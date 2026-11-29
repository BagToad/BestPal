package advent

import (
	"fmt"
	"strings"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

// The /trade wizard is an ephemeral form: pick a player, browse a set, add up
// to three pieces on each side, then send. Wants come from the whole catalog
// so the form never reveals what anyone else holds.
const (
	wizardPfx       = "advent:tw:"
	wizardUserID    = wizardPfx + "user"
	wizardSetID     = wizardPfx + "set"
	wizardGiveID    = wizardPfx + "give"
	wizardWantID    = wizardPfx + "want"
	wizardSendID    = wizardPfx + "send"
	wizardClrGiveID = wizardPfx + "cleargive"
	wizardClrWantID = wizardPfx + "clearwant"
	wizardCancelID  = wizardPfx + "cancel"

	// Discord caps select menus at 25 options.
	maxSelectOptions = 25
	draftTTL         = 30 * time.Minute
)

type tradeDraft struct {
	TargetID   string
	Set        *Set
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
	d := &tradeDraft{Set: sets[0], touched: now}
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
	if s := firstUnfinishedSet(h); s != nil {
		d.Set = s
	}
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

// firstUnfinishedSet is the first set the holdings have started but not
// completed, so browsing opens somewhere useful.
func firstUnfinishedSet(h Holdings) *Set {
	for _, s := range sets {
		if missing := missingUnique(h, s); missing > 0 && missing < len(s.Items) {
			return s
		}
	}
	return nil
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
	case wizardSetID:
		for _, set := range sets {
			if set.ID == value {
				d.Set = set
			}
		}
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

// joinAnd joins names as "A", "A and B" or "A, B, and C".
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// stillNeeded lists, per set, the pieces needed for its next copy.
func stillNeeded(h Holdings) string {
	var lines []string
	for _, s := range sets {
		n := completedCopies(h, s)
		var need []string
		for _, name := range s.Items {
			if held(h, name) <= n {
				need = append(need, name)
			}
		}
		lines = append(lines, fmt.Sprintf("%s - need %s", setIcon(s), joinAnd(need)))
	}
	return strings.Join(lines, "\n")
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
	desc = append(desc,
		"Pick who you're trading with, then add up to 3 pieces on each side. Browse a set to choose what you want.",
		"", "**What you still need**", stillNeeded(h))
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

	var userDefaults []discordgo.SelectMenuDefaultValue
	if d.TargetID != "" {
		userDefaults = []discordgo.SelectMenuDefaultValue{{ID: d.TargetID, Type: discordgo.SelectMenuDefaultValueUser}}
	}
	setOpts := make([]discordgo.SelectMenuOption, 0, len(sets))
	for _, s := range sets {
		setOpts = append(setOpts, discordgo.SelectMenuOption{
			Label: s.Name, Value: s.ID, Default: s == d.Set,
			Description: fmt.Sprintf("%d pieces · %s per set", len(s.Items), pluralPts(s.Points())),
			Emoji:       &discordgo.ComponentEmoji{Name: s.Color},
		})
	}

	return embed, []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.UserSelectMenu, CustomID: wizardUserID,
			Placeholder: "Who are you trading with?", DefaultValues: userDefaults,
		}}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: wizardSetID,
			Placeholder: "Browse a set", Options: setOpts,
		}}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{giveSelect(d, h)}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{wantSelect(d)}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Send Offer", Style: discordgo.SuccessButton, CustomID: wizardSendID,
				Disabled: d.TargetID == "" || len(d.Give) == 0 || len(d.Want) == 0},
			discordgo.Button{Label: "Clear Gives", Style: discordgo.SecondaryButton, CustomID: wizardClrGiveID, Disabled: len(d.Give) == 0},
			discordgo.Button{Label: "Clear Wants", Style: discordgo.SecondaryButton, CustomID: wizardClrWantID, Disabled: len(d.Want) == 0},
			discordgo.Button{Label: "Cancel", Style: discordgo.DangerButton, CustomID: wizardCancelID},
		}},
	}
}

// disabledSelect is a placeholder menu; Discord needs at least one option.
func disabledSelect(id, placeholder string) discordgo.SelectMenu {
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: id, Placeholder: placeholder, Disabled: true,
		Options: []discordgo.SelectMenuOption{{Label: "-", Value: "-"}},
	}
}

// giveSelect offers the pieces the proposer can still add. Past 25 it
// narrows to the browsed set.
func giveSelect(d *tradeDraft, h Holdings) discordgo.SelectMenu {
	if len(d.Give) >= maxTradeItemsSide {
		return disabledSelect(wizardGiveID, "You're giving the maximum of 3")
	}
	var avail []*Item
	for _, it := range allItems {
		if !it.Dud() && held(h, it.Name) > int64(countItem(d.Give, it)) {
			avail = append(avail, it)
		}
	}
	placeholder := "Add a piece you're giving"
	if len(avail) > maxSelectOptions {
		var inSet []*Item
		for _, it := range avail {
			if it.Set == d.Set {
				inSet = append(inSet, it)
			}
		}
		avail = inSet
		placeholder = "Add a piece you're giving from " + d.Set.Name
	}
	if len(avail) == 0 {
		return disabledSelect(wizardGiveID, "No pieces to give here")
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(avail))
	for _, it := range avail {
		opts = append(opts, discordgo.SelectMenuOption{
			Label: it.Name, Value: it.Name,
			Description: fmt.Sprintf("%s · you have %d", it.Set.Name, held(h, it.Name)-int64(countItem(d.Give, it))),
			Emoji:       &discordgo.ComponentEmoji{Name: it.Set.Color},
		})
	}
	return discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: wizardGiveID, Placeholder: placeholder, Options: opts}
}

// wantSelect lists every piece of the browsed set, whoever holds them.
func wantSelect(d *tradeDraft) discordgo.SelectMenu {
	if len(d.Want) >= maxTradeItemsSide {
		return disabledSelect(wizardWantID, "You're asking for the maximum of 3")
	}
	opts := make([]discordgo.SelectMenuOption, 0, len(d.Set.Items))
	for _, name := range d.Set.Items {
		opts = append(opts, discordgo.SelectMenuOption{
			Label: name, Value: name, Description: d.Set.Name,
			Emoji: &discordgo.ComponentEmoji{Name: d.Set.Color},
		})
	}
	return discordgo.SelectMenu{
		MenuType: discordgo.StringSelectMenu, CustomID: wizardWantID,
		Placeholder: "Add a piece you want from " + d.Set.Name, Options: opts,
	}
}
