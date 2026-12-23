package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"gamerpal/guard"
	guardmodule "gamerpal/internal/commands/modules/guard"
	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type pickerStore struct {
	values   map[string]map[string]string
	clearErr error
}

func (s *pickerStore) AllGuildConfig(guild string) (map[string]string, error) {
	out := make(map[string]string)
	for key, value := range s.values[guild] {
		out[key] = value
	}
	return out, nil
}

func (s *pickerStore) SetGuildConfigValue(guild, key, value, _ string) error {
	if s.values[guild] == nil {
		s.values[guild] = make(map[string]string)
	}
	s.values[guild][key] = value
	return nil
}

func (s *pickerStore) DeleteGuildConfigValue(guild, key string) error {
	if s.clearErr != nil {
		return s.clearErr
	}
	delete(s.values[guild], key)
	return nil
}

type pickerTransport func(*http.Request) (*http.Response, error)

func (f pickerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pickerModule(t *testing.T, settings ...config.Setting) (*Module, *discordgo.Session, *[]string) {
	t.Helper()
	return pickerModuleWithConfig(t, config.NewMockConfig(nil), settings...)
}

func pickerModuleWithConfig(t *testing.T, cfg *config.Config, settings ...config.Setting) (*Module, *discordgo.Session, *[]string) {
	t.Helper()
	cfg.SetGuildStore(&pickerStore{values: make(map[string]map[string]string)})
	cfg.ApplyRegistry(config.NewRegistry(settings))
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	var responses []string
	session.Client = &http.Client{Transport: pickerTransport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		responses = append(responses, string(body))
		return &http.Response{
			StatusCode: http.StatusNoContent, Status: "204 No Content", Header: make(http.Header), Request: r,
			Body: io.NopCloser(strings.NewReader("")),
		}, nil
	})}
	return &Module{config: cfg}, session, &responses
}

func pickerInteraction(values []string, resolved map[string]*discordgo.Channel) *discordgo.InteractionCreate {
	i := memberInteraction("editor", discordgo.PermissionBanMembers)
	i.ID, i.Token, i.GuildID = "interaction", "token", "guild"
	i.Type = discordgo.InteractionMessageComponent
	i.Data = discordgo.MessageComponentInteractionData{
		Values: values, Resolved: discordgo.ComponentInteractionDataResolved{Channels: resolved},
	}
	return i
}

func TestResetControlCopy(t *testing.T) {
	for _, tc := range []struct {
		kind        config.Kind
		placeholder string
	}{
		{config.KindChannel, "Select a value. Deselect to restore default"},
		{config.KindCategory, "Select a value. Deselect to restore default"},
		{config.KindRole, "Select a role. Deselect to restore default"},
		{config.KindRoleList, "Select roles. Deselect all to restore default"},
		{config.KindChannelList, "Select channels. Deselect all to restore default"},
		{config.KindEnum, "Select an option. Deselect to restore default"},
		{config.KindEnumList, "Select options. Deselect all to restore default"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			menu := buildSelect(config.Setting{Kind: tc.kind, EnumOptions: []config.Option{{Value: "example", Label: "Example"}}}, "").(discordgo.SelectMenu)
			require.Equal(t, tc.placeholder, menu.Placeholder)
		})
	}
	require.Equal(t, "whole number (blank restores default)", placeholderFor(config.Setting{Kind: config.KindInt}))
	require.Equal(t, "blank restores default", placeholderFor(config.Setting{Kind: config.KindString}))
	require.Equal(t, "5m, 2h or 30s (blank restores default)", placeholderFor(config.Setting{Kind: config.KindDuration}))
}

