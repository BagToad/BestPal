package advent

import (
	"fmt"
	"strings"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

// The /trade wizard is an ephemeral two-page form. Page one: pick a player,
// then a set and piece to give. Page two: a set and piece to want, then send.
// Wants come from the whole catalog so the form never reveals what anyone
// else holds.
const (
	wizardPfx       = "advent:tw:"
	wizardUserID    = wizardPfx + "user"
	wizardGiveSetID = wizardPfx + "giveset"
	wizardWantSetID = wizardPfx + "wantset"
	wizardNextID    = wizardPfx + "next"
	wizardBackID    = wizardPfx + "back"
	wizardGiveID    = wizardPfx + "give"
	wizardWantID    = wizardPfx + "want"
	wizardSendID    = wizardPfx + "send"
	wizardClrGiveID = wizardPfx + "cleargive"
	wizardClrWantID = wizardPfx + "clearwant"
	wizardCancelID  = wizardPfx + "cancel"

	draftTTL = 30 * time.Minute
)

type tradeDraft struct {
	TargetID         string
	GiveSet, WantSet *Set
	// WantPage is the second page, where wants are picked.
	WantPage   bool
	Give, Want []*Item
	Notice     string
	touched    time.Time
}

func draftKey(guildID, userID string) string { return guildID + ":" + userID }

// draft returns the user's live draft, or nil once it's gone stale.
func (m *Module) draft(guildID, userID string) *tradeDraft {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	d := m.drafts[draftKey(guildID, userID)]
	if d == nil || m.now().Sub(d.touched) > draftTTL {
		return nil
	}
	d.touched = m.now()
	return d
}

func (m *Module) newDraft(guildID, userID string) *tradeDraft {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	now := m.now()
	if m.drafts == nil {
		m.drafts = map[string]*tradeDraft{}
	}
	for k, d := range m.drafts {
		if now.Sub(d.touched) > draftTTL {
			delete(m.drafts, k)
		}
	}
	d := &tradeDraft{touched: now}
	m.drafts[draftKey(guildID, userID)] = d
	return d
}

func (m *Module) dropDraft(guildID, userID string) {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	delete(m.drafts, draftKey(guildID, userID))
}

func tradeCommand() *discordgo.ApplicationCommand {
	return &discordgo.ApplicationCommand{
		Name:        "trade",
		Description: "Put together an Advent Calendar trade offer",
		Contexts:    &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
	}
}

// handleTrade opens the trade wizard.
func (m *Module) handleTrade(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	if msg := m.tradingClosed(i.GuildID); msg != "" {
		m.respondEphemeral(s, i, msg)
		return
	}
	userID := invokerID(i)
	h, err := m.holdingsFor(i.GuildID, userID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to load holdings.")
		return
	}
	d := m.newDraft(i.GuildID, userID)
	embed, components := wizardView(d, h)
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags:           discordgo.MessageFlagsEphemeral,
			Embeds:          []*discordgo.MessageEmbed{embed},
			Components:      components,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to open trade wizard: %v", err)
	}
}

func (m *Module) holdingsFor(guildID, userID string) (Holdings, error) {
	h, err := m.store.AdventUserHoldings(guildID, userID, m.config.ForGuild(guildID).GetAdventCollectionName())
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load holdings: %v", err)
	}
	return h, err
}

