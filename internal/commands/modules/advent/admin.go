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
	maxGrantDoors       = 10
	defaultDropMinutes  = 60
	minDropMinutes      = 5
	maxDropMinutes      = 1440
	maxDropLabelLen     = 100
	maxAdjustCount      = 1000
	maxDebugAdvanceDays = 40
)

func adminCommand() *discordgo.ApplicationCommand {
	var modPerms int64 = discordgo.PermissionBanMembers
	minOne := 1.0
	minDrop, maxDrop := float64(minDropMinutes), float64(maxDropMinutes)
	maxGrant := float64(maxGrantDoors)
	maxAdjust := float64(maxAdjustCount)
	minDays, maxDays := float64(-maxDebugAdvanceDays), float64(maxDebugAdvanceDays)
	sub := func(name, desc string, opts ...*discordgo.ApplicationCommandOption) *discordgo.ApplicationCommandOption {
		return &discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionSubCommand, Name: name, Description: desc, Options: opts}
	}
	return &discordgo.ApplicationCommand{
		Name:                     "advent-admin",
		Description:              "Advent Calendar moderator tools",
		DefaultMemberPermissions: &modPerms,
		Contexts:                 &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
		Options: []*discordgo.ApplicationCommandOption{
			sub("setup-panel", "Post or re-anchor the activity log and calendar panel (Manage Server)"),
			sub("grant-door", "Give queued bonus doors to a user or everyone with a role",
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionUser, Name: "user", Description: "Who gets the doors"},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionRole, Name: "role", Description: "Everyone with this role gets the doors"},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionInteger, Name: "count", Description: "Doors each (default 1)", MinValue: &minOne, MaxValue: maxGrant},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionString, Name: "reason", Description: "Why (shown to you only)", MaxLength: 200},
			),
			sub("drop-bonus", "Post a Claim Bonus Door button",
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionChannel, Name: "channel", Description: "Where to post (defaults to here)",
					ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText}},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionInteger, Name: "expires_minutes", Description: "How long it stays claimable (default 60)", MinValue: &minDrop, MaxValue: maxDrop},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionRole, Name: "role", Description: "Only members with this role can claim"},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionString, Name: "label", Description: "Title, e.g. Trivia Night Bonus Door", MaxLength: maxDropLabelLen},
			),
			sub("adjust-item", "Add or remove a player's Advent item",
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionString, Name: "action", Description: "Add or remove", Required: true,
					Choices: []*discordgo.ApplicationCommandOptionChoice{{Name: "add", Value: "add"}, {Name: "remove", Value: "remove"}}},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionUser, Name: "user", Description: "Whose items", Required: true},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionString, Name: "item", Description: "Which item", Required: true, Autocomplete: true},
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionInteger, Name: "count", Description: "How many (default 1)", MinValue: &minOne, MaxValue: maxAdjust},
			),
			sub("debug-advance-day", "Testing: shift the calendar forward (or back) by days (Administrator)",
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionInteger, Name: "days", Description: "Days to shift (default 1; negative goes back)", MinValue: &minDays, MaxValue: maxDays},
			),
			sub("debug-reset", "Testing: wipe all Advent data in this server (Administrator)",
				&discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionBoolean, Name: "confirm", Description: "Set true to really wipe everything", Required: true},
			),
		},
	}
}

func (m *Module) handleAdmin(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	data := i.ApplicationCommandData()
	if len(data.Options) == 0 {
		m.respondEphemeral(s, i, "❌ Pick a subcommand.")
		return
	}
	sub := data.Options[0]
	opts := map[string]*discordgo.ApplicationCommandInteractionDataOption{}
	for _, o := range sub.Options {
		opts[o.Name] = o
	}
	switch sub.Name {
	case "setup-panel":
		if !isManager(i) {
			m.respondEphemeral(s, i, "❌ You need Manage Server to set up the panel.")
			return
		}
		m.handleSetupPanel(s, i)
	case "grant-door":
		if !isMod(i) {
			m.respondEphemeral(s, i, "❌ You need Ban Members to do that.")
			return
		}
		m.handleGrantDoor(s, i, opts)
	case "drop-bonus":
		if !isMod(i) {
			m.respondEphemeral(s, i, "❌ You need Ban Members to do that.")
			return
		}
		m.handleDropBonus(s, i, opts)
	case "adjust-item":
		if !isMod(i) {
			m.respondEphemeral(s, i, "❌ You need Ban Members to do that.")
			return
		}
		m.handleAdjustItem(s, i, opts)
	case "debug-advance-day":
		if !isAdmin(i) {
			m.respondEphemeral(s, i, "❌ You need Administrator to do that.")
			return
		}
		m.handleAdvanceDay(s, i, opts)
	case "debug-reset":
		if !isAdmin(i) {
			m.respondEphemeral(s, i, "❌ You need Administrator to do that.")
			return
		}
		m.handleReset(s, i, opts)
	default:
		m.respondEphemeral(s, i, "❌ Unknown subcommand.")
	}
}

