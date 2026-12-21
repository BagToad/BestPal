package config

import (
	"fmt"
	"gamerpal/internal/config"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// customID scheme for the config panel. The router in HandleComponent /
// HandleModalSubmit dispatches on these prefixes.
const (
	customIDPrefix = "config:"
	actHome        = "home"
	actCategory    = "cat"
	actTopic       = "topic"
	actPick        = "pick"
	actToggle      = "toggle"
	actEdit        = "edit"
	actModal       = "modal"
)

// Discord limits that still constrain the panel: max 5 buttons per action row,
// max 5 text inputs per modal, and (Components V2) max 40 components per
// message. Category panels render one labeled select per row, so they stay well
// within these.
const (
	maxButtonsPerRow   = 5
	maxPanelComponents = 40
	maxModalFields     = 5
	maxSelectValues    = 25
)

// pageSep separates a category from its page number in customIDs.
const pageSep = "|"

// pageRef names a page of a category in a customID; page 0 is just the
// category, so existing IDs keep working.
func pageRef(cat config.Category, page int) string {
	if page == 0 {
		return string(cat)
	}
	return string(cat) + pageSep + strconv.Itoa(page)
}

// parsePageRef reverses pageRef.
func parsePageRef(ref string) (config.Category, int) {
	cat, n, ok := strings.Cut(ref, pageSep)
	if !ok {
		return config.Category(ref), 0
	}
	page, _ := strconv.Atoi(n)
	return config.Category(cat), max(page, 0)
}

// legacySections maps squad categories from before they were merged into
// Squads to their section, so buttons on old panel messages still work.
var legacySections = map[config.Category]string{
	"Squad Timing":     "Timing",
	"Squad Feedback":   "Threads & feedback",
	"Squad Regions":    "Regions",
	"Squad Age Groups": "Age groups",
	"Squad Platforms":  "Platforms",
}

// resolvePageRef is parsePageRef, sending an old squad category to the
// Squads page with its section.
func (m *Module) resolvePageRef(ref string) (config.Category, int) {
	cat, page := parsePageRef(ref)
	section, ok := legacySections[cat]
	if !ok {
		return cat, page
	}
	for i, settings := range m.categoryPages(config.CategorySquads) {
		for _, st := range settings {
			if st.Section == section {
				return config.CategorySquads, i
			}
		}
	}
	return config.CategorySquads, 0
}

// hasControl reports whether a setting renders an inline control (a select
// or toggle) rather than being entered through the Edit values modal.
func hasControl(st config.Setting) bool {
	return isSelectKind(st.Kind) || st.Kind == config.KindBool
}

// startsSection reports whether st gets a section heading: it has a section
// and either opens the page or follows a setting from another section.
func startsSection(prev *config.Setting, st config.Setting) bool {
	return st.Section != "" && (prev == nil || prev.Section != st.Section)
}

// categoryPages splits a category's settings into pages that each fit
// Discord's limits: maxPanelComponents per message and maxModalFields in the
// Edit values modal. Most categories fit on one page.
func (m *Module) categoryPages(cat config.Category) [][]config.Setting {
	return m.settingPages(cat, m.config.Registry().ByCategory(cat), false)
}

func (m *Module) settingPages(cat config.Category, settings []config.Setting, topicView bool) [][]config.Setting {
	reg := m.config.Registry()
	// Container, header, a possible warning, and the nav row (Edit values,
	// previous, next, back).
	overhead := 3 + 1 + 4
	if topicView {
		overhead += 2 // topic select and its row
	}
	if n := len(reg.ActionsByCategory(cat)); n > 0 {
		overhead += n + (n+maxButtonsPerRow-1)/maxButtonsPerRow
	}
	var pages [][]config.Setting
	var cur []config.Setting
	used, modal := overhead, 0
	for _, st := range settings {
		var prev *config.Setting
		if len(cur) > 0 {
			prev = &cur[len(cur)-1]
		}
		cost := 2 // label and separator
		if hasControl(st) {
			cost += 2 // action row and its control
		}
		if startsSection(prev, st) {
			cost++
		}
		full := used+cost > maxPanelComponents || (!hasControl(st) && modal == maxModalFields)
		if full && len(cur) > 0 {
			pages = append(pages, cur)
			cur, used, modal = nil, overhead, 0
			cost = 2
			if hasControl(st) {
				cost += 2
			}
			if st.Section != "" {
				cost++
			}
		}
		cur = append(cur, st)
		used += cost
		if !hasControl(st) {
			modal++
		}
	}
	return append(pages, cur)
}

// pageOf returns the page of cat that holds key.
func (m *Module) pageOf(cat config.Category, key string) int {
	for n, page := range m.categoryPages(cat) {
		for _, st := range page {
			if st.Key == key {
				return n
			}
		}
	}
	return 0
}

// panelColor is the accent stripe for the panel container (Discord blurple),
// replacing the embed color the panel used before moving to Components V2.
const panelColor = 0x5865F2

// pickID/categoryID/etc. build the namespaced customIDs.
func pickID(key string) string    { return customIDPrefix + actPick + ":" + key }
func toggleID(key string) string  { return customIDPrefix + actToggle + ":" + key }
func categoryID(c string) string  { return customIDPrefix + actCategory + ":" + c }
func editID(c string) string      { return customIDPrefix + actEdit + ":" + c }
func editModalID(c string) string { return customIDPrefix + actModal + ":" + c }

// renderHome builds the ephemeral home panel: a status summary plus a button
// per registered category. Built with Components V2 (a Container of TextDisplay
// + button rows) so it stays consistent with the category panels, which need V2
// to label each select.
func (m *Module) renderHome(guildID string) *discordgo.InteractionResponseData {
	reg := m.config.Registry()
	cats := reg.Categories()
	if len(cats) == 0 {
		return &discordgo.InteractionResponseData{
			Content: "⚠️ No configurable settings are registered.",
			Flags:   discordgo.MessageFlagsEphemeral,
		}
	}

	gc := m.config.ForGuild(guildID)

	inner := []discordgo.MessageComponent{
		discordgo.TextDisplay{Content: "## ⚙️ Server Configuration\n" +
			"Pick a category to edit.\n\n" +
			m.statusLine(gc)},
	}

	var btns []discordgo.MessageComponent
	for _, c := range cats {
		btns = append(btns, discordgo.Button{
			Label:    string(c),
			Style:    discordgo.SecondaryButton,
			CustomID: categoryID(string(c)),
		})
		if len(btns) == maxButtonsPerRow {
			inner = append(inner, discordgo.ActionsRow{Components: btns})
			btns = nil
		}
	}
	if len(btns) > 0 {
		inner = append(inner, discordgo.ActionsRow{Components: btns})
	}

	return &discordgo.InteractionResponseData{
		Flags: discordgo.MessageFlagsEphemeral | discordgo.MessageFlagsIsComponentsV2,
		Components: []discordgo.MessageComponent{
			discordgo.Container{AccentColor: new(panelColor), Components: inner},
		},
	}
}

// statusLine produces a one-line live-status summary for the home panel.
func (m *Module) statusLine(gc *config.GuildConfig) string {
	return fmt.Sprintf("**ScamGuard:** %s\u2002·\u2002**New Pals:** %s\u2002·\u2002**Agent:** %s",
		onOff(effBool(gc, config.KeyScamGuardEnabled)),
		onOff(effBool(gc, config.KeyNewPalsSystemEnabled)),
		m.agentStatus(gc),
	)
}

// agentStatus summarizes the agent gating in one line and flags the lockout
// footgun (allowlist set with no role gate).
func (m *Module) agentStatus(gc *config.GuildConfig) string {
	role := effRaw(gc, config.KeyCopilotAgentRoleID) != ""
	exclude := effRaw(gc, config.KeyCopilotAgentExcludeRoleID) != ""
	allowlist := effRaw(gc, config.KeyCopilotAgentReplyAllowlist) != ""
	if allowlist && !role && !exclude {
		return "⚠️ locked out"
	}
	if !role && !exclude {
		return "closed"
	}
	return "gated"
}

// updateToHome re-renders the home panel in place.
func (m *Module) updateToHome(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := m.renderHome(i.GuildID)
	m.updateMessage(s, i, data)
}

// updateToCategory renders a category panel in place.
func (m *Module) updateToCategory(s *discordgo.Session, i *discordgo.InteractionCreate, ref string) {
	view, err := m.resolvePanelView(ref)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	m.updateMessage(s, i, m.renderPanelView(i.GuildID, view, ""))
}

// renderCategory builds the panel for one category. Each setting renders as a
// TextDisplay label (so you can tell which setting a control changes) followed
// by its control: a select for picker settings, a toggle button for bools, or
// nothing inline for modal-entered numeric/text settings (edited via the single
// "Edit values…" button). An optional note shows save feedback. Built with
// Components V2 because classic action rows have no per-select label.
func (m *Module) renderCategory(guildID string, cat config.Category, note string) *discordgo.InteractionResponseData {
	return m.renderCategoryPage(guildID, cat, 0, note)
}

// renderCategoryPage renders one page of a category; see renderCategory.
func (m *Module) renderCategoryPage(guildID string, cat config.Category, page int, note string) *discordgo.InteractionResponseData {
	view, err := m.newPanelView(cat, "", page)
	if err != nil {
		return &discordgo.InteractionResponseData{Content: err.Error(), Flags: discordgo.MessageFlagsEphemeral}
	}
	return m.renderPanelView(guildID, view, note)
}

func (m *Module) renderPanelView(guildID string, view panelView, note string) *discordgo.InteractionResponseData {
	reg := m.config.Registry()
	cat, page, pages := view.category, view.page, view.pages
	settings := view.pages[page]
	gc := m.config.ForGuild(guildID)

	header := "## ⚙️ " + string(cat)
	if len(view.topics) > 0 {
		topic := view.topics[view.topic]
		header += "\n### " + topic.label()
		if topic.description != "" {
			header += "\n" + topic.description
		}
	}
	if len(pages) > 1 {
		header += fmt.Sprintf("\n-# Page %d of %d", page+1, len(pages))
	}
	if note != "" {
		header += "\n" + note
	}
	inner := []discordgo.MessageComponent{discordgo.TextDisplay{Content: header}}
	if len(view.topics) > 0 {
		inner = append(inner, discordgo.ActionsRow{Components: []discordgo.MessageComponent{view.topicSelect()}})
	}

	hasModalFields := false
	for n, st := range settings {
		var prev *config.Setting
		if n > 0 {
			prev = &settings[n-1]
		}
		if startsSection(prev, st) {
			inner = append(inner, discordgo.TextDisplay{Content: "### " + st.Section})
		}
		raw, overridden := effectiveRaw(gc, st)

		label := fmt.Sprintf("**%s:** %s", st.Label, formatValue(st, raw))
		switch {
		case st.Description != "" && overridden:
			label += "\n-# " + st.Description + " · customized"
		case st.Description != "":
			label += "\n-# " + st.Description
		case overridden:
			label += "\n-# customized"
		}
		inner = append(inner, discordgo.TextDisplay{Content: label})

		switch {
		case isSelectKind(st.Kind):
			inner = append(inner, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{buildSelect(st, raw)},
			})
		case st.Kind == config.KindBool:
			inner = append(inner, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{discordgo.Button{
					Label:    toggleLabel(st.Label, effBool(gc, st.Key)),
					Style:    toggleStyle(effBool(gc, st.Key)),
					CustomID: toggleID(st.Key),
				}},
			})
		default:
			hasModalFields = true
		}

		inner = append(inner, discordgo.Separator{})
	}

	if cat == config.CategoryAgent {
		if w := m.agentWarning(gc); w != "" {
			inner = append(inner, discordgo.TextDisplay{Content: w})
		}
	}

	var actionBtns []discordgo.MessageComponent
	for _, a := range reg.ActionsByCategory(cat) {
		actionBtns = append(actionBtns, discordgo.Button{
			Label:    truncate(a.Label, 80),
			Style:    discordgo.SecondaryButton,
			CustomID: a.CustomID,
		})
		if len(actionBtns) == maxButtonsPerRow {
			inner = append(inner, discordgo.ActionsRow{Components: actionBtns})
			actionBtns = nil
		}
	}
	if len(actionBtns) > 0 {
		inner = append(inner, discordgo.ActionsRow{Components: actionBtns})
	}

	var navBtns []discordgo.MessageComponent
	if hasModalFields {
		navBtns = append(navBtns, discordgo.Button{
			Label:    "Edit values…",
			Style:    discordgo.PrimaryButton,
			CustomID: editID(view.ref(page)),
		})
	}
	if page > 0 {
		navBtns = append(navBtns, discordgo.Button{
			Label:    "◀ Previous",
			Style:    discordgo.SecondaryButton,
			CustomID: categoryID(view.ref(page - 1)),
		})
	}
	if page < len(pages)-1 {
		navBtns = append(navBtns, discordgo.Button{
			Label:    "Next ▶",
			Style:    discordgo.SecondaryButton,
			CustomID: categoryID(view.ref(page + 1)),
		})
	}
	navBtns = append(navBtns, discordgo.Button{
		Label:    "⬅ Back",
		Style:    discordgo.SecondaryButton,
		CustomID: customIDPrefix + actHome,
	})
	inner = append(inner, discordgo.ActionsRow{Components: navBtns})

	return &discordgo.InteractionResponseData{
		Flags: discordgo.MessageFlagsEphemeral | discordgo.MessageFlagsIsComponentsV2,
		Components: []discordgo.MessageComponent{
			discordgo.Container{AccentColor: new(panelColor), Components: inner},
		},
	}
}

