package vending

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
)

func selectShelf(items database.VendingShelf, id, placeholder string) discordgo.SelectMenu {
	menu := discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: prefix + id, Placeholder: placeholder}
	for j, s := range items {
		name := s.Name
		if name == "" {
			name = "Empty"
		} else if s.Skipped {
			name = "Skipped · " + name
		}
		if len([]rune(name)) > 90 {
			name = string([]rune(name)[:89]) + "…"
		}
		menu.Options = append(menu.Options, discordgo.SelectMenuOption{Value: codes[j], Label: codes[j] + " · " + name})
	}
	return menu
}

func manager(st database.VendingMachine) *data {
	modifiers := secondary("modifiers", "Modifiers")
	if !st.Configured() {
		return message("**Set up Lilly's Pad**\nChoose a panel channel and a private review channel. No history is read unless you enable it.",
			row(button("channels", "Choose channels", discordgo.PrimaryButton), modifiers, secondary("settings", "Settings")))
	}
	state := "Open"
	if st.Waiting {
		state = "Out of order · Restock pending approval"
	}
	if st.Maintenance {
		if st.Waiting {
			state += " · Maintenance is on"
		} else {
			state = "Out of order · Maintenance is on"
		}
	}
	status := fmt.Sprintf("**Manage Lilly's Pad**\n%s in <#%s> · %d things left\nNext restock <t:%d:F> · Review in <#%s>", state, st.Settings.Channel, quantity(st.Items), st.Next, st.Settings.Admin)
	toggle := button("maintenance:"+st.EditKey, "Mark out of order", discordgo.DangerButton)
	if st.Maintenance {
		toggle = button("maintenance:"+st.EditKey, "End maintenance", discordgo.SuccessButton)
	}
	actions := []discordgo.MessageComponent{button("next", "Next delivery", discordgo.PrimaryButton)}
	canStart := st.Proposal == nil && st.BuildingSince == 0
	if canStart {
		actions = append(actions, secondary("manual:"+st.ReviewKey, "Build manually"))
	}
	actions = append(actions, modifiers, secondary("wallets", "Wallets"), secondary("settings", "Settings"))
	out := message(status, row(selectShelf(st.Items, "live:"+st.EditKey, "Edit a live shelf")), row(actions...))
	if canStart {
		out.Components = append(out.Components, row(modifierMenu(st)))
	}
	out.Components = append(out.Components, row(secondary("repost", "Repost panel"), toggle))
	return out
}

func settings(st database.VendingMachine) *data {
	c := st.Settings
	text := fmt.Sprintf("**Lilly's Pad settings**\n%s %02d:%02d · %s\nWeekly allowance: %s · Regular cap: %s", c.Day, c.Hour, c.Minute, c.Zone, coins(c.Allowance), coins(c.RegularCap))
	text += "\nAutomatic modifiers: " + automaticStatus(st)
	text += fmt.Sprintf("\nProposal timeout: %d min per attempt", c.ProposalTimeoutMinutes)
	text += "\nLilly's shelf limit: " + shelfLimitLabel(c.AutoStockLimit)
	text += "\nLilly can rotate one unpinned regular and order 2 to 6 of each thing. An unpinned shelf can skip a delivery."
	if st.Configured() {
		text += fmt.Sprintf("\nPanel: <#%s> · Review: <#%s>", c.Channel, c.Admin)
	}
	text += "\nIdeas:"
	if len(c.Ideas) == 0 {
		text += " off"
	}
	for _, channel := range c.Ideas {
		text += " <#" + channel + ">"
	}
	return message(text, row(secondary("channels", "Channels"), secondary("schedule", "Schedule"), secondary("economy", "Economy"), secondary("rules", "Restock rules")), row(secondary("manage", "Back")))
}

