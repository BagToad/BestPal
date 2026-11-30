package advent

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

const (
	// logCharLimit keeps activity log embeds safely under Discord's 4096.
	logCharLimit = 3800
	// imageThrottle is the minimum gap between panel image re-uploads for
	// door-open stat changes. Phase and day changes re-render immediately.
	imageThrottle = 45 * time.Second
	emptyLogText  = "Nobody has opened a door yet today."
)

// Service runs the calendar's minute tick.
type Service struct{ m *Module }

// HydrateServiceDiscordSession stores the session and catches the panel up.
func (sv *Service) HydrateServiceDiscordSession(session *discordgo.Session) error {
	sv.m.session = session
	go func() {
		if err := sv.m.tick(); err != nil {
			sv.m.config.Logger.Errorf("advent: startup tick failed: %v", err)
		}
	}()
	return nil
}

// ScheduledFuncs runs rollovers, expiries and throttled panel updates.
func (sv *Service) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{"@every 1m": sv.m.tick}
}

func (m *Module) tick() error {
	if m.store == nil || m.session == nil {
		return nil
	}
	now := m.now()
	var errs []error
	expired, err := m.store.ExpireAdventTrades(now)
	errs = append(errs, err)
	for _, t := range expired {
		m.updateTradeCard(m.session, t, database.AdventTradeExpired, "")
	}
	drops, err := m.store.ExpireAdventBonusDrops("", now)
	errs = append(errs, err)
	for _, d := range drops {
		m.closeBonusDrop(m.session, d)
	}
	errs = append(errs, m.ensureCurrent(m.session, m.config.PrimaryGuild().GuildID(), false))
	return errors.Join(errs...)
}

// renderKey identifies what the panel image last showed: the log day while
// active, then fixed markers for wrap-up and frozen.
func renderKey(ph CalendarPhase, logDay, total int) int {
	switch ph {
	case PhaseWrapUp:
		return total + 1
	case PhaseFrozen:
		return total + 2
	default:
		return logDay
	}
}

// refreshLog is called after a door opens: flush the log line now and update
// the panel image if the throttle allows.
func (m *Module) refreshLog(s *discordgo.Session, guildID string) {
	if err := m.ensureCurrent(s, guildID, false); err != nil {
		m.config.Logger.Errorf("advent: failed to refresh panel: %v", err)
	}
}