// agentWarning returns the lockout-footgun warning text, or "" if safe.
func (m *Module) agentWarning(gc *config.GuildConfig) string {
	role := effRaw(gc, config.KeyCopilotAgentRoleID) != ""
	exclude := effRaw(gc, config.KeyCopilotAgentExcludeRoleID) != ""
	allowlist := effRaw(gc, config.KeyCopilotAgentReplyAllowlist) != ""
	if allowlist && !role && !exclude {
		return "⚠️ **Lockout warning:** a channel allowlist is set but no inclusion or exclusion role is configured. The role gate runs first, so only super admins can use the agent. Set an inclusion or exclusion role to open it up."
	}
	return ""
}

// handlePick persists a select choice (or clears it when nothing is selected).
func (m *Module) handlePick(s *discordgo.Session, i *discordgo.InteractionCreate, key string) {
	reg := m.config.Registry()
	st, ok := reg.Get(key)
	if !ok {
		respondEphemeral(s, i, "❌ Unknown setting. Run /config again.")
		return
	}
	view, err := m.settingView(st)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	gc := m.config.ForGuild(i.GuildID)
	vals := i.MessageComponentData().Values
	var note string
	if len(vals) == 0 {
		if err := validateReset(gc, st); err != nil {
			note = "❌ " + st.Label + ": " + err.Error()
		} else if err := gc.ClearOverride(key); err != nil {
			m.logSettingError("clear", key, err)
			note = "❌ Could not clear " + st.Label
		} else {
			note = "✅ Default restored for " + st.Label
		}
	} else {
		raw := pickedValue(st, vals)
		if problem := pickProblem(st, i.GuildID, i.MessageComponentData()); problem != "" {
			note = "❌ " + problem
		} else if err := gc.SetOverride(key, raw, interactionUserID(i)); err != nil {
			m.logSettingError("set", key, err)
			note = "❌ Could not save " + st.Label
		} else {
			note = "✅ Saved " + st.Label
		}
	}
	m.updateMessage(s, i, m.renderPanelView(i.GuildID, view, note))
}