func (m *Module) admin(i *discordgo.InteractionCreate, st database.VendingMachine, action, arg string) (*data, error) {
	guild, user := i.GuildID, i.Member.User.ID
	switch action {
	case "manage":
		return manager(st), nil
	case "settings":
		return settings(st), nil
	case "channels", "schedule", "economy", "rules":
		return settingsForm(st, action), nil
	}
	if !st.Configured() {
		return manager(st), nil
	}
	if action == "review" || action == "retry" || action == "manual" || action == "reject" {
		if oldPost(i, st.Review) && (arg != st.ReviewKey || st.Review.ID != "") {
			return m.dismissPost(i, action == "reject")
		}
		if action == "reject" && arg != st.ReviewKey && i.Message != nil && i.Message.Flags&discordgo.MessageFlagsEphemeral != 0 {
			return message("Preview closed. The current restock hasn't changed."), nil
		}
	}
	if action == "next" || action == "propose" {
		st, err := m.advanceRestock(guild, st, m.now())
		if err != nil {
			return nil, err
		}
		if st.Proposal != nil && st.BuildingSince == 0 {
			return preview(st)
		}
		return m.request(guild, st)
	}
	if m.now().Unix() >= st.Next {
		go func() {
			if err := m.tick(); err != nil {
				m.cfg.Logger.Errorf("vending: due: %v", err)
			}
		}()
		return message("Restock is due. Open the manager again in a moment."), nil
	}
	switch action {
	case "maintenance":
		if st.EditKey != arg {
			return nil, database.ErrVendingStale
		}
		label := "Mark out of order"
		detail := "Stop sales now? Stock, prices and balances stay put. The weekly schedule keeps running."
		if st.Maintenance {
			label = "End maintenance"
			detail = "End maintenance? If a restock still needs approval, the machine will stay out of order."
		}
		return m.confirm(i, "admin", label, message(detail), func() (*data, error) {
			var state string
			err := m.change(guild, arg, func(cur *database.VendingMachine) error {
				cur.Maintenance = !cur.Maintenance
				if cur.Maintenance {
					state = "Out of order. Maintenance is on."
					cur.ExcludeSales = true
				} else if cur.Waiting {
					state = "Maintenance ended. Still out of order until restock approval."
				} else {
					state = "Maintenance ended. Sales are open."
				}
				cur.InvalidateQuotes()
				return nil
			})
			return message(state), err
		}), nil
	case "repost":
		return m.confirm(i, "admin", "Repost panel", message("Replace the panel without changing stock, prices, balances or maintenance?"), func() (*data, error) {
			panelErr, otherErr := m.publishMessages(true)
			if panelErr != nil {
				return nil, errors.Join(panelErr, otherErr)
			}
			if otherErr != nil {
				m.cfg.Logger.Errorf("vending: repost follow-up: %v", otherErr)
				return message("Panel reposted. I'll retry updating the other messages."), nil
			}
			return message("Panel reposted."), nil
		}), nil
	case "wallets":
		return message("**Wallets**", row(discordgo.SelectMenu{MenuType: discordgo.UserSelectMenu, CustomID: prefix + "wallet", Placeholder: "Choose a member"})), nil
	case "wallet", "history", "adjust":
		return m.walletAction(i, st, action, arg)
	case "live", "edit", "pin", "clear":
		return m.liveAction(i, st, action, arg)
	}
	var draftCode string
	if action == "draft" {
		arg, draftCode, _ = strings.Cut(arg, ":")
	}
	if arg != st.ReviewKey || st.BuildingSince != 0 {
		if action == "approve" || action == "force" || action == "review" || action == "retry" || action == "reject" {
			return message("The proposal changed."), nil
		}
		return nil, database.ErrVendingStale
	}
	switch action {
	case "queue":
		return m.queueModifier(i, st)
	case "manual":
		if st.Proposal != nil {
			return nil, database.ErrVendingStale
		}
		err := m.changeDraft(guild, arg, func(cur *database.VendingMachine) error {
			p := starter(*cur)
			cur.RetireReview()
			cur.Proposal = &p
			cur.ChangeReview("ready")
			return nil
		})
		if err != nil {
			return nil, err
		}
		return m.currentPreview(guild)
	case "retry":
		return m.askAgain(i, st), nil
	case "reject":
		if st.ReviewClosed() {
			return message("This proposal is already closed."), nil
		}
		return m.confirm(i, "admin", "Reject proposal", message("Discard this proposal? A due restock will stay out of order until another proposal is approved."), func() (*data, error) {
			err := m.changeDraft(guild, arg, func(cur *database.VendingMachine) error {
				cur.Proposal = nil
				cur.ChangeReview("rejected")
				return nil
			})
			return message("Proposal rejected. No stock or prices changed."), err
		}), nil
	}
	if st.Proposal == nil {
		return nil, database.ErrVendingStale
	}
	switch action {
	case "review":
		return preview(st)
	case "empty":
		j := selectedSlot(i)
		if j < 0 {
			return nil, database.ErrVendingStale
		}
		err := m.changeDraft(guild, arg, func(cur *database.VendingMachine) error {
			p := cur.Proposal
			if p == nil {
				return database.ErrVendingStale
			}
			// Unlike skipping a delivery, clearing removes the regular too.
			removed := p.Items[j]
			p.Items[j] = database.VendingItem{}
			p.Reasons[j], p.Additions[j] = "", nil
			if mod := p.Modifier; mod != nil {
				wasModified := removed != mod.Base[j]
				mod.Base[j] = database.VendingItem{}
				if wasModified && p.Items == mod.Base {
					p.Modifier = nil
				}
			}
			cur.ChangeReview("ready")
			return nil
		})
		if err != nil {
			return nil, err
		}
		return m.currentPreview(guild)
	case "approve", "force":
		force := action == "force"
		if !st.Waiting && !force {
			return message("This is a preview. Use Force restock to apply it early."), nil
		}
		if st.Waiting && force {
			return nil, database.ErrVendingStale
		}
		if err := validate(*st.Proposal, st.Settings); err != nil {
			return message("Can't approve: "+err.Error()+".", row(secondary("next", "Next delivery"))), nil
		}
		if !force {
			return m.deliver(guild, arg, user, false)
		}
		text := fmt.Sprintf("Replace the live stock and prices with this preview now?\nBalances and maintenance won't change. Next scheduled restock: <t:%d:F>.", st.Next)
		if mod := st.Proposal.Modifier; mod != nil {
			text += "\nModifier: **" + clean(mod.Name) + "**"
		}
		return m.confirm(i, "admin", "Restock now", message(text), func() (*data, error) {
			return m.deliver(guild, arg, user, true)
		}), nil
	case "draft":
		slot := slices.Index(codes[:], draftCode)
		if draftCode == "" {
			// An editor opened before the switch to buttons used a select menu.
			slot = selectedSlot(i)
		}
		if slot < 0 {
			return nil, database.ErrVendingStale
		}
		return shelfForm(st, slot, true), nil
	}
	return nil, database.ErrVendingStale
}