func TestRoleAndVoiceListControls(t *testing.T) {
	roles := config.Setting{Key: "roles", Kind: config.KindRoleList}
	require.True(t, isSelectKind(roles.Kind))
	menu := buildSelect(roles, " r1, r2 ").(discordgo.SelectMenu)
	require.Equal(t, discordgo.RoleSelectMenu, menu.MenuType)
	require.Equal(t, pickID("roles"), menu.CustomID)
	require.Equal(t, 0, *menu.MinValues)
	require.Equal(t, 25, menu.MaxValues)
	require.Nil(t, menu.ChannelTypes)
	require.Equal(t, []discordgo.SelectMenuDefaultValue{
		{ID: "r1", Type: discordgo.SelectMenuDefaultValueRole},
		{ID: "r2", Type: discordgo.SelectMenuDefaultValueRole},
	}, menu.DefaultValues)
	require.Equal(t, "<@&r1>, <@&r2>", formatValue(roles, "r1, r2"))
	require.Equal(t, "_not set_", formatValue(roles, " , "))
	require.Equal(t, "_not set_", formatValue(roles, ""))

	voice := config.Setting{Key: "voice", Kind: config.KindChannelList, VoiceChannelOnly: true}
	menu = buildSelect(voice, "v1,v2").(discordgo.SelectMenu)
	require.Equal(t, discordgo.ChannelSelectMenu, menu.MenuType)
	require.Equal(t, []discordgo.ChannelType{discordgo.ChannelTypeGuildVoice}, menu.ChannelTypes)
	require.Equal(t, []discordgo.SelectMenuDefaultValue{
		{ID: "v1", Type: discordgo.SelectMenuDefaultValueChannel},
		{ID: "v2", Type: discordgo.SelectMenuDefaultValueChannel},
	}, menu.DefaultValues)
	require.Equal(t, "<#v1>, <#v2>", formatValue(voice, "v1, v2"))

	plain := config.Setting{Kind: config.KindChannelList}
	require.Equal(t, []discordgo.ChannelType{discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews}, buildSelect(plain, "").(discordgo.SelectMenu).ChannelTypes)
	text := config.Setting{Kind: config.KindChannelList, TextChannelOnly: true}
	require.Equal(t, []discordgo.ChannelType{discordgo.ChannelTypeGuildText}, buildSelect(text, "").(discordgo.SelectMenu).ChannelTypes)
	require.Equal(t, []discordgo.ChannelType{discordgo.ChannelTypeGuildVoice}, channelTypesFor(config.Setting{Kind: config.KindChannel, VoiceChannelOnly: true}))

	var ids []string
	for n := range 26 {
		ids = append(ids, strconv.Itoa(n))
	}
	require.Len(t, buildSelect(roles, strings.Join(ids, ",")).(discordgo.SelectMenu).DefaultValues, 25)
	require.Len(t, buildSelect(voice, strings.Join(ids, ",")).(discordgo.SelectMenu).DefaultValues, 25)
}

func TestPickerValidationChecksAllVoiceChannelsAndEnums(t *testing.T) {
	voice := config.Setting{Label: "Voice channels", Kind: config.KindChannelList, VoiceChannelOnly: true}
	resolved := map[string]*discordgo.Channel{
		"v1": {Type: discordgo.ChannelTypeGuildVoice},
		"v2": {Type: discordgo.ChannelTypeGuildVoice},
		"t1": {Type: discordgo.ChannelTypeGuildText},
		"s1": {Type: discordgo.ChannelTypeGuildStageVoice},
	}
	require.Empty(t, pickProblem(voice, "guild", pickerInteraction([]string{"v1", "v2"}, resolved).MessageComponentData()))
	require.Contains(t, pickProblem(voice, "guild", pickerInteraction([]string{"v1", "t1"}, resolved).MessageComponentData()), "only voice channels")
	require.Contains(t, pickProblem(voice, "guild", pickerInteraction([]string{"s1"}, resolved).MessageComponentData()), "only voice channels")
	require.Contains(t, pickProblem(voice, "guild", pickerInteraction([]string{"v1", "missing"}, resolved).MessageComponentData()), "only voice channels")
	require.Empty(t, pickProblem(voice, "guild", pickerInteraction(nil, nil).MessageComponentData()))

	text := config.Setting{Label: "Text channels", Kind: config.KindChannelList, TextChannelOnly: true}
	require.Contains(t, pickProblem(text, "guild", pickerInteraction([]string{"t1", "v1"}, resolved).MessageComponentData()), "regular text channel")
	require.Empty(t, pickProblem(config.Setting{Kind: config.KindChannelList}, "guild", pickerInteraction([]string{"missing"}, nil).MessageComponentData()))
	require.Empty(t, pickProblem(config.Setting{Kind: config.KindRoleList}, "guild", pickerInteraction([]string{"r1", "r2"}, nil).MessageComponentData()))
	require.Contains(t, pickProblem(config.Setting{Kind: config.KindRole}, "guild", pickerInteraction([]string{"r1", "r2"}, nil).MessageComponentData()), "only one")

	var seen string
	enum := config.Setting{
		Label: "Choice", Kind: config.KindEnum,
		EnumOptions: []config.Option{{Value: "a", Label: "A"}},
		Validate: func(raw string) error {
			seen = raw
			return errors.New("custom rejection")
		},
	}
	require.Contains(t, pickProblem(enum, "guild", pickerInteraction([]string{"a"}, nil).MessageComponentData()), "custom rejection")
	require.Equal(t, "a", seen)
	seen = ""
	require.Contains(t, pickProblem(enum, "guild", pickerInteraction([]string{"invalid"}, nil).MessageComponentData()), "listed options")
	require.Empty(t, seen, "invalid enum does not reach the custom validator")

	ids := make([]string, 26)
	for n := range ids {
		ids[n] = fmt.Sprint(n)
	}
	require.Contains(t, pickProblem(config.Setting{Kind: config.KindRoleList}, "guild", pickerInteraction(ids, nil).MessageComponentData()), "at most 25")
}

