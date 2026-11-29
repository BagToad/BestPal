package advent

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

const (
	tradeTTL          = 24 * time.Hour
	maxTradeItemsSide = 3
)

func tradeCommand() *discordgo.ApplicationCommand {
	item := func(name, desc string, required bool) *discordgo.ApplicationCommandOption {
		return &discordgo.ApplicationCommandOption{
			Type: discordgo.ApplicationCommandOptionString, Name: name, Description: desc,
			Required: required, Autocomplete: true,
		}
	}
	return &discordgo.ApplicationCommand{
		Name:        "trade",
		Description: "Offer an Advent Calendar trade to another player",
		Contexts:    &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
		Options: []*discordgo.ApplicationCommandOption{
			{Type: discordgo.ApplicationCommandOptionUser, Name: "user", Description: "Who to trade with", Required: true},
			item("give1", "A set piece you give", true),
			item("want1", "A set piece you want from them", true),
			item("give2", "Another piece you give", false),
			item("give3", "Another piece you give", false),
			item("want2", "Another piece you want", false),
			item("want3", "Another piece you want", false),
		},
	}
}

// tradeSuggestions autocompletes give* from the invoker's pieces and want*
// from the chosen user's.
func (m *Module) tradeSuggestions(i *discordgo.InteractionCreate) []string {
	var focused *discordgo.ApplicationCommandInteractionDataOption
	targetID := ""
	for _, o := range i.ApplicationCommandData().Options {
		if o.Focused {
			focused = o
		}
		if o.Name == "user" {
			targetID, _ = o.Value.(string)
		}
	}
	if focused == nil {
		return nil
	}
	owner := invokerID(i)
	if strings.HasPrefix(focused.Name, "want") {
		owner = targetID
	}
	if owner == "" {
		return nil
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	h, err := m.store.AdventUserHoldings(i.GuildID, owner, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: trade autocomplete failed: %v", err)
		return nil
	}
	q, _ := focused.Value.(string)
	return suggestTradable(h, q)
}

// tradeOffer is a validated /trade.
type tradeOffer struct {
	Give, Want []*Item
}

func names(items []*Item) []string {
	out := make([]string, len(items))
	for k, it := range items {
		out[k] = it.Name
	}
	return out
}

// tradeLines groups items into DB lines, keeping first-seen order.
func tradeLines(items []*Item) []database.AdventTradeItem {
	var out []database.AdventTradeItem
	idx := map[string]int{}
	for _, it := range items {
		if k, ok := idx[it.Name]; ok {
			out[k].Count++
			continue
		}
		idx[it.Name] = len(out)
		out = append(out, database.AdventTradeItem{Name: it.Name, Count: 1})
	}
	return out
}

// expandLines turns DB lines back into one name per copy.
func expandLines(lines []database.AdventTradeItem) []string {
	var out []string
	for _, l := range lines {
		for range l.Count {
			out = append(out, l.Name)
		}
	}
	return out
}

// needs counts copies of each item by key.
func needs(items []string) map[string]int64 {
	out := map[string]int64{}
	for _, n := range items {
		out[itemKey(n)]++
	}
	return out
}

// lacking lists items h doesn't hold enough of.
func lacking(h Holdings, items []string) []string {
	var out []string
	seen := map[string]bool{}
	need := needs(items)
	for _, n := range items {
		k := itemKey(n)
		if seen[k] {
			continue
		}
		seen[k] = true
		if h[k] < need[k] {
			if need[k] > 1 {
				out = append(out, fmt.Sprintf("%d× %s (has %d)", need[k], n, h[k]))
			} else {
				out = append(out, n)
			}
		}
	}
	return out
}

// parseTradeItems validates the give/want options.
func parseTradeItems(opts map[string]string) (tradeOffer, string) {
	var offer tradeOffer
	for _, side := range []string{"give", "want"} {
		for n := 1; n <= maxTradeItemsSide; n++ {
			raw := strings.TrimSpace(opts[side+strconv.Itoa(n)])
			if raw == "" {
				continue
			}
			it := lookupItem(raw)
			if it == nil {
				return offer, fmt.Sprintf("❌ **%s** isn't an Advent Calendar item.", raw)
			}
			if it.Dud() {
				return offer, fmt.Sprintf("❌ **%s** is a soulbound dud and can't be traded.", it.Name)
			}
			if side == "give" {
				offer.Give = append(offer.Give, it)
			} else {
				offer.Want = append(offer.Want, it)
			}
		}
	}
	if len(offer.Give) == 0 || len(offer.Want) == 0 {
		return offer, "❌ A trade needs at least one item on each side."
	}
	return offer, ""
}

// breakWarnings describes sets a trade would break for one player.
func breakWarnings(userID string, before, after Holdings) []string {
	var out []string
	for _, c := range losses(setChanges(before, after)) {
		out = append(out, fmt.Sprintf("⚠️ Heads up: This trade will break <@%s>'s **%s** set (%s)", userID, c.Set.Name, pluralPts(c.PointDelta())))
	}
	return out
}

func (m *Module) handleTrade(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	proposerID := invokerID(i)
	data := i.ApplicationCommandData()
	opts := map[string]string{}
	var target *discordgo.User
	for _, o := range data.Options {
		if o.Name == "user" {
			id, _ := o.Value.(string)
			if data.Resolved != nil && data.Resolved.Users[id] != nil {
				target = data.Resolved.Users[id]
			} else {
				target = &discordgo.User{ID: id}
			}
			continue
		}
		v, _ := o.Value.(string)
		opts[o.Name] = v
	}
	if msg := m.tradingClosed(i.GuildID); msg != "" {
		m.respondEphemeral(s, i, msg)
		return
	}
	if target == nil || target.ID == "" {
		m.respondEphemeral(s, i, "❌ Pick someone to trade with.")
		return
	}
	if target.ID == proposerID {
		m.respondEphemeral(s, i, "❌ You can't trade with yourself.")
		return
	}
	if target.Bot {
		m.respondEphemeral(s, i, "❌ Bots don't collect holiday items.")
		return
	}
	offer, problem := parseTradeItems(opts)
	if problem != "" {
		m.respondEphemeral(s, i, problem)
		return
	}

	gc, _, sc, err := m.guildSchedule(i.GuildID)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load state: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the calendar.")
		return
	}
	collection := gc.GetAdventCollectionName()
	ph, err := m.store.AdventUserHoldings(i.GuildID, proposerID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load holdings: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load holdings.")
		return
	}
	th, err := m.store.AdventUserHoldings(i.GuildID, target.ID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load holdings: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load holdings.")
		return
	}
	give, want := names(offer.Give), names(offer.Want)
	if miss := lacking(ph, give); len(miss) > 0 {
		m.respondEphemeral(s, i, "❌ You don't have: "+strings.Join(miss, ", ")+".")
		return
	}
	if miss := lacking(th, want); len(miss) > 0 {
		m.respondEphemeral(s, i, fmt.Sprintf("❌ <@%s> doesn't have: %s.", target.ID, strings.Join(miss, ", ")))
		return
	}

	now := m.now()
	expires := now.Add(tradeTTL)
	if sc.freezeAt.Before(expires) {
		expires = sc.freezeAt
	}
	t := database.AdventTrade{
		GuildID: i.GuildID, ChannelID: i.ChannelID, ProposerID: proposerID, TargetID: target.ID,
		Give: tradeLines(offer.Give), Want: tradeLines(offer.Want), Collection: collection,
		Status: database.AdventTradePending, CreatedAt: now, ExpiresAt: expires,
	}
	id, err := m.store.CreateAdventTrade(t)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to create trade: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to create the trade.")
		return
	}
	t.ID = id
	pAfter, tAfter := tradeSides(ph, th, give, want)
	warnings := append(breakWarnings(proposerID, ph, pAfter), breakWarnings(target.ID, th, tAfter)...)

	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:         fmt.Sprintf("<@%s>, you have a trade offer from <@%s>!", target.ID, proposerID),
			Embeds:          []*discordgo.MessageEmbed{tradeEmbed(t, warnings, nil)},
			Components:      tradeButtons(id),
			AllowedMentions: &discordgo.MessageAllowedMentions{Users: []string{target.ID}},
		},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to post trade card: %v", err)
		_, _ = m.store.ResolveAdventTrade(id, database.AdventTradeFailed, now)
		return
	}
	msg, err := m.ops.GetResponse(s, i.Interaction)
	if err != nil || msg == nil {
		m.config.Logger.Warnf("advent: couldn't fetch trade card message for trade %d: %v", id, err)
		return
	}
	if err := m.store.SetAdventTradeMessage(id, msg.ChannelID, msg.ID); err != nil {
		m.config.Logger.Errorf("advent: failed to save trade card message: %v", err)
	}
}