func (m *Module) deliver(guild, key, user string, force bool) (*data, error) {
	var maintenance bool
	err := m.updateDraft(guild, key, func(cur *database.VendingMachine) error {
		maintenance = cur.Maintenance
		return approve(cur, user, m.now(), force)
	})
	if errors.Is(err, database.ErrVendingStale) {
		return message("The proposal changed."), nil
	}
	if err != nil {
		return nil, err
	}
	panelErr, otherErr := m.publishMessages(false)
	if err := errors.Join(panelErr, otherErr); err != nil {
		m.cfg.Logger.Errorf("vending: publish approved restock: %v", err)
	}
	if panelErr != nil {
		return message("Restock approved. I couldn't update the panel. I'll retry."), nil
	}
	if maintenance {
		return message("Restocked. Still out of order until maintenance ends."), nil
	}
	return message("Restocked. Sales are open."), nil
}

func (m *Module) askAgain(i *discordgo.InteractionCreate, st database.VendingMachine) *data {
	return m.confirm(i, "admin", "Ask Lilly again", message("Ask Lilly for a fresh proposal? This replaces your edits if it succeeds."), func() (*data, error) {
		return m.request(i.GuildID, st)
	})
}

func (m *Module) request(guild string, st database.VendingMachine) (*data, error) {
	build, err := m.startProposal(guild, st.ReviewKey)
	if err != nil {
		if (st.Proposal == nil || st.BuildingSince != 0) && errors.Is(err, database.ErrVendingStale) {
			return m.currentPreview(guild)
		}
		return nil, err
	}
	<-build.done
	if build.err != nil {
		return nil, build.err
	}
	return m.currentPreview(guild)
}

