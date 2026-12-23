package commands

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gamerpal/guard"
	guardmodule "gamerpal/internal/commands/modules/guard"
	"gamerpal/internal/commands/modules/lfg"
	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type testGuardEngine struct {
	commands []*discordgo.ApplicationCommand
	handle   func(*discordgo.Session, *discordgo.InteractionCreate) bool
	handlers func(func(any) func())
	intents  discordgo.Intent
}

func (e *testGuardEngine) Commands() []*discordgo.ApplicationCommand { return e.commands }

func (e *testGuardEngine) HandleInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) bool {
	if e.handle != nil {
		return e.handle(s, i)
	}
	return false
}

func (e *testGuardEngine) RegisterHandlers(add func(any) func()) {
	if e.handlers != nil {
		e.handlers(add)
	}
}

func (e *testGuardEngine) Intents() discordgo.Intent { return e.intents }

type configGuardEngine struct {
	testGuardEngine
	settings []guard.Setting
	get      func(string, string) (string, bool)
}

type databaseGuardEngine struct {
	configGuardEngine
	conn *sql.DB
	err  error
}

func (e *databaseGuardEngine) BindDatabase(conn *sql.DB) error {
	e.conn = conn
	return e.err
}

func TestGuardDatabaseBindingFailurePreservesRegistration(t *testing.T) {
	cfg := config.NewMockConfig(map[string]any{"database_path": filepath.Join(t.TempDir(), "commands.db")})
	var output bytes.Buffer
	cfg.Logger.SetOutput(&output)
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	handled := false
	engine := &databaseGuardEngine{
		configGuardEngine: configGuardEngine{
			testGuardEngine: testGuardEngine{
				commands: []*discordgo.ApplicationCommand{{Name: "example"}},
				handle: func(*discordgo.Session, *discordgo.InteractionCreate) bool {
					handled = true
					return true
				},
			},
			settings: []guard.Setting{{Key: "example", Category: guard.CategoryMisc, Kind: guard.KindBool}},
		},
		err: errors.New("provider-specific detail"),
	}
	h := NewModuleHandlerWithGuard(cfg, session, engine)
	t.Cleanup(func() { require.NoError(t, h.GetDB().Close()) })
	require.Same(t, h.GetDB().SQLDB(), engine.conn)
	require.NoError(t, h.Validate())
	require.NoError(t, engine.conn.Ping())
	require.NotNil(t, h.GetModule("ping"))
	require.NotNil(t, h.commands["ping"])
	require.NotNil(t, h.commands["example"])
	_, found := h.CollectConfigSettings().Get("example")
	require.True(t, found)
	require.NotNil(t, engine.get)
	h.HandleInteraction(session, slashInteraction("example"))
	require.True(t, handled, "the provider keeps responsibility for interaction feedback")
	require.Contains(t, output.String(), "guard: provider initialization failed")
	require.NotContains(t, output.String(), engine.err.Error())
}

func (e *configGuardEngine) ConfigSettings() []guard.Setting { return e.settings }

func (e *configGuardEngine) BindConfig(get func(string, string) (string, bool)) { e.get = get }

type guardRoundTripper func(*http.Request) (*http.Response, error)

func (f guardRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newGuardHandler(t *testing.T, engine *testGuardEngine) (*ModuleHandler, *guardmodule.Module) {
	t.Helper()
	cfg := config.NewMockConfig(nil)
	deps := &types.Dependencies{Config: cfg}
	if engine != nil {
		deps.Guard = engine
	}
	mod := guardmodule.New(deps)
	h := &ModuleHandler{
		config:   cfg,
		commands: make(map[string]*types.Command),
		modules: map[string]types.CommandModule{
			"guard": mod,
			"lfg":   lfg.New(deps),
		},
	}
	return h, mod
}

func slashInteraction(name string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionApplicationCommand,
		Data: discordgo.ApplicationCommandInteractionData{Name: name},
	}}
}

func autocompleteInteraction(name string) *discordgo.InteractionCreate {
	i := slashInteraction(name)
	i.Type = discordgo.InteractionApplicationCommandAutocomplete
	return i
}

func componentInteraction(id string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent,
		Data: discordgo.MessageComponentInteractionData{CustomID: id},
	}}
}