func TestPickerSavesRoleAndVoiceListsAndValidatesBeforeSaving(t *testing.T) {
	var seen string
	m, s, responses := pickerModule(t,
		config.Setting{Key: "roles", Category: config.CategoryMisc, Label: "Roles", Kind: config.KindRoleList},
		config.Setting{Key: "voice", Category: config.CategoryMisc, Label: "Voice", Kind: config.KindChannelList, VoiceChannelOnly: true},
		config.Setting{Key: "choice", Category: config.CategoryMisc, Label: "Choice", Kind: config.KindEnum, EnumOptions: []config.Option{{Value: "a", Label: "A"}}},
		config.Setting{Key: "custom", Category: config.CategoryMisc, Label: "Custom", Kind: config.KindRoleList, Validate: func(raw string) error {
			seen = raw
			if raw == "r1,r2" {
				return errors.New("custom rejection")
			}
			return nil
		}},
	)
	gc := m.config.ForGuild("guild")
	m.handlePick(s, pickerInteraction([]string{"r1", "r2"}, nil), "roles")
	raw, found := gc.OverrideValue("roles")
	require.True(t, found)
	require.Equal(t, "r1,r2", raw)
	m.handlePick(s, pickerInteraction(nil, nil), "roles")
	raw, found = gc.OverrideValue("roles")
	require.False(t, found)
	require.Empty(t, raw)
	require.Contains(t, (*responses)[len(*responses)-1], "Default restored for Roles")

	channels := map[string]*discordgo.Channel{
		"v1": {Type: discordgo.ChannelTypeGuildVoice}, "v2": {Type: discordgo.ChannelTypeGuildVoice}, "t1": {Type: discordgo.ChannelTypeGuildText},
	}
	m.handlePick(s, pickerInteraction([]string{"v1", "v2"}, channels), "voice")
	raw, found = gc.OverrideValue("voice")
	require.True(t, found)
	require.Equal(t, "v1,v2", raw)
	m.handlePick(s, pickerInteraction([]string{"v1", "t1"}, channels), "voice")
	raw, found = gc.OverrideValue("voice")
	require.True(t, found)
	require.Equal(t, "v1,v2", raw)
	require.Contains(t, (*responses)[len(*responses)-1], "only voice channels")

	m.handlePick(s, pickerInteraction([]string{"invalid"}, nil), "choice")
	_, found = gc.OverrideValue("choice")
	require.False(t, found)
	require.Contains(t, (*responses)[len(*responses)-1], "listed options")
	m.handlePick(s, pickerInteraction([]string{"a"}, nil), "choice")
	raw, found = gc.OverrideValue("choice")
	require.True(t, found)
	require.Equal(t, "a", raw)

	m.handlePick(s, pickerInteraction([]string{"r1", "r2"}, nil), "custom")
	require.Equal(t, "r1,r2", seen)
	_, found = gc.OverrideValue("custom")
	require.False(t, found)
	require.Contains(t, (*responses)[len(*responses)-1], "custom rejection")
}