// handleToggle flips a boolean setting and saves it.
func (m *Module) handleToggle(s *discordgo.Session, i *discordgo.InteractionCreate, key string) {
	reg := m.config.Registry()
	st, ok := reg.Get(key)
	if !ok {
		respondEphemeral(s, i, "❌ Unknown setting. Run /config again.")
		return
	}
	view, err := m.settingView(st)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	gc := m.config.ForGuild(i.GuildID)
	next := !effBool(gc, key)
	raw := strconv.FormatBool(next)
	note := "✅ " + st.Label + " " + onOff(next)
	if st.Kind != config.KindBool {
		note = "❌ " + st.Label + " is not a toggle."
	} else if err := config.ValidateValueForGuild(st, i.GuildID, raw); err != nil {
		note = "❌ " + st.Label + ": " + err.Error()
	} else if err := gc.SetOverride(key, raw, interactionUserID(i)); err != nil {
		m.logSettingError("toggle", key, err)
		note = "❌ Could not update " + st.Label
	}
	m.updateMessage(s, i, m.renderPanelView(i.GuildID, view, note))
}

// handleOpenEditModal opens a modal holding every modal-entered setting in the
// category page (int/duration/string), prefilled with current values.
func (m *Module) handleOpenEditModal(s *discordgo.Session, i *discordgo.InteractionCreate, ref string) {
	view, err := m.resolvePanelView(ref)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	gc := m.config.ForGuild(i.GuildID)

	var rows []discordgo.MessageComponent
	for _, st := range view.pages[view.page] {
		if hasControl(st) {
			continue
		}
		raw, _ := effectiveRaw(gc, st)
		rows = append(rows, discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{&discordgo.TextInput{
				CustomID:    st.Key,
				Label:       truncate(st.Label, 45),
				Style:       discordgo.TextInputShort,
				Value:       raw,
				Placeholder: placeholderFor(st),
				Required:    new(false),
				MaxLength:   200,
			}},
		})
	}
	if len(rows) == 0 {
		respondEphemeral(s, i, "Nothing to edit here.")
		return
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID:   editModalID(view.ref(view.page)),
			Title:      truncate("Edit "+string(view.category), 45),
			Components: rows,
		},
	})
}