func modalInteraction(id string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionModalSubmit,
		Data: discordgo.ModalSubmitInteractionData{CustomID: id},
	}}
}

func TestGuardDefaultLeavesRoutingAndRegistrationsAlone(t *testing.T) {
	h, mod := newGuardHandler(t, nil)
	h.commands["public"] = &types.Command{ApplicationCommand: &discordgo.ApplicationCommand{Name: "public"}}
	mod.Register(h.commands, nil)
	require.NoError(t, h.Validate())
	require.Len(t, h.commands, 1)
	require.Nil(t, mod.Service())
	require.Zero(t, mod.Intents())
	require.False(t, mod.HandlesCommand("unknown"))
	require.False(t, mod.HandleInteraction(nil, componentInteraction("unknown")))
	registrations := 0
	mod.RegisterHandlers(func(any) func() {
		registrations++
		return func() {}
	})
	require.Zero(t, registrations)
	h.HandleComponentInteraction(nil, componentInteraction("unknown"))
	h.HandleModalSubmit(nil, modalInteraction("unknown"))
	h.HandleAutocomplete(nil, autocompleteInteraction("unknown"))
}

func TestGuardDispatchesRegisteredCommandsAndAutocomplete(t *testing.T) {
	permissions := int64(discordgo.PermissionBanMembers)
	definition := &discordgo.ApplicationCommand{
		Name: "provider-command", Type: discordgo.ChatApplicationCommand, DefaultMemberPermissions: &permissions,
	}
	contextDefinition := &discordgo.ApplicationCommand{Name: "Provider action", Type: discordgo.MessageApplicationCommand}
	var calls []discordgo.InteractionType
	engine := &testGuardEngine{
		commands: []*discordgo.ApplicationCommand{definition, contextDefinition},
		handle: func(_ *discordgo.Session, i *discordgo.InteractionCreate) bool {
			calls = append(calls, i.Type)
			return true
		},
	}
	h, mod := newGuardHandler(t, engine)
	publicCalls := 0
	h.commands["public"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{Name: "public"},
		HandlerFunc:        func(*discordgo.Session, *discordgo.InteractionCreate) { publicCalls++ },
	}
	mod.Register(h.commands, nil)
	require.NoError(t, h.Validate())
	require.Same(t, definition, h.commands["provider-command"].ApplicationCommand)
	require.Same(t, contextDefinition, h.commands["Provider action"].ApplicationCommand)

	h.HandleInteraction(nil, slashInteraction("provider-command"))
	h.HandleInteraction(nil, slashInteraction("Provider action"))
	h.HandleAutocomplete(nil, autocompleteInteraction("provider-command"))
	h.HandleAutocomplete(nil, autocompleteInteraction("unknown"))
	h.HandleInteraction(nil, slashInteraction("public"))
	require.Equal(t, []discordgo.InteractionType{
		discordgo.InteractionApplicationCommand,
		discordgo.InteractionApplicationCommand,
		discordgo.InteractionApplicationCommandAutocomplete,
	}, calls)
	require.Equal(t, 1, publicCalls)
}

func TestGuardComponentsAndModalsPreserveExistingRouting(t *testing.T) {
	var calls []string
	engine := &testGuardEngine{handle: func(_ *discordgo.Session, i *discordgo.InteractionCreate) bool {
		switch i.Type {
		case discordgo.InteractionMessageComponent:
			calls = append(calls, i.MessageComponentData().CustomID)
			return i.MessageComponentData().CustomID == "provider:component"
		case discordgo.InteractionModalSubmit:
			calls = append(calls, i.ModalSubmitData().CustomID)
			return i.ModalSubmitData().CustomID == "provider:modal"
		}
		return false
	}}
	h, mod := newGuardHandler(t, engine)
	mod.Register(h.commands, nil)
	h.HandleComponentInteraction(nil, componentInteraction("provider:component"))
	h.HandleModalSubmit(nil, modalInteraction("provider:modal"))
	h.HandleComponentInteraction(nil, componentInteraction("unowned"))
	h.HandleModalSubmit(nil, modalInteraction("unowned"))
	// LFG's own prefixes cannot be taken over, including a valid ID whose
	// handler returns without network access when IGDB is not configured.
	h.HandleComponentInteraction(nil, componentInteraction("lfg_more_suggestions::example"))
	h.HandleModalSubmit(nil, modalInteraction("lfg_unknown"))
	// Existing central prefixes also keep precedence.
	h.HandleComponentInteraction(nil, componentInteraction("c4:example"))
	h.HandleModalSubmit(nil, modalInteraction("config:example"))
	require.Equal(t, []string{"provider:component", "provider:modal", "unowned", "unowned"}, calls)
}

