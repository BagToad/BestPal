package vending

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

func (m *Module) Service() types.ModuleService { return m }

func (m *Module) HydrateServiceDiscordSession(s *discordgo.Session) error {
	m.session = s
	go func() {
		// The panel (or the pending review) may have been deleted during downtime.
		if err := m.restorePanels(); err != nil {
			m.cfg.Logger.Errorf("vending: restore panels: %v", err)
		}
		if err := m.tick(); err != nil {
			m.cfg.Logger.Errorf("vending: startup: %v", err)
		}
		if err := m.auditControls(); err != nil {
			m.cfg.Logger.Errorf("vending: audit controls: %v", err)
		}
	}()
	return nil
}

func (m *Module) restorePanels() error {
	if m.db == nil || m.session == nil {
		return nil
	}
	// Keep a startup title edit from overwriting a concurrent stock update.
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	guild := m.cfg.GetGamerPalsServerID()
	st, err := m.db.Vending(guild)
	if err != nil || !st.Configured() {
		return err
	}
	for _, post := range []database.VendingMessage{st.Panel, st.Review} {
		if post.ID == "" || post.Dirty {
			continue
		}
		msg, err := m.session.ChannelMessage(post.Channel, post.ID)
		if err == nil && post.ID == st.Panel.ID {
			if len(msg.Attachments) == 1 && msg.Attachments[0] != nil {
				m.panelFile = msg.Attachments[0].Filename
				if err := m.publishPanel(st, false); err != nil {
					return err
				}
				if m.panelFile != msg.Attachments[0].Filename {
					// The full refresh already set the title and new attachment.
					continue
				}
			}
			if slices.Contains(vendingControls(msg), prefix+"pick:"+st.SaleKey) {
				if err := m.editPicker(m.session, st); err != nil {
					return err
				}
			}
			if len(msg.Embeds) == 1 && msg.Embeds[0].Title != panelTitle {
				msg.Embeds[0].Title = panelTitle
				_, err = m.session.ChannelMessageEditEmbeds(post.Channel, post.ID, msg.Embeds)
			}
		}
		// Refresh an open review after a layout change without replacing the
		// draft, invalidating its controls or editing past deliveries.
		if err == nil && post.ID == st.Review.ID && reviewNeedsRefresh(st, msg) {
			err = m.db.UpdateVending(guild, func(cur *database.VendingMachine) error {
				if cur.Review == post && cur.ReviewKey == st.ReviewKey {
					cur.Review.Dirty = true
				}
				return nil
			})
		}
		if err != nil {
			if !missingMessage(err) {
				return err
			}
			m.OnMessageDelete(m.session, &discordgo.MessageDelete{Message: &discordgo.Message{ID: post.ID, GuildID: guild, ChannelID: post.Channel}})
		}
	}
	return nil
}

func (m *Module) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{"@every 1m": m.tick, "@hourly": m.auditControls}
}

func nextRestock(c database.VendingSettings, now time.Time) (int64, error) {
	loc, err := time.LoadLocation(c.Zone)
	if err != nil {
		return 0, err
	}
	local := now.In(loc)
	date := local.AddDate(0, 0, (int(c.Day)-int(local.Weekday())+7)%7)
	next := time.Date(date.Year(), date.Month(), date.Day(), c.Hour, c.Minute, 0, 0, loc)
	if !next.After(now) {
		next = next.AddDate(0, 0, 7)
	}
	return next.Unix(), nil
}

// An admin can move the weekly schedule, but not schedule another allowance
// before seven local calendar days have elapsed.
func reschedule(c database.VendingSettings, now time.Time, last int64) (int64, error) {
	loc, err := time.LoadLocation(c.Zone)
	if err != nil {
		return 0, err
	}
	if last > 0 {
		paid := time.Unix(last, 0).In(loc)
		from := time.Date(paid.Year(), paid.Month(), paid.Day()+7, 0, 0, 0, 0, loc).Add(-time.Second)
		if from.After(now) {
			now = from
		}
	}
	return nextRestock(c, now)
}

