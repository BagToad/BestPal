package vending

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
)

// Leave time for the retry and final edit within Discord's 15-minute interaction window.
const maxProposalTimeoutMinutes = 7

func shelfLimitLabel(limit int) string {
	if limit == 0 {
		return "Auto"
	}
	return strconv.Itoa(limit)
}

func pinnedCount(items database.VendingShelf) int {
	count := 0
	for _, item := range items {
		if item.Pinned {
			count++
		}
	}
	return count
}

func form(id, title string, inputs ...discordgo.MessageComponent) *data {
	return &data{CustomID: prefix + id, Title: title, Components: inputs}
}

func field(id, label string, value any, length int) discordgo.Label {
	return discordgo.Label{Label: label, Component: discordgo.TextInput{CustomID: id, Style: discordgo.TextInputShort,
		Value: fmt.Sprint(value), MaxLength: length, Required: new(true)}}
}

func choice(id, label, selected string, options ...string) discordgo.Label {
	menu := discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: id, Required: new(true), MaxValues: 1}
	for _, option := range options {
		menu.Options = append(menu.Options, discordgo.SelectMenuOption{Value: option, Label: option, Default: option == selected})
	}
	return discordgo.Label{Label: label, Component: menu}
}

func enabled(id, label string, on bool) discordgo.Label {
	value := "Off"
	if on {
		value = "On"
	}
	return choice(id, label, value, "On", "Off")
}

func channelField(id, label string, channels ...string) discordgo.Label {
	menu := discordgo.SelectMenu{MenuType: discordgo.ChannelSelectMenu, CustomID: id, Required: new(true), MinValues: new(1), MaxValues: 1,
		ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText}}
	if id == "ideas" {
		menu.Required = new(false)
		menu.MinValues = new(0)
		menu.MaxValues = 5
	}
	for _, channel := range channels {
		if channel != "" {
			menu.DefaultValues = append(menu.DefaultValues, discordgo.SelectMenuDefaultValue{Type: discordgo.SelectMenuDefaultValueChannel, ID: channel})
		}
	}
	return discordgo.Label{Label: label, Component: menu}
}

func settingsForm(st database.VendingMachine, action string) *data {
	c := st.Settings
	id := "save-" + action + ":" + st.EditKey
	switch action {
	case "channels":
		ideas := channelField("ideas", "Public chats for ideas (optional)", c.Ideas...)
		ideas.Description = "Leave empty for no history. Notify members before enabling."
		return form(id, "Machine channels", channelField("panel", "Panel channel", c.Channel), channelField("admin", "Private admin channel", c.Admin), ideas)
	case "schedule":
		var days []string
		for d := time.Sunday; d <= time.Saturday; d++ {
			days = append(days, d.String())
		}
		return form(id, "Weekly restock", choice("day", "Day", c.Day.String(), days...),
			field("time", "Time (HH:MM)", fmt.Sprintf("%02d:%02d", c.Hour, c.Minute), 5), field("zone", "Time zone", c.Zone, 60))
	case "economy":
		return form(id, "Weekly coin rules", field("allowance", "Coins added each week", c.Allowance, 6),
			field("cap", "Maximum regular coins held", c.RegularCap, 6), enabled("bonuses", "Moderator bonuses", c.Bonuses))
	case "rules":
		return form(id, "Restock rules",
			enabled("automatic", "Automatic modifiers", c.AutoModifiers),
			field("cooldown", "Weeks between automatic modifiers", c.Cooldown, 2),
			field("timeout", fmt.Sprintf("Proposal timeout (1 to %d min per attempt)", maxProposalTimeoutMinutes), c.ProposalTimeoutMinutes, 1),
			choice("shelves", "Lilly's shelf limit (includes pins)", shelfLimitLabel(c.AutoStockLimit), "Auto", "1", "2", "3", "4", "5", "6"))
	}
	return message("Unknown setting.")
}

