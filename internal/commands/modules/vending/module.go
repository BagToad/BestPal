// Package vending runs Lilly's Pad, the guild's shop for general things.
package vending

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/agentengine"
	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
	copilot "github.com/github/copilot-sdk/go"
)

const (
	prefix           = "vend:"
	panelTitle       = "🐸"
	closedPanelImage = "lillys-pad-unifont.png"
	green            = 0x82e1ac
)

type Module struct {
	cfg       *config.Config
	db        *database.DB
	session   *discordgo.Session
	now       func() time.Time
	ask       func(context.Context, string, []copilot.Tool) (string, error)
	publishMu sync.Mutex
	// Protected by publishMu. Loading a new season doesn't mean Discord
	// has accepted it, so track the last published attachment separately.
	panelFile string
	backdrop  *backdrop
	mu        sync.Mutex
	confirms  map[string]confirmation
	build     *proposalBuild

	// How many tokens the model accepts, or 0 if unknown.
	promptLimit func(context.Context) int
}

func New(deps *types.Dependencies, agent *agentengine.Agent) *Module {
	m := &Module{cfg: deps.Config, db: deps.DB, session: deps.Session, now: time.Now, confirms: make(map[string]confirmation)}
	if agent != nil {
		m.ask, m.promptLimit = agent.RequestDraft, agent.PromptLimit
	}
	return m
}

func (m *Module) ConfigActions() []config.Action {
	return []config.Action{{Category: config.CategoryVending, Label: "Manage machine", CustomID: prefix + "manage"}}
}

func (m *Module) Register(cmds map[string]*types.Command, _ *types.Dependencies) {
	guild := &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild}
	mod := int64(discordgo.PermissionBanMembers)
	cmds["vending"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{Name: "vending", Description: "Manage Lilly's Pad", Contexts: guild, DefaultMemberPermissions: &mod,
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "manage", Description: "Manage restock modifiers and vending machine settings"},
				{Type: discordgo.ApplicationCommandOptionSubCommand, Name: "propose", Description: "Start or resume the next restock (Administrator)"},
			}},
		HandlerFunc: m.handle,
	}
	cmds["vending-bonus"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{Name: "vending-bonus", Description: "Give a member bonus vending coins", Contexts: guild, DefaultMemberPermissions: &mod,
			Options: []*discordgo.ApplicationCommandOption{
				{Type: discordgo.ApplicationCommandOptionUser, Name: "user", Description: "Who gets the coins", Required: true},
				{Type: discordgo.ApplicationCommandOptionInteger, Name: "amount", Description: "Number of bonus coins", MinValue: new(1.0), Required: true},
				{Type: discordgo.ApplicationCommandOptionString, Name: "reason", Description: "Why (visible to admins)", Required: true, MaxLength: 100},
			}},
		HandlerFunc: m.handle,
	}
}

type data = discordgo.InteractionResponseData

func message(text string, rows ...discordgo.MessageComponent) *data {
	return &data{Content: text, Components: rows}
}
func row(items ...discordgo.MessageComponent) discordgo.ActionsRow {
	return discordgo.ActionsRow{Components: items}
}
func button(id, label string, style discordgo.ButtonStyle) discordgo.Button {
	return discordgo.Button{Label: label, Style: style, CustomID: prefix + id}
}
func secondary(id, label string) discordgo.Button {
	return button(id, label, discordgo.SecondaryButton)
}
func coins(n int64) string {
	if n == 1 {
		return "1 coin"
	}
	return fmt.Sprintf("%d coins", n)
}
func pngFile(name string, b []byte) *discordgo.File {
	return &discordgo.File{Name: name, ContentType: "image/png", Reader: bytes.NewReader(b)}
}
func clean(text string) string {
	return strings.NewReplacer("`", "'", "*", "\\*", "_", "\\_", "~", "\\~", "|", "\\|").Replace(text)
}

func (m *Module) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	m.handle(s, i)
}
func (m *Module) HandleModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	m.handle(s, i)
}

func interactionAction(i *discordgo.InteractionCreate) (string, string) {
	var id string
	switch i.Type {
	case discordgo.InteractionApplicationCommand:
		cmd := i.ApplicationCommandData()
		if cmd.Name == "vending-bonus" {
			return "bonus", ""
		}
		if cmd.Name == "vending" && len(cmd.Options) == 1 {
			return cmd.Options[0].Name, ""
		}
	case discordgo.InteractionMessageComponent:
		id = i.MessageComponentData().CustomID
	case discordgo.InteractionModalSubmit:
		id = i.ModalSubmitData().CustomID
	}
	if !strings.HasPrefix(id, prefix) {
		return "", ""
	}
	action, arg, _ := strings.Cut(strings.TrimPrefix(id, prefix), ":")
	return action, arg
}