func TestBooleanToggleHonorsDescriptorDefault(t *testing.T) {
	st := config.Setting{Key: "example", Category: config.CategoryMisc, Label: "Example", Kind: config.KindBool, Default: true}
	m, s, responses := pickerModule(t, st)
	gc := m.config.ForGuild("guild")
	require.True(t, effBool(gc, "example"))
	require.Equal(t, "true", effRaw(gc, "example"))
	var button discordgo.Button
	for _, c := range categoryInner(t, m.renderCategory("guild", config.CategoryMisc, "")) {
		if row, ok := c.(discordgo.ActionsRow); ok {
			for _, inner := range row.Components {
				if b, ok := inner.(discordgo.Button); ok && b.CustomID == toggleID("example") {
					button = b
				}
			}
		}
	}
	require.Equal(t, "Disable Example", button.Label)
	require.Equal(t, discordgo.DangerButton, button.Style)

	m.handleToggle(s, pickerInteraction(nil, nil), "example")
	raw, found := gc.OverrideValue("example")
	require.True(t, found)
	require.Equal(t, "false", raw)
	require.False(t, effBool(gc, "example"))
	require.Contains(t, (*responses)[len(*responses)-1], "Enable Example")
	m.handleToggle(s, pickerInteraction(nil, nil), "example")
	raw, found = gc.OverrideValue("example")
	require.True(t, found)
	require.Equal(t, "true", raw)
	require.NoError(t, gc.ClearOverride("example"))
	require.True(t, effBool(gc, "example"))

	cfg := config.NewMockConfig(map[string]any{"example": false})
	cfg.ApplyRegistry(config.NewRegistry([]config.Setting{st}))
	require.False(t, effBool(cfg.ForGuild("guild"), "example"), "an explicit environment false beats the descriptor default")

	st.Validate = func(raw string) error { return errors.New("not allowed") }
	m, s, responses = pickerModule(t, st)
	m.handleToggle(s, pickerInteraction(nil, nil), "example")
	_, found = m.config.ForGuild("guild").OverrideValue("example")
	require.False(t, found)
	require.Contains(t, (*responses)[len(*responses)-1], "not allowed")
}

func TestProviderSettingErrorsDoNotExposeKeys(t *testing.T) {
	m, _, _ := pickerModule(t, config.Setting{Key: "provider_key", Kind: config.KindString})
	m.config.ApplyRegistry(config.NewRegistry([]config.Setting{{Key: "provider_key", Kind: config.KindString}}).
		WithOwners(map[string]string{"provider_key": "guard"}))
	var output bytes.Buffer
	m.config.Logger.SetOutput(&output)
	m.logSettingError("set", "provider_key", errors.New("provider-specific detail"))
	m.logSettingError("clear", "public_key", errors.New("public detail"))
	require.Contains(t, output.String(), "set provider setting failed")
	require.NotContains(t, output.String(), "provider_key")
	require.NotContains(t, output.String(), "provider-specific detail")
	require.Contains(t, output.String(), "clear public_key: public detail")
}

type contextualConfigEngine struct {
	guard.Noop
	guildID     string
	setting     guard.Setting
	get         func(string, string) (string, bool)
	inputs      []string
	guildInputs [][2]string
}

func (e *contextualConfigEngine) BindConfig(get func(string, string) (string, bool)) {
	e.get = get
}

func (e *contextualConfigEngine) ConfigSettings() []guard.Setting {
	st := e.setting
	st.Key, st.Label, st.Category = "example", "Example", guard.CategoryMisc
	inputValidator := st.Validate
	st.Validate = func(raw string) error {
		e.inputs = append(e.inputs, raw)
		if inputValidator != nil {
			return inputValidator(raw)
		}
		return nil
	}
	st.ValidateForGuild = func(guildID, raw string) error {
		e.guildInputs = append(e.guildInputs, [2]string{guildID, raw})
		if guildID == "" {
			guildID = e.guildID
		}
		allowed, ok := e.get(guildID, "related_value")
		if !ok || raw != allowed {
			return errors.New("incompatible value")
		}
		return nil
	}
	return []guard.Setting{st}
}

func bindContextualSettings(m *Module, engine *contextualConfigEngine) {
	mod := guardmodule.New(&types.Dependencies{Config: m.config, Guard: engine})
	mod.Register(nil, nil)
	m.config.ApplyRegistry(config.NewRegistry(mod.ConfigSettings()).WithOwners(map[string]string{"example": "guard"}))
}