// Opening the editor can reach the weekly boundary before the minute tick.
// BeginRestock credits the allowance only for the caller that claims it.
func (m *Module) advanceRestock(guild string, st database.VendingMachine, now time.Time) (database.VendingMachine, error) {
	if now.Unix() < st.Next {
		return st, nil
	}
	next, err := nextRestock(st.Settings, now)
	if err != nil {
		return st, err
	}
	if err := m.db.BeginRestock(guild, st.Next, next, now.Unix()); err != nil && !errors.Is(err, database.ErrVendingStale) {
		return st, err
	}
	return m.db.Vending(guild)
}

func (m *Module) tick() error {
	if m.db == nil || m.session == nil {
		return nil
	}
	now := m.now()
	m.mu.Lock()
	active := m.build
	for id, c := range m.confirms {
		if !now.Before(c.expires) {
			delete(m.confirms, id)
		}
	}
	m.mu.Unlock()
	guild := m.cfg.GetGamerPalsServerID()
	st, err := m.db.Vending(guild)
	if err != nil || !st.Configured() {
		return err
	}
	st, err = m.advanceRestock(guild, st, now)
	if err != nil {
		return err
	}
	if st.ReviewStatus == "due" {
		if _, err := m.startProposal(guild, st.ReviewKey); err != nil {
			return err
		}
	} else if st.BuildingSince != 0 {
		// Allow both attempts plus session cleanup before recovering a lost build.
		minutes := st.Settings.ProposalTimeoutMinutes
		if active != nil && active.buildingKey == st.ReviewKey {
			minutes = active.timeoutMinutes
		}
		recoverAfter := time.Duration(2*minutes+1) * time.Minute
		if now.Sub(time.Unix(st.BuildingSince, 0)) >= recoverAfter {
			if err := m.finishProposal(guild, st.ReviewKey, nil, context.DeadlineExceeded); err != nil {
				return err
			}
		}
	}
	return m.publish(false)
}

// Serialize panel edits. A sale that lands during a slow upload leaves the
// dirty flag set, so an older render can never be the last one published.
func (m *Module) refresh() {
	if m.session == nil {
		return
	}
	go func() {
		if err := m.publish(false); err != nil {
			m.cfg.Logger.Errorf("vending: refresh: %v", err)
		}
	}()
}

func (m *Module) publish(repost bool) error {
	return errors.Join(m.publishMessages(repost))
}

// A panel can be live even if an admin receipt or an older post still needs
// updating. Callers reporting the result of an action need both outcomes.
func (m *Module) publishMessages(repost bool) (panelErr, otherErr error) {
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	if m.session == nil {
		return errors.New("vending: Discord session unavailable"), nil
	}
	guild := m.cfg.GetGamerPalsServerID()
	st, err := m.db.Vending(guild)
	if err != nil || !st.Configured() {
		return err, nil
	}
	panelErr = m.publishPanel(st, repost)
	if st.Review.Dirty || (st.Review.PendingPanel && panelErr == nil) {
		// Remove the buttons on approval, but only confirm delivery once the
		// public edit succeeds. A later tick can finish the same receipt.
		st.Review.PendingPanel = st.ReviewStatus == "approved" && panelErr != nil
		// Never redirect a failed private review to the public panel.
		otherErr = m.checkChannel(guild, st.Settings.Admin, "review")
		if otherErr == nil {
			otherErr = m.post(st, reviewMessage(st), true, false)
		}
	}
	return panelErr, errors.Join(otherErr, m.retirePosts(guild))
}

// The minute tick also updates the season on a quiet machine. A failed
// upload leaves panelFile unchanged, so the next tick will try again.
func (m *Module) publishPanel(st database.VendingMachine, repost bool) error {
	now := m.now()
	if !repost && !st.Panel.Dirty && st.Panel.ID != "" {
		current, err := panelFilename(st, now)
		if err != nil || current == m.panelFile {
			return err
		}
	}
	msg, err := m.panelMessage(st, now)
	if err != nil {
		return err
	}
	return m.post(st, msg, false, repost)
}

func missingMessage(err error) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeUnknownMessage
}