// handleWizard handles every wizard select and button.
func (m *Module) handleWizard(s *discordgo.Session, i *discordgo.InteractionCreate, cid string) {
	userID := invokerID(i)
	d := m.draft(i.GuildID, userID)
	if d == nil {
		m.updateWizard(s, i, &discordgo.InteractionResponseData{
			Content:    "⌛ This trade form expired. Run `/trade` again.",
			Embeds:     []*discordgo.MessageEmbed{},
			Components: []discordgo.MessageComponent{},
		})
		return
	}
	if cid == wizardCancelID {
		m.dropDraft(i.GuildID, userID)
		m.updateWizard(s, i, &discordgo.InteractionResponseData{
			Content:    "🚫 Trade offer discarded.",
			Embeds:     []*discordgo.MessageEmbed{},
			Components: []discordgo.MessageComponent{},
		})
		return
	}
	if msg := m.tradingClosed(i.GuildID); msg != "" {
		m.dropDraft(i.GuildID, userID)
		m.updateWizard(s, i, &discordgo.InteractionResponseData{
			Content: msg, Embeds: []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{},
		})
		return
	}
	h, err := m.holdingsFor(i.GuildID, userID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to load holdings.")
		return
	}
	data := i.MessageComponentData()
	value := ""
	if len(data.Values) > 0 {
		value = data.Values[0]
	}
	d.Notice = ""
	switch cid {
	case wizardUserID:
		var u *discordgo.User
		if data.Resolved.Users != nil {
			u = data.Resolved.Users[value]
		}
		switch {
		case value == userID:
			d.Notice = "❌ You can't trade with yourself."
		case u != nil && u.Bot:
			d.Notice = "❌ Bots don't collect holiday items."
		default:
			d.TargetID = value
		}
	case wizardGiveSetID:
		d.GiveSet = setByID(value)
	case wizardWantSetID:
		d.WantSet = setByID(value)
	case wizardNextID:
		if d.TargetID == "" || len(d.Give) == 0 {
			d.Notice = "❌ Pick a player and at least one piece to give first."
		} else {
			d.WantPage = true
		}
	case wizardBackID:
		d.WantPage = false
	case wizardGiveID:
		it := lookupItem(value)
		switch {
		case it == nil || it.Dud():
			d.Notice = "❌ That piece can't be traded."
		case len(d.Give) >= maxTradeItemsSide:
			d.Notice = fmt.Sprintf("❌ You can give up to %d pieces.", maxTradeItemsSide)
		case int64(countItem(d.Give, it)) >= held(h, it.Name):
			d.Notice = fmt.Sprintf("❌ You don't have another %s.", it.Name)
		default:
			d.Give = append(d.Give, it)
		}
	case wizardWantID:
		it := lookupItem(value)
		switch {
		case it == nil || it.Dud():
			d.Notice = "❌ That piece can't be traded."
		case len(d.Want) >= maxTradeItemsSide:
			d.Notice = fmt.Sprintf("❌ You can ask for up to %d pieces.", maxTradeItemsSide)
		default:
			d.Want = append(d.Want, it)
		}
	case wizardClrGiveID:
		d.Give = nil
	case wizardClrWantID:
		d.Want = nil
	case wizardSendID:
		m.sendDraft(s, i, d, h)
		return
	}
	embed, components := wizardView(d, h)
	m.updateWizard(s, i, &discordgo.InteractionResponseData{
		Embeds: []*discordgo.MessageEmbed{embed}, Components: components,
	})
}

func (m *Module) updateWizard(s *discordgo.Session, i *discordgo.InteractionCreate, data *discordgo.InteractionResponseData) {
	data.AllowedMentions = &discordgo.MessageAllowedMentions{}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage, Data: data,
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to update trade wizard: %v", err)
	}
}

func setByID(id string) *Set {
	for _, s := range sets {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func countItem(items []*Item, it *Item) int {
	n := 0
	for _, x := range items {
		if x == it {
			n++
		}
	}
	return n
}

// sendDraft posts the public offer. The target's holdings are deliberately
// not checked here so the form can't be used to probe them; accepting
// re-verifies both sides.
func (m *Module) sendDraft(s *discordgo.Session, i *discordgo.InteractionCreate, d *tradeDraft, ph Holdings) {
	proposerID := invokerID(i)
	retry := func(notice string) {
		d.Notice = notice
		embed, components := wizardView(d, ph)
		m.updateWizard(s, i, &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed}, Components: components,
		})
	}
	if d.TargetID == "" || len(d.Give) == 0 || len(d.Want) == 0 {
		retry("❌ Pick a player and at least one piece on each side.")
		return
	}
	if miss := lacking(ph, names(d.Give)); len(miss) > 0 {
		retry("❌ You don't have: " + strings.Join(miss, ", ") + ".")
		return
	}
	gc, _, sc, err := m.guildSchedule(i.GuildID)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load state: %v", err)
		retry("❌ Failed to load the calendar.")
		return
	}
	now := m.now()
	expires := now.Add(tradeTTL)
	if sc.freezeAt.Before(expires) {
		expires = sc.freezeAt
	}
	t := database.AdventTrade{
		GuildID: i.GuildID, ChannelID: i.ChannelID, ProposerID: proposerID, TargetID: d.TargetID,
		Give: tradeLines(d.Give), Want: tradeLines(d.Want), Collection: gc.GetAdventCollectionName(),
		Status: database.AdventTradePending, CreatedAt: now, ExpiresAt: expires,
	}
	id, err := m.store.CreateAdventTrade(t)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to create trade: %v", err)
		retry("❌ Failed to create the trade.")
		return
	}
	t.ID = id
	msg, err := m.ops.SendMessage(s, i.ChannelID, &discordgo.MessageSend{
		Content:         fmt.Sprintf("<@%s>, you have a trade offer from <@%s>!", d.TargetID, proposerID),
		Embeds:          []*discordgo.MessageEmbed{tradeEmbed(t, nil, nil)},
		Components:      tradeButtons(id),
		AllowedMentions: &discordgo.MessageAllowedMentions{Users: []string{d.TargetID}},
	})
	if err != nil {
		m.config.Logger.Errorf("advent: failed to post trade card: %v", err)
		_, _ = m.store.ResolveAdventTrade(id, database.AdventTradeFailed, now)
		retry("❌ Couldn't post the offer in this channel.")
		return
	}
	if err := m.store.SetAdventTradeMessage(id, msg.ChannelID, msg.ID); err != nil {
		m.config.Logger.Errorf("advent: failed to save trade card message: %v", err)
	}
	m.dropDraft(i.GuildID, proposerID)
	m.updateWizard(s, i, &discordgo.InteractionResponseData{
		Content:    fmt.Sprintf("✅ Offer sent to <@%s>!", d.TargetID),
		Embeds:     []*discordgo.MessageEmbed{},
		Components: []discordgo.MessageComponent{},
	})
}