func (m *Module) change(guild, key string, fn func(*database.VendingMachine) error) error {
	err := m.db.UpdateVending(guild, func(cur *database.VendingMachine) error {
		if cur.EditKey != key {
			return database.ErrVendingStale
		}
		if err := fn(cur); err != nil {
			return err
		}
		cur.EditKey = rand.Text()
		return nil
	})
	if err == nil {
		m.refresh()
	}
	return err
}

func (m *Module) changeDraft(guild, key string, fn func(*database.VendingMachine) error) error {
	err := m.updateDraft(guild, key, fn)
	if err == nil {
		m.refresh()
	}
	return err
}

func (m *Module) updateDraft(guild, key string, fn func(*database.VendingMachine) error) error {
	return m.db.UpdateVending(guild, func(cur *database.VendingMachine) error {
		if !cur.Configured() || cur.ReviewKey != key || cur.BuildingSince != 0 || m.now().Unix() >= cur.Next {
			return database.ErrVendingStale
		}
		return fn(cur)
	})
}

func (m *Module) currentPreview(guild string) (*data, error) {
	st, err := m.db.Vending(guild)
	if err != nil {
		return nil, err
	}
	if st.BuildingSince != 0 {
		return message("Lilly is preparing the restock for <#"+st.Settings.Admin+">.", row(secondary("next", "Open restock"))), nil
	}
	if st.Proposal == nil && st.ReviewFailed() {
		review := reviewMessage(st)
		return &data{Embeds: review.Embeds, Components: review.Components}, nil
	}
	return preview(st)
}

func preview(st database.VendingMachine) (*data, error) {
	if st.Proposal == nil {
		return nil, database.ErrVendingStale
	}
	card := reviewMessage(st).Embeds[0]
	view := fill(*st.Proposal)
	img, err := render(view, false)
	if err != nil {
		return nil, err
	}
	card.Image = &discordgo.MessageEmbedImage{URL: "attachment://preview.png"}
	suffix := ":" + st.ReviewKey
	deliver := button("force"+suffix, "Force restock", discordgo.PrimaryButton)
	if st.Waiting {
		deliver = button("approve"+suffix, "Approve restock", discordgo.SuccessButton)
	}
	// Closing a modal sends no interaction to reset its source menu. Buttons
	// can reopen the same shelf without changing the draft or its review key.
	editRow := func(slots []string) discordgo.ActionsRow {
		var buttons []discordgo.MessageComponent
		for _, code := range slots {
			buttons = append(buttons, secondary("draft"+suffix+":"+code, "Edit "+code))
		}
		return row(buttons...)
	}
	return &data{Embeds: []*discordgo.MessageEmbed{card}, Files: []*discordgo.File{pngFile("preview.png", img)},
		Components: []discordgo.MessageComponent{editRow(codes[:3]), editRow(codes[3:]),
			row(selectShelf(view, "empty"+suffix, "Empty a shelf")), row(modifierMenu(st)),
			row(deliver, secondary("retry"+suffix, "Ask Lilly again"), button("reject"+suffix, "Reject", discordgo.DangerButton))}}, nil
}

func selectedSlot(i *discordgo.InteractionCreate) int {
	v := i.MessageComponentData().Values
	if len(v) != 1 {
		return -1
	}
	return slices.Index(codes[:], v[0])
}

