// Package guard defines an optional integration point for Discord providers.
package guard

import (
	"database/sql"
	"errors"
	"reflect"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// Engine is a Discord provider. Commands are registered globally; the provider
// handles their interactions and any component or modal it recognizes.
type Engine interface {
	Commands() []*discordgo.ApplicationCommand
	// HandleInteraction returns true when it claimed an interaction, including
	// when it acknowledges it asynchronously. Return false for unowned components
	// and modals so other modules can keep handling them.
	HandleInteraction(*discordgo.Session, *discordgo.InteractionCreate) bool
	// RegisterHandlers receives Session.AddHandler. Providers may register typed
	// DiscordGo handlers or raw gateway handlers through it.
	RegisterHandlers(add func(any) func())
	// Intents are added to the bot's existing gateway intents, not substituted.
	Intents() discordgo.Intent
}

// DatabaseBinder is optional. The database is borrowed from the bot and retains
// its existing connection configuration. Providers must not close it.
type DatabaseBinder interface {
	BindDatabase(*sql.DB) error
}

// Service is optional. An engine that also implements it participates in the
// normal module service initialization and scheduler registration.
type Service interface {
	HydrateServiceDiscordSession(*discordgo.Session) error
	ScheduledFuncs() map[string]func() error
}

// ServiceFor adapts an optional provider service without exposing provider types
// or errors in public module and scheduler logs.
func ServiceFor(engine Engine) Service {
	service, ok := engine.(Service)
	if !ok {
		return nil
	}
	return serviceAdapter{service}
}

type serviceAdapter struct{ service Service }

func (s serviceAdapter) HydrateServiceDiscordSession(session *discordgo.Session) error {
	return SafeError("guard: provider service initialization failed", s.service.HydrateServiceDiscordSession(session))
}

func (s serviceAdapter) ScheduledFuncs() map[string]func() error {
	funcs := s.service.ScheduledFuncs()
	if funcs == nil {
		return nil
	}
	wrapped := make(map[string]func() error, len(funcs))
	for schedule, fn := range funcs {
		if fn == nil {
			wrapped[schedule] = func() error { return errors.New("guard: nil provider scheduled task") }
			continue
		}
		wrapped[schedule] = func() error {
			return SafeError("guard: provider scheduled task failed", fn())
		}
	}
	return wrapped
}

// Noop is the default engine. It adds no commands, handlers, or intents.
type Noop struct{}

func (Noop) Commands() []*discordgo.ApplicationCommand { return nil }

func (Noop) HandleInteraction(*discordgo.Session, *discordgo.InteractionCreate) bool {
	return false
}

func (Noop) RegisterHandlers(func(any) func()) {}

func (Noop) Intents() discordgo.Intent { return 0 }

var _ Engine = Noop{}

// Factory constructs a provider with the bot's Discord session.
type Factory func(*discordgo.Session) (Engine, error)

var registry struct {
	sync.RWMutex
	factory Factory
}

// RegisterFactory installs a provider factory. It is intended for process
// startup, before Bot.New. A duplicate registration is an error.
func RegisterFactory(factory Factory) error {
	if factory == nil {
		return errors.New("guard: nil provider factory")
	}
	registry.Lock()
	defer registry.Unlock()
	if registry.factory != nil {
		return errors.New("guard: provider already registered")
	}
	registry.factory = factory
	return nil
}

// RegisterEngine installs an already constructed provider.
func RegisterEngine(engine Engine) error {
	if nilEngine(engine) {
		return errors.New("guard: nil provider")
	}
	return RegisterFactory(func(*discordgo.Session) (Engine, error) { return engine, nil })
}

// New returns the registered provider or the default no-op. Factory errors are
// returned to the bot so a configured provider cannot silently disappear.
func New(session *discordgo.Session) (Engine, error) {
	registry.RLock()
	factory := registry.factory
	registry.RUnlock()
	if factory == nil {
		return Noop{}, nil
	}
	engine, err := factory(session)
	if err != nil {
		return nil, SafeError("guard: provider initialization failed", err)
	}
	if nilEngine(engine) {
		return nil, errors.New("guard: provider factory returned nil")
	}
	return engine, nil
}

// The cause remains available to callers but is not printed in public logs.
type providerError struct {
	message string
	cause   error
}

func (e providerError) Error() string { return e.message }

func (e providerError) Unwrap() error { return e.cause }

// SafeError preserves the cause for callers but only prints the generic message.
func SafeError(message string, err error) error {
	if err == nil {
		return nil
	}
	return providerError{message: message, cause: err}
}

func nilEngine(engine Engine) bool {
	if engine == nil {
		return true
	}
	switch v := reflect.ValueOf(engine); v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