func (m *Module) post(st database.VendingMachine, msg *discordgo.MessageSend, review, repost bool) error {
	channel, old := st.Settings.Channel, st.Panel
	if review {
		channel, old = st.Settings.Admin, st.Review
	}
	msg.AllowedMentions = &discordgo.MessageAllowedMentions{}
	id := old.ID
	fresh := repost || id == "" || channel != old.Channel
	if !fresh {
		_, err := m.session.ChannelMessageEditComplex(&discordgo.MessageEdit{
			ID: id, Channel: channel, Content: &msg.Content, Embeds: &msg.Embeds, Components: &msg.Components,
			AllowedMentions: msg.AllowedMentions, Files: msg.Files, Attachments: &[]*discordgo.MessageAttachment{},
		})
		if err != nil {
			if !missingMessage(err) {
				return fmt.Errorf("edit panel: %w", err)
			}
			fresh = true
			if !review {
				// The failed edit already consumed the attachment reader.
				msg, err = m.panelMessage(st, m.now())
				if err != nil {
					return err
				}
			}
		}
	}
	if fresh {
		sent, err := m.session.ChannelMessageSendComplex(channel, msg)
		if err != nil {
			return fmt.Errorf("post panel: %w", err)
		}
		id = sent.ID
	}
	err := m.db.UpdateVending(m.cfg.GetGamerPalsServerID(), func(cur *database.VendingMachine) error {
		target := &cur.Panel
		dirty := st.EditKey != cur.EditKey || st.SaleKey != cur.SaleKey
		if review {
			target = &cur.Review
			dirty = st.ReviewKey != cur.ReviewKey
			if fresh && dirty {
				// A new draft may also be waiting for its first message ID.
				return database.ErrVendingStale
			}
		}
		if target.ID != old.ID || target.Channel != old.Channel {
			return database.ErrVendingStale
		}
		if fresh && old.ID != "" && old.ID != id {
			if review {
				cur.RetireMessage(old, "superseded")
			} else {
				cur.RetireMessage(old, "repost")
			}
		}
		*target = database.VendingMessage{Channel: channel, ID: id, Dirty: dirty, PendingPanel: old.PendingPanel}
		return nil
	})
	if err != nil {
		if fresh {
			// The post went out but could not be bound. Keep a retry path if
			// Discord also fails to remove the untracked copy.
			if removeErr := m.session.ChannelMessageDelete(channel, id); removeErr != nil && !missingMessage(removeErr) {
				err = errors.Join(err, removeErr, m.db.UpdateVending(m.cfg.GetGamerPalsServerID(), func(cur *database.VendingMachine) error {
					cur.RetireMessage(database.VendingMessage{Channel: channel, ID: id}, "superseded")
					return nil
				}))
			}
		}
		return err
	}
	if !review {
		m.panelFile = msg.Files[0].Name
	}
	return nil
}

func (m *Module) panelMessage(st database.VendingMachine, now time.Time) (*discordgo.MessageSend, error) {
	closed := st.Closed(now)
	name, err := panelFilename(st, now)
	if err != nil {
		return nil, err
	}
	scene, err := renderScene(st.Items, closed)
	if err != nil {
		return nil, err
	}
	var file *discordgo.File
	if closed {
		data, err := encodePNG(scene)
		if err != nil {
			return nil, err
		}
		file = pngFile(name, data)
	} else {
		if m.backdrop == nil || m.backdrop.name != name {
			m.backdrop, err = loadBackdrop(name)
			if err != nil {
				return nil, fmt.Errorf("load %s: %w", name, err)
			}
		}
		data, err := m.backdrop.animate(scene, st.Items)
		if err != nil {
			return nil, fmt.Errorf("animate %s: %w", name, err)
		}
		file = &discordgo.File{Name: name, ContentType: "image/gif", Reader: bytes.NewReader(data)}
	}
	embed := &discordgo.MessageEmbed{Title: panelTitle, Color: green, Image: &discordgo.MessageEmbedImage{URL: "attachment://" + name}}
	pick := shelfPicker(st, closed)
	embed.Description = fmt.Sprintf("Restock <t:%d:R>", st.Next)
	if closed {
		embed.Color = 0xffc174
		embed.Description = "**Out of order** · " + embed.Description
		if st.Waiting || now.Unix() >= st.Next {
			embed.Description = "**Out of order** · Restock pending approval"
		}
	} else if pick.Disabled {
		embed.Description += "\nThe pond is picked clean."
	} else if st.Modifier != nil {
		embed.Description += "\n**This week:** " + clean(st.Modifier.Name)
	}
	return &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{embed}, Files: []*discordgo.File{file},
		Components:      panelControls(pick),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}, nil
}