func shelfForm(st database.VendingMachine, j int, draft bool) *data {
	// Discord can restore unsaved input by custom ID, including the colour
	// select. Give each opening its own form and fields, not a new edit key.
	instance := ":" + rand.Text()
	s := st.Items[j]
	id := "save-live:" + st.EditKey + ":" + codes[j] + instance
	if draft {
		s = st.Proposal.Items[j]
		if s.Name == "" {
			s = database.VendingItem{Price: 1, Stock: 4, Color: colours[j]}
		}
		id = "save-draft:" + st.ReviewKey + ":" + codes[j] + instance
		stock := "Normal stock (2 to 6)"
		if st.Proposal.Modifier != nil {
			stock = "Stock this week (2 to 6)"
		}
		if regular := normalShelf(st)[j]; regular.Name != "" && !regular.Pinned {
			stock = "Stock (2 to 6, or 0 to skip this delivery)"
		}
		if s.Skipped {
			s.Stock = 0
		}
		return form(id, "Next restock · "+codes[j], field("name"+instance, "Thing", s.Name, 100),
			field("price"+instance, "Price at restock (1 to 3 coins)", s.Price, 1), field("stock"+instance, stock, s.Stock, 1),
			choice("colour"+instance, "Shelf colour", s.Color, colours...))
	}
	return form(id, "Live shelf · "+codes[j], field("stock"+instance, "Quantity left (0 to 6)", s.Left, 1),
		choice("colour"+instance, "Shelf colour", s.Color, colours...))
}

type answers map[string][]string

func valuesOf(i *discordgo.InteractionCreate) answers {
	out := answers{}
	for _, c := range i.ModalSubmitData().Components {
		if label, ok := c.(*discordgo.Label); ok {
			c = label.Component
		}
		switch v := c.(type) {
		case *discordgo.TextInput:
			out[v.CustomID] = []string{strings.TrimSpace(v.Value)}
		case *discordgo.SelectMenu:
			out[v.CustomID] = v.Values
		}
	}
	return out
}

func (a answers) one(key string) string {
	if len(a[key]) != 1 {
		return ""
	}
	return a[key][0]
}
func (a answers) number(key string, max int64) (int64, bool) {
	n, err := strconv.ParseInt(a.one(key), 10, 64)
	return n, err == nil && n >= 0 && n <= max
}

