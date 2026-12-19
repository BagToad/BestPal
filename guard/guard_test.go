package guard

import (
	"errors"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func resetRegistry(t *testing.T) {
	t.Helper()
	registry.Lock()
	previous := registry.factory
	registry.factory = nil
	registry.Unlock()
	t.Cleanup(func() {
		registry.Lock()
		registry.factory = previous
		registry.Unlock()
	})
}

type testEngine struct {
	Noop
	commands []*discordgo.ApplicationCommand
	intents  discordgo.Intent
}

func (e *testEngine) Commands() []*discordgo.ApplicationCommand { return e.commands }

func (e *testEngine) Intents() discordgo.Intent { return e.intents }

func TestDefaultEngineIsNoop(t *testing.T) {
	resetRegistry(t)
	engine, err := New(nil)
	require.NoError(t, err)
	require.IsType(t, Noop{}, engine)
	require.Empty(t, engine.Commands())
	require.Zero(t, engine.Intents())
	require.False(t, engine.HandleInteraction(nil, nil))
	calls := 0
	engine.RegisterHandlers(func(any) func() {
		calls++
		return func() {}
	})
	require.Zero(t, calls)
	require.Nil(t, ServiceFor(engine))
}

func TestRegisterFactoryPassesSessionAndRejectsDuplicates(t *testing.T) {
	resetRegistry(t)
	require.Error(t, RegisterFactory(nil))
	require.Error(t, RegisterEngine(nil))
	var typedNil *testEngine
	require.Error(t, RegisterEngine(typedNil))

	session := &discordgo.Session{}
	engine := &testEngine{intents: discordgo.IntentGuildVoiceStates}
	var seen *discordgo.Session
	require.NoError(t, RegisterFactory(func(s *discordgo.Session) (Engine, error) {
		seen = s
		return engine, nil
	}))
	require.Error(t, RegisterEngine(engine))
	got, err := New(session)
	require.NoError(t, err)
	require.Same(t, engine, got)
	require.Same(t, session, seen)
	require.Equal(t, discordgo.IntentGuildVoiceStates, got.Intents())
}

func TestRegisterEngine(t *testing.T) {
	resetRegistry(t)
	engine := &testEngine{commands: []*discordgo.ApplicationCommand{{Name: "example"}}}
	require.NoError(t, RegisterEngine(engine))
	got, err := New(nil)
	require.NoError(t, err)
	require.Same(t, engine, got)
	require.Equal(t, engine.commands, got.Commands())
}

func TestFactoryFailuresAreReturnedWithoutPrintingTheCause(t *testing.T) {
	resetRegistry(t)
	cause := errors.New("provider-specific detail")
	require.NoError(t, RegisterFactory(func(*discordgo.Session) (Engine, error) {
		return nil, cause
	}))
	_, err := New(nil)
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), cause.Error())

	registry.Lock()
	registry.factory = nil
	registry.Unlock()
	require.NoError(t, RegisterFactory(func(*discordgo.Session) (Engine, error) {
		var typedNil *testEngine
		return typedNil, nil
	}))
	_, err = New(nil)
	require.Error(t, err)
}

type testServiceEngine struct {
	testEngine
	hydrate func(*discordgo.Session) error
	jobs    map[string]func() error
}

func (e *testServiceEngine) HydrateServiceDiscordSession(s *discordgo.Session) error {
	return e.hydrate(s)
}

func (e *testServiceEngine) ScheduledFuncs() map[string]func() error { return e.jobs }

func TestOptionalServiceIsAdapted(t *testing.T) {
	cause := errors.New("provider-specific detail")
	session := &discordgo.Session{}
	var hydrated *discordgo.Session
	engine := &testServiceEngine{
		hydrate: func(s *discordgo.Session) error {
			hydrated = s
			return cause
		},
		jobs: map[string]func() error{
			"@hourly": func() error { return cause },
			"@daily":  func() error { return nil },
			"invalid": nil,
		},
	}
	service := ServiceFor(engine)
	require.NotNil(t, service)
	err := service.HydrateServiceDiscordSession(session)
	require.Same(t, session, hydrated)
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), cause.Error())

	jobs := service.ScheduledFuncs()
	require.Len(t, jobs, 3)
	err = jobs["@hourly"]()
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), cause.Error())
	require.NoError(t, jobs["@daily"]())
	require.Error(t, jobs["invalid"]())
}