// handleEditModalSubmit validates and persists modal values, then re-renders the
// category. Blank inputs clear the override; invalid inputs are reported and the
// previous value is kept for that field.
func (m *Module) handleEditModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate, ref string) {
	view, err := m.resolvePanelView(ref)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	if len(view.topics) > 0 && ref != view.ref(view.page) {
		respondEphemeral(s, i, errStaleView.Error())
		return
	}
	inputs, err := view.modalInputs(i.ModalSubmitData())
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	gc := m.config.ForGuild(i.GuildID)
	userID := interactionUserID(i)

	var saved, errs []string
	for _, input := range inputs {
		st, raw := input.setting, input.raw
		if raw == "" {
			if err := validateReset(gc, st); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %s", st.Label, err.Error()))
			} else if err := gc.ClearOverride(st.Key); err != nil {
				m.logSettingError("clear", st.Key, err)
				errs = append(errs, fmt.Sprintf("%s: could not clear", st.Label))
			}
			continue
		}
		if err := config.ValidateValueForGuild(st, i.GuildID, raw); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", st.Label, err.Error()))
			continue
		}
		if err := gc.SetOverride(st.Key, raw, userID); err != nil {
			m.logSettingError("set", st.Key, err)
			errs = append(errs, fmt.Sprintf("%s: could not save", st.Label))
			continue
		}
		saved = append(saved, st.Label)
	}

	note := "✅ Saved"
	if len(saved) > 0 {
		note = "✅ Saved: " + strings.Join(saved, ", ")
	}
	if len(errs) > 0 {
		problem := "⚠️ " + strings.Join(errs, "; ")
		if len(saved) > 0 {
			note += "\n" + problem
		} else {
			note = problem
		}
	}
	m.updateMessage(s, i, m.renderPanelView(i.GuildID, view, note))
}