// setIcon is a set's colour, plus the sparkle for high-value sets.
func setIcon(s *Set) string {
	if s.Tier == TierHighValue {
		return s.Color + highValueMark
	}
	return s.Color
}

// setProgress shows each set like /advent's rows, plus which pieces are
// collected and missing toward its next copy.
func setProgress(h Holdings) string {
	var blocks []string
	for _, s := range sets {
		n := completedCopies(h, s)
		var have, need []string
		for _, name := range s.Items {
			if held(h, name) > n {
				have = append(have, name)
			} else {
				need = append(need, name)
			}
		}
		lines := []string{fmt.Sprintf("%s %s: %s", setIcon(s), s.Name, progressHearts(h, s))}
		if len(have) > 0 {
			lines = append(lines, "-# Collected: "+strings.Join(have, ", "))
		}
		lines = append(lines, "-# *Missing: "+strings.Join(need, ", ")+"*")
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

func wizardItemList(items []*Item) string {
	if len(items) == 0 {
		return "*nothing yet*"
	}
	var out []string
	for _, l := range tradeLines(items) {
		text := describeItem(lookupItem(l.Name))
		if l.Count > 1 {
			text = fmt.Sprintf("%d× %s", l.Count, text)
		}
		out = append(out, "• "+text)
	}
	return strings.Join(out, "\n")
}

func wizardView(d *tradeDraft, h Holdings) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	target := "*pick someone below*"
	if d.TargetID != "" {
		target = "<@" + d.TargetID + ">"
	}
	var desc []string
	if d.Notice != "" {
		desc = append(desc, d.Notice, "")
	}
	step := "**Step 1 of 2:** Choose who you're trading with, then pick a set and a piece to give. Add up to 3."
	if d.WantPage {
		step = "**Step 2 of 2:** Pick a set and a piece you want. Add up to 3, then send your offer."
	}
	desc = append(desc, step, "", setProgress(h))
	if len(d.Give) > 0 {
		after := applyItems(h, names(d.Give), -1)
		for _, c := range losses(setChanges(h, after)) {
			desc = append(desc, "", fmt.Sprintf("⚠️ Giving these breaks your %s set (%s).", c.Set.Label(), pluralPts(c.PointDelta())))
		}
	}
	embed := &discordgo.MessageEmbed{
		Title:       "🔄 New Trade Offer",
		Color:       festiveColor,
		Description: strings.Join(desc, "\n"),
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Trading with", Value: target},
			{Name: fmt.Sprintf("You give (%d/%d)", len(d.Give), maxTradeItemsSide), Value: truncateField(wizardItemList(d.Give)), Inline: true},
			{Name: fmt.Sprintf("You want (%d/%d)", len(d.Want), maxTradeItemsSide), Value: truncateField(wizardItemList(d.Want)), Inline: true},
		},
	}
	row := func(c discordgo.MessageComponent) discordgo.MessageComponent {
		return discordgo.ActionsRow{Components: []discordgo.MessageComponent{c}}
	}

	if d.WantPage {
		return embed, []discordgo.MessageComponent{
			row(setSelect(wizardWantSetID, "Want: choose a set", sets, d.WantSet, nil)),
			row(wantSelect(d)),
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "Back", Style: discordgo.SecondaryButton, CustomID: wizardBackID},
				discordgo.Button{Label: "Send Offer", Style: discordgo.SuccessButton, CustomID: wizardSendID, Disabled: len(d.Want) == 0},
				discordgo.Button{Label: "Clear Wants", Style: discordgo.SecondaryButton, CustomID: wizardClrWantID, Disabled: len(d.Want) == 0},
				discordgo.Button{Label: "Cancel", Style: discordgo.DangerButton, CustomID: wizardCancelID},
			}},
		}
	}

	var userDefaults []discordgo.SelectMenuDefaultValue
	if d.TargetID != "" {
		userDefaults = []discordgo.SelectMenuDefaultValue{{ID: d.TargetID, Type: discordgo.SelectMenuDefaultValueUser}}
	}
	var giveSets []*Set
	avail := map[*Set]int64{}
	for _, it := range allItems {
		if it.Dud() {
			continue
		}
		if n := held(h, it.Name) - int64(countItem(d.Give, it)); n > 0 {
			if avail[it.Set] == 0 {
				giveSets = append(giveSets, it.Set)
			}
			avail[it.Set] += n
		}
	}
	var giveSetMenu discordgo.SelectMenu
	if len(giveSets) == 0 || len(d.Give) >= maxTradeItemsSide {
		giveSetMenu = disabledSelect(wizardGiveSetID, "Give: choose a set")
		if len(d.Give) == 0 {
			giveSetMenu.Placeholder = "You don't have any set pieces to give yet"
		}
	} else {
		giveSetMenu = setSelect(wizardGiveSetID, "Give: choose a set", giveSets, d.GiveSet, func(s *Set) string {
			return fmt.Sprintf("You have %d to give", avail[s])
		})
	}
	return embed, []discordgo.MessageComponent{
		row(discordgo.SelectMenu{
			MenuType: discordgo.UserSelectMenu, CustomID: wizardUserID,
			Placeholder: "Choose who to trade with", DefaultValues: userDefaults,
		}),
		row(giveSetMenu),
		row(giveSelect(d, h)),
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Next: What You Want", Style: discordgo.PrimaryButton, CustomID: wizardNextID,
				Disabled: d.TargetID == "" || len(d.Give) == 0},
			discordgo.Button{Label: "Clear Gives", Style: discordgo.SecondaryButton, CustomID: wizardClrGiveID, Disabled: len(d.Give) == 0},
			discordgo.Button{Label: "Cancel", Style: discordgo.DangerButton, CustomID: wizardCancelID},
		}},
	}
}