// deferEphemeral acknowledges slow work and returns an edit func.
func (m *Module) deferEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate) (func(string), bool) {
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to defer: %v", err)
		return nil, false
	}
	return func(content string) {
		if err := m.ops.EditResponse(s, i.Interaction, &discordgo.WebhookEdit{
			Content: &content, AllowedMentions: &discordgo.MessageAllowedMentions{},
		}); err != nil {
			m.config.Logger.Errorf("advent: failed to edit response: %v", err)
		}
	}, true
}

func (m *Module) handleSetupPanel(s *discordgo.Session, i *discordgo.InteractionCreate) {
	gc := m.config.ForGuild(i.GuildID)
	channelID := gc.GetAdventChannelID()
	if channelID == "" {
		m.respondEphemeral(s, i, "❌ Set the calendar channel in `/config` → Advent Calendar first.")
		return
	}
	edit, ok := m.deferEphemeral(s, i)
	if !ok {
		return
	}
	if err := m.ensureCurrent(s, i.GuildID, true); err != nil {
		m.config.Logger.Errorf("advent: setup-panel failed: %v", err)
		edit("❌ Failed to post the panel. Check I can send messages and attach files in <#" + channelID + ">.")
		return
	}
	msg := fmt.Sprintf("✅ Calendar panel posted in <#%s>.", channelID)
	if !gc.GetAdventEnabled() {
		msg += " The calendar is still **disabled**: turn on `Enabled` in `/config` → Advent Calendar to start rollovers and doors."
	}
	edit(msg)
}

func (m *Module) handleGrantDoor(s *discordgo.Session, i *discordgo.InteractionCreate, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	count := int64(1)
	if o := opts["count"]; o != nil {
		count = o.IntValue()
	}
	userOpt, roleOpt := opts["user"], opts["role"]
	if (userOpt == nil) == (roleOpt == nil) {
		m.respondEphemeral(s, i, "❌ Pick exactly one of `user` or `role`.")
		return
	}
	reason := ""
	if o := opts["reason"]; o != nil {
		reason = " Reason: " + o.StringValue()
	}
	doors := "bonus door"
	if count > 1 {
		doors = "bonus doors"
	}
	now := m.now()
	if userOpt != nil {
		id, _ := userOpt.Value.(string)
		if u := resolvedUser(i, id); u != nil && u.Bot {
			m.respondEphemeral(s, i, "❌ Bots can't open doors.")
			return
		}
		if err := m.store.GrantAdventBonusDoors(i.GuildID, []string{id}, count, now); err != nil {
			m.config.Logger.Errorf("advent: grant failed: %v", err)
			m.respondEphemeral(s, i, "❌ Failed to grant doors.")
			return
		}
		m.respondEphemeral(s, i, fmt.Sprintf("✅ Gave <@%s> %d %s.%s", id, count, doors, reason))
		return
	}
	roleID, _ := roleOpt.Value.(string)
	edit, ok := m.deferEphemeral(s, i)
	if !ok {
		return
	}
	var ids []string
	after := ""
	for {
		page, err := m.ops.GuildMembers(s, i.GuildID, after, memberPageSize)
		if err != nil {
			m.config.Logger.Errorf("advent: member list failed: %v", err)
			edit("❌ Couldn't load the member list, so nobody got doors.")
			return
		}
		for _, mem := range page {
			if mem.User == nil {
				continue
			}
			after = mem.User.ID
			if mem.User.Bot {
				continue
			}
			for _, r := range mem.Roles {
				if r == roleID {
					ids = append(ids, mem.User.ID)
					break
				}
			}
		}
		if len(page) < memberPageSize {
			break
		}
	}
	if len(ids) == 0 {
		edit(fmt.Sprintf("ℹ️ Nobody has <@&%s>, so no doors were granted.", roleID))
		return
	}
	if err := m.store.GrantAdventBonusDoors(i.GuildID, ids, count, now); err != nil {
		m.config.Logger.Errorf("advent: grant failed: %v", err)
		edit("❌ Failed to grant doors.")
		return
	}
	people := "members"
	if len(ids) == 1 {
		people = "member"
	}
	edit(fmt.Sprintf("✅ Gave %d %s %d %s each.%s", len(ids), people, count, doors, reason))
}

