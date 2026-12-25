package score

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

type giftStore interface {
	DraftGift(database.Gift, time.Time) (database.Gift, error)
	Gift(string, string) (database.Gift, error)
	ActOnGift(string, string, string, string, string, string, time.Time) (database.Gift, error)
	BindGift(string, string) error
	ForgetGift(string) error
	ForgetDeletedGifts(string, string, []string) error
	ClosedGifts(time.Time) ([]database.Gift, error)
}

func (m *Module) Service() types.ModuleService { return m }
func (m *Module) HydrateServiceDiscordSession(s *discordgo.Session) error {
	m.session = s
	return nil
}
func (m *Module) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{"@every 1m": m.expireGifts}
}

func (m *Module) OnMessageDelete(_ *discordgo.Session, e *discordgo.MessageDelete) {
	if e == nil || e.Message == nil || (e.BeforeDelete != nil && e.BeforeDelete.Author != nil && !e.BeforeDelete.Author.Bot) {
		return
	}
	m.forgetDeletedGifts(e.GuildID, e.ChannelID, []string{e.ID})
}

func (m *Module) OnMessageDeleteBulk(_ *discordgo.Session, e *discordgo.MessageDeleteBulk) {
	if e != nil {
		m.forgetDeletedGifts(e.GuildID, e.ChannelID, e.Messages)
	}
}

func (m *Module) forgetDeletedGifts(guild, channel string, messages []string) {
	if m.store == nil || guild == "" || channel == "" {
		return
	}
	if err := m.store.ForgetDeletedGifts(guild, channel, messages); err != nil {
		m.config.Logger.Errorf("gift: remove deleted offers: %v", err)
	}
}

func (m *Module) expireGifts() error {
	if m.store == nil || m.session == nil {
		return nil
	}
	gifts, err := m.store.ClosedGifts(m.now())
	if err != nil {
		return err
	}
	for _, g := range gifts {
		err = errors.Join(err, m.finishGift(m.session, g))
	}
	return err
}

func giftButton(g database.Gift, action, label string, style discordgo.ButtonStyle) discordgo.Button {
	return discordgo.Button{CustomID: "gift:" + action + ":" + g.ID, Label: label, Style: style}
}

func giftNotice(err error) string {
	switch {
	case errors.Is(err, database.ErrGiftActor):
		return "That isn't your gift to manage."
	case errors.Is(err, database.ErrGiftPending):
		return "Withdraw your open offer before posting another."
	case errors.Is(err, database.ErrGiftHoldings):
		return "You don't have enough of that thing. Nothing was posted."
	case errors.Is(err, database.ErrGiftClosed):
		return "That offer has closed or expired."
	default:
		return "Couldn't update that gift. Check /score before trying again."
	}
}

func (m *Module) handleGive(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Member == nil || i.Member.User == nil || i.GuildID == "" || i.Member.User.Bot || m.store == nil || !botCanPost(s, i) {
		m.respondEphemeral(s, i, "I can't post a gift here.")
		return
	}
	data := i.ApplicationCommandData()
	g := database.Gift{ID: i.ID, GuildID: i.GuildID, ChannelID: i.ChannelID, Sender: i.Member.User.ID, Count: 1}
	for _, o := range data.Options {
		switch o.Name {
		case "user":
			g.Recipient = o.UserValue(nil).ID
		case "thing":
			g.Name = o.StringValue()
		case "count":
			g.Count = o.IntValue()
		}
	}
	if data.Resolved == nil || data.Resolved.Users[g.Recipient] == nil || data.Resolved.Users[g.Recipient].Bot ||
		data.Resolved.Members[g.Recipient] == nil || g.Recipient == g.Sender {
		m.respondEphemeral(s, i, "Pick another member of this server, not yourself or a bot.")
		return
	}
	g, err := m.store.DraftGift(g, m.now())
	if err != nil {
		if !errors.Is(err, database.ErrGiftHoldings) {
			m.config.Logger.Warnf("gift: draft: %v", err)
		}
		m.respondEphemeral(s, i, giftNotice(err))
		return
	}
	row := discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		giftButton(g, "post", "Post offer", discordgo.PrimaryButton), giftButton(g, "cancel", "Cancel", discordgo.SecondaryButton),
	}}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: &discordgo.MessageAllowedMentions{},
			Content:    fmt.Sprintf("Offer **%s** to <@%s> in <#%s>? They have 10 minutes to accept. Until then it stays yours.", formatThing(g.Name, g.Count), g.Recipient, g.ChannelID),
			Components: []discordgo.MessageComponent{row}},
	}); err != nil {
		m.config.Logger.Errorf("gift: confirm: %v", err)
	}
}