func (m *Module) logSettingError(action, key string, err error) {
	if m.config.Registry().Owner(key) == "guard" {
		m.config.Logger.Warnf("config panel: %s provider setting failed", action)
		return
	}
	m.config.Logger.Warnf("config panel: %s %s: %v", action, key, err)
}

// updateMessage edits the originating panel message in place.
func (m *Module) updateMessage(s *discordgo.Session, i *discordgo.InteractionCreate, data *discordgo.InteractionResponseData) {
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: data,
	}); err != nil {
		if m.config.Registry().HasOwner("guard") {
			m.config.Logger.Warn("config panel: update message failed")
		} else {
			m.config.Logger.Warnf("config panel: update message: %v", err)
		}
	}
}

// ---- value helpers ----

// effectiveRaw returns the value in effect for a setting (override else
// env/default) and whether a per-guild override is set.
func effectiveRaw(gc *config.GuildConfig, st config.Setting) (string, bool) {
	if ov, ok := gc.OverrideValue(st.Key); ok {
		return ov, true
	}
	return fallbackRaw(gc, st), false
}

func fallbackRaw(gc *config.GuildConfig, st config.Setting) string {
	v := gc.EnvString(st.Key)
	if v == "" && st.Default != nil {
		v = fmt.Sprint(st.Default)
	}
	return v
}