// ensureCurrent brings the channel up to date: daily rollover, pending log
// lines, freeze/unfreeze, and the panel image. It does nothing until
// setup-panel has run. forceRepost re-anchors everything.
func (m *Module) ensureCurrent(s *discordgo.Session, guildID string, forceRepost bool) error {
	if s == nil || m.store == nil || guildID == "" {
		return nil
	}
	m.panelMu.Lock()
	defer m.panelMu.Unlock()

	gc, st, sc, err := m.guildSchedule(guildID)
	if err != nil {
		return err
	}
	if !gc.GetAdventEnabled() && !forceRepost {
		return nil
	}
	if st.ChannelID == "" && !forceRepost {
		return nil
	}
	channelID := gc.GetAdventChannelID()
	if channelID == "" {
		return nil
	}
	now := m.now()
	ph := sc.phase(now)
	logDay := sc.logDay(now)
	prevChannel := st.ChannelID
	channelChanged := prevChannel != "" && prevChannel != channelID
	panelChannel := prevChannel
	if m.stalePanelChannel != "" {
		panelChannel = m.stalePanelChannel
	}
	repost := forceRepost || channelChanged || st.PanelMessageID == "" || m.stalePanelChannel != ""
	st.ChannelID = channelID

	if ph == PhaseFrozen && !st.Frozen {
		st.Frozen = true
		trades, err := m.store.ExpireAllAdventTrades(guildID, now)
		if err != nil {
			m.config.Logger.Errorf("advent: failed to expire trades at freeze: %v", err)
		}
		for _, t := range trades {
			m.updateTradeCard(s, t, database.AdventTradeExpired, "")
		}
	} else if ph != PhaseFrozen && st.Frozen {
		st.Frozen = false
	}

	// Daily rollover: finish the old day's log, then a fresh log message for
	// the new day with the panel below it. A moved channel or a re-anchor
	// gets a fresh copy of the current log part.
	rewriteLog := false
	if channelChanged {
		st.PrevLogMessageID = ""
	} else if logDay >= 1 && logDay != st.LogDay && st.LogDay >= 1 && st.LogMessageID != "" {
		st.PrevLogDay, st.PrevLogPart, st.PrevLogMessageID = st.LogDay, st.LogPart, st.LogMessageID
	}
	// Lines can land on the previous day's log just after a rollover.
	if st.PrevLogMessageID != "" && st.PrevLogDay != logDay {
		prev := database.AdventState{GuildID: st.GuildID, ChannelID: st.ChannelID,
			LogDay: st.PrevLogDay, LogPart: st.PrevLogPart, LogMessageID: st.PrevLogMessageID}
		spilled, err := m.flushLog(s, &prev, false)
		if err != nil {
			m.config.Logger.Errorf("advent: failed to flush day %d log: %v", prev.LogDay, err)
		}
		st.PrevLogPart, st.PrevLogMessageID = prev.LogPart, prev.LogMessageID
		repost = repost || spilled
	}
	if logDay >= 1 && (forceRepost || logDay != st.LogDay || st.LogMessageID == "" || channelChanged) {
		part := 1
		if logDay == st.LogDay && st.LogPart > 0 {
			part = st.LogPart
		}
		oldLog := ""
		if forceRepost && !channelChanged && logDay == st.LogDay {
			oldLog = st.LogMessageID
		}
		msg, err := m.ops.SendMessage(s, channelID, &discordgo.MessageSend{
			Embeds:          []*discordgo.MessageEmbed{logEmbed(logDay, part, nil)},
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		})
		if err != nil {
			return fmt.Errorf("post activity log: %w", err)
		}
		if oldLog != "" {
			if err := m.ops.DeleteMessage(s, channelID, oldLog); err != nil {
				m.config.Logger.Warnf("advent: failed to delete old activity log: %v", err)
			}
		}
		rewriteLog = logDay == st.LogDay
		st.LogDay, st.LogPart, st.LogMessageID = logDay, part, msg.ID
		repost = true
	}

	if st.LogDay >= 1 && st.LogMessageID != "" {
		spilled, err := m.flushLog(s, &st, rewriteLog)
		if err != nil {
			m.config.Logger.Errorf("advent: failed to flush activity log: %v", err)
		}
		repost = repost || spilled
	}

	key := renderKey(ph, logDay, sc.total)
	needImage := repost || key != st.LastRenderedDay || (m.dirty && now.Sub(m.lastUpload) >= imageThrottle)
	if needImage {
		if err := m.postPanel(s, &st, panelChannel, sc, ph, now, repost); err != nil {
			_ = m.store.SaveAdventState(st)
			return err
		}
		st.LastRenderedDay = key
		m.dirty = false
		m.lastUpload = now
	}
	return m.store.SaveAdventState(st)
}

