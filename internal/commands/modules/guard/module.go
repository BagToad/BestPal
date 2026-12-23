package guard

import (
	"errors"
	"slices"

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

func (m *Module) Register(cmds map[string]*types.Command, deps *types.Dependencies) {
	if deps != nil && deps.Config != nil {
		m.config = deps.Config
	}
	if binder, ok := m.provider().(guard.ConfigBinder); ok && m.config != nil {
		cfg := m.config
		binder.BindConfig(func(guildID, key string) (string, bool) {
			return cfg.ForGuild(guildID).OverrideValue(key)
		})
	}
	if binder, ok := m.provider().(guard.DatabaseBinder); ok && deps != nil && deps.DB != nil {
		if err := binder.BindDatabase(deps.DB.SQLDB()); err != nil {
			if m.config != nil && m.config.Logger != nil {
				m.config.Logger.Error("guard: provider initialization failed")
			}
		}
	}
	if cmds == nil {
		cmds = make(map[string]*types.Command)
	}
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

func (m *Module) ConfigSettings() []config.Setting {
	provider, ok := m.provider().(guard.ConfigProvider)
	if !ok {
		return nil
	}
	settings := provider.ConfigSettings()
	if settings == nil {
		return nil
	}
	out := make([]config.Setting, len(settings))
	for n, st := range settings {
		out[n] = config.Setting{
			Key:              st.Key,
			Category:         config.Category(st.Category),
			Label:            st.Label,
			Description:      st.Description,
			Kind:             config.Kind(st.Kind),
			Default:          st.Default,
			Topic:            st.Topic,
			TopicDescription: st.TopicDescription,
			Section:          st.Section,
			TextChannelOnly:  st.TextChannelOnly,
			VoiceChannelOnly: st.VoiceChannelOnly,
			Validate:         st.Validate,
			ValidateForGuild: st.ValidateForGuild,
		}
		if st.EnumOptions != nil {
			out[n].EnumOptions = make([]config.Option, len(st.EnumOptions))
			for i, opt := range st.EnumOptions {
				out[n].EnumOptions[i] = config.Option{Value: opt.Value, Label: opt.Label, Aliases: slices.Clone(opt.Aliases)}
			}
		}
	}
	return out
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
