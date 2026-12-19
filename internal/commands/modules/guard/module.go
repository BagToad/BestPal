package guard

import (
	"errors"

	"gamerpal/guard"
	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

// Module bridges the optional provider to command, interaction and service routing.
type Module struct {
	engine   guard.Engine
	config   *config.Config
	commands map[string]struct{}
	err      error
}

func New(deps *types.Dependencies) *Module {
	var engine guard.Engine = guard.Noop{}
	if deps != nil && deps.Guard != nil {
		engine = deps.Guard
	}
	var cfg *config.Config
	if deps != nil {
		cfg = deps.Config
	}
	return &Module{engine: engine, config: cfg, commands: make(map[string]struct{})}
}

func (m *Module) Register(cmds map[string]*types.Command, _ *types.Dependencies) {
	if m.commands == nil {
		m.commands = make(map[string]struct{})
	}
	for _, definition := range m.provider().Commands() {
		if definition == nil || definition.Name == "" {
			m.err = errors.Join(m.err, errors.New("guard: invalid command definition"))
			continue
		}
		if commandExists(cmds, definition.Name) {
			m.err = errors.Join(m.err, errors.New("guard: command name already registered"))
			continue
		}
		cmds[definition.Name] = &types.Command{
			ApplicationCommand: definition,
			HandlerFunc:        m.handleCommand,
		}
		m.commands[definition.Name] = struct{}{}
	}
}

func commandExists(cmds map[string]*types.Command, name string) bool {
	if _, exists := cmds[name]; exists {
		return true
	}
	for _, cmd := range cmds {
		if cmd != nil && cmd.ApplicationCommand != nil && cmd.ApplicationCommand.Name == name {
			return true
		}
	}
	return false
}

// Err reports invalid or colliding definitions without logging provider command names.
func (m *Module) Err() error { return m.err }

func (m *Module) Service() types.ModuleService {
	return guard.ServiceFor(m.provider())
}

func (m *Module) Intents() discordgo.Intent { return m.provider().Intents() }

func (m *Module) RegisterHandlers(add func(any) func()) {
	if add != nil {
		m.provider().RegisterHandlers(add)
	}
}

func (m *Module) HandleInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) bool {
	if i == nil || i.Interaction == nil || i.Data == nil {
		return false
	}
	return m.provider().HandleInteraction(s, i)
}

func (m *Module) HandlesCommand(name string) bool {
	_, exists := m.commands[name]
	return exists
}

func (m *Module) HasCommands() bool { return len(m.commands) != 0 }

func (m *Module) provider() guard.Engine {
	if m == nil || m.engine == nil {
		return guard.Noop{}
	}
	return m.engine
}

func (m *Module) handleCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !m.HandleInteraction(s, i) {
		m.warnUnhandled()
		m.respond(s, i, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "Unable to handle this interaction.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
	}
}

func (m *Module) HandleAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !m.HandleInteraction(s, i) {
		m.warnUnhandled()
		m.respond(s, i, &discordgo.InteractionResponse{
			Type: discordgo.InteractionApplicationCommandAutocompleteResult,
			Data: &discordgo.InteractionResponseData{Choices: []*discordgo.ApplicationCommandOptionChoice{}},
		})
	}
}

func (m *Module) warnUnhandled() {
	if m.config != nil && m.config.Logger != nil {
		m.config.Logger.Warn("guard: command interaction was not handled")
	}
}

func (m *Module) respond(s *discordgo.Session, i *discordgo.InteractionCreate, response *discordgo.InteractionResponse) {
	if s == nil || i == nil || i.Interaction == nil {
		return
	}
	if err := s.InteractionRespond(i.Interaction, response); err != nil {
		if m.config != nil && m.config.Logger != nil {
			m.config.Logger.Warn("guard: failed to acknowledge unhandled command interaction")
		}
	}
}
