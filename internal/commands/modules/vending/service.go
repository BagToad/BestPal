package vending

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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
		if err == nil && post.ID == st.Panel.ID && len(msg.Embeds) == 1 && msg.Embeds[0].Title != panelTitle {
			msg.Embeds[0].Title = panelTitle
			_, err = m.session.ChannelMessageEditEmbeds(post.Channel, post.ID, msg.Embeds)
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
	return map[string]func() error{"@every 1m": m.tick}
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

func (m *Module) tick() error {
	if m.db == nil || m.session == nil {
		return nil
	}
	now := m.now()
	m.mu.Lock()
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
	if now.Unix() >= st.Next {
		next, err := nextRestock(st.Settings, now)
		if err != nil {
			return err
		}
		if err := m.db.BeginRestock(guild, st.Next, next, now.Unix()); err != nil {
			return err
		}
		st, err = m.db.Vending(guild)
		if err != nil {
			return err
		}
	}
	if st.ReviewStatus == "due" {
		if err := m.startProposal(guild, st.ReviewKey); err != nil {
			return err
		}
	} else if st.BuildingSince != 0 && now.Unix()-st.BuildingSince > 180 {
		// A process may have gone away between claiming the job and publishing it.
		if err := m.finishProposal(guild, st.ReviewKey, nil, context.DeadlineExceeded); err != nil {
			return err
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
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	guild := m.cfg.GetGamerPalsServerID()
	st, err := m.db.Vending(guild)
	if err != nil || !st.Configured() {
		return err
	}
	if repost || st.Panel.Dirty || st.Panel.ID == "" {
		msg, e := panelMessage(st, m.now())
		if e == nil {
			e = m.post(st, msg, false, repost)
		}
		err = errors.Join(err, e)
	}
	if st.Review.Dirty {
		// Never redirect a failed private review to the public panel.
		e := m.checkChannel(guild, st.Settings.Admin, "review")
		if e == nil {
			e = m.post(st, reviewMessage(st), true, false)
		}
		err = errors.Join(err, e)
	}
	return err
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
				msg, err = panelMessage(st, m.now())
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
		*target = database.VendingMessage{Channel: channel, ID: id, Dirty: dirty}
		return nil
	})
	if err != nil {
		if fresh {
			err = errors.Join(err, m.session.ChannelMessageDelete(channel, id))
		}
		return err
	}
	if !review && fresh && old.ID != "" && old.ID != id {
		if err := m.session.ChannelMessageDelete(old.Channel, old.ID); err != nil && !missingMessage(err) {
			return fmt.Errorf("retire old panel: %w", err)
		}
	}
	return nil
}

func panelMessage(st database.VendingMachine, now time.Time) (*discordgo.MessageSend, error) {
	closed := st.Closed(now)
	img, err := render(st.Items, closed)
	if err != nil {
		return nil, err
	}
	embed := &discordgo.MessageEmbed{Title: panelTitle, Color: green, Image: &discordgo.MessageEmbedImage{URL: "attachment://machine.png"}}
	pick := discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: prefix + "pick:" + st.SaleKey, Placeholder: "Choose a thing"}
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
		pick.Options = append(pick.Options, discordgo.SelectMenuOption{Value: codes[j], Label: label, Description: coins(int64(item.Price)) + " · " + left})
	}
	embed.Description = fmt.Sprintf("Restock <t:%d:R>", st.Next)
	if closed {
		embed.Color = 0xffc174
		embed.Description = "**Out of order** · " + embed.Description
		if st.Waiting || now.Unix() >= st.Next {
			embed.Description = "**Out of order** · Restock pending approval"
		}
		pick.Placeholder = "Purchases unavailable"
	} else if !available {
		pick.Placeholder = "All sold out"
		embed.Description += "\nThe pond is picked clean."
	} else if st.Modifier != nil {
		embed.Description += "\n**This week:** " + clean(st.Modifier.Name)
	}
	if closed || !available {
		pick.Disabled = true
		pick.Options = []discordgo.SelectMenuOption{{Label: pick.Placeholder, Value: "-"}}
	}
	return &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{embed}, Files: []*discordgo.File{pngFile("machine.png", img)},
		Components:      []discordgo.MessageComponent{row(pick), row(secondary("coins", "My coins"), secondary("help", "How to give"))},
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}, nil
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
		Name:  fmt.Sprintf("Ideas · %d %s read · %d distinct", total, unit, p.DistinctIdeas),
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
	case "approved":
		embed.Description = fmt.Sprintf("<@%s> approved the restock. **%d units** delivered to <#%s>.", st.ReviewedBy, quantity(st.Items), st.Settings.Channel)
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
				title = "Manual restock"
				embed.Title = title
				if p.Modifier != nil && st.NextModifier != nil {
					embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
						Name: "Edit the shelves to apply this prompt", Value: clean(st.NextModifier.Prompt),
					})
				}
			} else if p.Ideas != nil {
				embed.Fields = append(embed.Fields, ideaSummary(p))
			}
			if st.ReviewStatus == "invalid-order" {
				lines = append(lines, "Lilly's new order didn't pass the restock checks. The previous draft is still here.")
			} else if st.ReviewStatus == "failed" {
				lines = append(lines, "Lilly couldn't replace this proposal. The previous draft is still here.")
			}
			lines = append(lines, note)
			if p.Modifier != nil {
				lines = append(lines, "**Modifier:** "+clean(p.Modifier.Name)+" · This delivery only.")
			}
			normal := normalShelf(st)
			for j, item := range p.Items {
				price := coins(int64(item.Price))
				old := normal[j]
				if item.Name == old.Name && old.Price != item.Price {
					price = coins(int64(old.Price)) + " to " + price
				}
				line := fmt.Sprintf("**%s · %s** · %s · %d in stock", codes[j], clean(item.Name), price, item.Stock)
				base := item
				if p.Modifier != nil {
					base = p.Modifier.Base[j]
				}
				if item.Skipped {
					line = fmt.Sprintf("**%s · %s** · Skipped this week. Normally %d at %s.", codes[j], clean(item.Name), item.Stock, price)
				} else if base != item {
					line += fmt.Sprintf("\nNormally %s · %s · %d in stock", clean(base.Name), coins(int64(base.Price)), base.Stock)
				}
				if old.Name != "" && base.Name != old.Name {
					line += "\nReplaces " + clean(old.Name) + "."
				}
				if p.Reasons[j] != "" {
					line += "\n" + clean(p.Reasons[j])
				}
				lines = append(lines, line)
			}
			lines = append(lines, fmt.Sprintf("**%d units** · Review all six prices before approval.", quantity(fill(*p))))
			embed.Description = strings.Join(lines, "\n\n")
			buttons = append(buttons, button("review:"+st.ReviewKey, "Review restock", discordgo.PrimaryButton))
		} else {
			embed.Color = 0xffc174
			switch st.ReviewStatus {
			case "rejected":
				embed.Description = "Proposal rejected. "
			case "invalidated":
				embed.Description = "Things or settings changed. Request a fresh proposal. "
			case "invalid-order":
				embed.Description = "Lilly couldn't submit a valid six-shelf order. Ask Lilly again or build one manually. "
			default:
				embed.Description = "Lilly couldn't finish the proposal. "
			}
			embed.Description += note
			buttons = append(buttons, secondary("manual:"+st.ReviewKey, "Build manually"))
		}
		buttons = append(buttons, secondary("retry:"+st.ReviewKey, "Ask Lilly again"))
		if st.Proposal != nil {
			buttons = append(buttons, button("reject:"+st.ReviewKey, "Reject", discordgo.DangerButton))
		}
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
			cur.Review = database.VendingMessage{Dirty: cur.ReviewStatus != "approved"}
		}
		return nil
	})
	if err != nil {
		m.cfg.Logger.Errorf("vending: queue replacement: %v", err)
		return
	}
	m.refresh()
}