func (m *Module) handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	action, arg := interactionAction(i)
	update := (i.Type == discordgo.InteractionMessageComponent || i.Type == discordgo.InteractionModalSubmit) &&
		i.Message != nil && i.Message.Flags&discordgo.MessageFlagsEphemeral != 0 && i.Message.Flags&discordgo.MessageFlagsIsComponentsV2 == 0
	opening := action == "next" || action == "propose"
	deferReply := opening || action == "save-channels" || action == "commit" || action == "approve"
	if deferReply {
		ack := &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredChannelMessageWithSource, Data: &data{Flags: discordgo.MessageFlagsEphemeral}}
		if update && opening {
			// A deferred component update shows no progress while Lilly works.
			ack = &discordgo.InteractionResponse{Type: discordgo.InteractionResponseUpdateMessage,
				Data: &data{Content: "Opening the restock...", Components: []discordgo.MessageComponent{}, Embeds: []*discordgo.MessageEmbed{}}}
		} else if update {
			ack = &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}
		}
		if err := s.InteractionRespond(i.Interaction, ack); err != nil {
			m.cfg.Logger.Errorf("vending: acknowledge: %v", err)
			return
		}
	}
	out, err := m.dispatch(i, action, arg)
	resetPicker := action == "pick" && err == nil && i.Type == discordgo.InteractionMessageComponent
	if err != nil {
		switch {
		case errors.Is(err, database.ErrVendingClosed):
			out = message("Out of order. You weren't charged.")
		case errors.Is(err, database.ErrVendingStale):
			out = message("That changed or expired. Please open it again. Nothing was applied.")
		case errors.Is(err, database.ErrSoldOut):
			out = message("Someone got there first. You weren't charged.")
		default:
			m.cfg.Logger.Errorf("vending: %s: %v", action, err)
			out = message("I couldn't finish that. Check the current state before trying again.")
		}
	}
	out.AllowedMentions = &discordgo.MessageAllowedMentions{}
	if (update || deferReply) && out.CustomID == "" {
		out.Attachments = &[]*discordgo.MessageAttachment{}
		if out.Components == nil {
			out.Components = []discordgo.MessageComponent{}
		}
		if out.Embeds == nil {
			out.Embeds = []*discordgo.MessageEmbed{}
		}
	}
	if deferReply {
		_, err = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &out.Content, Embeds: &out.Embeds,
			Components: &out.Components, Files: out.Files, Attachments: out.Attachments, AllowedMentions: out.AllowedMentions})
	} else {
		kind := discordgo.InteractionResponseChannelMessageWithSource
		if out.CustomID != "" {
			kind = discordgo.InteractionResponseModal
			out.AllowedMentions = nil
		} else if update {
			kind = discordgo.InteractionResponseUpdateMessage
		} else {
			out.Flags = discordgo.MessageFlagsEphemeral
		}
		err = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: kind, Data: out})
	}
	if err != nil {
		m.cfg.Logger.Errorf("vending: reply to %s: %v", action, err)
	}
	if resetPicker {
		if err := m.resetPicker(s, i, arg); err != nil {
			m.cfg.Logger.Errorf("vending: reset shelf menu: %v", err)
		}
	}
}

func administrator(i *discordgo.InteractionCreate) bool {
	return i.Member != nil && i.Member.Permissions&discordgo.PermissionAdministrator != 0
}

func (m *Module) dispatch(i *discordgo.InteractionCreate, action, arg string) (*data, error) {
	if i.GuildID == "" || i.GuildID != m.cfg.GetGamerPalsServerID() || i.Member == nil || i.Member.User == nil || i.Member.User.Bot {
		return message("Use Lilly's Pad in this server."), nil
	}
	if m.db == nil {
		return message("The machine's database is unavailable."), nil
	}
	switch action {
	case "commit", "cancel":
		return m.resolve(i, arg, action == "cancel")
	case "pick", "coins", "help":
		return m.player(i, action, arg)
	case "manage":
		if !utils.HasBanPermissions(i) {
			return message("You need Ban Members to manage Lilly's Pad."), nil
		}
		if !administrator(i) {
			return message("**Manage Lilly's Pad**\nAdd, edit or delete restock prompts for Lilly.",
				row(button("modifiers", "Modifiers", discordgo.PrimaryButton))), nil
		}
	case "modifiers", "mod-view", "mod-add", "mod-edit", "mod-save", "mod-delete":
		if !utils.HasBanPermissions(i) {
			return message("You need Ban Members to manage modifier prompts."), nil
		}
		return m.modifierLibrary(i, action, arg)
	case "bonus":
		if i.Type != discordgo.InteractionApplicationCommand || !utils.HasBanPermissions(i) {
			return message("You need Ban Members to grant bonus coins."), nil
		}
		return m.bonus(i)
	}
	if !administrator(i) {
		return message("You need Administrator for this action."), nil
	}
	st, err := m.db.Vending(i.GuildID)
	if err != nil {
		return nil, err
	}
	if i.Type == discordgo.InteractionModalSubmit {
		return m.submit(i, st, action, arg)
	}
	return m.admin(i, st, action, arg)
}

// Short-lived confirmations are bound to their original actor, channel and
// action. After a restart old buttons expire rather than repeating a write.
type confirmation struct {
	user, channel, permission string
	expires                   time.Time
	apply                     func() (*data, error)
}