// tradingClosed explains why trades can't happen right now, or "".
func (m *Module) tradingClosed(guildID string) string {
	gc, _, sc, err := m.guildSchedule(guildID)
	if err != nil {
		return "❌ Failed to load the calendar."
	}
	if !gc.GetAdventEnabled() {
		return "⏸️ The Advent Calendar is paused right now."
	}
	switch sc.phase(m.now()) {
	case PhasePre:
		return fmt.Sprintf("🎁 Trading opens with Day 1 <t:%d:R>.", sc.day1.Unix())
	case PhaseFrozen:
		return "🎄 The Advent Calendar has concluded, so trading is closed."
	}
	return ""
}

func tradeButtons(id int64) []discordgo.MessageComponent {
	sid := strconv.FormatInt(id, 10)
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Accept", Style: discordgo.SuccessButton, CustomID: tradeAcceptPfx + sid},
		discordgo.Button{Label: "Decline", Style: discordgo.DangerButton, CustomID: tradeDeclinePfx + sid},
		discordgo.Button{Label: "Cancel", Style: discordgo.SecondaryButton, CustomID: tradeCancelPfx + sid},
	}}}
}

func tradeItemList(lines []database.AdventTradeItem) string {
	var out []string
	for _, l := range lines {
		it := lookupItem(l.Name)
		text := l.Name
		if it != nil {
			text = describeItem(it)
		}
		if l.Count > 1 {
			text = fmt.Sprintf("%d× %s", l.Count, text)
		}
		out = append(out, "• "+text)
	}
	return truncateField(strings.Join(out, "\n"))
}