func resolvedUser(i *discordgo.InteractionCreate, id string) *discordgo.User {
	d := i.ApplicationCommandData()
	if d.Resolved == nil {
		return nil
	}
	return d.Resolved.Users[id]
}

func (m *Module) handleDropBonus(s *discordgo.Session, i *discordgo.InteractionCreate, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	_, _, sc, err := m.guildSchedule(i.GuildID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to load the calendar.")
		return
	}
	if sc.phase(m.now()) == PhaseFrozen {
		m.respondEphemeral(s, i, "❌ The Advent Calendar has concluded, so bonus doors can't be opened anymore.")
		return
	}
	channelID := i.ChannelID
	if o := opts["channel"]; o != nil {
		channelID, _ = o.Value.(string)
	}
	minutes := int64(defaultDropMinutes)
	if o := opts["expires_minutes"]; o != nil {
		minutes = o.IntValue()
	}
	roleID := ""
	if o := opts["role"]; o != nil {
		roleID, _ = o.Value.(string)
	}
	label := "Bonus Door Drop"
	if o := opts["label"]; o != nil && strings.TrimSpace(o.StringValue()) != "" {
		label = strings.TrimSpace(o.StringValue())
	}
	now := m.now()
	expires := now.Add(time.Duration(minutes) * time.Minute)
	if sc.freezeAt.Before(expires) {
		expires = sc.freezeAt
	}
	d := database.AdventBonusDrop{
		GuildID: i.GuildID, ChannelID: channelID, RoleID: roleID, Label: label,
		CreatedBy: invokerID(i), Active: true, ExpiresAt: expires,
	}
	edit, ok := m.deferEphemeral(s, i)
	if !ok {
		return
	}
	id, err := m.store.CreateAdventBonusDrop(d, now)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to create drop: %v", err)
		edit("❌ Failed to create the drop.")
		return
	}
	d.ID = id
	msg, err := m.ops.SendMessage(s, channelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{dropEmbed(d)},
		Components:      dropButtons(id, true),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		m.config.Logger.Errorf("advent: failed to post drop: %v", err)
		_ = m.store.DeleteAdventBonusDrop(id)
		edit(fmt.Sprintf("❌ Couldn't post in <#%s>. Check my permissions there.", channelID))
		return
	}
	if err := m.store.SetAdventBonusDropMessage(id, msg.ID); err != nil {
		m.config.Logger.Errorf("advent: failed to save drop message: %v", err)
	}
	edit(fmt.Sprintf("✅ Bonus door drop posted in <#%s>, claimable until <t:%d:f>.", channelID, expires.Unix()))
}

func dropEmbed(d database.AdventBonusDrop) *discordgo.MessageEmbed {
	desc := fmt.Sprintf("Click **Claim Bonus Door** to add a free bonus door to your calendar! Closes <t:%d:R>.", d.ExpiresAt.Unix())
	if !d.Active {
		desc = "This bonus door drop has closed."
	}
	if d.RoleID != "" {
		desc += fmt.Sprintf("\nOpen to members with <@&%s>.", d.RoleID)
	}
	return &discordgo.MessageEmbed{Title: "🎁 " + d.Label, Description: desc, Color: festiveColor}
}

func dropButtons(id int64, active bool) []discordgo.MessageComponent {
	if !active {
		return []discordgo.MessageComponent{}
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Claim Bonus Door", Style: discordgo.SuccessButton, CustomID: bonusClaimPfx + strconv.FormatInt(id, 10), Emoji: &discordgo.ComponentEmoji{Name: "🎁"}},
	}}}
}

// closeBonusDrop removes an expired drop's button.
func (m *Module) closeBonusDrop(s *discordgo.Session, d database.AdventBonusDrop) {
	if s == nil || d.MessageID == "" {
		return
	}
	d.Active = false
	if err := m.ops.EditMessage(s, &discordgo.MessageEdit{
		Channel: d.ChannelID, ID: d.MessageID,
		Embeds:     &[]*discordgo.MessageEmbed{dropEmbed(d)},
		Components: &[]discordgo.MessageComponent{},
	}); err != nil {
		m.config.Logger.Warnf("advent: failed to close drop %d: %v", d.ID, err)
	}
}

