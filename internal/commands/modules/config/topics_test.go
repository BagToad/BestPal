package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type nativeResponse struct {
	kind       discordgo.InteractionResponseType
	content    string
	customID   string
	components []discordgo.MessageComponent
}

func readNativeResponse(t *testing.T, body string) nativeResponse {
	t.Helper()
	var raw struct {
		Type discordgo.InteractionResponseType `json:"type"`
		Data struct {
			Content    string            `json:"content"`
			CustomID   string            `json:"custom_id"`
			Components []json.RawMessage `json:"components"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &raw))
	out := nativeResponse{kind: raw.Type, content: raw.Data.Content, customID: raw.Data.CustomID}
	for _, rawComponent := range raw.Data.Components {
		component, err := discordgo.MessageComponentFromJSON(rawComponent)
		require.NoError(t, err)
		out.components = append(out.components, component)
	}
	return out
}

func nativeTree(t *testing.T, components []discordgo.MessageComponent) []discordgo.MessageComponent {
	t.Helper()
	var flat []discordgo.MessageComponent
	for _, component := range components {
		switch c := component.(type) {
		case *discordgo.Container:
			component = *c
		case *discordgo.ActionsRow:
			component = *c
		case *discordgo.Button:
			component = *c
		case *discordgo.SelectMenu:
			component = *c
		case *discordgo.TextInput:
			component = *c
		case *discordgo.TextDisplay:
			component = *c
		case *discordgo.Separator:
			component = *c
		}
		flat = append(flat, component)
		switch c := component.(type) {
		case discordgo.Container:
			flat = append(flat, nativeTree(t, c.Components)...)
		case discordgo.ActionsRow:
			require.LessOrEqual(t, len(c.Components), 5)
			for _, child := range c.Components {
				if child.Type() == discordgo.SelectMenuComponent || child.Type() == discordgo.ChannelSelectMenuComponent ||
					child.Type() == discordgo.RoleSelectMenuComponent {
					require.Len(t, c.Components, 1)
				}
			}
			flat = append(flat, nativeTree(t, c.Components)...)
		case discordgo.SelectMenu:
			require.LessOrEqual(t, len(c.Options), 25)
			require.LessOrEqual(t, c.MaxValues, 25)
			require.LessOrEqual(t, len(c.CustomID), 100)
			for _, opt := range c.Options {
				require.LessOrEqual(t, len([]rune(opt.Label)), 100)
				require.LessOrEqual(t, len([]rune(opt.Description)), 100)
				require.LessOrEqual(t, len(opt.Value), 100)
			}
		case discordgo.Button:
			require.LessOrEqual(t, len(c.CustomID), 100)
		case discordgo.TextInput:
			require.LessOrEqual(t, len(c.CustomID), 100)
		case discordgo.TextDisplay, discordgo.Separator:
		default:
			t.Fatalf("unhandled native component %T", component)
		}
	}
	return flat
}

func nativeTopicMenu(t *testing.T, components []discordgo.MessageComponent) discordgo.SelectMenu {
	t.Helper()
	var menus []discordgo.SelectMenu
	for _, c := range nativeTree(t, components) {
		if menu, ok := c.(discordgo.SelectMenu); ok && strings.HasPrefix(menu.CustomID, customIDPrefix+actTopic+":") {
			menus = append(menus, menu)
		}
	}
	require.Len(t, menus, 1)
	return menus[0]
}

func nativeModalInputs(t *testing.T, components []discordgo.MessageComponent) []*discordgo.TextInput {
	t.Helper()
	var inputs []*discordgo.TextInput
	for _, c := range nativeTree(t, components) {
		if input, ok := c.(discordgo.TextInput); ok {
			inputs = append(inputs, &input)
		}
	}
	require.LessOrEqual(t, len(inputs), 5)
	return inputs
}

func exampleTopicSettings() []config.Setting {
	cat := config.CategoryAgent
	settings := []config.Setting{
		{Key: "overview_a", Category: cat, Topic: "Overview", TopicDescription: "Overview help.", Section: "Related fields", Label: "First related value", Kind: config.KindBool},
		{Key: "detail_0", Category: cat, Topic: "Details", TopicDescription: "Detail help.", Section: "Detail fields", Label: "Detail value zero", Kind: config.KindString},
		{Key: "overview_b", Category: cat, Topic: "Overview", Section: "Related fields", Label: "Second related value", Kind: config.KindBool},
		{Key: "general", Category: cat, Label: "Unassigned value", Kind: config.KindString},
	}
	for n := 1; n <= 24; n++ {
		st := config.Setting{
			Key: fmt.Sprintf("detail_%d", n), Category: cat, Topic: "Details", Section: "Detail fields",
			Label: fmt.Sprintf("Detail value %d", n), Kind: config.KindBool,
		}
		switch n % 3 {
		case 0:
			st.Kind = config.KindString
		case 1:
			st.Kind = config.KindEnumList
			st.EnumOptions = []config.Option{{Value: "a", Label: "Choice A"}, {Value: "b", Label: "Choice B"}}
		}
		settings = append(settings, st)
	}
	for n := range 11 {
		settings = append(settings, config.Setting{
			Key: fmt.Sprintf("entry_%d", n), Category: cat, Topic: "Data entry", TopicDescription: "Data entry help.",
			Label: fmt.Sprintf("Entry %d", n), Kind: config.KindString,
		})
	}
	return settings
}

func TestTopicsGroupInterleavedFieldsAndKeepLegacyViews(t *testing.T) {
	m, _, _ := pickerModule(t, exampleTopicSettings()...)
	view, err := m.resolvePanelView(string(config.CategoryAgent))
	require.NoError(t, err)
	require.Equal(t, []string{"overview_a", "overview_b"}, []string{view.pages[0][0].Key, view.pages[0][1].Key})
	require.Len(t, view.pages, 1)
	require.Equal(t, []string{"Overview", "Details", "General", "Data entry"}, []string{
		view.topics[0].label(), view.topics[1].label(), view.topics[2].label(), view.topics[3].label(),
	})
	data := m.renderCategory("guild", config.CategoryAgent, "")
	menu := nativeTopicMenu(t, data.Components)
	require.True(t, menu.Options[0].Default)
	require.Equal(t, "Overview help.", menu.Options[0].Description)
	var headings []string
	for _, c := range nativeTree(t, data.Components) {
		if text, ok := c.(discordgo.TextDisplay); ok {
			headings = append(headings, text.Content)
		}
	}
	require.Contains(t, headings, "### Related fields")
	require.Contains(t, strings.Join(headings, "\n"), "First related value")
	require.Contains(t, strings.Join(headings, "\n"), "Second related value")
	require.NotContains(t, strings.Join(headings, "\n"), "Detail value zero")

	legacy := newTestModule()
	for _, cat := range legacy.config.Registry().Categories() {
		view, err := legacy.resolvePanelView(string(cat))
		require.NoError(t, err)
		require.Empty(t, view.topics)
		require.Equal(t, legacy.categoryPages(cat), view.pages)
		require.Equal(t, string(cat), view.ref(0))
		for _, c := range nativeTree(t, legacy.renderCategory("guild", cat, "").Components) {
			if selectMenu, ok := c.(discordgo.SelectMenu); ok {
				require.NotContains(t, selectMenu.CustomID, customIDPrefix+actTopic+":")
			}
		}
	}
}

func TestTopicViewsRespectActualDiscordComponentAndModalLimits(t *testing.T) {
	settings := exampleTopicSettings()
	cfg := config.NewMockConfig(map[string]any{"copilot_agent_reply_channel_allowlist": "123"})
	m, s, responses := pickerModuleWithConfig(t, cfg, settings...)
	var actions []config.Action
	for n := range 6 {
		actions = append(actions, config.Action{Category: config.CategoryAgent, Label: "Example action", CustomID: fmt.Sprintf("example:%d", n)})
	}
	cfg.Registry().WithActions(actions)
	topics, err := m.categoryTopics(config.CategoryAgent)
	require.NoError(t, err)
	seen := make(map[string]int)
	maxInputs := 0
	for _, topic := range topics {
		view, err := m.newPanelView(config.CategoryAgent, panelToken(topic.name), 0)
		require.NoError(t, err)
		for page, fields := range view.pages {
			view.page = page
			data := m.renderPanelView("guild", view, "A nonempty status message.")
			flat := nativeTree(t, data.Components)
			require.LessOrEqual(t, len(flat), 40)
			menu := nativeTopicMenu(t, data.Components)
			require.True(t, menu.Options[view.topic].Default)
			var text []string
			var modalCount int
			var modalKeys []string
			controls := make(map[string]bool)
			for _, st := range fields {
				require.Equal(t, topic.name, st.Topic)
				seen[st.Key]++
				if !hasControl(st) {
					modalCount++
					modalKeys = append(modalKeys, st.Key)
				}
			}
			for _, c := range flat {
				if td, ok := c.(discordgo.TextDisplay); ok {
					text = append(text, td.Content)
				}
				if button, ok := c.(discordgo.Button); ok {
					controls[button.CustomID] = true
				}
				if menu, ok := c.(discordgo.SelectMenu); ok {
					controls[menu.CustomID] = true
				}
				if button, ok := c.(discordgo.Button); ok && strings.HasPrefix(button.CustomID, customIDPrefix+actCategory+":") {
					target, err := m.resolvePanelView(strings.TrimPrefix(button.CustomID, customIDPrefix+actCategory+":"))
					require.NoError(t, err)
					require.Equal(t, view.topic, target.topic)
				}
			}
			require.Contains(t, strings.Join(text, "\n"), "Lockout warning")
			require.Contains(t, strings.Join(text, "\n"), "A nonempty status message.")
			for _, st := range fields {
				require.Contains(t, strings.Join(text, "\n"), "**"+st.Label+":")
				if isSelectKind(st.Kind) {
					require.True(t, controls[pickID(st.Key)])
				} else if st.Kind == config.KindBool {
					require.True(t, controls[toggleID(st.Key)])
				}
			}
			if topic.description != "" {
				require.Contains(t, strings.Join(text, "\n"), topic.description)
			}
			if modalCount > 0 {
				m.handleOpenEditModal(s, pickerInteraction(nil, nil), view.ref(page))
				response := readNativeResponse(t, (*responses)[len(*responses)-1])
				require.Equal(t, discordgo.InteractionResponseModal, response.kind)
				inputs := nativeModalInputs(t, response.components)
				require.Len(t, inputs, modalCount)
				var actualKeys []string
				for _, input := range inputs {
					actualKeys = append(actualKeys, input.CustomID)
				}
				require.ElementsMatch(t, modalKeys, actualKeys)
				maxInputs = max(maxInputs, len(inputs))
				require.Equal(t, editModalID(view.ref(page)), response.customID)
				require.LessOrEqual(t, len(response.customID), 100)
			}
		}
	}
	require.Equal(t, 5, maxInputs)
	require.Len(t, seen, len(settings))
	for _, st := range settings {
		require.Equal(t, 1, seen[st.Key])
	}
}

func TestTopicJumpAndEditingStayInSelectedTopic(t *testing.T) {
	m, s, responses := pickerModule(t,
		config.Setting{Key: "first", Category: config.CategoryMisc, Topic: "First", Label: "First field", Kind: config.KindString},
		config.Setting{Key: "middle", Category: config.CategoryMisc, Topic: "Middle", Label: "Middle field", Kind: config.KindString},
		config.Setting{Key: "last", Category: config.CategoryMisc, Topic: "Last | : topic", Label: "Last field", Kind: config.KindString},
		config.Setting{Key: "last_flag", Category: config.CategoryMisc, Topic: "Last | : topic", Label: "Last flag", Kind: config.KindBool},
	)
	menu := nativeTopicMenu(t, m.renderCategory("guild", config.CategoryMisc, "").Components)
	i := pickerInteraction(nil, nil)
	i.Data = discordgo.MessageComponentInteractionData{CustomID: menu.CustomID, Values: []string{menu.Options[2].Value}}
	i.Member.Permissions = 0
	m.HandleComponent(s, i)
	require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "Ban Members permission")
	i.Member.Permissions = discordgo.PermissionBanMembers
	m.HandleComponent(s, i)
	response := readNativeResponse(t, (*responses)[len(*responses)-1])
	require.True(t, nativeTopicMenu(t, response.components).Options[2].Default)

	i.Data = discordgo.MessageComponentInteractionData{CustomID: toggleID("last_flag")}
	m.HandleComponent(s, i)
	raw, found := m.config.ForGuild("guild").OverrideValue("last_flag")
	require.True(t, found)
	require.Equal(t, "true", raw)
	require.True(t, nativeTopicMenu(t, readNativeResponse(t, (*responses)[len(*responses)-1]).components).Options[2].Default)

	i.Data = discordgo.MessageComponentInteractionData{CustomID: editID(menu.Options[2].Value)}
	m.HandleComponent(s, i)
	modal := readNativeResponse(t, (*responses)[len(*responses)-1])
	inputs := nativeModalInputs(t, modal.components)
	require.Len(t, inputs, 1)
	require.Equal(t, "last", inputs[0].CustomID)
	inputs[0].Value = "updated"
	i.Type = discordgo.InteractionModalSubmit
	i.Data = discordgo.ModalSubmitInteractionData{
		CustomID: modal.customID, Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{inputs[0]}}},
	}
	m.HandleModalSubmit(s, i)
	raw, found = m.config.ForGuild("guild").OverrideValue("last")
	require.True(t, found)
	require.Equal(t, "updated", raw)
	require.True(t, nativeTopicMenu(t, readNativeResponse(t, (*responses)[len(*responses)-1]).components).Options[2].Default)
	_, found = m.config.ForGuild("guild").OverrideValue("first")
	require.False(t, found)
}

func TestStaleTopicReferencesAndFormsNeverWrite(t *testing.T) {
	m, s, responses := pickerModule(t,
		config.Setting{Key: "first", Category: config.CategoryMisc, Topic: "First", Label: "First field", Kind: config.KindString},
		config.Setting{Key: "second", Category: config.CategoryMisc, Topic: "Second", Label: "Second field", Kind: config.KindString},
	)
	view, err := m.newPanelView(config.CategoryMisc, "", 0)
	require.NoError(t, err)
	valid := view.ref(0)
	for _, ref := range []string{"t.bad", valid + ".extra", view.ref(-1), view.ref(99), pageRef(config.CategoryMisc, 1)} {
		m.updateToCategory(s, pickerInteraction(nil, nil), ref)
		require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "out of date")
	}
	m.updateToCategory(s, pickerInteraction(nil, nil), string(config.CategoryMisc))
	require.True(t, nativeTopicMenu(t, readNativeResponse(t, (*responses)[len(*responses)-1]).components).Options[0].Default)

	for _, ref := range []string{string(config.CategoryMisc), valid} {
		i := pickerInteraction(nil, nil)
		i.Type = discordgo.InteractionModalSubmit
		i.Data = discordgo.ModalSubmitInteractionData{Components: []discordgo.MessageComponent{discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "first", Value: "changed"}, &discordgo.TextInput{CustomID: "second", Value: "changed"}},
		}}}
		m.handleEditModalSubmit(s, i, ref)
		require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "out of date")
		for _, key := range []string{"first", "second"} {
			_, found := m.config.ForGuild("guild").OverrideValue(key)
			require.False(t, found)
		}
	}
	menu := view.topicSelect()
	i := pickerInteraction(nil, nil)
	for _, values := range [][]string{nil, {valid, valid}, {"t.invalid"}, {string(config.CategoryMisc)}} {
		i.Data = discordgo.MessageComponentInteractionData{CustomID: menu.CustomID, Values: values}
		m.HandleComponent(s, i)
		require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "out of date")
	}
	i.Data = discordgo.MessageComponentInteractionData{CustomID: customIDPrefix + actTopic + ":wrong-category", Values: []string{valid}}
	m.HandleComponent(s, i)
	require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "out of date")
	m.config.ApplyRegistry(config.NewRegistry([]config.Setting{{Key: "first", Category: config.CategoryMisc, Topic: "Renamed", Kind: config.KindString}}))
	m.updateToCategory(s, i, valid)
	require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "out of date")
}

func TestTopicLimitNotifiesInsteadOfDroppingFields(t *testing.T) {
	var settings []config.Setting
	for n := range 25 {
		settings = append(settings, config.Setting{Key: fmt.Sprintf("key_%d", n), Category: "Example | : category", Topic: fmt.Sprintf("Topic | : %d", n), Kind: config.KindBool})
	}
	m, s, responses := pickerModule(t, settings...)
	view, err := m.resolvePanelView("Example | : category")
	require.NoError(t, err)
	menu := view.topicSelect()
	require.Len(t, menu.Options, 25)
	for _, opt := range menu.Options {
		target, err := m.resolvePanelView(opt.Value)
		require.NoError(t, err)
		require.Len(t, target.pages[0], 1)
		require.LessOrEqual(t, len(opt.Value), 100)
	}
	settings = append(settings, config.Setting{Key: "extra", Category: "Example | : category", Topic: "One more", Kind: config.KindBool})
	m.config.ApplyRegistry(config.NewRegistry(settings))
	m.updateToCategory(s, pickerInteraction(nil, nil), "Example | : category")
	require.Contains(t, readNativeResponse(t, (*responses)[len(*responses)-1]).content, "at most 25 topics")
}

func TestTopicChooserTruncatesHumanLabelsByCharacter(t *testing.T) {
	m, _, _ := pickerModule(t, config.Setting{
		Key: "example", Category: config.CategoryMisc, Topic: strings.Repeat("é", 101),
		TopicDescription: strings.Repeat("é", 101), Kind: config.KindBool,
	})
	view, err := m.newPanelView(config.CategoryMisc, "", 0)
	require.NoError(t, err)
	option := view.topicSelect().Options[0]
	require.Equal(t, strings.Repeat("é", 99)+"…", option.Label)
	require.Equal(t, strings.Repeat("é", 99)+"…", option.Description)
}