func changeExampleSetting(m *Module, s *discordgo.Session, guildID, kind, value string) {
	i := pickerInteraction(nil, nil)
	i.GuildID = guildID
	switch kind {
	case guard.KindEnum:
		if value != "" {
			i.Data = discordgo.MessageComponentInteractionData{Values: []string{value}}
		}
		m.handlePick(s, i, "example")
	case guard.KindBool:
		m.handleToggle(s, i, "example")
	default:
		i.Type = discordgo.InteractionModalSubmit
		i.Data = discordgo.ModalSubmitInteractionData{Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "example", Value: value}}},
		}}
		m.handleEditModalSubmit(s, i, string(config.CategoryMisc))
	}
}

func TestProviderValidationUsesEditingGuildForEveryWritePath(t *testing.T) {
	cases := []struct {
		name     string
		setting  guard.Setting
		initial  string
		proposed string
	}{
		{"select", guard.Setting{Kind: guard.KindEnum, EnumOptions: []guard.Option{{Value: "a"}, {Value: "b"}}}, "b", "a"},
		{"toggle", guard.Setting{Kind: guard.KindBool, Default: false, Validate: config.ValidateBool}, "false", "true"},
		{"modal", guard.Setting{Kind: guard.KindInt, Default: 1, Validate: config.ValidateNonNegativeInt}, "1", "2"},
	}
	for _, operatingGuild := range []string{"operating-guild", ""} {
		for _, tc := range cases {
			t.Run(operatingGuild+"/"+tc.name, func(t *testing.T) {
				cfg := config.NewMockConfig(map[string]any{"gamerpals_server_id": operatingGuild})
				m, s, responses := pickerModuleWithConfig(t, cfg)
				engine := &contextualConfigEngine{guildID: operatingGuild, setting: tc.setting}
				bindContextualSettings(m, engine)
				for _, guildID := range []string{"guild-a", "guild-b"} {
					require.NoError(t, cfg.ForGuild(guildID).SetOverride("example", tc.initial, "editor"))
					allowed := tc.proposed
					if guildID == "guild-b" {
						allowed = tc.initial
					}
					require.NoError(t, cfg.ForGuild(guildID).SetOverride("related_value", allowed, "editor"))
					changeExampleSetting(m, s, guildID, tc.setting.Kind, tc.proposed)
					raw, found := cfg.ForGuild(guildID).OverrideValue("example")
					require.True(t, found)
					require.Equal(t, allowed, raw)
				}
				require.Equal(t, []string{tc.proposed, tc.proposed}, engine.inputs)
				require.Equal(t, [][2]string{{"guild-a", tc.proposed}, {"guild-b", tc.proposed}}, engine.guildInputs)
				require.Contains(t, (*responses)[len(*responses)-1], "incompatible value")
				require.NotContains(t, (*responses)[len(*responses)-1], "Saved")
				_, found := cfg.ForGuild(operatingGuild).OverrideValue("example")
				require.False(t, found)
			})
		}
	}
}

func TestContextualResetsValidateResolvedFallbackBeforeClearing(t *testing.T) {
	for _, kind := range []string{guard.KindEnum, guard.KindInt} {
		for _, envValue := range []string{"", "2"} {
			t.Run(kind+"/env="+envValue, func(t *testing.T) {
				m, s, responses := pickerModuleWithConfig(t, config.NewMockConfig(map[string]any{"example": envValue}))
				engine := &contextualConfigEngine{setting: guard.Setting{
					Kind: kind, Default: "1", EnumOptions: []guard.Option{{Value: "1"}, {Value: "2"}, {Value: "3"}},
					Validate: config.ValidateNonNegativeInt,
				}}
				bindContextualSettings(m, engine)
				fallback := envValue
				if fallback == "" {
					fallback = "1"
				}
				for _, guildID := range []string{"guild-a", "guild-b"} {
					gc := m.config.ForGuild(guildID)
					require.NoError(t, gc.SetOverride("example", "3", "editor"))
					allowed := fallback
					if guildID == "guild-b" {
						allowed = "3"
					}
					require.NoError(t, gc.SetOverride("related_value", allowed, "editor"))
					changeExampleSetting(m, s, guildID, kind, "")
					raw, found := gc.OverrideValue("example")
					if guildID == "guild-a" {
						require.False(t, found)
						require.Empty(t, raw)
					} else {
						require.True(t, found)
						require.Equal(t, "3", raw)
					}
				}
				require.Equal(t, []string{fallback, fallback}, engine.inputs)
				require.Equal(t, [][2]string{{"guild-a", fallback}, {"guild-b", fallback}}, engine.guildInputs)
				require.Contains(t, (*responses)[len(*responses)-1], "incompatible value")
				require.NotContains(t, (*responses)[len(*responses)-1], "Default restored")
				require.NotContains(t, (*responses)[len(*responses)-1], "Saved")
			})
		}
	}
}

