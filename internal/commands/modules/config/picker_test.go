package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type pickerStore struct{ values map[string]map[string]string }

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
	delete(s.values[guild], key)
	return nil
}

type pickerTransport func(*http.Request) (*http.Response, error)

func (f pickerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pickerModule(t *testing.T, settings ...config.Setting) (*Module, *discordgo.Session, *[]string) {
	t.Helper()
	cfg := config.NewMockConfig(nil)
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
	require.Empty(t, pickProblem(voice, pickerInteraction([]string{"v1", "v2"}, resolved).MessageComponentData()))
	require.Contains(t, pickProblem(voice, pickerInteraction([]string{"v1", "t1"}, resolved).MessageComponentData()), "only voice channels")
	require.Contains(t, pickProblem(voice, pickerInteraction([]string{"s1"}, resolved).MessageComponentData()), "only voice channels")
	require.Contains(t, pickProblem(voice, pickerInteraction([]string{"v1", "missing"}, resolved).MessageComponentData()), "only voice channels")
	require.Empty(t, pickProblem(voice, pickerInteraction(nil, nil).MessageComponentData()))

	text := config.Setting{Label: "Text channels", Kind: config.KindChannelList, TextChannelOnly: true}
	require.Contains(t, pickProblem(text, pickerInteraction([]string{"t1", "v1"}, resolved).MessageComponentData()), "regular text channel")
	require.Empty(t, pickProblem(config.Setting{Kind: config.KindChannelList}, pickerInteraction([]string{"missing"}, nil).MessageComponentData()))
	require.Empty(t, pickProblem(config.Setting{Kind: config.KindRoleList}, pickerInteraction([]string{"r1", "r2"}, nil).MessageComponentData()))
	require.Contains(t, pickProblem(config.Setting{Kind: config.KindRole}, pickerInteraction([]string{"r1", "r2"}, nil).MessageComponentData()), "only one")

	var seen string
	enum := config.Setting{
		Label: "Choice", Kind: config.KindEnum,
		EnumOptions: []config.Option{{Value: "a", Label: "A"}},
		Validate: func(raw string) error {
			seen = raw
			return errors.New("custom rejection")
		},
	}
	require.Contains(t, pickProblem(enum, pickerInteraction([]string{"a"}, nil).MessageComponentData()), "custom rejection")
	require.Equal(t, "a", seen)
	seen = ""
	require.Contains(t, pickProblem(enum, pickerInteraction([]string{"invalid"}, nil).MessageComponentData()), "listed options")
	require.Empty(t, seen, "invalid enum does not reach the custom validator")

	ids := make([]string, 26)
	for n := range ids {
		ids[n] = fmt.Sprint(n)
	}
	require.Contains(t, pickProblem(config.Setting{Kind: config.KindRoleList}, pickerInteraction(ids, nil).MessageComponentData()), "at most 25")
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
