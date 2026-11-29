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
	if action == tradeAcceptPfx {
		// Offers aren't checked against the target's holdings when sent, so
		// tell them privately rather than failing the card in public.
		if th, err := m.store.AdventUserHoldings(i.GuildID, userID, collection); err == nil {
			if miss := lacking(th, expandLines(t.Want)); len(miss) > 0 {
				m.respondEphemeral(s, i, "❌ You don't have: "+strings.Join(miss, ", ")+", so you can't accept this. You can decline it instead.")
				return
			}
		}
	}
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
			lines = append(lines, fmt.Sprintf("%s (%s)", c.Set.Label(), pluralPts(c.PointDelta())))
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
			out = append(out, fmt.Sprintf("🎉 <@%s> completed %s (+%s)!", userID, c.Set.Label(), pluralPts(c.PointDelta())))
		} else {
			out = append(out, fmt.Sprintf("💔 <@%s> broke %s (%s).", userID, c.Set.Label(), pluralPts(c.PointDelta())))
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