func TestLegacyResetSkipsValidationAndReportsClearFailures(t *testing.T) {
	for _, failClear := range []bool{false, true} {
		t.Run(strconv.FormatBool(failClear), func(t *testing.T) {
			m, s, responses := pickerModule(t, config.Setting{
				Key: "example", Category: config.CategoryMisc, Label: "Example", Kind: config.KindInt,
				Validate: func(string) error {
					t.Fatal("legacy resets must not start running input validation")
					return nil
				},
			})
			if failClear {
				m.config.SetGuildStore(&pickerStore{
					values: map[string]map[string]string{}, clearErr: errors.New("store unavailable"),
				})
			}
			gc := m.config.ForGuild("guild")
			require.NoError(t, gc.SetOverride("example", "1", "editor"))
			changeExampleSetting(m, s, "guild", guard.KindInt, "")
			raw, found := gc.OverrideValue("example")
			if failClear {
				require.True(t, found)
				require.Equal(t, "1", raw)
				require.Contains(t, (*responses)[len(*responses)-1], "could not clear")
				require.NotContains(t, (*responses)[len(*responses)-1], "Saved")
			} else {
				require.False(t, found)
			}
		})
	}
}

func TestEnumListLabelsAliasesCanonicalEditsAndContextualReset(t *testing.T) {
	var calls []string
	blockReset := false
	st := config.Setting{
		Key: "choices", Category: config.CategoryMisc, Label: "Example choices", Kind: config.KindEnumList, Default: "beta",
		EnumOptions: []config.Option{
			{Value: "alpha", Label: "First choice", Aliases: []string{"alpha-old", "alpha-v1"}},
			{Value: "beta", Label: "Second choice"},
		},
		ValidateForGuild: func(guildID, raw string) error {
			calls = append(calls, guildID+":"+raw)
			if blockReset && raw == "beta" {
				return errors.New("reset not allowed")
			}
			return nil
		},
	}
	m, s, responses := pickerModule(t, st)
	gc := m.config.ForGuild("guild")
	for _, alias := range []string{"alpha-old", "alpha-v1"} {
		require.Equal(t, "First choice", formatValue(st, alias))
		menu := buildSelect(st, alias).(discordgo.SelectMenu)
		require.Len(t, menu.Options, 2)
		require.Equal(t, "alpha", menu.Options[0].Value)
		require.Equal(t, "First choice", menu.Options[0].Label)
		require.True(t, menu.Options[0].Default)
		require.False(t, menu.Options[1].Default)
	}
	require.Equal(t, "First choice, Second choice", formatValue(st, "alpha-old,alpha,beta"))
	require.Equal(t, "Unavailable option", formatValue(st, "unknown-internal-value"))
	require.NoError(t, gc.SetOverride("choices", "alpha-old,alpha-v1,beta", "editor"))
	_ = m.renderCategory("guild", config.CategoryMisc, "")
	raw, found := gc.OverrideValue("choices")
	require.True(t, found)
	require.Equal(t, "alpha-old,alpha-v1,beta", raw, "rendering must not migrate stored values")
	require.Empty(t, calls)

	m.handlePick(s, pickerInteraction([]string{"alpha-old", "beta"}, nil), "choices")
	raw, found = gc.OverrideValue("choices")
	require.True(t, found)
	require.Equal(t, "alpha,beta", raw)
	require.Equal(t, []string{"guild:alpha,beta"}, calls)
	m.handlePick(s, pickerInteraction([]string{"alpha", "alpha-v1"}, nil), "choices")
	raw, _ = gc.OverrideValue("choices")
	require.Equal(t, "alpha,beta", raw)
	require.Contains(t, (*responses)[len(*responses)-1], "only once")
	require.Len(t, calls, 1)
	m.handlePick(s, pickerInteraction([]string{"unknown"}, nil), "choices")
	require.Contains(t, (*responses)[len(*responses)-1], "listed options")
	require.Len(t, calls, 1)

	blockReset = true
	m.handlePick(s, pickerInteraction(nil, nil), "choices")
	raw, found = gc.OverrideValue("choices")
	require.True(t, found)
	require.Equal(t, "alpha,beta", raw)
	require.Contains(t, (*responses)[len(*responses)-1], "reset not allowed")
	blockReset = false
	m.handlePick(s, pickerInteraction(nil, nil), "choices")
	_, found = gc.OverrideValue("choices")
	require.False(t, found)
	require.Contains(t, (*responses)[len(*responses)-1], "Default restored for Example choices")
	require.Equal(t, []string{"guild:alpha,beta", "guild:beta", "guild:beta"}, calls)
	require.Equal(t, "Second choice", formatValue(st, effRaw(gc, "choices")))
}