func validateReset(gc *config.GuildConfig, st config.Setting) error {
	if st.ValidateForGuild == nil {
		return nil
	}
	return config.ValidateValueForGuild(st, gc.GuildID(), fallbackRaw(gc, st))
}

// effRaw is effectiveRaw by key, ignoring the override flag.
func effRaw(gc *config.GuildConfig, key string) string {
	if st, ok := gc.Registry().Get(key); ok {
		raw, _ := effectiveRaw(gc, st)
		return raw
	}
	if ov, ok := gc.OverrideValue(key); ok {
		return ov
	}
	return gc.EnvString(key)
}

// effBool resolves a boolean setting in effect.
func effBool(gc *config.GuildConfig, key string) bool {
	b, _ := strconv.ParseBool(strings.TrimSpace(effRaw(gc, key)))
	return b
}

// formatValue renders a setting's current value for display in an embed.
func formatValue(st config.Setting, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "_not set_"
	}
	switch st.Kind {
	case config.KindChannel, config.KindCategory:
		return "<#" + raw + ">"
	case config.KindRole:
		return "<@&" + raw + ">"
	case config.KindRoleList:
		parts := splitCSV(raw)
		if len(parts) == 0 {
			return "_not set_"
		}
		for idx, p := range parts {
			parts[idx] = "<@&" + p + ">"
		}
		return strings.Join(parts, ", ")
	case config.KindChannelList:
		parts := splitCSV(raw)
		if len(parts) == 0 {
			return "_not set_"
		}
		for idx, p := range parts {
			parts[idx] = "<#" + p + ">"
		}
		return strings.Join(parts, ", ")
	case config.KindBool:
		b, _ := strconv.ParseBool(raw)
		return onOff(b)
	case config.KindEnum:
		if opt, ok := config.MatchOption(st.EnumOptions, raw); ok {
			return opt.Label
		}
		return raw
	case config.KindEnumList:
		var labels []string
		seen := make(map[string]bool)
		for _, value := range splitCSV(raw) {
			if opt, ok := config.MatchOption(st.EnumOptions, value); ok {
				if !seen[opt.Value] {
					labels = append(labels, opt.Label)
					seen[opt.Value] = true
				}
			} else {
				labels = append(labels, "Unavailable option")
			}
		}
		if len(labels) == 0 {
			return "_not set_"
		}
		return strings.Join(labels, ", ")
	case config.KindDuration:
		return formatDuration(raw)
	default:
		return "`" + raw + "`"
	}
}

