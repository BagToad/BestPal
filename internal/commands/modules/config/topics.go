package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

const topicRefPrefix = "t."

var errStaleView = errors.New("This view is out of date. Open /config again.")

type panelTopic struct {
	name        string
	description string
	settings    []config.Setting
}

func (t panelTopic) label() string {
	if t.name == "" {
		return "General"
	}
	return t.name
}

type panelView struct {
	category config.Category
	topics   []panelTopic
	topic    int
	page     int
	pages    [][]config.Setting
}

func panelToken(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

func (v panelView) ref(page int) string {
	if len(v.topics) == 0 {
		return pageRef(v.category, page)
	}
	return topicRefPrefix + panelToken(string(v.category)) + "." + panelToken(v.topics[v.topic].name) + "." + strconv.Itoa(page)
}

func (m *Module) categoryTopics(cat config.Category) ([]panelTopic, error) {
	settings := m.config.Registry().ByCategory(cat)
	if !slices.ContainsFunc(settings, func(st config.Setting) bool { return st.Topic != "" }) {
		return nil, nil
	}
	var topics []panelTopic
	indices := make(map[string]int)
	for _, st := range settings {
		n, exists := indices[st.Topic]
		if !exists {
			n = len(topics)
			indices[st.Topic] = n
			topics = append(topics, panelTopic{name: st.Topic})
		}
		if topics[n].description == "" {
			topics[n].description = st.TopicDescription
		}
		topics[n].settings = append(topics[n].settings, st)
	}
	if len(topics) > maxSelectValues {
		return nil, errors.New("This category has too many topics. Configure at most 25 topics.")
	}
	return topics, nil
}

func (m *Module) newPanelView(cat config.Category, topicToken string, page int) (panelView, error) {
	if !slices.Contains(m.config.Registry().Categories(), cat) {
		return panelView{}, errStaleView
	}
	topics, err := m.categoryTopics(cat)
	if err != nil {
		return panelView{}, err
	}
	view := panelView{category: cat, topics: topics, page: page}
	settings := m.config.Registry().ByCategory(cat)
	if len(topics) > 0 {
		if topicToken != "" {
			var matches int
			for n, topic := range topics {
				if panelToken(topic.name) == topicToken {
					view.topic = n
					matches++
				}
			}
			if matches != 1 {
				return panelView{}, errStaleView
			}
		}
		settings = topics[view.topic].settings
	} else if topicToken != "" {
		return panelView{}, errStaleView
	}
	for _, st := range settings {
		if st.Kind == config.KindEnumList && (len(st.EnumOptions) == 0 || len(st.EnumOptions) > maxSelectValues) {
			return panelView{}, errors.New("A multiple-choice setting needs between 1 and 25 options.")
		}
	}
	view.pages = m.settingPages(cat, settings, len(topics) > 0)
	if page < 0 || page >= len(view.pages) {
		return panelView{}, errStaleView
	}
	return view, nil
}

func (m *Module) resolvePanelView(ref string) (panelView, error) {
	if slices.Contains(m.config.Registry().Categories(), config.Category(ref)) {
		return m.newPanelView(config.Category(ref), "", 0)
	}
	if strings.HasPrefix(ref, topicRefPrefix) {
		parts := strings.Split(ref, ".")
		if len(parts) != 4 {
			return panelView{}, errStaleView
		}
		page, err := strconv.Atoi(parts[3])
		if err != nil || page < 0 || strconv.Itoa(page) != parts[3] {
			return panelView{}, errStaleView
		}
		var cat config.Category
		var matches int
		for _, candidate := range m.config.Registry().Categories() {
			if panelToken(string(candidate)) == parts[1] {
				cat = candidate
				matches++
			}
		}
		if matches != 1 || parts[2] == "" {
			return panelView{}, errStaleView
		}
		return m.newPanelView(cat, parts[2], page)
	}
	cat, page := m.resolvePageRef(ref)
	topics, err := m.categoryTopics(cat)
	if err != nil {
		return panelView{}, err
	}
	if len(topics) > 0 {
		return panelView{}, errStaleView
	}
	return m.newPanelView(cat, "", page)
}

func (m *Module) settingView(st config.Setting) (panelView, error) {
	view, err := m.newPanelView(st.Category, "", 0)
	if err != nil {
		return panelView{}, err
	}
	if len(view.topics) > 0 {
		view, err = m.newPanelView(st.Category, panelToken(st.Topic), 0)
		if err != nil {
			return panelView{}, err
		}
	}
	for n, settings := range view.pages {
		if slices.ContainsFunc(settings, func(candidate config.Setting) bool { return candidate.Key == st.Key }) {
			view.page = n
			return view, nil
		}
	}
	return panelView{}, errStaleView
}

func (v panelView) topicSelect() discordgo.SelectMenu {
	options := make([]discordgo.SelectMenuOption, len(v.topics))
	for n, topic := range v.topics {
		target := v
		target.topic = n
		options[n] = discordgo.SelectMenuOption{
			Label: truncate(topic.label(), 100), Description: truncate(topic.description, 100),
			Value: target.ref(0), Default: n == v.topic,
		}
	}
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: customIDPrefix + actTopic + ":" + panelToken(string(v.category)),
		Placeholder: "Choose a topic", MinValues: new(1), MaxValues: 1, Options: options,
	}
}

func (m *Module) handleTopic(s *discordgo.Session, i *discordgo.InteractionCreate, categoryToken string) {
	values := i.MessageComponentData().Values
	if len(values) != 1 {
		respondEphemeral(s, i, errStaleView.Error())
		return
	}
	view, err := m.resolvePanelView(values[0])
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	if len(view.topics) == 0 || view.page != 0 || values[0] != view.ref(0) || panelToken(string(view.category)) != categoryToken {
		respondEphemeral(s, i, errStaleView.Error())
		return
	}
	m.updateMessage(s, i, m.renderPanelView(i.GuildID, view, ""))
}

type panelInput struct {
	setting config.Setting
	raw     string
}

func (v panelView) modalInputs(data discordgo.ModalSubmitInteractionData) ([]panelInput, error) {
	allowed := make(map[string]config.Setting)
	for _, st := range v.pages[v.page] {
		if !hasControl(st) {
			allowed[st.Key] = st
		}
	}
	var inputs []panelInput
	for _, component := range data.Components {
		var row discordgo.ActionsRow
		switch c := component.(type) {
		case discordgo.ActionsRow:
			row = c
		case *discordgo.ActionsRow:
			if c == nil {
				return nil, errStaleView
			}
			row = *c
		default:
			return nil, errStaleView
		}
		for _, component := range row.Components {
			input, ok := component.(*discordgo.TextInput)
			if !ok || input == nil {
				return nil, errStaleView
			}
			st, exists := allowed[input.CustomID]
			if !exists {
				return nil, errStaleView
			}
			delete(allowed, input.CustomID)
			inputs = append(inputs, panelInput{setting: st, raw: strings.TrimSpace(input.Value)})
		}
	}
	if len(inputs) == 0 || len(allowed) != 0 {
		return nil, errStaleView
	}
	return inputs, nil
}