func TestSingleEnumAliasesKeepOneOptionAndSaveCanonicalValue(t *testing.T) {
	st := config.Setting{
		Key: "choice", Category: config.CategoryMisc, Kind: config.KindEnum,
		EnumOptions: []config.Option{{Value: "canonical", Label: "Friendly choice", Aliases: []string{"legacy", "older"}}},
	}
	m, s, _ := pickerModule(t, st)
	menu := buildSelect(st, "older").(discordgo.SelectMenu)
	require.Len(t, menu.Options, 1)
	require.True(t, menu.Options[0].Default)
	require.Equal(t, "Friendly choice", formatValue(st, "legacy"))
	m.handlePick(s, pickerInteraction([]string{"legacy"}, nil), "choice")
	raw, found := m.config.ForGuild("guild").OverrideValue("choice")
	require.True(t, found)
	require.Equal(t, "canonical", raw)
}

func TestEnumListChoiceLimitProducesNotification(t *testing.T) {
	for _, count := range []int{0, 26} {
		var options []config.Option
		for n := range count {
			options = append(options, config.Option{Value: fmt.Sprint(n), Label: fmt.Sprintf("Choice %d", n)})
		}
		m, s, responses := pickerModule(t, config.Setting{Key: "choices", Category: config.CategoryMisc, Kind: config.KindEnumList, EnumOptions: options})
		m.updateToCategory(s, pickerInteraction(nil, nil), string(config.CategoryMisc))
		require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "between 1 and 25 options")
	}
}

func TestDurationDisplayDoesNotChangeEditorOrStoredSyntax(t *testing.T) {
	st := config.Setting{Key: "duration", Category: config.CategoryMisc, Label: "Example duration", Kind: config.KindDuration, Default: "5m0s"}
	m, s, responses := pickerModule(t, st)
	gc := m.config.ForGuild("guild")
	require.NoError(t, gc.SetOverride("duration", "1h30m", "editor"))
	data := m.renderCategory("guild", config.CategoryMisc, "")
	body, err := json.Marshal(data)
	require.NoError(t, err)
	require.Contains(t, string(body), "1 hour 30 minutes")
	i := pickerInteraction(nil, nil)
	m.handleOpenEditModal(s, i, string(config.CategoryMisc))
	modal := readNativeResponse(t, (*responses)[len(*responses)-1])
	inputs := nativeModalInputs(t, modal.components)
	require.Len(t, inputs, 1)
	require.Equal(t, "1h30m", inputs[0].Value)
	require.Contains(t, inputs[0].Placeholder, "5m, 2h or 30s")
	require.Contains(t, inputs[0].Placeholder, "blank restores default")

	i.Type = discordgo.InteractionModalSubmit
	inputs[0].Value = "2h0m"
	i.Data = discordgo.ModalSubmitInteractionData{Components: []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{inputs[0]}},
	}}
	m.handleEditModalSubmit(s, i, string(config.CategoryMisc))
	raw, found := gc.OverrideValue("duration")
	require.True(t, found)
	require.Equal(t, "2h0m", raw)
	require.Contains(t, (*responses)[len(*responses)-1], "2 hours")
	inputs[0].Value = "2 days"
	m.handleEditModalSubmit(s, i, string(config.CategoryMisc))
	raw, _ = gc.OverrideValue("duration")
	require.Equal(t, "2h0m", raw)
	require.Contains(t, (*responses)[len(*responses)-1], "must be a duration")
}