func (m *Module) handleBonusClaim(s *discordgo.Session, i *discordgo.InteractionCreate, raw string) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Unknown drop.")
		return
	}
	d, found, err := m.store.GetAdventBonusDrop(id)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load drop: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the drop.")
		return
	}
	if !found || d.GuildID != i.GuildID {
		m.respondEphemeral(s, i, "❌ That drop no longer exists.")
		return
	}
	gc, _, sc, err := m.guildSchedule(i.GuildID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to load the calendar.")
		return
	}
	if !gc.GetAdventEnabled() {
		m.respondEphemeral(s, i, "⏸️ The Advent Calendar is paused right now.")
		return
	}
	now := m.now()
	if sc.phase(now) == PhaseFrozen {
		m.respondEphemeral(s, i, "🎄 The Advent Calendar has concluded.")
		return
	}
	if i.Member == nil || i.Member.User == nil || i.Member.User.Bot {
		m.respondEphemeral(s, i, "❌ Only server members can claim this.")
		return
	}
	if d.RoleID != "" && !hasRole(i.Member, d.RoleID) {
		m.respondEphemeral(s, i, fmt.Sprintf("❌ This drop is only for members with <@&%s>.", d.RoleID))
		return
	}
	status, err := m.store.ClaimAdventBonusDrop(id, i.GuildID, i.Member.User.ID, now)
	if err != nil {
		m.config.Logger.Errorf("advent: claim failed: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to claim. Please try again.")
		return
	}
	switch status {
	case database.AdventClaimDone:
		// The claim queued a bonus door; open it right away. Before Day 1 (or
		// if the open fails) it stays queued for the calendar's Open Door.
		if sc.phase(now) == PhasePre {
			m.respondEphemeral(s, i, fmt.Sprintf("🎁 Bonus door saved! You can open it once Day 1 starts <t:%d:R>.", sc.day1.Unix()))
			return
		}
		res, roll, err := m.openDoor(i.GuildID, i.Member.User.ID, gc, sc, now, nil)
		if err != nil || res.Door.Kind != database.AdventDoorBonus {
			m.config.Logger.Errorf("advent: drop door open failed for %s: %v", i.Member.User.ID, err)
			m.respondEphemeral(s, i, "🎁 Bonus door claimed, but it couldn't be opened just now. It's waiting for you under **Open Door** on the calendar.")
			return
		}
		m.revealDoor(s, i, res, roll, sc.day(now))
	case database.AdventClaimAlready:
		m.respondEphemeral(s, i, "ℹ️ You already claimed this one.")
	default:
		m.respondEphemeral(s, i, "⌛ This drop has closed.")
		if d.Active {
			if closed, err := m.store.ExpireAdventBonusDrops(i.GuildID, now); err == nil {
				for _, c := range closed {
					m.closeBonusDrop(s, c)
				}
			}
		}
	}
}

func hasRole(mem *discordgo.Member, roleID string) bool {
	for _, r := range mem.Roles {
		if r == roleID {
			return true
		}
	}
	return false
}

func (m *Module) handleAdjustItem(s *discordgo.Session, i *discordgo.InteractionCreate, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	action := opts["action"].StringValue()
	userID, _ := opts["user"].Value.(string)
	it := lookupItem(opts["item"].StringValue())
	if it == nil {
		m.respondEphemeral(s, i, fmt.Sprintf("❌ **%s** isn't an Advent Calendar item.", opts["item"].StringValue()))
		return
	}
	count := int64(1)
	if o := opts["count"]; o != nil {
		count = o.IntValue()
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	before, err := m.store.AdventUserHoldings(i.GuildID, userID, collection)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to load holdings.")
		return
	}
	switch action {
	case "add":
		res, err := m.store.GiveAdventItem(i.GuildID, userID, collection, it.Name, count)
		if err != nil || res != database.GiveApplied {
			m.config.Logger.Errorf("advent: adjust add failed: %v", err)
			m.respondEphemeral(s, i, "❌ Failed to add the item.")
			return
		}
	case "remove":
		res, held, err := m.store.TakeAdventItem(i.GuildID, userID, collection, it.Name, count)
		if err != nil {
			m.config.Logger.Errorf("advent: adjust remove failed: %v", err)
			m.respondEphemeral(s, i, "❌ Failed to remove the item.")
			return
		}
		if res != database.TakeApplied {
			m.respondEphemeral(s, i, fmt.Sprintf("❌ <@%s> only has %d× %s.", userID, held, it.Name))
			return
		}
		count = -count
	default:
		m.respondEphemeral(s, i, "❌ Action must be add or remove.")
		return
	}
	after := cloneHoldings(before)
	after[itemKey(it.Name)] += count
	msg := fmt.Sprintf("✅ <@%s> now has %d× %s.", userID, after[itemKey(it.Name)], it.Name)
	for _, c := range setChanges(before, after) {
		if c.Delta > 0 {
			msg += fmt.Sprintf("\n🎉 Completed %s (+%s)", c.Set.Label(), pluralPts(c.PointDelta()))
		} else {
			msg += fmt.Sprintf("\n💔 Broke %s (%s)", c.Set.Label(), pluralPts(c.PointDelta()))
		}
	}
	m.markDirty()
	m.respondEphemeral(s, i, msg)
}