// buildSelect returns the select component for a picker-kind setting, with the
// current value pre-selected. MinValues 0 lets the admin restore the default.
func buildSelect(st config.Setting, raw string) discordgo.MessageComponent {
	switch st.Kind {
	case config.KindRole:
		sm := discordgo.SelectMenu{
			MenuType:    discordgo.RoleSelectMenu,
			CustomID:    pickID(st.Key),
			Placeholder: "Select a role. Deselect to restore default",
			MinValues:   new(0),
			MaxValues:   1,
		}
		if raw != "" {
			sm.DefaultValues = []discordgo.SelectMenuDefaultValue{{ID: raw, Type: discordgo.SelectMenuDefaultValueRole}}
		}
		return sm
	case config.KindRoleList:
		ids := splitCSV(raw)
		sm := discordgo.SelectMenu{
			MenuType:    discordgo.RoleSelectMenu,
			CustomID:    pickID(st.Key),
			Placeholder: "Select roles. Deselect all to restore default",
			MinValues:   new(0),
			MaxValues:   maxSelectValues,
		}
		for _, id := range ids[:min(len(ids), maxSelectValues)] {
			sm.DefaultValues = append(sm.DefaultValues, discordgo.SelectMenuDefaultValue{ID: id, Type: discordgo.SelectMenuDefaultValueRole})
		}
		return sm
	case config.KindChannelList:
		ids := splitCSV(raw)
		sm := discordgo.SelectMenu{
			MenuType:     discordgo.ChannelSelectMenu,
			CustomID:     pickID(st.Key),
			Placeholder:  "Select channels. Deselect all to restore default",
			MinValues:    new(0),
			MaxValues:    maxSelectValues,
			ChannelTypes: listChannelTypes(st),
		}
		for _, id := range ids[:min(len(ids), maxSelectValues)] {
			sm.DefaultValues = append(sm.DefaultValues, discordgo.SelectMenuDefaultValue{ID: id, Type: discordgo.SelectMenuDefaultValueChannel})
		}
		return sm
	case config.KindEnum, config.KindEnumList:
		selected := make(map[string]bool)
		values := []string{raw}
		maxValues := 1
		placeholder := "Select an option. Deselect to restore default"
		if st.Kind == config.KindEnumList {
			values = splitCSV(raw)
			maxValues = min(len(st.EnumOptions), maxSelectValues)
			placeholder = "Select options. Deselect all to restore default"
		}
		for _, value := range values {
			if opt, ok := config.MatchOption(st.EnumOptions, value); ok {
				selected[opt.Value] = true
			}
		}
		opts := make([]discordgo.SelectMenuOption, 0, len(st.EnumOptions))
		for _, o := range st.EnumOptions {
			opts = append(opts, discordgo.SelectMenuOption{Label: o.Label, Value: o.Value, Default: selected[o.Value]})
		}
		return discordgo.SelectMenu{
			MenuType:    discordgo.StringSelectMenu,
			CustomID:    pickID(st.Key),
			Placeholder: placeholder,
			MinValues:   new(0),
			MaxValues:   maxValues,
			Options:     opts,
		}
	default: // KindChannel / KindCategory
		sm := discordgo.SelectMenu{
			MenuType:     discordgo.ChannelSelectMenu,
			CustomID:     pickID(st.Key),
			Placeholder:  "Select a value. Deselect to restore default",
			MinValues:    new(0),
			MaxValues:    1,
			ChannelTypes: channelTypesFor(st),
		}
		if raw != "" {
			sm.DefaultValues = []discordgo.SelectMenuDefaultValue{{ID: raw, Type: discordgo.SelectMenuDefaultValueChannel}}
		}
		return sm
	}
}

func pickedValue(st config.Setting, values []string) string {
	if len(values) == 0 {
		return ""
	}
	if isListKind(st.Kind) {
		if st.Kind == config.KindEnumList {
			canonical := make([]string, len(values))
			for n, value := range values {
				canonical[n] = value
				if opt, ok := config.MatchOption(st.EnumOptions, value); ok {
					canonical[n] = opt.Value
				}
			}
			return strings.Join(canonical, ",")
		}
		return strings.Join(values, ",")
	}
	if st.Kind == config.KindEnum {
		if opt, ok := config.MatchOption(st.EnumOptions, values[0]); ok {
			return opt.Value
		}
	}
	return values[0]
}

func isListKind(k config.Kind) bool {
	return k == config.KindRoleList || k == config.KindChannelList || k == config.KindEnumList
}