func (m *Module) liveAction(i *discordgo.InteractionCreate, st database.VendingMachine, action, arg string) (*data, error) {
	key, code, _ := strings.Cut(arg, ":")
	j := slices.Index(codes[:], code)
	if action == "live" {
		j = selectedSlot(i)
	}
	if j < 0 || key != st.EditKey {
		return nil, database.ErrVendingStale
	}
	s := st.Items[j]
	if s.Name == "" {
		return message("Add a new thing through the next delivery.", row(secondary("next", "Next delivery"))), nil
	}
	label := codes[j] + " · " + clean(s.Name)
	switch action {
	case "live":
		pin := "Pin"
		if s.Pinned {
			pin = "Unpin"
		}
		suffix := ":" + key + ":" + codes[j]
		return message(fmt.Sprintf("**%s**\n%d left · %s until restock · %s\nNormal stock: %d", label, s.Left, coins(int64(s.Price)), s.Color, normalShelf(st)[j].Stock),
			row(button("edit"+suffix, "Edit stock", discordgo.PrimaryButton), secondary("pin"+suffix, pin), button("clear"+suffix, "Clear", discordgo.DangerButton), secondary("next", "Next delivery"))), nil
	case "edit":
		return shelfForm(st, j, false), nil
	case "pin":
		if limit := st.Settings.AutoStockLimit; !s.Pinned && limit > 0 && pinnedCount(st.Items) >= limit {
			return message("Pinned shelves count toward Lilly's shelf limit. Unpin another shelf or raise the limit in Restock rules."), nil
		}
		err := m.change(i.GuildID, key, func(cur *database.VendingMachine) error {
			cur.Items[j].Pinned = !s.Pinned
			cur.InvalidateReview()
			return nil
		})
		return message(fmt.Sprintf("%s · Pinned: %t. Request a fresh proposal if one was pending.", label, !s.Pinned)), err
	case "clear":
		return m.confirm(i, "admin", "Clear shelf", message("Clear **"+label+"**? Nobody loses a thing they own."), func() (*data, error) {
			return m.saveLive(i.GuildID, key, j, 0, s.Color)
		}), nil
	}
	return nil, database.ErrVendingStale
}

func (m *Module) saveLive(guild, key string, j, n int, color string) (*data, error) {
	err := m.change(guild, key, func(st *database.VendingMachine) error {
		if st.Items[j].Left != n {
			st.ExcludeSales = true
		}
		if n > 0 {
			st.Items[j].Skipped = false
		}
		st.Items[j].Left = n
		st.Items[j].Color = color
		st.InvalidateQuotes()
		return nil
	})
	return message(fmt.Sprintf("Updated %s. %d left.", codes[j], n)), err
}

func (m *Module) walletAction(i *discordgo.InteractionCreate, st database.VendingMachine, action, user string) (*data, error) {
	if action == "wallet" {
		v := i.MessageComponentData()
		if len(v.Values) != 1 {
			return nil, database.ErrVendingStale
		}
		user = v.Values[0]
		if u := v.Resolved.Users[user]; u == nil || u.Bot || v.Resolved.Members[user] == nil {
			return message("Choose a member, not a bot."), nil
		}
	}
	w, err := m.db.VendingWallet(i.GuildID, user)
	if err != nil {
		return nil, err
	}
	switch action {
	case "wallet":
		return message(fmt.Sprintf("**<@%s> · Wallet**\n%d regular + %d bonus = **%s**", user, w.Regular, w.Bonus, coins(w.Total())),
			row(button("adjust:"+user, "Adjust balance", discordgo.PrimaryButton), secondary("history:"+user, "View history"))), nil
	case "history":
		history, err := m.db.WalletHistory(i.GuildID, user)
		if err != nil {
			return nil, err
		}
		lines := []string{"**Recent purchases and adjustments for <@" + user + ">**"}
		for _, e := range history {
			line := fmt.Sprintf("<t:%d:R> <@%s> · %d to %d · %s", e.Created, e.Actor, e.Before, e.After, clean(e.Reason))
			if len(strings.Join(lines, "\n"))+len(line) > 1900 {
				break
			}
			lines = append(lines, line)
		}
		if len(lines) == 1 {
			lines = append(lines, "No recent activity.")
		}
		return message(strings.Join(lines, "\n")), nil
	case "adjust":
		return form(fmt.Sprintf("correct:%s:%d:%d:%d", user, w.Regular, w.Bonus, st.Next), "Correct a wallet",
			field("regular", "Regular coins", w.Regular, 6), field("bonus", "Bonus coins", w.Bonus, 16), field("reason", "Reason", "", 100)), nil
	}
	return nil, database.ErrVendingStale
}