// tradeStatusTitle is the card title for a resolved status.
func tradeStatusTitle(status string) string {
	switch status {
	case database.AdventTradeAccepted:
		return "✅ Trade Accepted"
	case database.AdventTradeDeclined:
		return "❌ Trade Declined"
	case database.AdventTradeCancelled:
		return "🚫 Trade Cancelled"
	case database.AdventTradeExpired:
		return "⌛ Trade Expired"
	case database.AdventTradeFailed:
		return "⚠️ Trade Failed - items no longer available"
	default:
		return "🔄 Trade Offer"
	}
}

// tradeEmbed renders a trade card. Pending cards show expiry and set-break
// warnings; resolved ones show the outcome and any notes.
func tradeEmbed(t database.AdventTrade, warnings, notes []string) *discordgo.MessageEmbed {
	e := &discordgo.MessageEmbed{
		Title: tradeStatusTitle(t.Status),
		Color: festiveColor,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Offering", Value: fmt.Sprintf("<@%s> gives:\n%s", t.ProposerID, tradeItemList(t.Give)), Inline: true},
			{Name: "Requesting", Value: fmt.Sprintf("<@%s> gives:\n%s", t.TargetID, tradeItemList(t.Want)), Inline: true},
		},
	}
	var desc []string
	if t.Status == database.AdventTradePending {
		desc = append(desc, fmt.Sprintf("<@%s> wants to trade with <@%s>. Expires <t:%d:R>.", t.ProposerID, t.TargetID, t.ExpiresAt.Unix()))
		desc = append(desc, warnings...)
	} else {
		desc = append(desc, notes...)
	}
	e.Description = strings.Join(desc, "\n")
	return e
}