// setSelect lists sets, keeping the chosen one selected. describe, if set,
// overrides each option's description.
func setSelect(id, placeholder string, list []*Set, chosen *Set, describe func(*Set) string) discordgo.SelectMenu {
	opts := make([]discordgo.SelectMenuOption, 0, len(list))
	for _, s := range list {
		desc := fmt.Sprintf("%d pieces · %s per set", len(s.Items), pluralPts(s.Points()))
		if describe != nil {
			desc = describe(s)
		}
		opts = append(opts, discordgo.SelectMenuOption{
			Label: s.Name, Value: s.ID, Default: s == chosen, Description: desc,
			Emoji: &discordgo.ComponentEmoji{Name: s.Color},
		})
	}
	return discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: id, Placeholder: placeholder, Options: opts}
}

// disabledSelect is a placeholder menu; Discord needs at least one option.
func disabledSelect(id, placeholder string) discordgo.SelectMenu {
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: id, Placeholder: placeholder, Disabled: true,
		Options: []discordgo.SelectMenuOption{{Label: "-", Value: "-"}},
	}
}

// giveSelect offers the chosen set's pieces the proposer can still add.
func giveSelect(d *tradeDraft, h Holdings) discordgo.SelectMenu {
	switch {
	case len(d.Give) >= maxTradeItemsSide:
		return disabledSelect(wizardGiveID, "You're giving the maximum of 3")
	case d.GiveSet == nil:
		return disabledSelect(wizardGiveID, "Give: choose a set first")
	}
	var opts []discordgo.SelectMenuOption
	for _, name := range d.GiveSet.Items {
		it := lookupItem(name)
		if n := held(h, name) - int64(countItem(d.Give, it)); n > 0 {
			opts = append(opts, discordgo.SelectMenuOption{
				Label: name, Value: name, Description: fmt.Sprintf("You have %d", n),
				Emoji: &discordgo.ComponentEmoji{Name: d.GiveSet.Color},
			})
		}
	}
	if len(opts) == 0 {
		return disabledSelect(wizardGiveID, "Nothing left to give from "+d.GiveSet.Name)
	}
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: wizardGiveID,
		Placeholder: "Give: choose a piece from " + d.GiveSet.Name, Options: opts,
	}
}

// wantSelect lists every piece of the chosen set, whoever holds them.
func wantSelect(d *tradeDraft) discordgo.SelectMenu {
	switch {
	case len(d.Want) >= maxTradeItemsSide:
		return disabledSelect(wizardWantID, "You're asking for the maximum of 3")
	case d.WantSet == nil:
		return disabledSelect(wizardWantID, "Want: choose a set first")
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(d.WantSet.Items))
	for _, name := range d.WantSet.Items {
		opts = append(opts, discordgo.SelectMenuOption{
			Label: name, Value: name, Emoji: &discordgo.ComponentEmoji{Name: d.WantSet.Color},
		})
	}
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: wizardWantID,
		Placeholder: "Want: choose a piece from " + d.WantSet.Name, Options: opts,
	}
}