func (m *Module) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	action, id, ok := strings.Cut(strings.TrimPrefix(i.MessageComponentData().CustomID, "gift:"), ":")
	if !ok || m.store == nil || i.GuildID == "" || i.Member == nil || i.Member.User == nil || i.Member.User.Bot || i.Message == nil {
		m.respondEphemeral(s, i, "Invalid gift.")
		return
	}
	private := action == "post" || action == "cancel"
	ack := &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral}}
	if private {
		ack = &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}
	}
	if err := m.ops.Respond(s, i.Interaction, ack); err != nil {
		m.config.Logger.Errorf("gift: acknowledge: %v", err)
		return
	}
	respond := func(text string) {
		edit := &discordgo.WebhookEdit{Content: &text, AllowedMentions: &discordgo.MessageAllowedMentions{}}
		if private {
			edit.Components = &[]discordgo.MessageComponent{}
		}
		if err := m.ops.EditResponse(s, i.Interaction, edit); err != nil {
			m.config.Logger.Errorf("gift: reply: %v", err)
		}
	}
	actor := i.Member.User.ID
	if action == "post" || action == "accept" {
		g, err := m.store.Gift(i.GuildID, id)
		if err != nil {
			m.config.Logger.Warnf("gift: lookup: %v", err)
			respond(giftNotice(err))
			return
		}
		expect, other := g.Sender, g.Recipient
		if action == "accept" {
			expect, other = g.Recipient, g.Sender
		}
		if actor != expect || i.ChannelID != g.ChannelID {
			respond(giftNotice(database.ErrGiftActor))
			return
		}
		// Discord supplied the clicking member. Recheck the other one.
		member, err := m.ops.IsMember(s, g.GuildID, other)
		if err != nil {
			m.config.Logger.Errorf("gift: membership: %v", err)
			respond("I couldn't verify membership. Nothing moved.")
			return
		}
		if !member {
			respond("That member has left the server. Nothing moved.")
			return
		}
	}
	g, err := m.store.ActOnGift(i.GuildID, id, actor, i.ChannelID, i.Message.ID, action, m.now())
	if err != nil {
		m.config.Logger.Warnf("gift: %s: %v", action, err)
		respond(giftNotice(err))
		return
	}
	if action == "post" {
		buttons := discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			giftButton(g, "accept", "Accept", discordgo.SuccessButton), giftButton(g, "pass", "Pass", discordgo.SecondaryButton),
			giftButton(g, "withdraw", "Withdraw", discordgo.SecondaryButton),
		}}
		msg, err := m.ops.PostGift(s, g.ChannelID, &discordgo.MessageSend{
			Content:         fmt.Sprintf("<@%s> is offering <@%s> **%s**. Expires <t:%d:R>.", g.Sender, g.Recipient, formatThing(g.Name, g.Count), g.Expires),
			AllowedMentions: &discordgo.MessageAllowedMentions{Users: []string{g.Recipient}}, Components: []discordgo.MessageComponent{buttons},
		})
		if err == nil {
			err = m.store.BindGift(g.ID, msg.ID)
			if err != nil {
				err = errors.Join(err, s.ChannelMessageDelete(g.ChannelID, msg.ID))
			}
		}
		if err != nil {
			m.config.Logger.Errorf("gift: post: %v", errors.Join(err, m.store.ForgetGift(g.ID)))
			respond("Couldn't post the offer. Nothing moved.")
			return
		}
		respond("Offer posted.")
		return
	}
	text := giftResult(g)
	if err := m.finishGift(s, g); err != nil {
		m.config.Logger.Errorf("gift: close: %v", err)
		text += " I couldn't refresh the offer. I'll retry."
	}
	respond(text)
}

func giftResult(g database.Gift) string {
	switch g.Status {
	case "accepted":
		return fmt.Sprintf("<@%s> gave <@%s> **%s**.", g.Sender, g.Recipient, formatThing(g.Name, g.Count))
	case "expired":
		return "Time's up. Nothing changed hands."
	case "unavailable":
		return "That thing is no longer available. Nothing moved."
	case "cancelled":
		return "Gift cancelled."
	default:
		return "Offer closed. Nothing changed hands."
	}
}

func (m *Module) finishGift(s *discordgo.Session, g database.Gift) error {
	if g.MessageID != "" {
		text := giftResult(g)
		err := m.ops.EditGift(s, &discordgo.MessageEdit{Channel: g.ChannelID, ID: g.MessageID, Content: &text,
			Components: &[]discordgo.MessageComponent{}, AllowedMentions: &discordgo.MessageAllowedMentions{}})
		if err != nil {
			var rest *discordgo.RESTError
			if !errors.As(err, &rest) || rest.Message == nil || (rest.Message.Code != discordgo.ErrCodeUnknownMessage && rest.Message.Code != discordgo.ErrCodeUnknownChannel) {
				return err
			}
		}
	}
	return m.store.ForgetGift(g.ID)
}