func (m *Module) submit(i *discordgo.InteractionCreate, st database.VendingMachine, action, arg string) (*data, error) {
	v := valuesOf(i)
	switch action {
	case "correct":
		parts := strings.Split(arg, ":")
		if len(parts) != 4 {
			return nil, database.ErrVendingStale
		}
		before, err := m.db.VendingWallet(i.GuildID, parts[0])
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%s:%d:%d:%d", parts[0], before.Regular, before.Bonus, st.Next) != arg {
			return nil, database.ErrVendingStale
		}
		regular, ok := v.number("regular", st.Settings.RegularCap)
		bonus, valid := v.number("bonus", maxCoins-regular)
		if !ok || !valid {
			return message("Use non-negative balances within the regular coin cap."), nil
		}
		return m.walletConfirmation(i, st, parts[0], before, database.Wallet{Regular: regular, Bonus: bonus}, v.one("reason"), false)
	case "save-draft", "save-live":
		return m.submitShelf(i, st, action, arg, v)
	}
	if arg != st.EditKey {
		return nil, database.ErrVendingStale
	}
	c := st.Settings
	var details string
	switch action {
	case "save-channels":
		c.Channel, c.Admin, c.Ideas = v.one("panel"), v.one("admin"), v["ideas"]
		if c.Channel == "" || c.Admin == "" || c.Channel == c.Admin || len(c.Ideas) > 5 {
			return message("Choose different panel and admin text channels."), nil
		}
		if err := m.checkChannel(i.GuildID, c.Channel, "panel"); err != nil {
			m.cfg.Logger.Warnf("vending: panel channel: %v", err)
			return message("Choose an accessible panel text channel in this server."), nil
		}
		if err := m.checkChannel(i.GuildID, c.Admin, "review"); err != nil {
			m.cfg.Logger.Warnf("vending: admin channel: %v", err)
			return message("Choose a private admin text channel the bot can access."), nil
		}
		details = fmt.Sprintf("Panel: <#%s>\nReview: <#%s>\nIdeas:", c.Channel, c.Admin)
		if len(c.Ideas) == 0 {
			details += " off"
		}
		for j, ch := range c.Ideas {
			if ch == c.Channel || ch == c.Admin || slices.Contains(c.Ideas[:j], ch) {
				return message("Choose separate public chat channels for ideas."), nil
			}
			if err := m.checkChannel(i.GuildID, ch, "ideas"); err != nil {
				m.cfg.Logger.Warnf("vending: chat channel: %v", err)
				return message("Only public text channels with visible history can supply ideas."), nil
			}
			details += " <#" + ch + ">"
		}
		if len(c.Ideas) > 0 {
			details += fmt.Sprintf("\nConfirm only after notifying members. Lilly reads up to %d messages from the past seven days per selected channel for each proposal.", ideaMessageLimit)
		}
	case "save-schedule":
		clock, err := time.Parse("15:04", v.one("time"))
		if err != nil {
			return message("Use 24-hour time, like 18:00."), nil
		}
		c.Hour, c.Minute = clock.Hour(), clock.Minute()
		c.Zone = v.one("zone")
		if _, err := time.LoadLocation(c.Zone); err != nil || c.Zone == "" || c.Zone == "Local" {
			return message("Use a time zone like America/Chicago or UTC."), nil
		}
		c.Day = time.Sunday
		for c.Day <= time.Saturday && c.Day.String() != v.one("day") {
			c.Day++
		}
		if c.Day > time.Saturday {
			return message("Choose a day of the week."), nil
		}
		details = "Weekly restock: " + c.Day.String() + " at " + v.one("time") + " " + c.Zone
	case "save-economy":
		allowance, ok := v.number("allowance", 999999)
		capacity, valid := v.number("cap", 999999)
		if !ok || !valid || allowance < 1 || capacity < allowance || !onOff(v.one("bonuses")) {
			return message("Use a positive weekly allowance and a regular cap at least as large."), nil
		}
		c.Allowance, c.RegularCap, c.Bonuses = allowance, capacity, v.one("bonuses") == "On"
		details = fmt.Sprintf("Weekly allowance: %s\nRegular cap: %s\nModerator bonuses: %s\nExisting coins are unchanged until the next weekly top-up.", coins(allowance), coins(capacity), v.one("bonuses"))
	case "save-rules":
		cooldown, valid := v.number("cooldown", 52)
		if !valid || !onOff(v.one("automatic")) {
			return message("Choose On or Off and a cooldown of 0 to 52 weeks."), nil
		}
		timeout, valid := v.number("timeout", maxProposalTimeoutMinutes)
		if !valid || timeout == 0 {
			return message(fmt.Sprintf("Use a proposal timeout of 1 to %d whole minutes per attempt.", maxProposalTimeoutMinutes)), nil
		}
		limit := 0
		if value := v.one("shelves"); value != "Auto" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > database.ShelfCount {
				return message("Choose Auto or a shelf limit from 1 to 6."), nil
			}
			if n < pinnedCount(st.Items) {
				return message("Lilly's shelf limit can't be lower than the number of pinned shelves."), nil
			}
			limit = n
		}
		c.AutoStockLimit = limit
		c.ProposalTimeoutMinutes = timeout
		c.Cooldown = int(cooldown)
		c.AutoModifiers = v.one("automatic") == "On"
		details = fmt.Sprintf("Proposal timeout: %d min per attempt\nLilly's shelf limit: %s\nAutomatic modifiers: %s. Cooldown: %d weeks.\nManual choices in Next delivery still apply.", timeout, shelfLimitLabel(limit), v.one("automatic"), cooldown)
	default:
		return nil, database.ErrVendingStale
	}
	if action == "save-schedule" || !st.Configured() {
		next, err := reschedule(c, m.now(), st.LastPay)
		if err != nil {
			return nil, err
		}
		details += fmt.Sprintf("\nNext scheduled restock: <t:%d:F>", next)
	}
	// A new timeout applies to future builds, not the current draft.
	discard := action != "save-rules" || c.AutoModifiers != st.Settings.AutoModifiers ||
		c.Cooldown != st.Settings.Cooldown || c.AutoStockLimit != st.Settings.AutoStockLimit
	if discard && (st.Proposal != nil || st.BuildingSince != 0) {
		details += "\nThis will discard the pending proposal."
	}
	guild := i.GuildID
	return m.confirm(i, "admin", "Save settings", message(details), func() (*data, error) {
		err := m.change(guild, arg, func(cur *database.VendingMachine) error {
			if st.ReviewKey != cur.ReviewKey || cur.Configured() && m.now().Unix() >= cur.Next {
				return database.ErrVendingStale
			}
			if (action == "save-schedule" || !cur.Configured()) && c.Channel != "" {
				next, err := reschedule(c, m.now(), cur.LastPay)
				if err != nil {
					return err
				}
				if !cur.Configured() {
					cur.Unspent = min(c.Allowance, c.RegularCap)
				}
				cur.Next = next
			}
			if c.Channel != cur.Settings.Channel || c.Admin != cur.Settings.Admin {
				cur.LastControlAudit = 0
			}
			cur.Settings = c
			if discard {
				cur.InvalidateReview()
			}
			if cur.ReviewKey == "" {
				cur.ReviewKey = rand.Text()
			}
			if action != "save-rules" {
				cur.InvalidateQuotes()
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		cur, err := m.db.Vending(guild)
		if err != nil {
			return nil, err
		}
		out := manager(cur)
		out.Content = "Settings saved.\n" + out.Content
		return out, nil
	}), nil
}

func onOff(v string) bool { return v == "On" || v == "Off" }

func (m *Module) submitShelf(i *discordgo.InteractionCreate, st database.VendingMachine, action, arg string, v answers) (*data, error) {
	key, code, _ := strings.Cut(arg, ":")
	code, instance, tagged := strings.Cut(code, ":")
	if tagged {
		instance = ":" + instance
	}
	j := slices.Index(codes[:], code)
	if j < 0 || !st.Configured() {
		return nil, database.ErrVendingStale
	}
	color := v.one("colour" + instance)
	n, ok := v.number("stock"+instance, 6)
	if !ok || !slices.Contains(colours, color) {
		return message("Choose a shelf colour and a quantity from 0 to 6."), nil
	}
	guild := i.GuildID
	if action == "save-live" {
		if st.EditKey != key || st.Items[j].Name == "" {
			return nil, database.ErrVendingStale
		}
		before := st.Items[j]
		st.Items[j].Left, st.Items[j].Color = int(n), color
		if n > 0 {
			st.Items[j].Skipped = false
		}
		img, err := render(st.Items, st.Closed(m.now()))
		if err != nil {
			return nil, err
		}
		out := message(fmt.Sprintf("**%s · %s** · %s\n%d to %d left · %s to %s. This delivery only.", code, clean(before.Name), coins(int64(before.Price)), before.Left, n, before.Color, color))
		out.Files = []*discordgo.File{pngFile("preview.png", img)}
		return m.confirm(i, "admin", "Apply live", out, func() (*data, error) { return m.saveLive(guild, key, j, int(n), color) }), nil
	}
	if st.Proposal == nil || key != st.ReviewKey {
		return nil, database.ErrVendingStale
	}
	price, valid := v.number("price"+instance, 3)
	if !valid || price < 1 || n == 1 {
		return message("Use 1 to 3 coins and 2 to 6 units."), nil
	}
	p := *st.Proposal
	before := p.Items[j]
	item := before
	item.Name = database.NormalizeScoreItemName(v.one("name" + instance))
	item.Stock, item.Price, item.Color = int(n), int(price), color
	item.Skipped = n == 0
	if !strings.EqualFold(item.Name, before.Name) {
		item.Pinned = false
		p.Additions[j] = nil
	}
	if n == 0 {
		regular := normalShelf(st)[j]
		if regular.Name == "" || regular.Pinned {
			return message("Only an existing, unpinned thing can skip a delivery."), nil
		}
		if item.Name != regular.Name || item.Price != regular.Price {
			return message(fmt.Sprintf("To skip %s, keep **%s** at %s.", code, clean(regular.Name), coins(int64(regular.Price)))), nil
		}
		item.Stock = regular.Stock
		p.Additions[j] = nil
	}
	// A cap change can leave several shelves needing repair. Check the whole
	// lineup at approval, not while the admin is fixing one shelf at a time.
	if err := validateItem(code, item, st.Settings); err != nil {
		return message(err.Error() + "."), nil
	}
	if p.Modifier != nil {
		effect := *p.Modifier
		base := &effect.Base[j]
		// A newly filled vacancy needs a regular underneath the weekly offer.
		if item.Skipped || base.Name == "" || (!p.Manual && before == *base) || (p.Manual && validateShelf(effect.Base, st.Settings) != nil) {
			*base = item
			base.Skipped = false
		}
		base.Pinned = item.Pinned
		p.Modifier = &effect
	}
	p.Items[j] = item
	p.Reasons[j] = "Edited by an admin."
	err := m.changeDraft(guild, key, func(cur *database.VendingMachine) error {
		cur.Proposal = &p
		cur.ChangeReview("ready")
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.currentPreview(guild)
}