func (m *Module) handleTradeButton(s *discordgo.Session, i *discordgo.InteractionCreate, cid string) {
	var action, raw string
	for _, p := range []string{tradeAcceptPfx, tradeDeclinePfx, tradeCancelPfx, tradeConfirmPfx} {
		if strings.HasPrefix(cid, p) {
			action, raw = p, strings.TrimPrefix(cid, p)
		}
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if action == "" || err != nil {
		m.respondEphemeral(s, i, "❌ Unknown trade.")
		return
	}
	t, found, err := m.store.GetAdventTrade(id)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load trade %d: %v", id, err)
		m.respondEphemeral(s, i, "❌ Failed to load the trade.")
		return
	}
	if !found || t.GuildID != i.GuildID {
		m.respondEphemeral(s, i, "❌ That trade no longer exists.")
		return
	}
	userID := invokerID(i)
	fromCard := action != tradeConfirmPfx
	switch action {
	case tradeAcceptPfx, tradeConfirmPfx, tradeDeclinePfx:
		if userID != t.TargetID {
			m.respondEphemeral(s, i, "❌ Only the person this trade was offered to can do that.")
			return
		}
	case tradeCancelPfx:
		if userID != t.ProposerID {
			m.respondEphemeral(s, i, "❌ Only the person who proposed this trade can cancel it.")
			return
		}
	}
	if fromCard && t.MessageID == "" && i.Message != nil {
		// The card ID is saved after posting; backfill it if that failed.
		t.ChannelID, t.MessageID = i.ChannelID, i.Message.ID
		if err := m.store.SetAdventTradeMessage(t.ID, t.ChannelID, t.MessageID); err != nil {
			m.config.Logger.Warnf("advent: failed to backfill trade card %d: %v", t.ID, err)
		}
	}
	if t.Status != database.AdventTradePending {
		m.respondAlreadyResolved(s, i, fromCard, t.Status)
		return
	}

	switch action {
	case tradeDeclinePfx, tradeCancelPfx:
		status := database.AdventTradeDeclined
		if action == tradeCancelPfx {
			status = database.AdventTradeCancelled
		}
		m.tradeMu.Lock()
		ok, err := m.store.ResolveAdventTrade(id, status, m.now())
		m.tradeMu.Unlock()
		if err != nil {
			m.config.Logger.Errorf("advent: failed to resolve trade %d: %v", id, err)
			m.respondEphemeral(s, i, "❌ Failed to update the trade.")
			return
		}
		if t2, found, _ := m.store.GetAdventTrade(id); found {
			t = t2
		}
		if !ok {
			m.respondAlreadyResolved(s, i, true, t.Status)
			return
		}
		m.respondTradeResolved(s, i, t, true, nil, "")
		return
	}

	if msg := m.tradingClosed(i.GuildID); msg != "" {
		m.respondEphemeral(s, i, msg)
		return
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	// A plain accept must not break the target's set; the check runs inside
	// the trade transaction so a concurrent trade can't slip past it.
	var guard func(proposer, target Holdings) bool
	if action == tradeAcceptPfx {
		guard = func(_, target Holdings) bool {
			return len(acceptLosses(t, target)) == 0
		}
	}
	m.tradeMu.Lock()
	res, err := m.store.AcceptAdventTrade(id, collection, m.now(), guard)
	m.tradeMu.Unlock()
	if err != nil {
		m.config.Logger.Errorf("advent: failed to accept trade %d: %v", id, err)
		m.respondEphemeral(s, i, "❌ Failed to complete the trade.")
		return
	}
	switch res.Status {
	case database.AdventAcceptNeedsConfirm:
		var lines []string
		var lost int64
		for _, c := range acceptLosses(t, res.TargetBefore) {
			lines = append(lines, fmt.Sprintf("**%s** (%s)", c.Set.Name, pluralPts(c.PointDelta())))
			lost += c.PointDelta()
		}
		m.respondEphemeral(s, i,
			fmt.Sprintf("⚠️ Accepting this trade will break your %s, for %s total. Still want to do it?", strings.Join(lines, ", "), pluralPts(lost)),
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "Confirm Trade Anyway", Style: discordgo.DangerButton, CustomID: tradeConfirmPfx + raw},
			}})
		return
	case database.AdventAcceptNotPending:
		m.respondAlreadyResolved(s, i, fromCard, res.Trade.Status)
		return
	}
	var notes []string
	reply := ""
	switch res.Status {
	case database.AdventAcceptDone:
		give, want := expandLines(t.Give), expandLines(t.Want)
		pAfter, tAfter := tradeSides(res.ProposerBefore, res.TargetBefore, give, want)
		notes = append(notes, tradeNotes(t.ProposerID, res.ProposerBefore, pAfter)...)
		notes = append(notes, tradeNotes(t.TargetID, res.TargetBefore, tAfter)...)
		m.markDirty()
		reply = "✅ Trade complete!"
	case database.AdventAcceptExpired:
		reply = "⌛ This trade expired."
	case database.AdventAcceptInsufficient:
		reply = "⚠️ Someone no longer has the items, so the trade failed."
	}
	t = res.Trade
	if fromCard {
		reply = ""
	}
	m.respondTradeResolved(s, i, t, fromCard, notes, reply)
}