// flushLog moves pending (part 0) lines into the current log message,
// spilling into a continuation part when it would pass logCharLimit.
// Reports whether a new part was posted (so the panel must move below it).
func (m *Module) flushLog(s *discordgo.Session, st *database.AdventState, rewrite bool) (bool, error) {
	entries, err := m.store.AdventLogEntries(st.GuildID, st.LogDay)
	if err != nil {
		return false, err
	}
	var current []string
	var pending []database.AdventLogEntry
	for _, e := range entries {
		switch e.Part {
		case st.LogPart:
			current = append(current, e.Text)
		case 0:
			pending = append(pending, e)
		}
	}
	if len(pending) == 0 && !rewrite {
		return false, nil
	}
	spilled := false
	var batch []int64
	commit := func() error {
		if len(batch) == 0 && !rewrite {
			return nil
		}
		rewrite = false
		embed := logEmbed(st.LogDay, st.LogPart, current)
		if err := m.ops.EditMessage(s, &discordgo.MessageEdit{
			Channel: st.ChannelID, ID: st.LogMessageID,
			Embeds:          &[]*discordgo.MessageEmbed{embed},
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		}); err != nil {
			if !isUnknownMessage(err) {
				return err
			}
			// Someone deleted the log message: post a replacement.
			msg, err := m.ops.SendMessage(s, st.ChannelID, &discordgo.MessageSend{
				Embeds:          []*discordgo.MessageEmbed{embed},
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
			if err != nil {
				return err
			}
			st.LogMessageID = msg.ID
			spilled = true
		}
		if len(batch) == 0 {
			return nil
		}
		if err := m.store.AssignAdventLogPart(batch, st.LogPart); err != nil {
			return err
		}
		batch = nil
		return nil
	}
	for _, e := range pending {
		if len(current) > 0 && logLen(current)+1+len([]rune(e.Text)) > logCharLimit {
			if err := commit(); err != nil {
				return spilled, err
			}
			msg, err := m.ops.SendMessage(s, st.ChannelID, &discordgo.MessageSend{
				Embeds:          []*discordgo.MessageEmbed{logEmbed(st.LogDay, st.LogPart+1, nil)},
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
			if err != nil {
				return spilled, err
			}
			st.LogPart++
			st.LogMessageID = msg.ID
			current = nil
			spilled = true
		}
		current = append(current, e.Text)
		batch = append(batch, e.ID)
	}
	return spilled, commit()
}

func isUnknownMessage(err error) bool {
	var re *discordgo.RESTError
	return errors.As(err, &re) && re.Message != nil && re.Message.Code == discordgo.ErrCodeUnknownMessage
}

func logLen(lines []string) int {
	n := 0
	for k, l := range lines {
		if k > 0 {
			n++
		}
		n += len([]rune(l))
	}
	return n
}

func logEmbed(day, part int, lines []string) *discordgo.MessageEmbed {
	title := fmt.Sprintf("📜 Day %d Activity Log", day)
	if part > 1 {
		title += fmt.Sprintf(" (Part %d)", part)
	}
	desc := emptyLogText
	if len(lines) > 0 {
		desc = strings.Join(lines, "\n")
	}
	if r := []rune(desc); len(r) > 4096 {
		desc = string(r[:4095]) + "…"
	}
	return &discordgo.MessageEmbed{Title: title, Description: desc, Color: festiveColor}
}

// postPanel renders the calendar and edits the panel in place, or deletes
// and reposts it at the bottom of the channel when repost is set.
func (m *Module) postPanel(s *discordgo.Session, st *database.AdventState, oldChannel string, sc schedule, ph CalendarPhase, now time.Time, repost bool) error {
	collection := m.config.ForGuild(st.GuildID).GetAdventCollectionName()
	all, err := m.standings(st.GuildID, collection)
	if err != nil {
		return err
	}
	t, err := m.totals(st.GuildID, all)
	if err != nil {
		return err
	}
	cur := sc.day(now)
	png, err := RenderCalendarPNG(CalendarData{
		TotalDays: sc.total, CurrentDay: min(cur, sc.total), Phase: ph,
		DoorsOpened: t.Doors, SetsCompleted: t.Sets, TradesMade: t.Trades,
	})
	if err != nil {
		return fmt.Errorf("render calendar: %w", err)
	}
	embed := panelEmbed(sc, ph, now)
	var buttons []discordgo.MessageComponent
	if ph != PhaseFrozen {
		buttons = append(buttons, discordgo.Button{Label: "Open Door", Style: discordgo.PrimaryButton, CustomID: openDoorID, Emoji: &discordgo.ComponentEmoji{Name: "🎁"}})
	}
	buttons = append(buttons,
		discordgo.Button{Label: "My Progress", Style: discordgo.SecondaryButton, CustomID: progressID, Emoji: &discordgo.ComponentEmoji{Name: "📊"}},
		discordgo.Button{Label: "My Inventory", Style: discordgo.SecondaryButton, CustomID: inventoryID, Emoji: &discordgo.ComponentEmoji{Name: "🎒"}},
	)
	components := []discordgo.MessageComponent{discordgo.ActionsRow{Components: buttons}}
	file := func() *discordgo.File {
		return &discordgo.File{Name: "calendar.png", ContentType: "image/png", Reader: bytes.NewReader(png)}
	}

	if !repost && st.PanelMessageID != "" {
		err := m.ops.EditMessage(s, &discordgo.MessageEdit{
			Channel: st.ChannelID, ID: st.PanelMessageID,
			Embeds:      &[]*discordgo.MessageEmbed{embed},
			Components:  &components,
			Files:       []*discordgo.File{file()},
			Attachments: &[]*discordgo.MessageAttachment{},
		})
		if err == nil {
			return nil
		}
		m.config.Logger.Warnf("advent: panel edit failed, reposting: %v", err)
	}
	msg, err := m.ops.SendMessage(s, st.ChannelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{embed},
		Components:      components,
		Files:           []*discordgo.File{file()},
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		// Keep the old panel (and its button) until a repost succeeds.
		if st.PanelMessageID != "" {
			m.stalePanelChannel = cmp.Or(oldChannel, st.ChannelID)
		}
		return fmt.Errorf("post panel: %w", err)
	}
	if st.PanelMessageID != "" {
		if err := m.ops.DeleteMessage(s, cmp.Or(oldChannel, st.ChannelID), st.PanelMessageID); err != nil {
			m.config.Logger.Warnf("advent: failed to delete old panel: %v", err)
		}
	}
	m.stalePanelChannel = ""
	st.PanelMessageID = msg.ID
	return nil
}

// panelButtonsHelp explains the panel's own buttons.
const panelButtonsHelp = "**Buttons:** 📊 My Progress shows your sets · 🎒 My Inventory shows every item you have"

func panelEmbed(sc schedule, ph CalendarPhase, now time.Time) *discordgo.MessageEmbed {
	var desc string
	switch ph {
	case PhasePre:
		desc = fmt.Sprintf("🎁 Day 1 opens <t:%d:R>!", sc.day1.Unix())
	case PhaseActive:
		if next := sc.nextDoorAt(now); !next.IsZero() {
			desc = fmt.Sprintf("🎁 Next door opens <t:%d:R>.", next.Unix())
		} else {
			desc = fmt.Sprintf("🎁 That's the final door! Wrap-up trading ends <t:%d:R>.", sc.freezeAt.Unix())
		}
		desc += "\nEach door stays open for 48 hours, so you can still catch up on yesterday's."
	case PhaseWrapUp:
		desc = fmt.Sprintf("⏳ **Final Trading Window**: scores lock <t:%d:R>. Open any bonus doors and finish your swaps!", sc.freezeAt.Unix())
	case PhaseFrozen:
		desc = "🎄 The Advent Calendar has concluded. Thanks for playing, and happy holidays!"
	}
	if ph != PhaseFrozen {
		desc += "\n\n" + panelButtonsHelp + "\n**Commands:** `/trade` swap pieces · `/advent-leaderboard` standings"
	} else {
		desc += "\n\n" + panelButtonsHelp + "\n**Commands:** `/advent-leaderboard` final standings"
	}
	return &discordgo.MessageEmbed{
		Title:       "🎄 GamerPals Advent Calendar",
		Description: desc,
		Color:       festiveColor,
		Image:       &discordgo.MessageEmbedImage{URL: "attachment://calendar.png"},
	}
}
