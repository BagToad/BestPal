package vending

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gamerpal/internal/commands/modules/msgsearch"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

// A Discord send can succeed without its ID reaching the database. Overlap
// successful scans by an hour to allow for Discord's search indexing delay.
func (m *Module) auditControls() error {
	if m.session == nil || m.db == nil {
		return nil
	}
	guild := m.cfg.GetGamerPalsServerID()
	st, err := m.db.Vending(guild)
	if err != nil || !st.Configured() {
		return err
	}
	started := m.now().Unix()
	var since time.Time
	if st.LastControlAudit != 0 {
		since = time.Unix(st.LastControlAudit, 0).Add(-time.Hour)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var candidates []database.VendingMessage
	for _, channel := range []string{st.Settings.Admin, st.Settings.Channel} {
		posts, err := msgsearch.BotControlPosts(ctx, m.session, guild, channel, since)
		if err != nil {
			return err
		}
		for _, msg := range posts {
			if len(vendingControls(msg)) > 0 {
				candidates = append(candidates, database.VendingMessage{Channel: channel, ID: msg.ID})
			}
		}
	}

	// A new post could have gone out during the search. Wait until its ID is
	// bound and check the current IDs, not the ones at the start of the scan.
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	queued := 0
	err = m.db.UpdateVending(guild, func(cur *database.VendingMachine) error {
		if cur.Settings.Channel != st.Settings.Channel || cur.Settings.Admin != st.Settings.Admin {
			return database.ErrVendingStale
		}
		for _, post := range candidates {
			if post.ID != cur.Panel.ID && post.ID != cur.Review.ID {
				cur.RetireMessage(post, "superseded")
				queued++
			}
		}
		cur.LastControlAudit = max(cur.LastControlAudit, started)
		return nil
	})
	if err != nil {
		return err
	}
	if queued > 0 {
		m.cfg.Logger.Infof("vending: queued %d obsolete posts for button cleanup", queued)
	}
	return m.retirePosts(guild)
}

func reviewNeedsRefresh(st database.VendingMachine, msg *discordgo.Message) bool {
	if st.ReviewClosed() {
		return len(msg.Components) > 0
	}
	return len(msg.Embeds) != 1 || msg.Embeds[0].Description != reviewMessage(st).Embeds[0].Description ||
		!slices.Contains(vendingControls(msg), prefix+"reject:"+st.ReviewKey)
}

func vendingControls(msg *discordgo.Message) []string {
	var ids []string
	for _, component := range msg.Components {
		r, ok := component.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, child := range r.Components {
			switch c := child.(type) {
			case *discordgo.Button:
				if strings.HasPrefix(c.CustomID, prefix+"review:") || strings.HasPrefix(c.CustomID, prefix+"retry:") ||
					strings.HasPrefix(c.CustomID, prefix+"reject:") || strings.HasPrefix(c.CustomID, prefix+"manual:") {
					ids = append(ids, c.CustomID)
				}
			case *discordgo.SelectMenu:
				if strings.HasPrefix(c.CustomID, prefix+"pick:") {
					ids = append(ids, c.CustomID)
				}
			}
		}
	}
	return ids
}

func oldPost(i *discordgo.InteractionCreate, current database.VendingMessage) bool {
	msg := i.Message
	return i.Type == discordgo.InteractionMessageComponent && msg != nil && msg.ID != "" && msg.ID != current.ID &&
		msg.Flags&discordgo.MessageFlagsEphemeral == 0 && msg.WebhookID == "" && msg.ChannelID == i.ChannelID &&
		(msg.GuildID == "" || msg.GuildID == i.GuildID) && msg.Author != nil && i.AppID != "" && msg.Author.ID == i.AppID &&
		len(vendingControls(msg)) > 0
}

func (m *Module) dismissPost(i *discordgo.InteractionCreate, reject bool) (*data, error) {
	status, text := "superseded", "This message is out of date."
	if reject {
		status, text = "rejected", "Old proposal rejected. The current restock hasn't changed."
	}
	err := m.db.UpdateVending(i.GuildID, func(st *database.VendingMachine) error {
		if i.Message.ID == st.Review.ID || i.Message.ID == st.Panel.ID {
			return database.ErrVendingStale
		}
		st.RetireMessage(database.VendingMessage{Channel: i.ChannelID, ID: i.Message.ID}, status)
		return nil
	})
	if err == nil {
		m.refresh()
	}
	return message(text), err
}

// Called with publishMu held. Only deliberate public panel reposts delete
// messages. Older reviews keep their history but lose their controls.
func (m *Module) retirePosts(guild string) error {
	st, err := m.db.Vending(guild)
	if err != nil || len(st.Retired) == 0 {
		return err
	}
	var done []string
	for id, post := range st.Retired {
		if id == st.Review.ID || id == st.Panel.ID {
			continue
		}
		var retireErr error
		if post.Status == "repost" {
			retireErr = m.session.ChannelMessageDelete(post.Channel, id)
		} else {
			edit := &discordgo.MessageEdit{Channel: post.Channel, ID: id, Components: &[]discordgo.MessageComponent{},
				AllowedMentions: &discordgo.MessageAllowedMentions{}}
			switch post.Status {
			case "rejected":
				edit.Embeds = &[]*discordgo.MessageEmbed{{Description: "Proposal rejected.", Color: green}}
			case "approved":
				edit.Embeds = &[]*discordgo.MessageEmbed{{Description: "Restock approved.", Color: green}}
			}
			_, retireErr = m.session.ChannelMessageEditComplex(edit)
		}
		var rest *discordgo.RESTError
		missingChannel := errors.As(retireErr, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeUnknownChannel
		if retireErr != nil && !missingMessage(retireErr) && !missingChannel {
			err = errors.Join(err, fmt.Errorf("retire vending post: %w", retireErr))
			continue
		}
		done = append(done, id)
	}
	if len(done) == 0 {
		return err
	}
	return errors.Join(err, m.db.UpdateVending(guild, func(cur *database.VendingMachine) error {
		for _, id := range done {
			if cur.Retired[id] == st.Retired[id] {
				delete(cur.Retired, id)
			}
		}
		return nil
	}))
}