func TestGuardRejectsInvalidAndCollidingCommandsWithoutReplacingPublicCommands(t *testing.T) {
	original := &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{Name: "public"},
	}
	engine := &testGuardEngine{commands: []*discordgo.ApplicationCommand{
		nil, {}, {Name: "public"}, {Name: "provider-command"}, {Name: "provider-command"},
	}}
	h, mod := newGuardHandler(t, engine)
	h.commands["public"] = original
	mod.Register(h.commands, nil)
	require.Same(t, original, h.commands["public"])
	require.Same(t, engine.commands[3], h.commands["provider-command"].ApplicationCommand)
	require.Error(t, h.Validate())
	require.NotContains(t, h.Validate().Error(), "provider-command")
	require.Error(t, h.RegisterCommands(nil))
}

func TestGuardUnhandledRegisteredCommandLogsNoProviderDetails(t *testing.T) {
	engine := &testGuardEngine{commands: []*discordgo.ApplicationCommand{{Name: "provider-command"}}}
	h, mod := newGuardHandler(t, engine)
	var output bytes.Buffer
	h.config.Logger.SetOutput(&output)
	mod.Register(h.commands, nil)
	h.HandleInteraction(nil, slashInteraction("provider-command"))
	h.HandleAutocomplete(nil, autocompleteInteraction("provider-command"))
	require.Contains(t, output.String(), "guard: command interaction was not handled")
	require.NotContains(t, output.String(), "provider-command")
}

func TestGuardRegistersAfterPublicModules(t *testing.T) {
	cfg := config.NewMockConfig(map[string]any{"database_path": filepath.Join(t.TempDir(), "commands.db")})
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	engine := &testGuardEngine{commands: []*discordgo.ApplicationCommand{
		{Name: "ping"}, {Name: "provider-command"},
	}}
	h := NewModuleHandlerWithGuard(cfg, session, engine)
	t.Cleanup(func() { require.NoError(t, h.GetDB().Close()) })
	require.Error(t, h.Validate())
	require.NotSame(t, engine.commands[0], h.commands["ping"].ApplicationCommand)
	require.Same(t, engine.commands[1], h.commands["provider-command"].ApplicationCommand)
}

func TestGuardCommandUnregistrationLogsNoProviderDetails(t *testing.T) {
	engine := &testGuardEngine{commands: []*discordgo.ApplicationCommand{{Name: "provider-command"}}}
	h, mod := newGuardHandler(t, engine)
	var output bytes.Buffer
	h.config.Logger.SetOutput(&output)
	mod.Register(h.commands, nil)
	h.logCommandUnregister("provider-command", nil)
	h.logCommandUnregister("provider-command", errors.New("provider-specific detail"))
	h.logCommandUnregister("public", nil)
	require.Contains(t, output.String(), "guard: unregistered provider command")
	require.Contains(t, output.String(), "guard: error deleting provider command")
	require.Contains(t, output.String(), "Unregistered command: public")
	require.NotContains(t, output.String(), "provider-command")
	require.NotContains(t, output.String(), "provider-specific detail")
}