func (m *Module) bonus(i *discordgo.InteractionCreate) (*data, error) {
	cmd := i.ApplicationCommandData()
	if cmd.Resolved == nil || cmd.GetOption("user") == nil || cmd.GetOption("amount") == nil || cmd.GetOption("reason") == nil {
		return message("Choose a member, an amount and a reason."), nil
	}
	user := cmd.GetOption("user").UserValue(nil).ID
	if u := cmd.Resolved.Users[user]; u == nil || u.Bot || cmd.Resolved.Members[user] == nil {
		return message("Choose a member, not a bot."), nil
	}
	st, err := m.db.Vending(i.GuildID)
	if err != nil {
		return nil, err
	}
	if !st.Settings.Bonuses || !st.Configured() {
		return message("Moderator bonuses are off."), nil
	}
	w, err := m.db.VendingWallet(i.GuildID, user)
	if err != nil {
		return nil, err
	}
	amount := cmd.GetOption("amount").IntValue()
	if amount <= 0 || amount > maxCoins-w.Total() {
		return message("That amount is outside the supported range."), nil
	}
	after := w
	after.Bonus += amount
	return m.walletConfirmation(i, st, user, w, after, cmd.GetOption("reason").StringValue(), true)
}

const maxCoins = 1<<53 - 1

func (m *Module) walletConfirmation(i *discordgo.InteractionCreate, st database.VendingMachine, user string, before, after database.Wallet, reason string, bonus bool) (*data, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || !safeText(reason) {
		return message("Enter a short reason without links or mentions."), nil
	}
	role, label := "admin", "Apply correction"
	if bonus {
		role, label = "mod", "Grant "+coins(after.Bonus-before.Bonus)
	}
	note := fmt.Sprintf("<@%s> · %s to **%s**\nReason: %s", user, coins(before.Total()), coins(after.Total()), clean(reason))
	guild, actor, id := i.GuildID, i.Member.User.ID, i.ID
	if _, err := strconv.ParseUint(user, 10, 64); err != nil {
		return nil, database.ErrVendingStale
	}
	return m.confirm(i, role, label, message(note), func() (*data, error) {
		member, err := m.session.GuildMember(guild, user)
		if err != nil || member == nil || member.User == nil || member.User.Bot {
			if err != nil {
				m.cfg.Logger.Warnf("vending: verify wallet member: %v", err)
			}
			return message("Couldn't verify that member. No coins changed."), nil
		}
		if err := m.checkChannel(guild, st.Settings.Admin, "review"); err != nil {
			m.cfg.Logger.Warnf("vending: verify wallet log: %v", err)
			return message("Check the private admin channel. No coins changed."), nil
		}
		e := database.WalletEntry{ID: id, Guild: guild, User: user, Actor: actor, Reason: reason, Created: m.now().Unix()}
		if err := m.db.AdjustWallet(e, before, after, bonus, st.Next); err != nil {
			return nil, err
		}
		_, err = m.session.ChannelMessageSendComplex(st.Settings.Admin, &discordgo.MessageSend{Content: "**Wallet updated by <@" + actor + ">**\n" + note, AllowedMentions: &discordgo.MessageAllowedMentions{}})
		if err != nil {
			m.cfg.Logger.Errorf("vending: wallet audit: %v", err)
			return message("Balance saved, but I couldn't post to the admin log. Don't repeat the change."), nil
		}
		return message("Wallet updated. " + note), nil
	}), nil
}