// acceptLosses lists the target's sets the trade would break, given their
// holdings.
func acceptLosses(t database.AdventTrade, target Holdings) []SetChange {
	after := applyItems(applyItems(target, expandLines(t.Want), -1), expandLines(t.Give), 1)
	return losses(setChanges(target, after))
}

// respondAlreadyResolved answers a click on a trade that was resolved
// earlier, leaving the card (and its notes) alone.
func (m *Module) respondAlreadyResolved(s *discordgo.Session, i *discordgo.InteractionCreate, fromCard bool, status string) {
	msg := "ℹ️ This trade is already " + status + "."
	if fromCard {
		m.respondEphemeral(s, i, msg)
		return
	}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{Content: msg, Components: []discordgo.MessageComponent{}},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to update confirm prompt: %v", err)
	}
}

// tradeNotes lists set completions and breaks a trade caused for one player.
func tradeNotes(userID string, before, after Holdings) []string {
	var out []string
	for _, c := range setChanges(before, after) {
		if c.Delta > 0 {
			out = append(out, fmt.Sprintf("🎉 <@%s> completed **%s** (+%s)!", userID, c.Set.Name, pluralPts(c.PointDelta())))
		} else {
			out = append(out, fmt.Sprintf("💔 <@%s> broke **%s** (%s).", userID, c.Set.Name, pluralPts(c.PointDelta())))
		}
	}
	return out
}

// respondTradeResolved shows a resolved trade. From the card itself the card
// is updated in place (plus an optional private note); from the ephemeral
// confirm step, the card is edited and the ephemeral prompt replaced.
func (m *Module) respondTradeResolved(s *discordgo.Session, i *discordgo.InteractionCreate, t database.AdventTrade, fromCard bool, notes []string, reply string) {
	embed := tradeEmbed(t, nil, notes)
	if fromCard && reply == "" {
		if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseUpdateMessage,
			Data: &discordgo.InteractionResponseData{
				Embeds:          []*discordgo.MessageEmbed{embed},
				Components:      []discordgo.MessageComponent{},
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			},
		}); err != nil {
			m.config.Logger.Errorf("advent: failed to update trade card: %v", err)
		}
		return
	}
	// Acknowledge first so the card edit can't push past Discord's deadline.
	if fromCard {
		m.respondEphemeral(s, i, reply)
	} else {
		if reply == "" {
			reply = "Done."
		}
		if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseUpdateMessage,
			Data: &discordgo.InteractionResponseData{Content: reply, Components: []discordgo.MessageComponent{}},
		}); err != nil {
			m.config.Logger.Errorf("advent: failed to update confirm prompt: %v", err)
		}
	}
	m.editTradeCard(s, t, embed)
}

// updateTradeCard edits a card after a background resolution (expiry,
// freeze, member leaving).
func (m *Module) updateTradeCard(s *discordgo.Session, t database.AdventTrade, status, note string) {
	t.Status = status
	var notes []string
	if note != "" {
		notes = []string{note}
	}
	m.editTradeCard(s, t, tradeEmbed(t, nil, notes))
}

func (m *Module) editTradeCard(s *discordgo.Session, t database.AdventTrade, embed *discordgo.MessageEmbed) {
	if s == nil || t.ChannelID == "" || t.MessageID == "" {
		return
	}
	content := ""
	if err := m.ops.EditMessage(s, &discordgo.MessageEdit{
		Channel: t.ChannelID, ID: t.MessageID,
		Content:         &content,
		Embeds:          &[]*discordgo.MessageEmbed{embed},
		Components:      &[]discordgo.MessageComponent{},
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}); err != nil {
		m.config.Logger.Warnf("advent: failed to edit trade card %d: %v", t.ID, err)
	}
}