func panelControls(pick discordgo.SelectMenu) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{row(pick), row(secondary("coins", "My coins"), secondary("help", "How to give"))}
}

func shelfPicker(st database.VendingMachine, closed bool) discordgo.SelectMenu {
	// Discord suppresses repeat selections. Rotate the menu and its option
	// values without invalidating anyone's outstanding purchase quote.
	instance := ":" + rand.Text()
	pick := discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: prefix + "pick:" + st.SaleKey + instance, Placeholder: "Choose a thing"}
	available := false
	for j, item := range st.Items {
		if item.Name == "" || item.Skipped {
			continue
		}
		left := "Sold out"
		if item.Left > 0 {
			left = fmt.Sprintf("%d left", item.Left)
			available = true
		}
		label := codes[j] + " · " + item.Name
		if len([]rune(label)) > 100 {
			label = string([]rune(label)[:99]) + "…"
		}
		pick.Options = append(pick.Options, discordgo.SelectMenuOption{Value: codes[j] + instance, Label: label, Description: coins(int64(item.Price)) + " · " + left})
	}
	if closed {
		pick.Placeholder = "Purchases unavailable"
	} else if !available {
		pick.Placeholder = "All sold out"
	}
	if closed || !available {
		pick.Disabled = true
		pick.Options = []discordgo.SelectMenuOption{{Label: pick.Placeholder, Value: "-"}}
	}
	return pick
}

// Reset when a choice is made, not when checkout closes: an abandoned quote
// can expire without another interaction. Never replay an older stock snapshot.
func (m *Module) resetPicker(s *discordgo.Session, i *discordgo.InteractionCreate, arg string) error {
	if m.db == nil || i.Message == nil || i.GuildID != m.cfg.GetGamerPalsServerID() {
		return nil
	}
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	st, err := m.db.Vending(i.GuildID)
	if err != nil {
		return err
	}
	key, _, _ := strings.Cut(arg, ":")
	if i.Message.ID != st.Panel.ID || i.ChannelID != st.Panel.Channel || key != st.SaleKey || st.Closed(m.now()) {
		return nil
	}
	return m.editPicker(s, st)
}

// Called under publishMu. A components-only edit leaves the animated attachment intact.
func (m *Module) editPicker(s *discordgo.Session, st database.VendingMachine) error {
	controls := panelControls(shelfPicker(st, st.Closed(m.now())))
	_, err := s.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID: st.Panel.ID, Channel: st.Panel.Channel, Components: &controls,
	})
	if err == nil {
		return nil
	}
	// Leave a retry for the regular panel publisher if Discord was unavailable.
	return errors.Join(err, m.db.UpdateVending(m.cfg.GetGamerPalsServerID(), func(cur *database.VendingMachine) error {
		if cur.Panel.ID == st.Panel.ID {
			cur.Panel.Dirty = true
		}
		return nil
	}))
}

func ideaSummary(p *database.VendingProposal) *discordgo.MessageEmbedField {
	total := 0
	var lines []string
	for _, source := range p.Ideas {
		total += source.Messages
		if source.Unavailable {
			lines = append(lines, fmt.Sprintf("<#%s> · unavailable", source.Channel))
		} else {
			lines = append(lines, fmt.Sprintf("<#%s> · %d", source.Channel, source.Messages))
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "No ideas channels configured.")
	}
	unit := "messages"
	if total == 1 {
		unit = "message"
	}
	return &discordgo.MessageEmbedField{
		Name:  fmt.Sprintf("Ideas · %d %s read", total, unit),
		Value: strings.Join(lines, "\n"),
	}
}

