package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestService(t *testing.T, clock *fakeClock, kv map[string]any) *Service {
	t.Helper()
	cfg := config.NewMockConfig(kv)
	svc := NewService(cfg)
	svc.now = clock.Now
	svc.lockRetryDelay = 0
	svc.startedAt = clock.Now()
	return svc
}

func TestDefaultProbeSession_DetectsDeadlockAndStaleHeartbeat(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 9, 20, 55, 0, 0, time.UTC)}
	svc := newTestService(t, clock, nil)

	sess := &discordgo.Session{
		DataReady:        true,
		LastHeartbeatAck: clock.Now().Add(-20 * time.Second),
	}
	require.NoError(t, svc.HydrateServiceDiscordSession(sess))

	// Healthy session passes immediately.
	st, dur := svc.Evaluate()
	require.Equal(t, http.StatusOK, st.HTTPCode)
	require.Equal(t, "ok", st.State)
	require.Equal(t, int64(20), st.HeartbeatAgeSeconds)
	require.Zero(t, dur)

	// Simulate the discordgo Open()/Op 9 self-deadlock holding Session.Lock().
	sess.Lock()
	locked := true
	defer func() {
		if locked {
			sess.Unlock()
		}
	}()

	// Within probeGrace, status is degraded (200) so brief reconnects don't restart.
	st, _ = svc.Evaluate()
	require.Equal(t, http.StatusOK, st.HTTPCode)
	require.Equal(t, "degraded", st.State)
	require.Equal(t, "discord session lock held", st.Reason)

	// Once probeGrace elapses, /healthz reports 503 unhealthy.
	clock.Advance(defaultProbeGrace)
	st, dur = svc.Evaluate()
	require.Equal(t, http.StatusServiceUnavailable, st.HTTPCode)
	require.Equal(t, "unhealthy", st.State)
	require.Equal(t, defaultProbeGrace, dur)

	// Releasing the lock (with a fresh heartbeat) recovers cleanly.
	sess.LastHeartbeatAck = clock.Now().Add(-10 * time.Second)
	sess.Unlock()
	locked = false

	st, dur = svc.Evaluate()
	require.Equal(t, http.StatusOK, st.HTTPCode)
	require.Equal(t, "ok", st.State)
	require.Zero(t, dur)

	// Advancing time past maxHeartbeatAge flags stale heartbeats.
	clock.Advance(defaultMaxHeartbeatAge + 15*time.Second)
	st, _ = svc.Evaluate()
	require.Equal(t, "degraded", st.State)
	require.Contains(t, st.Reason, "heartbeat ack stale")

	clock.Advance(defaultProbeGrace)
	st, _ = svc.Evaluate()
	require.Equal(t, http.StatusServiceUnavailable, st.HTTPCode)
	require.Equal(t, "unhealthy", st.State)

	// DataReady == false also flags unhealthy.
	sess.LastHeartbeatAck = clock.Now()
	sess.DataReady = false
	st, _ = svc.Evaluate()
	require.Equal(t, http.StatusServiceUnavailable, st.HTTPCode)
	require.Equal(t, "discord gateway not ready", st.Reason)
}

func TestWatchdogExitsAfterThresholdAndResetsOnRecovery(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)}
	svc := newTestService(t, clock, nil)

	healthy := true
	svc.probeFn = func(*discordgo.Session) (bool, time.Duration, string) {
		if healthy {
			return true, 5 * time.Second, ""
		}
		return false, 0, "discord session lock held"
	}

	var exitCodes []int
	svc.exitFn = func(code int) { exitCodes = append(exitCodes, code) }

	// Mark healthy once so startupGrace no longer applies.
	require.NoError(t, svc.watchdogTick())
	require.Empty(t, exitCodes)

	// Become unhealthy, stay below watchdogExitAfter, then recover: no exit.
	healthy = false
	require.NoError(t, svc.watchdogTick())
	clock.Advance(defaultWatchdogExitAfter - 30*time.Second)
	require.NoError(t, svc.watchdogTick())
	require.Empty(t, exitCodes)

	healthy = true
	require.NoError(t, svc.watchdogTick())
	require.Empty(t, exitCodes)

	// Unhealthy again: timer starts fresh and only exits at full threshold.
	healthy = false
	require.NoError(t, svc.watchdogTick())
	clock.Advance(defaultWatchdogExitAfter - time.Second)
	require.NoError(t, svc.watchdogTick())
	require.Empty(t, exitCodes)

	clock.Advance(time.Second)
	require.NoError(t, svc.watchdogTick())
	require.Equal(t, []int{1}, exitCodes)
}

func TestStartupGraceMasksInitialNotReady(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)}
	svc := newTestService(t, clock, nil)
	svc.probeFn = func(*discordgo.Session) (bool, time.Duration, string) {
		return false, 0, "discord gateway not ready"
	}

	st, _ := svc.Evaluate()
	require.Equal(t, http.StatusOK, st.HTTPCode)
	require.Equal(t, "starting", st.State)

	// After startupGrace passes, normal unhealthy tracking begins.
	clock.Advance(defaultStartupGrace)
	st, _ = svc.Evaluate()
	require.Equal(t, http.StatusOK, st.HTTPCode)
	require.Equal(t, "degraded", st.State)

	clock.Advance(defaultProbeGrace)
	st, _ = svc.Evaluate()
	require.Equal(t, http.StatusServiceUnavailable, st.HTTPCode)
	require.Equal(t, "unhealthy", st.State)
}

func TestHealthzHTTPServer(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)}
	svc := newTestService(t, clock, map[string]any{"health_addr": "127.0.0.1:0"})

	sess := &discordgo.Session{
		DataReady:        true,
		LastHeartbeatAck: clock.Now().Add(-12 * time.Second),
	}
	require.NoError(t, svc.HydrateServiceDiscordSession(sess))
	defer func() {
		require.NoError(t, svc.Stop(context.Background()))
	}()

	addr := svc.ListenAddr()
	require.NotEmpty(t, addr)

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	resp, err := client.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body Status
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Equal(t, "ok", body.State)
	require.Equal(t, int64(12), body.HeartbeatAgeSeconds)

	// Lock the session and advance past probeGrace: /healthz returns 503.
	sess.Lock()
	defer sess.Unlock()

	resp2, err := client.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	resp2.Body.Close()
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	clock.Advance(defaultProbeGrace)
	resp3, err := client.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	defer resp3.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp3.StatusCode)

	var body3 Status
	require.NoError(t, json.NewDecoder(resp3.Body).Decode(&body3))
	require.Equal(t, "unhealthy", body3.State)
	require.Equal(t, "discord session lock held", body3.Reason)
}