func (m *Module) handleAdvanceDay(s *discordgo.Session, i *discordgo.InteractionCreate, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	days := int64(1)
	if o := opts["days"]; o != nil {
		days = o.IntValue()
	}
	if days == 0 {
		m.respondEphemeral(s, i, "ℹ️ Shifting by 0 days changes nothing.")
		return
	}
	edit, ok := m.deferEphemeral(s, i)
	if !ok {
		return
	}
	m.panelMu.Lock()
	st, err := m.store.GetAdventState(i.GuildID)
	if err == nil {
		st.DayOffset += int(days)
		err = m.store.SaveAdventState(st)
	}
	m.panelMu.Unlock()
	if err != nil {
		m.config.Logger.Errorf("advent: advance day failed: %v", err)
		edit("❌ Failed to shift the calendar.")
		return
	}
	if err := m.ensureCurrent(s, i.GuildID, false); err != nil {
		m.config.Logger.Errorf("advent: refresh after advance failed: %v", err)
	}
	_, _, sc, _ := m.guildSchedule(i.GuildID)
	now := m.now()
	edit(fmt.Sprintf("⏩ Shifted the calendar by %d day(s) (total offset %d). It's now **%s**, day %d of %d.",
		days, st.DayOffset, phaseName(sc.phase(now)), sc.day(now), sc.total))
}

func phaseName(p CalendarPhase) string {
	switch p {
	case PhasePre:
		return "pre-event"
	case PhaseActive:
		return "active"
	case PhaseWrapUp:
		return "wrap-up"
	default:
		return "frozen"
	}
}

func (m *Module) handleReset(s *discordgo.Session, i *discordgo.InteractionCreate, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	if o := opts["confirm"]; o == nil || !o.BoolValue() {
		m.respondEphemeral(s, i, "ℹ️ Nothing wiped. Set `confirm: True` to really reset.")
		return
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	m.panelMu.Lock()
	st, _ := m.store.GetAdventState(i.GuildID)
	err := m.store.ResetAdvent(i.GuildID, collection)
	m.dirty = false
	m.stalePanelChannel = ""
	m.panelMu.Unlock()
	if err != nil {
		m.config.Logger.Errorf("advent: reset failed: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to reset.")
		return
	}
	m.respondEphemeral(s, i, fmt.Sprintf("🧹 Wiped all Advent Calendar data and **%s** items. Run `/advent-admin setup-panel` to start fresh.", collection))
	if st.ChannelID != "" && st.PanelMessageID != "" {
		if err := m.ops.DeleteMessage(s, st.ChannelID, st.PanelMessageID); err != nil {
			m.config.Logger.Warnf("advent: failed to delete panel on reset: %v", err)
		}
	}
}

// OnGuildMemberRemove cancels a departing member's pending trades.
func (m *Module) OnGuildMemberRemove(s *discordgo.Session, e *discordgo.GuildMemberRemove) {
	if m.store == nil || e == nil || e.User == nil {
		return
	}
	trades, err := m.store.CancelAdventTradesForUser(e.GuildID, e.User.ID, m.now())
	if err != nil {
		m.config.Logger.Errorf("advent: failed to cancel trades for departing member: %v", err)
		return
	}
	for _, t := range trades {
		m.updateTradeCard(s, t, database.AdventTradeCancelled, fmt.Sprintf("<@%s> left the server.", e.User.ID))
	}
	m.markDirty()
}