// pickProblem explains why a picked value can't be saved, or returns "".
func pickProblem(st config.Setting, guildID string, data discordgo.MessageComponentInteractionData) string {
	if len(data.Values) == 0 {
		return ""
	}
	if !isSelectKind(st.Kind) {
		return st.Label + " is not a picker."
	}
	if !isListKind(st.Kind) && len(data.Values) > 1 {
		return st.Label + " accepts only one selection."
	}
	if isListKind(st.Kind) && len(data.Values) > maxSelectValues {
		return st.Label + " accepts at most 25 selections."
	}
	if st.Kind == config.KindChannel || st.Kind == config.KindChannelList {
		if st.VoiceChannelOnly {
			for _, id := range data.Values {
				ch := data.Resolved.Channels[id]
				if ch == nil || ch.Type != discordgo.ChannelTypeGuildVoice {
					return st.Label + " must select only voice channels."
				}
			}
		} else if st.TextChannelOnly {
			for _, id := range data.Values {
				ch := data.Resolved.Channels[id]
				if ch == nil || ch.Type != discordgo.ChannelTypeGuildText {
					return st.Label + " must be a regular text channel."
				}
			}
		}
	}
	if err := config.ValidateValueForGuild(st, guildID, pickedValue(st, data.Values)); err != nil {
		return st.Label + ": " + err.Error()
	}
	return ""
}

func listChannelTypes(st config.Setting) []discordgo.ChannelType {
	if st.VoiceChannelOnly {
		return []discordgo.ChannelType{discordgo.ChannelTypeGuildVoice}
	}
	if st.TextChannelOnly {
		return []discordgo.ChannelType{discordgo.ChannelTypeGuildText}
	}
	return []discordgo.ChannelType{discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews}
}

func channelTypesFor(st config.Setting) []discordgo.ChannelType {
	if st.Kind == config.KindCategory {
		return []discordgo.ChannelType{discordgo.ChannelTypeGuildCategory}
	}
	if st.Kind == config.KindChannelList {
		return listChannelTypes(st)
	}
	if st.VoiceChannelOnly {
		return []discordgo.ChannelType{discordgo.ChannelTypeGuildVoice}
	}
	if st.TextChannelOnly {
		return []discordgo.ChannelType{discordgo.ChannelTypeGuildText}
	}
	return []discordgo.ChannelType{
		discordgo.ChannelTypeGuildText,
		discordgo.ChannelTypeGuildNews,
		discordgo.ChannelTypeGuildForum,
		discordgo.ChannelTypeGuildVoice,
	}
}

func isSelectKind(k config.Kind) bool {
	switch k {
	case config.KindChannel, config.KindCategory, config.KindRole, config.KindRoleList, config.KindChannelList, config.KindEnum, config.KindEnumList:
		return true
	default:
		return false
	}
}

func placeholderFor(st config.Setting) string {
	switch st.Kind {
	case config.KindInt:
		return "whole number (blank restores default)"
	case config.KindDuration:
		return "5m, 2h or 30s (blank restores default)"
	default:
		return "blank restores default"
	}
}

func formatDuration(raw string) string {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return "`" + raw + "`"
	}
	if d == 0 {
		return "0 seconds"
	}
	sign := ""
	n := uint64(d)
	if d < 0 {
		sign = "-"
		n = uint64(-(d + 1)) + 1
	}
	var parts []string
	for _, unit := range []struct {
		size time.Duration
		name string
	}{
		{time.Hour, "hour"}, {time.Minute, "minute"}, {time.Second, "second"},
		{time.Millisecond, "millisecond"}, {time.Microsecond, "microsecond"}, {time.Nanosecond, "nanosecond"},
	} {
		count := n / uint64(unit.size)
		if count == 0 {
			continue
		}
		name := unit.name
		if count != 1 {
			name += "s"
		}
		parts = append(parts, fmt.Sprintf("%d %s", count, name))
		n %= uint64(unit.size)
	}
	return sign + strings.Join(parts, " ")
}

func toggleLabel(label string, on bool) string {
	if on {
		return "Disable " + label
	}
	return "Enable " + label
}

func toggleStyle(on bool) discordgo.ButtonStyle {
	if on {
		return discordgo.DangerButton
	}
	return discordgo.SuccessButton
}

func onOff(b bool) string {
	if b {
		return "✅ On"
	}
	return "❌ Off"
}

func splitCSV(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n <= 1 {
		return string(runes[:n])
	}
	return string(runes[:n-1]) + "…"
}
