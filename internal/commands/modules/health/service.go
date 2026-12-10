package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

const (
	// defaultMaxHeartbeatAge is slightly above discordgo's own 5-heartbeat
	// reconnect threshold (~206s for a 41.25s interval) so discordgo gets a
	// chance to reconnect itself before we treat the gateway as stale.
	defaultMaxHeartbeatAge = 4 * time.Minute

	// defaultStartupGrace allows initial startup before reporting failures.
	// It ends early as soon as the gateway passes one healthy check.
	defaultStartupGrace = 2 * time.Minute

	// defaultProbeGrace absorbs short Discord Op 7 reconnects (typically 2-5s)
	// before /healthz flips from 200 to 503.
	defaultProbeGrace = 1 * time.Minute

	// defaultWatchdogExitAfter is longer than the ACA liveness probe restart
	// window (~2 to 2.5m with 30s period and 3 failures) so ACA handles
	// restarts when configured, while the watchdog guarantees recovery even
	// without external probes.
	defaultWatchdogExitAfter = 5 * time.Minute

	// defaultLockRetryDelay avoids false alarms if TryRLock collides with a
	// brief Op 11 heartbeat ACK write.
	defaultLockRetryDelay = 50 * time.Millisecond

	watchdogSchedule = "@every 30s"
)

// Status represents a point-in-time gateway health evaluation.
type Status struct {
	State               string `json:"status"`
	Reason              string `json:"reason,omitempty"`
	HeartbeatAgeSeconds int64  `json:"heartbeat_age_seconds,omitempty"`
	UnhealthyForSeconds int64  `json:"unhealthy_for_seconds,omitempty"`
	HTTPCode            int    `json:"-"`
}

// Service tracks Discord gateway health, serves /healthz, and runs the
// scheduled watchdog fallback.
type Service struct {
	types.BaseService
	config *config.Config

	maxHeartbeatAge   time.Duration
	startupGrace      time.Duration
	probeGrace        time.Duration
	watchdogExitAfter time.Duration
	lockRetryDelay    time.Duration

	now     func() time.Time
	probeFn func(sess *discordgo.Session) (healthy bool, heartbeatAge time.Duration, reason string)
	exitFn  func(code int)

	mu              sync.Mutex
	startedAt       time.Time
	everHealthy     bool
	unhealthySince  time.Time
	unhealthyReason string
	server          *http.Server
	addr            string
}

// NewService creates a health service with production defaults.
func NewService(cfg *config.Config) *Service {
	s := &Service{
		config:            cfg,
		maxHeartbeatAge:   defaultMaxHeartbeatAge,
		startupGrace:      defaultStartupGrace,
		probeGrace:        defaultProbeGrace,
		watchdogExitAfter: defaultWatchdogExitAfter,
		lockRetryDelay:    defaultLockRetryDelay,
		now:               time.Now,
		exitFn:            os.Exit,
	}
	s.probeFn = s.defaultProbeSession
	s.startedAt = s.now()
	return s
}

// HydrateServiceDiscordSession binds the Discord session and starts the
// /healthz HTTP server when GAMERPAL_HEALTH_ADDR is configured.
func (s *Service) HydrateServiceDiscordSession(sess *discordgo.Session) error {
	s.mu.Lock()
	s.Session = sess
	s.startedAt = s.now()
	alreadyListening := s.server != nil
	s.mu.Unlock()

	if !alreadyListening && s.config != nil {
		if addr := s.config.GetHealthAddr(); addr != "" {
			if err := s.startHTTPServer(addr); err != nil {
				s.warnf("health: failed to start HTTP server on %s: %v", addr, err)
			}
		}
	}
	return nil
}

// ScheduledFuncs registers the periodic watchdog tick with the bot scheduler.
func (s *Service) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{
		watchdogSchedule: s.watchdogTick,
	}
}

// ListenAddr returns the bound HTTP listen address, or empty if not serving.
func (s *Service) ListenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Stop gracefully shuts down the /healthz HTTP server if running.
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.server
	s.server = nil
	s.addr = ""
	s.mu.Unlock()

	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

func (s *Service) startHTTPServer(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}

	s.mu.Lock()
	s.server = srv
	s.addr = ln.Addr().String()
	s.mu.Unlock()

	s.infof("health: listening on %s", ln.Addr().String())

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.warnf("health: HTTP server stopped unexpectedly: %v", err)
		}
	}()
	return nil
}