func reviewMessage(st database.VendingMachine) *discordgo.MessageSend {
	title := "Lilly's " + st.Settings.Day.String() + " restock"
	embed := &discordgo.MessageEmbed{Title: title, Color: green}
	var buttons []discordgo.MessageComponent
	note := "Out of order until approved."
	if !st.Waiting {
		note = fmt.Sprintf("Early preview. Next scheduled restock <t:%d:R>.", st.Next)
	}
	switch st.ReviewStatus {
	case "rejected":
		embed.Description = "Proposal rejected."
	case "invalidated":
		embed.Description = "Proposal closed. Things or settings changed."
	case "approved":
		if st.Review.PendingPanel {
			embed.Description = fmt.Sprintf("<@%s> approved the restock. The panel update is pending.", st.ReviewedBy)
			break
		}
		units := 0
		for _, item := range st.Items {
			if !item.Skipped {
				units += item.Stock
			}
		}
		embed.Description = fmt.Sprintf("<@%s> approved the restock. **%d units** delivered to <#%s>.", st.ReviewedBy, units, st.Settings.Channel)
		if st.Modifier != nil {
			embed.Description += "\n**Modifier:** " + clean(st.Modifier.Name)
		}
		if st.Maintenance {
			embed.Description += "\nStill out of order for maintenance."
		}
	case "building", "due":
		embed.Description = "Lilly is preparing the shelves.\n" + note
	default:
		if st.Proposal != nil {
			p := st.Proposal
			var lines []string
			if p.Manual {
				embed.Title = "Manual restock"
				if p.Modifier != nil && st.NextModifier != nil {
					embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
						Name: "Modifier prompt", Value: clean(st.NextModifier.Prompt),
					})
				}
			} else if p.Ideas != nil {
				embed.Fields = append(embed.Fields, ideaSummary(p))
			}
			switch st.ReviewStatus {
			case "timed-out":
				lines = append(lines, "Lilly timed out. The previous draft is still here.")
			case "invalid-order":
				lines = append(lines, "Lilly's new order didn't pass the restock checks. The previous draft is still here.")
			case "failed":
				lines = append(lines, "Lilly couldn't replace this proposal. The previous draft is still here.")
			}
			lines = append(lines, note, proposalSummary(st))
			embed.Description = strings.Join(lines, "\n\n")
			buttons = append(buttons, button("review:"+st.ReviewKey, "Review restock", discordgo.PrimaryButton))
		} else {
			embed.Color = 0xffc174
			switch st.ReviewStatus {
			case "timed-out":
				embed.Description = "Lilly timed out preparing the proposal. "
			case "invalid-order":
				embed.Description = "Lilly couldn't submit a valid order. "
			default:
				embed.Description = "Lilly couldn't finish the proposal. "
			}
			embed.Description += note
			buttons = append(buttons, secondary("manual:"+st.ReviewKey, "Build manually"))
		}
		buttons = append(buttons, secondary("retry:"+st.ReviewKey, "Ask Lilly again"), button("reject:"+st.ReviewKey, "Reject", discordgo.DangerButton))
	}
	msg := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{embed}, Components: []discordgo.MessageComponent{}}
	if len(buttons) > 0 {
		msg.Components = append(msg.Components, row(buttons...))
	}
	return msg
}

// A deleted active panel is repaired from the persisted state.
func (m *Module) OnMessageDelete(_ *discordgo.Session, e *discordgo.MessageDelete) {
	if e == nil || e.Message == nil || m.db == nil || e.GuildID != m.cfg.GetGamerPalsServerID() {
		return
	}
	if e.BeforeDelete != nil && e.BeforeDelete.Author != nil && !e.BeforeDelete.Author.Bot {
		return
	}
	st, err := m.db.Vending(e.GuildID)
	if err != nil {
		m.cfg.Logger.Errorf("vending: deleted panel lookup: %v", err)
		return
	}
	if e.ID != st.Panel.ID && e.ID != st.Review.ID {
		return
	}
	err = m.db.UpdateVending(e.GuildID, func(cur *database.VendingMachine) error {
		if e.ID == cur.Panel.ID {
			cur.Panel = database.VendingMessage{Dirty: true}
			cur.EditKey = rand.Text()
			cur.InvalidateQuotes()
		}
		if e.ID == cur.Review.ID {
			cur.Review = database.VendingMessage{Dirty: !cur.ReviewClosed()}
		}
		return nil
	})
	if err != nil {
		m.cfg.Logger.Errorf("vending: queue replacement: %v", err)
		return
	}
	m.refresh()
}