func TestGuardCommandRegistrationPreservesPermissionsAndSanitizesErrors(t *testing.T) {
	permissions := int64(discordgo.PermissionBanMembers)
	engine := &testGuardEngine{commands: []*discordgo.ApplicationCommand{{
		Name: "provider-command", DefaultMemberPermissions: &permissions,
	}}}
	h, mod := newGuardHandler(t, engine)
	mod.Register(h.commands, nil)
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	session.State.User = &discordgo.User{ID: "application"}
	session.Client = &http.Client{Transport: guardRoundTripper(func(req *http.Request) (*http.Response, error) {
		var definitions []*discordgo.ApplicationCommand
		require.NoError(t, json.NewDecoder(req.Body).Decode(&definitions))
		require.Len(t, definitions, 1)
		require.Equal(t, "provider-command", definitions[0].Name)
		require.Equal(t, &permissions, definitions[0].DefaultMemberPermissions)
		return &http.Response{
			StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"message":"provider-command"}`)),
		}, nil
	})}
	err = h.RegisterCommands(session)
	require.Error(t, err)
	var rest *discordgo.RESTError
	require.ErrorAs(t, err, &rest)
	require.NotContains(t, err.Error(), "provider-command")
}

func TestGuardRegistersTypedAndRawDiscordEvents(t *testing.T) {
	var events []reflect.Type
	record := func(e any) { events = append(events, reflect.TypeOf(e)) }
	engine := &testGuardEngine{
		intents: discordgo.IntentGuildVoiceStates | discordgo.IntentGuildMessageTyping | discordgo.IntentAutoModerationExecution,
		handlers: func(add func(any) func()) {
			add(func(_ *discordgo.Session, e *discordgo.GuildMemberAdd) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.GuildMemberUpdate) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.MessageCreate) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.MessageUpdate) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.MessageDelete) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.TypingStart) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.VoiceStateUpdate) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.AutoModerationActionExecution) { record(e) })
			add(func(_ *discordgo.Session, e *discordgo.Event) { record(e) })
		},
	}
	_, mod := newGuardHandler(t, engine)
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	var handlers []reflect.Value
	mod.RegisterHandlers(func(handler any) func() {
		handlers = append(handlers, reflect.ValueOf(handler))
		return session.AddHandler(handler)
	})
	require.Equal(t, engine.intents, mod.Intents())
	require.Len(t, handlers, 9)
	for _, handler := range handlers {
		event := reflect.New(handler.Type().In(1).Elem())
		handler.Call([]reflect.Value{reflect.ValueOf(session), event})
	}
	require.Equal(t, []reflect.Type{
		reflect.TypeFor[*discordgo.GuildMemberAdd](),
		reflect.TypeFor[*discordgo.GuildMemberUpdate](),
		reflect.TypeFor[*discordgo.MessageCreate](),
		reflect.TypeFor[*discordgo.MessageUpdate](),
		reflect.TypeFor[*discordgo.MessageDelete](),
		reflect.TypeFor[*discordgo.TypingStart](),
		reflect.TypeFor[*discordgo.VoiceStateUpdate](),
		reflect.TypeFor[*discordgo.AutoModerationActionExecution](),
		reflect.TypeFor[*discordgo.Event](),
	}, events)
}

func TestGuardSettingsAreCollectedIntoPublicRegistry(t *testing.T) {
	cfg := config.NewMockConfig(map[string]any{"database_path": filepath.Join(t.TempDir(), "commands.db")})
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	engine := &configGuardEngine{settings: []guard.Setting{
		{Key: "example_role", Category: "Example category", Label: "Example roles", Kind: guard.KindRoleList},
		{Key: "example_channels", Category: "Example category", Label: "Example channels", Kind: guard.KindChannelList, VoiceChannelOnly: true},
		{Key: "example_bool", Category: guard.CategoryMisc, Label: "Example switch", Kind: guard.KindBool, Default: true},
	}}
	h := NewModuleHandlerWithGuard(cfg, session, engine)
	t.Cleanup(func() { require.NoError(t, h.GetDB().Close()) })
	reg := h.CollectConfigSettings()
	cfg.ApplyRegistry(reg)
	require.Contains(t, reg.Categories(), config.Category("Example category"))
	require.Len(t, reg.ByCategory("Example category"), 2)
	st, ok := reg.Get("example_role")
	require.True(t, ok)
	require.Equal(t, config.KindRoleList, st.Kind)
	require.Equal(t, "guard", reg.Owner("example_role"))
	require.True(t, reg.HasOwner("guard"))
	require.Equal(t, "core", reg.Owner(config.KeyModActionLogChannelID))
	st, ok = reg.Get("example_channels")
	require.True(t, ok)
	require.True(t, st.VoiceChannelOnly)
	st, ok = reg.Get("example_bool")
	require.True(t, ok)
	require.Equal(t, true, st.Default)
	require.NotNil(t, engine.get)
	require.NoError(t, cfg.ForGuild("guild").SetOverride("example_bool", "false", "editor"))
	raw, found := engine.get("guild", "example_bool")
	require.True(t, found)
	require.Equal(t, "false", raw)

	_, mod := newGuardHandler(t, nil)
	require.Nil(t, mod.ConfigSettings())
}

func TestGuardSettingCollisionsDoNotLogProviderKeys(t *testing.T) {
	cfg := config.NewMockConfig(nil)
	var output bytes.Buffer
	cfg.Logger.SetOutput(&output)
	engine := &configGuardEngine{settings: []guard.Setting{{
		Key: config.KeyModActionLogChannelID, Category: guard.CategoryMisc, Kind: guard.KindString,
	}}}
	h := &ModuleHandler{config: cfg, modules: map[string]types.CommandModule{
		"guard": guardmodule.New(&types.Dependencies{Config: cfg, Guard: engine}),
	}}
	reg := h.CollectConfigSettings()
	st, found := reg.Get(config.KeyModActionLogChannelID)
	require.True(t, found)
	require.Equal(t, "Mod action log", st.Label)
	require.Contains(t, output.String(), "duplicate key involving guard provider")
	require.NotContains(t, output.String(), config.KeyModActionLogChannelID)
}

func TestGuardSettingsCannotReplacePublicDescriptors(t *testing.T) {
	h := realProviderHandler()
	var output bytes.Buffer
	h.config.Logger.SetOutput(&output)
	engine := &configGuardEngine{settings: []guard.Setting{
		{Key: config.KeyLFGNowRoleDuration, Category: "Example category", Label: "Replacement", Kind: guard.KindString, Default: "replacement"},
		{Key: config.KeyScamGuardAction, Category: "Example category", Label: "Replacement", Kind: guard.KindBool, Default: true},
		{Key: "example_option", Category: "Example category", Label: "Example", Kind: guard.KindString},
	}}
	mod := guardmodule.New(&types.Dependencies{Config: h.config, Guard: engine})
	mod.Register(map[string]*types.Command{}, nil)
	h.modules["guard"] = mod

	reg := h.CollectConfigSettings()
	lfgSetting, found := reg.Get(config.KeyLFGNowRoleDuration)
	require.True(t, found)
	require.Equal(t, "lfg", reg.Owner(config.KeyLFGNowRoleDuration))
	require.Equal(t, config.KindDuration, lfgSetting.Kind)
	require.Equal(t, "1h", lfgSetting.Default)
	require.Equal(t, "Looking NOW role duration", lfgSetting.Label)
	require.NoError(t, config.ValidateValue(lfgSetting, "2h"))
	require.Error(t, config.ValidateValue(lfgSetting, "replacement"))

	scamSetting, found := reg.Get(config.KeyScamGuardAction)
	require.True(t, found)
	require.Equal(t, "scamguard", reg.Owner(config.KeyScamGuardAction))
	require.Equal(t, config.KindEnum, scamSetting.Kind)
	require.Equal(t, "timeout", scamSetting.Default)
	require.Equal(t, "Action on match", scamSetting.Label)
	require.Equal(t, []config.Option{
		{Value: "log", Label: "Log only"},
		{Value: "delete", Label: "Delete message"},
		{Value: "timeout", Label: "Delete + timeout"},
	}, scamSetting.EnumOptions)
	require.NoError(t, config.ValidateValue(scamSetting, "log"))
	require.Error(t, config.ValidateValue(scamSetting, "replacement"))

	require.Equal(t, "core", reg.Owner(config.KeyModActionLogChannelID))
	require.Equal(t, config.KeyModActionLogChannelID, reg.All()[0].Key)
	require.Contains(t, reg.Categories(), config.Category("Example category"))
	require.Equal(t, "guard", reg.Owner("example_option"))
	require.Equal(t, "example_option", reg.All()[len(reg.All())-1].Key)
	require.Equal(t, 2, strings.Count(output.String(), "duplicate key involving guard provider"))
	require.NotContains(t, output.String(), config.KeyLFGNowRoleDuration)
	require.NotContains(t, output.String(), config.KeyScamGuardAction)
}