func (s *Service) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	st, _ := s.Evaluate()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st.HTTPCode)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(st)
}

func (s *Service) watchdogTick() error {
	st, unhealthyFor := s.Evaluate()
	if st.State == "unhealthy" && unhealthyFor >= s.watchdogExitAfter {
		s.errorf("health: gateway unhealthy for %s (%s); exiting to trigger restart",
			unhealthyFor.Round(time.Second), st.Reason)
		s.exitFn(1)
	}
	return nil
}

// Evaluate checks Discord gateway liveness and updates unhealthy-duration state.
func (s *Service) Evaluate() (Status, time.Duration) {
	s.mu.Lock()
	sess := s.Session
	s.mu.Unlock()

	healthy, hbAge, reason := s.probeFn(sess)
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()

	if healthy {
		if !s.unhealthySince.IsZero() {
			s.infof("health: gateway recovered after %s", now.Sub(s.unhealthySince).Round(time.Second))
			s.unhealthySince = time.Time{}
			s.unhealthyReason = ""
		}
		s.everHealthy = true
		return Status{
			State:               "ok",
			HeartbeatAgeSeconds: int64(hbAge / time.Second),
			HTTPCode:            http.StatusOK,
		}, 0
	}

	if !s.everHealthy && now.Sub(s.startedAt) < s.startupGrace {
		return Status{
			State:    "starting",
			Reason:   reason,
			HTTPCode: http.StatusOK,
		}, 0
	}

	if s.unhealthySince.IsZero() {
		s.unhealthySince = now
		s.unhealthyReason = reason
		s.warnf("health: gateway unhealthy: %s", reason)
	} else if s.unhealthyReason != reason {
		s.unhealthyReason = reason
		s.warnf("health: gateway unhealthy reason changed: %s", reason)
	}

	unhealthyFor := now.Sub(s.unhealthySince)
	if unhealthyFor < 0 {
		unhealthyFor = 0
	}

	if unhealthyFor < s.probeGrace {
		return Status{
			State:               "degraded",
			Reason:              reason,
			UnhealthyForSeconds: int64(unhealthyFor / time.Second),
			HTTPCode:            http.StatusOK,
		}, unhealthyFor
	}

	return Status{
		State:               "unhealthy",
		Reason:              reason,
		UnhealthyForSeconds: int64(unhealthyFor / time.Second),
		HTTPCode:            http.StatusServiceUnavailable,
	}, unhealthyFor
}

// defaultProbeSession inspects discordgo.Session without blocking. TryRLock
// catches the discordgo Open()/Op 9 self-deadlock on Session.RWMutex without
// hanging the caller or leaking goroutines, and gives race-free reads of
// DataReady and LastHeartbeatAck.
func (s *Service) defaultProbeSession(sess *discordgo.Session) (bool, time.Duration, string) {
	if sess == nil {
		return false, 0, "discord session not initialized"
	}

	if !sess.TryRLock() {
		if s.lockRetryDelay > 0 {
			time.Sleep(s.lockRetryDelay)
		}
		if !sess.TryRLock() {
			return false, 0, "discord session lock held"
		}
	}
	dataReady := sess.DataReady
	lastAck := sess.LastHeartbeatAck
	sess.RUnlock()

	if !dataReady {
		return false, 0, "discord gateway not ready"
	}
	if lastAck.IsZero() {
		return false, 0, "no discord heartbeat ack recorded"
	}

	age := s.now().Sub(lastAck)
	if age < 0 {
		age = 0
	}
	if age > s.maxHeartbeatAge {
		return false, age, fmt.Sprintf("discord heartbeat ack stale (%s)", age.Round(time.Second))
	}
	return true, age, ""
}

func (s *Service) infof(format string, args ...any) {
	if s.config != nil && s.config.Logger != nil {
		s.config.Logger.Infof(format, args...)
	}
}

func (s *Service) warnf(format string, args ...any) {
	if s.config != nil && s.config.Logger != nil {
		s.config.Logger.Warnf(format, args...)
	}
}

func (s *Service) errorf(format string, args ...any) {
	if s.config != nil && s.config.Logger != nil {
		s.config.Logger.Errorf(format, args...)
	}
}