func (m *Module) confirm(i *discordgo.InteractionCreate, permission, label string, out *data, apply func() (*data, error)) *data {
	key := rand.Text()
	ttl := 10 * time.Minute
	if permission == "buyer" {
		ttl = time.Minute
	}
	m.mu.Lock()
	m.confirms[key] = confirmation{i.Member.User.ID, i.ChannelID, permission, m.now().Add(ttl), apply}
	m.mu.Unlock()
	style := discordgo.SuccessButton
	switch label {
	case "Clear shelf", "Mark out of order", "Reject proposal", "Delete modifier":
		style = discordgo.DangerButton
	}
	out.Components = []discordgo.MessageComponent{row(button("commit:"+key, label, style), secondary("cancel:"+key, "Cancel"))}
	return out
}

func (m *Module) resolve(i *discordgo.InteractionCreate, key string, cancel bool) (*data, error) {
	m.mu.Lock()
	c, ok := m.confirms[key]
	if ok && c.user == i.Member.User.ID && c.channel == i.ChannelID {
		delete(m.confirms, key)
	} else {
		ok = false
	}
	m.mu.Unlock()
	if !ok || !m.now().Before(c.expires) {
		return nil, database.ErrVendingStale
	}
	if cancel {
		return message("Cancelled. Nothing changed."), nil
	}
	if (c.permission == "admin" && !administrator(i)) || (c.permission == "mod" && !utils.HasBanPermissions(i)) {
		return message("You no longer have permission to do that."), nil
	}
	return c.apply()
}

func (m *Module) player(i *discordgo.InteractionCreate, action, arg string) (*data, error) {
	st, err := m.db.Vending(i.GuildID)
	if err != nil {
		return nil, err
	}
	if !st.Configured() || i.Message == nil || i.Message.ID != st.Panel.ID || i.ChannelID != st.Settings.Channel {
		if st.Configured() && oldPost(i, st.Panel) {
			return m.dismissPost(i, false)
		}
		return message("Use the current Lilly's Pad panel."), nil
	}
	if action == "help" {
		return message("Use `/give` to offer a thing you own. Your friend has 10 minutes to accept."), nil
	}
	user := i.Member.User.ID
	w, err := m.db.VendingWallet(i.GuildID, user)
	if err != nil {
		return nil, err
	}
	if action == "coins" {
		icon, err := artwork.ReadFile("assets/coin.png")
		if err != nil {
			return nil, err
		}
		return &data{
			Embeds: []*discordgo.MessageEmbed{{
				Color:  green,
				Author: &discordgo.MessageEmbedAuthor{Name: coins(w.Total()), IconURL: "attachment://coin.png"},
			}},
			Files: []*discordgo.File{pngFile("coin.png", icon)},
		}, nil
	}
	if st.Closed(m.now()) {
		return nil, database.ErrVendingClosed
	}
	values := i.MessageComponentData().Values
	key, instance, _ := strings.Cut(arg, ":")
	if len(values) != 1 || key != st.SaleKey {
		return nil, database.ErrVendingStale
	}
	code, selected, _ := strings.Cut(values[0], ":")
	idx := slices.Index(codes[:], code)
	if idx < 0 || selected != instance {
		return nil, database.ErrVendingStale
	}
	item := st.Items[idx]
	if item.Skipped {
		return message(codes[idx] + " is unavailable this week."), nil
	}
	if item.Left == 0 {
		return message(codes[idx] + " is sold out."), nil
	}
	if price := int64(item.Price); w.Total() < price {
		return message(fmt.Sprintf("You're %s short. %s costs %s.", coins(price-w.Total()), codes[idx], coins(price))), nil
	}
	keys, err := keypad(idx)
	if err != nil {
		return nil, err
	}
	q := database.VendingQuote{ID: i.ID, Key: key, Guild: i.GuildID, User: user, Panel: st.Panel.ID, Slot: idx, Price: item.Price, Name: item.Name, Expires: m.now().Add(time.Minute).Unix()}
	out := &data{Embeds: []*discordgo.MessageEmbed{{
		Title: codes[idx] + " · " + clean(item.Name), Color: green,
		Description: fmt.Sprintf("%d left · %s\nBalance after purchase: **%s**", item.Left, coins(int64(q.Price)), coins(w.Total()-int64(q.Price))),
		Thumbnail:   &discordgo.MessageEmbedThumbnail{URL: "attachment://keypad.png"},
	}}, Files: []*discordgo.File{pngFile("keypad.png", keys)}}
	return m.confirm(i, "buyer", "Buy for "+coins(int64(q.Price)), out, func() (*data, error) {
		w, err := m.db.Vend(q, m.now())
		if errors.Is(err, database.ErrNotEnoughCoins) {
			return message("Not enough coins. You have " + coins(w.Total()) + "."), nil
		}
		if err != nil {
			return nil, err
		}
		m.refresh()
		return message(fmt.Sprintf("Clunk. Added **%s** to `/score`.\nPaid %s · %s left", clean(q.Name), coins(int64(q.Price)), coins(w.Total()))), nil
	}), nil
}
