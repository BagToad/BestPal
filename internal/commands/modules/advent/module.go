package advent

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

// Component custom IDs. All start with "advent:" so the module handler routes
// them here.
const (
	openDoorID      = "advent:open"
	progressID      = "advent:progress"
	inventoryID     = "advent:inventory"
	tradeAcceptPfx  = "advent:trade:accept:"
	tradeDeclinePfx = "advent:trade:decline:"
	tradeCancelPfx  = "advent:trade:cancel:"
	tradeConfirmPfx = "advent:trade:confirm:"
	bonusClaimPfx   = "advent:bonus:"
)

const (
	festiveColor = 0xA81D2B
	day          = 24 * time.Hour
	doorGrace    = 48 * time.Hour
)

// discordOps wraps the Discord calls the module makes so tests can capture them.
type discordOps struct {
	Respond       func(s *discordgo.Session, i *discordgo.Interaction, resp *discordgo.InteractionResponse) error
	EditResponse  func(s *discordgo.Session, i *discordgo.Interaction, edit *discordgo.WebhookEdit) error
	GetResponse   func(s *discordgo.Session, i *discordgo.Interaction) (*discordgo.Message, error)
	SendMessage   func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) (*discordgo.Message, error)
	EditMessage   func(s *discordgo.Session, edit *discordgo.MessageEdit) error
	DeleteMessage func(s *discordgo.Session, channelID, messageID string) error
	GuildMembers  func(s *discordgo.Session, guildID, after string, limit int) ([]*discordgo.Member, error)
}

func defaultDiscordOps() discordOps {
	return discordOps{
		Respond: func(s *discordgo.Session, i *discordgo.Interaction, resp *discordgo.InteractionResponse) error {
			return s.InteractionRespond(i, resp)
		},
		EditResponse: func(s *discordgo.Session, i *discordgo.Interaction, edit *discordgo.WebhookEdit) error {
			_, err := s.InteractionResponseEdit(i, edit)
			return err
		},
		GetResponse: func(s *discordgo.Session, i *discordgo.Interaction) (*discordgo.Message, error) {
			return s.InteractionResponse(i)
		},
		SendMessage: func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) (*discordgo.Message, error) {
			return s.ChannelMessageSendComplex(channelID, msg)
		},
		EditMessage: func(s *discordgo.Session, edit *discordgo.MessageEdit) error {
			_, err := s.ChannelMessageEditComplex(edit)
			return err
		},
		DeleteMessage: func(s *discordgo.Session, channelID, messageID string) error {
			return s.ChannelMessageDelete(channelID, messageID)
		},
		GuildMembers: func(s *discordgo.Session, guildID, after string, limit int) ([]*discordgo.Member, error) {
			return s.GuildMembers(guildID, after, limit)
		},
	}
}

// Module runs the GamerPals Advent Calendar: daily doors on a sticky panel,
// public trades, leaderboards and moderator tools. Items live in score_items
// under the configured collection so they stay visible through /score.
type Module struct {
	config    *config.Config
	store     *database.DB
	ops       discordOps
	session   *discordgo.Session
	service   *Service
	now       func() time.Time
	randN     func(n int) int
	randFloat func() float64

	// panelMu serializes activity log and panel edits/reposts.
	panelMu sync.Mutex
	// dirty marks the panel image stale; lastUpload throttles re-renders.
	dirty      bool
	lastUpload time.Time
	// stalePanelChannel is where the last panel still sits after a failed
	// repost; the next refresh retries the repost and removes it from there.
	stalePanelChannel string
	// tradeMu serializes trade resolution so a card is only updated once.
	tradeMu sync.Mutex
	// wizMu guards drafts, the in-progress /trade forms.
	wizMu  sync.Mutex
	drafts map[string]*tradeDraft
}

// New creates the advent module.
func New(deps *types.Dependencies) *Module {
	m := &Module{
		config:    deps.Config,
		store:     deps.DB,
		ops:       defaultDiscordOps(),
		session:   deps.Session,
		now:       time.Now,
		randN:     rand.IntN,
		randFloat: rand.Float64,
	}
	m.service = &Service{m: m}
	return m
}

// Service returns the scheduler service.
func (m *Module) Service() types.ModuleService { return m.service }

// Schedule
// -----

type phase = CalendarPhase

// schedule is the calendar's timeline for one guild.
type schedule struct {
	day1     time.Time
	total    int
	freezeAt time.Time
}

// scheduleFor builds the timeline from config, shifted earlier by the debug
// day offset.
func scheduleFor(gc *config.GuildConfig, offsetDays int) schedule {
	start := gc.GetAdventStartDate()
	day1 := time.Date(start.Year(), start.Month(), start.Day()-offsetDays, gc.GetAdventResetHour(), 0, 0, 0, gc.GetAdventResetLocation())
	sc := schedule{day1: day1, total: gc.GetAdventTotalDays()}
	sc.freezeAt = sc.dayStart(sc.total + 1).Add(time.Duration(gc.GetAdventPostTradeHours()) * time.Hour)
	return sc
}

// day returns the calendar day at now: 0 before Day 1, and past total after
// the final day. Days roll over at the reset hour on local calendar dates, so
// a DST change doesn't shift later resets.
func (sc schedule) day(now time.Time) int {
	if now.Before(sc.day1) {
		return 0
	}
	d := int(now.Sub(sc.day1)/day) + 1
	for d > 1 && now.Before(sc.dayStart(d)) {
		d--
	}
	for !now.Before(sc.dayStart(d + 1)) {
		d++
	}
	return d
}

func (sc schedule) dayStart(d int) time.Time {
	return time.Date(sc.day1.Year(), sc.day1.Month(), sc.day1.Day()+d-1, sc.day1.Hour(), 0, 0, 0, sc.day1.Location())
}

func (sc schedule) phase(now time.Time) phase {
	switch d := sc.day(now); {
	case d == 0:
		return PhasePre
	case !now.Before(sc.freezeAt):
		return PhaseFrozen
	case d > sc.total:
		return PhaseWrapUp
	default:
		return PhaseActive
	}
}

// openDays lists the daily doors open at now in claim priority order,
// oldest first. Each door stays open for exactly doorGrace after it opens,
// even across a DST change.
func (sc schedule) openDays(now time.Time) []int {
	if sc.phase(now) == PhaseFrozen {
		return nil
	}
	today := sc.day(now)
	var out []int
	for d := max(1, today-2); d <= min(today, sc.total); d++ {
		if now.Before(sc.dayStart(d).Add(doorGrace)) {
			out = append(out, d)
		}
	}
	return out
}

// logDay is the activity log day at now: today, or the final day during
// wrap-up.
func (sc schedule) logDay(now time.Time) int {
	return min(sc.day(now), sc.total)
}

// nextDoorAt is when the next daily door opens, or zero after the last one.
func (sc schedule) nextDoorAt(now time.Time) time.Time {
	d := sc.day(now)
	if d >= sc.total {
		return time.Time{}
	}
	return sc.dayStart(d + 1)
}

func (m *Module) guildSchedule(guildID string) (*config.GuildConfig, database.AdventState, schedule, error) {
	gc := m.config.ForGuild(guildID)
	st, err := m.store.GetAdventState(guildID)
	if err != nil {
		return gc, st, schedule{}, err
	}
	return gc, st, scheduleFor(gc, st.DayOffset), nil
}

// Config
// -----

// ConfigSettings declares the calendar's per-guild settings.
func (m *Module) ConfigSettings() []config.Setting {
	return []config.Setting{
		{
			Key: config.KeyAdventEnabled, Category: config.CategoryAdvent, Label: "Enabled",
			Description: "Master switch: doors, trades, bonus claims, daily rollovers and panel updates.",
			Kind:        config.KindBool, Default: false,
		},
		{
			Key: config.KeyAdventChannelID, Category: config.CategoryAdvent, Label: "Calendar channel",
			Description: "Where the daily activity log and calendar panel live (run /advent-admin setup-panel after setting).",
			Kind:        config.KindChannel, TextChannelOnly: true,
		},
		{
			Key: config.KeyAdventStartDate, Category: config.CategoryAdvent, Label: "Start date",
			Description: "Day 1's date, YYYY-MM-DD.",
			Kind:        config.KindString, Default: config.AdventDefaultStartDate, Validate: config.ValidateDate,
		},
		{
			Key: config.KeyAdventTotalDays, Category: config.CategoryAdvent, Label: "Total days",
			Description: fmt.Sprintf("How many doors the calendar has (%d–%d).", config.AdventMinTotalDays, config.AdventMaxTotalDays),
			Kind:        config.KindInt, Default: config.AdventDefaultTotalDays,
			Validate: config.ValidateIntRange(config.AdventMinTotalDays, config.AdventMaxTotalDays),
		},
		{
			Key: config.KeyAdventResetTimezone, Category: config.CategoryAdvent, Label: "Reset timezone",
			Description: "IANA timezone doors reset in, e.g. UTC or America/Edmonton.",
			Kind:        config.KindString, Default: config.AdventDefaultTimezone, Validate: config.ValidateTimezone,
		},
		{
			Key: config.KeyAdventResetHour, Category: config.CategoryAdvent, Label: "Reset hour",
			Description: "Local hour (0–23) each new door opens.",
			Kind:        config.KindInt, Default: 0, Validate: config.ValidateIntRange(0, 23),
		},
		{
			Key: config.KeyAdventItemsPerDoor, Category: config.CategoryAdvent, Label: "Items per door",
			Description: fmt.Sprintf("Items in each pack, including the mystery slot (%d–%d).", config.AdventMinItemsPerDoor, config.AdventMaxItemsPerDoor),
			Kind:        config.KindInt, Default: config.AdventDefaultItemsPerDoor,
			Validate: config.ValidateIntRange(config.AdventMinItemsPerDoor, config.AdventMaxItemsPerDoor),
		},
		{
			Key: config.KeyAdventPostTradeHours, Category: config.CategoryAdvent, Label: "Wrap-up trading hours",
			Description: fmt.Sprintf("Hours trading and bonus doors stay open after the last day ends (0–%d).", config.AdventMaxPostTradeHours),
			Kind:        config.KindInt, Default: config.AdventDefaultPostTradeHours,
			Validate: config.ValidateIntRange(0, config.AdventMaxPostTradeHours),
		},
		{
			Key: config.KeyAdventCollectionName, Category: config.CategoryAdvent, Label: "Collection name",
			Description: "The /things collection soulbound duds are stored in. Set pieces are kept separately.",
			Kind:        config.KindString, Default: config.AdventDefaultCollection, Validate: config.ValidateCollectionName,
		},
	}
}

// Commands
// -----

// Register adds /advent, /advent-leaderboard, /trade, /advent-admin and
// /advent-export.
func (m *Module) Register(cmds map[string]*types.Command, deps *types.Dependencies) {
	guildOnly := &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild}
	var modPerms int64 = discordgo.PermissionBanMembers

	cmds["advent"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:        "advent",
			Description: "See your Advent Calendar collection",
			Contexts:    guildOnly,
			Options: []*discordgo.ApplicationCommandOption{{
				Type: discordgo.ApplicationCommandOptionBoolean, Name: "detailed",
				Description: "Show every item you hold, for planning trades",
			}},
		},
		HandlerFunc: m.handleCollection,
	}
	cmds["advent-leaderboard"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:        "advent-leaderboard",
			Description: "See the Advent Calendar standings",
			Contexts:    guildOnly,
		},
		HandlerFunc: m.handleLeaderboard,
	}
	cmds["trade"] = &types.Command{
		ApplicationCommand: tradeCommand(),
		HandlerFunc:        m.handleTrade,
	}
	cmds["advent-admin"] = &types.Command{
		ApplicationCommand: adminCommand(),
		HandlerFunc:        m.handleAdmin,
	}
	cmds["advent-export"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:                     "advent-export",
			Description:              "Export Advent Calendar standings as a CSV",
			DefaultMemberPermissions: &modPerms,
			Contexts:                 guildOnly,
		},
		HandlerFunc: m.handleExport,
	}
}

// HandleComponent routes "advent:" buttons.
func (m *Module) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	cid := i.MessageComponentData().CustomID
	switch {
	case cid == openDoorID:
		m.handleOpenDoor(s, i)
	case cid == progressID:
		m.showCollection(s, i, false)
	case cid == inventoryID:
		m.showCollection(s, i, true)
	case strings.HasPrefix(cid, wizardPfx):
		m.handleWizard(s, i, cid)
	case strings.HasPrefix(cid, "advent:trade:"):
		m.handleTradeButton(s, i, cid)
	case strings.HasPrefix(cid, bonusClaimPfx):
		m.handleBonusClaim(s, i, strings.TrimPrefix(cid, bonusClaimPfx))
	default:
		m.respondEphemeral(s, i, "❌ Unknown button.")
	}
}

// HandleAutocomplete serves /advent-admin item options.
func (m *Module) HandleAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()
	choices := []*discordgo.ApplicationCommandOptionChoice{}
	if m.store != nil {
		var names []string
		switch data.Name {
		case "advent-admin":
			opts := data.Options
			if len(opts) == 1 && opts[0].Type == discordgo.ApplicationCommandOptionSubCommand {
				opts = opts[0].Options
			}
			for _, o := range opts {
				if o.Focused && o.Name == "item" {
					q, _ := o.Value.(string)
					names = suggestCatalog(q)
				}
			}
		}
		for _, n := range names {
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: n, Value: n})
		}
	}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to respond to autocomplete: %v", err)
	}
}

// Door opening
// -----

func (m *Module) handleOpenDoor(s *discordgo.Session, i *discordgo.InteractionCreate) {
	userID := invokerID(i)
	if userID == "" {
		m.respondEphemeral(s, i, "❌ Couldn't tell who clicked.")
		return
	}
	gc, _, sc, err := m.guildSchedule(i.GuildID)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load state: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the calendar.")
		return
	}
	if !gc.GetAdventEnabled() {
		m.respondEphemeral(s, i, "⏸️ The Advent Calendar is paused right now.")
		return
	}
	now := m.now()
	switch sc.phase(now) {
	case PhasePre:
		m.respondEphemeral(s, i, fmt.Sprintf("🎁 Day 1 opens <t:%d:R> (<t:%d:f>).", sc.day1.Unix(), sc.day1.Unix()))
		return
	case PhaseFrozen:
		m.respondEphemeral(s, i, "🎄 The Advent Calendar has concluded. Thanks for playing!")
		return
	}

	res, roll, err := m.openDoor(i.GuildID, userID, gc, sc, now, sc.openDays(now))
	if err != nil {
		m.config.Logger.Errorf("advent: door open failed for %s: %v", userID, err)
		m.respondEphemeral(s, i, "❌ Failed to open the door. Please try again.")
		return
	}
	if res.Door.Kind == database.AdventDoorNone {
		if next := sc.nextDoorAt(now); !next.IsZero() {
			m.respondEphemeral(s, i, fmt.Sprintf("🔒 You've opened every door available. The next one opens <t:%d:R>.", next.Unix()))
		} else {
			m.respondEphemeral(s, i, fmt.Sprintf("🔒 You've opened every door. Trading stays open until <t:%d:f>.", sc.freezeAt.Unix()))
		}
		return
	}
	m.revealDoor(s, i, res, roll, sc.day(now))
}

// openDoor opens the first unopened door in days, else a queued bonus door.
func (m *Module) openDoor(guildID, userID string, gc *config.GuildConfig, sc schedule, now time.Time, days []int) (database.AdventOpenResult, Roll, error) {
	today := sc.day(now)
	perDoor := gc.GetAdventItemsPerDoor()
	var roll Roll
	res, err := m.store.OpenAdventDoor(database.AdventOpenRequest{
		GuildID: guildID, UserID: userID, Collection: gc.GetAdventCollectionName(),
		Days: days, AllowBonus: true, LogDay: sc.logDay(now), Now: now,
		Roll: func(door database.AdventDoor, before database.AdventHoldings) (database.AdventPack, error) {
			roll = rollPack(perDoor, m.randFloat, m.randN)
			pack := database.AdventPack{BonusDoor: roll.BonusDoor}
			for _, it := range roll.Items {
				pack.Items = append(pack.Items, it.Name)
			}
			after := applyItems(before, pack.Items, 1)
			pack.LogText = logLine(now, userID, door, today, roll, gains(setChanges(before, after)))
			return pack, nil
		},
	})
	return res, roll, err
}

// revealDoor sends the clicker their pack and refreshes the public log.
func (m *Module) revealDoor(s *discordgo.Session, i *discordgo.InteractionCreate, res database.AdventOpenResult, roll Roll, today int) {
	after := applyItems(res.Before, res.Pack.Items, 1)
	m.respondEphemeral(s, i, revealMessage(res, roll, today, res.Before, after))
	m.markDirty()
	m.refreshLog(s, i.GuildID)
}

// doorLabel names a door in the log, e.g. "**Day 11** *(catch-up)*".
func doorLabel(door database.AdventDoor, today int) string {
	if door.Kind == database.AdventDoorBonus {
		return "a **Bonus Door**"
	}
	label := fmt.Sprintf("**Day %d**", door.Day)
	if door.Day < today {
		label += " *(catch-up)*"
	}
	return label
}

// logLine is a door's public activity log line.
func logLine(now time.Time, userID string, door database.AdventDoor, today int, roll Roll, completed []SetChange) string {
	var colors []string
	var duds []string
	for _, it := range roll.Items {
		if it.Dud() {
			duds = append(duds, dudIcon+" *"+it.Name+"*")
		} else {
			colors = append(colors, it.Icon())
		}
	}
	parts := append([]string{strings.Join(colors, " ")}, duds...)
	if roll.BonusDoor {
		parts = append(parts, "🎁 **Bonus Door!**")
	}
	line := fmt.Sprintf("• <t:%d:t> <@%s> opened %s: %s", now.Unix(), userID, doorLabel(door, today), strings.Join(parts, " · "))
	for _, c := range completed {
		line += fmt.Sprintf(" 🎉 Completed %s!", c.Set.Label())
	}
	return line
}

// revealMessage is the clicker's private pack breakdown.
func revealMessage(res database.AdventOpenResult, roll Roll, today int, before, after Holdings) string {
	var b strings.Builder
	if res.Door.Kind == database.AdventDoorBonus {
		b.WriteString("🎁 You opened a **Bonus Door**!\n")
	} else {
		fmt.Fprintf(&b, "🎄 You opened %s!\n", doorLabel(res.Door, today))
	}
	for _, it := range roll.Items {
		b.WriteString("\n" + describeItem(it))
	}
	if roll.BonusDoor {
		b.WriteString("\n🎁 **Mystery Slot: Free Bonus Door!** Click **Open Door** again for a fresh pack.")
	}
	for _, c := range gains(setChanges(before, after)) {
		fmt.Fprintf(&b, "\n🎉 Completed %s (+%s)!", c.Set.Label(), pluralPts(c.PointDelta()))
	}
	fmt.Fprintf(&b, "\n\nYou now have **%s**.", pluralPts(scoreHoldings(after).Points))

	var ready []string
	for d, claimed := range res.Claimed {
		if !claimed {
			ready = append(ready, fmt.Sprintf("**Day %d**", d))
		}
	}
	sort.Strings(ready)
	if res.BonusDoorsAvailable > 0 {
		doors := "bonus door"
		if res.BonusDoorsAvailable > 1 {
			doors = "bonus doors"
		}
		ready = append(ready, fmt.Sprintf("%d %s", res.BonusDoorsAvailable, doors))
	}
	if len(ready) > 0 {
		fmt.Fprintf(&b, "\nYou also have %s ready. Click **Open Door** again!", strings.Join(ready, " and "))
	}
	return b.String()
}

// Collection & leaderboard
// -----

// standing is one player's live score.
type standing struct {
	UserID string
	Score  Score
	Rank   int
}

// standings scores every holder in the collection, ranked by points with
// shared ranks for ties. Players with no points are ranked after everyone
// else, sharing the last rank.
func (m *Module) standings(guildID, collection string) ([]standing, error) {
	all, err := m.store.AdventCollectionHoldings(guildID, collection)
	if err != nil {
		return nil, err
	}
	out := make([]standing, 0, len(all))
	for id, h := range all {
		out = append(out, standing{UserID: id, Score: scoreHoldings(h)})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Score.Points != out[b].Score.Points {
			return out[a].Score.Points > out[b].Score.Points
		}
		return out[a].UserID < out[b].UserID
	})
	for k := range out {
		if k == 0 || out[k].Score.Points != out[k-1].Score.Points {
			out[k].Rank = k + 1
		} else {
			out[k].Rank = out[k-1].Rank
		}
	}
	return out, nil
}

func (m *Module) handleCollection(s *discordgo.Session, i *discordgo.InteractionCreate) {
	detailed := false
	for _, o := range i.ApplicationCommandData().Options {
		if o.Name == "detailed" {
			detailed = o.BoolValue()
		}
	}
	m.showCollection(s, i, detailed)
}

// showCollection replies privately with /advent (or /advent detailed) output.
// The panel's My Progress and My Inventory buttons use it too.
func (m *Module) showCollection(s *discordgo.Session, i *discordgo.InteractionCreate, detailed bool) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	userID := invokerID(i)
	gc := m.config.ForGuild(i.GuildID)
	collection := gc.GetAdventCollectionName()
	h, err := m.store.AdventUserHoldings(i.GuildID, userID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load holdings: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the collection.")
		return
	}
	user, err := m.store.GetAdventUser(i.GuildID, userID)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load user: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the collection.")
		return
	}
	all, err := m.standings(i.GuildID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to rank: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the collection.")
		return
	}
	rank := 0
	for _, st := range all {
		if st.UserID == userID && st.Score.Points > 0 {
			rank = st.Rank
		}
	}
	embed := collectionEmbed(userID, h, user, rank)
	if detailed {
		embed = inventoryEmbed(userID, h)
	}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags:           discordgo.MessageFlagsEphemeral,
			Embeds:          []*discordgo.MessageEmbed{embed},
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to respond: %v", err)
	}
}

// maxFieldLen is Discord's embed field value limit.
const maxFieldLen = 1024

func truncateField(s string) string {
	if r := []rune(s); len(r) > maxFieldLen {
		return string(r[:maxFieldLen-1]) + "…"
	}
	return s
}

// missingUnique is how many different pieces of a set the holdings still
// need for their next completed copy.
func missingUnique(h Holdings, s *Set) int {
	n := completedCopies(h, s)
	missing := 0
	for _, name := range s.Items {
		if held(h, name) <= n {
			missing++
		}
	}
	return missing
}

// uncollectedMark fills the empty slots of a set's progress row.
const uncollectedMark = "🩶"

// progressHearts shows progress toward a set's next copy: one coloured heart
// per different piece held, grey for the rest, without saying which is which.
func progressHearts(h Holdings, s *Set) string {
	missing := missingUnique(h, s)
	return strings.Repeat(s.Color, len(s.Items)-missing) + strings.Repeat(uncollectedMark, missing)
}

// legendText is /advent's key: which colours are worth what.
func legendText() string {
	var b strings.Builder
	for _, tier := range []Tier{TierSmall, TierLarge, TierHighValue} {
		var colors []string
		pieces := 0
		for _, s := range sets {
			if s.Tier == tier {
				colors = append(colors, s.Color)
				pieces = len(s.Items) // every set in a tier has the same size
			}
		}
		mark := ""
		if tier == TierHighValue {
			mark = highValueMark
		}
		fmt.Fprintf(&b, "%s%s %d pieces · %s per set\n", strings.Join(colors, ""), mark, pieces, pluralPts(tier.Points()))
	}
	b.WriteString(uncollectedMark + " = uncollected\n")
	b.WriteString("A set needs one of each **different** piece in its colour; duplicates don't count.\n")
	b.WriteString(dudIcon + " Duds are soulbound trinkets: no points, no trades.")
	return b.String()
}

// collectionEmbed is /advent's per-colour progress. It shows how many
// different pieces each set still needs without naming them.
func collectionEmbed(userID string, h Holdings, user database.AdventUser, rank int) *discordgo.MessageEmbed {
	sc := scoreHoldings(h)
	rankText := "—"
	if rank > 0 {
		rankText = fmt.Sprintf("#%d", rank)
	}
	desc := fmt.Sprintf("<@%s>\n**%s** · Rank **%s** · **%d** sets · **%d** doors · %s **%d** duds",
		userID, pluralPts(sc.Points), rankText, sc.Sets, user.DoorsOpened, dudIcon, sc.Duds)
	if user.BonusDoorsAvailable > 0 {
		desc += fmt.Sprintf(" · 🎁 **%d** bonus ready", user.BonusDoorsAvailable)
	}
	var lines []string
	for _, s := range sets {
		line := s.Color
		if s.Tier == TierHighValue {
			line += highValueMark
		}
		line += " " + s.Name + ": " + progressHearts(h, s)
		lines = append(lines, line)
	}
	return &discordgo.MessageEmbed{
		Title:       "🎄 Holiday Collection",
		Description: desc,
		Color:       festiveColor,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Sets", Value: truncateField(strings.Join(lines, "\n"))},
			{Name: "Legend", Value: truncateField(legendText())},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: "Run /advent detailed: True to see every item you have."},
	}
}

// inventoryEmbed is /advent detailed: every item held, grouped by set, with
// how many copies of each set are completed.
func inventoryEmbed(userID string, h Holdings) *discordgo.MessageEmbed {
	sc := scoreHoldings(h)
	embed := &discordgo.MessageEmbed{
		Title:       "🎒 Holiday Inventory",
		Description: fmt.Sprintf("<@%s> · **%s** from **%d** completed sets", userID, pluralPts(sc.Points), sc.Sets),
		Color:       festiveColor,
	}
	var untouched []string
	for _, s := range sets {
		done := sc.Completed[s.ID]
		var lines []string
		for _, name := range s.Items {
			n := held(h, name)
			if n <= 0 {
				continue
			}
			lines = append(lines, fmt.Sprintf("%dx - %s", n, name))
		}
		label := s.Color
		if s.Tier == TierHighValue {
			label += highValueMark
		}
		if len(lines) == 0 {
			untouched = append(untouched, label)
			continue
		}
		title := fmt.Sprintf("%s %s · Sets completed: %d", label, s.Name, done)
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:  title,
			Value: truncateField(strings.Join(lines, "\n")),
		})
	}
	if len(untouched) > 0 {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:  "Not started",
			Value: strings.Join(untouched, " "),
		})
	}
	var duds []string
	for _, d := range dudItems {
		if n := held(h, d.Name); n > 0 {
			duds = append(duds, fmt.Sprintf("%dx - %s", n, d.Name))
		}
	}
	if len(duds) > 0 {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:  dudIcon + " Duds (soulbound)",
			Value: truncateField(strings.Join(duds, "\n")),
		})
	}
	return embed
}

const leaderboardSize = 10

// serverTotals are the panel/leaderboard footer stats.
type serverTotals struct {
	Doors, Sets, Trades int64
}

func (m *Module) totals(guildID string, all []standing) (serverTotals, error) {
	var t serverTotals
	users, err := m.store.ListAdventUsers(guildID)
	if err != nil {
		return t, err
	}
	for _, u := range users {
		t.Doors += u.DoorsOpened
	}
	for _, s := range all {
		t.Sets += s.Score.Sets
	}
	t.Trades, err = m.store.CountAcceptedAdventTrades(guildID)
	return t, err
}

func (m *Module) handleLeaderboard(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	all, err := m.standings(i.GuildID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load standings: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the leaderboard.")
		return
	}
	t, err := m.totals(i.GuildID, all)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load totals: %v", err)
		m.respondEphemeral(s, i, "❌ Failed to load the leaderboard.")
		return
	}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds:          []*discordgo.MessageEmbed{leaderboardEmbed(all, invokerID(i), t)},
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to respond: %v", err)
	}
}

func leaderboardEmbed(all []standing, callerID string, t serverTotals) *discordgo.MessageEmbed {
	var b strings.Builder
	shown := 0
	callerShown := false
	for _, st := range all {
		if st.Score.Points <= 0 || shown == leaderboardSize {
			break
		}
		fmt.Fprintf(&b, "%d\\. <@%s>\n", st.Rank, st.UserID)
		shown++
		callerShown = callerShown || st.UserID == callerID
	}
	if shown == 0 {
		b.WriteString("Nobody has completed a set yet.\n")
	}
	if !callerShown && shown > 0 {
		for _, st := range all {
			if st.UserID == callerID && st.Score.Points > 0 {
				fmt.Fprintf(&b, "…\n%d\\. <@%s>\n", st.Rank, st.UserID)
			}
		}
	}

	var top int64
	var leaders []string
	for _, st := range all {
		switch d := st.Score.Duds; {
		case d > top:
			top, leaders = d, []string{st.UserID}
		case d == top && d > 0:
			leaders = append(leaders, st.UserID)
		}
	}
	if top > 0 {
		sort.Strings(leaders)
		var names []string
		for k, id := range leaders {
			if k == 3 {
				names = append(names, "& more")
				break
			}
			names = append(names, "<@"+id+">")
		}
		noun := "duds"
		if top == 1 {
			noun = "dud"
		}
		fmt.Fprintf(&b, "\n"+dudIcon+" **Top Dud Collector:** %s (%d %s)", strings.Join(names, ", "), top, noun)
	}
	b.WriteString("\n\n🤫 *Points are secret until the event concludes.*")
	return &discordgo.MessageEmbed{
		Title:       "🏆 Advent Calendar Leaderboard",
		Description: b.String(),
		Color:       festiveColor,
		Footer: &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("Server Totals: %s Doors Opened | %s Sets Completed | %s Trades Made",
			formatInt(int(t.Doors)), formatInt(int(t.Sets)), formatInt(int(t.Trades)))},
	}
}

// Helpers
// -----

func invokerID(i *discordgo.InteractionCreate) string {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

func isMod(i *discordgo.InteractionCreate) bool {
	return i.Member != nil && i.Member.Permissions&(discordgo.PermissionBanMembers|discordgo.PermissionAdministrator) != 0
}

func isManager(i *discordgo.InteractionCreate) bool {
	return i.Member != nil && i.Member.Permissions&(discordgo.PermissionManageGuild|discordgo.PermissionAdministrator) != 0
}

func isAdmin(i *discordgo.InteractionCreate) bool {
	return i.Member != nil && i.Member.Permissions&discordgo.PermissionAdministrator != 0
}

func (m *Module) respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string, components ...discordgo.MessageComponent) {
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:         content,
			Flags:           discordgo.MessageFlagsEphemeral,
			Components:      components,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to respond: %v", err)
	}
}

func (m *Module) markDirty() {
	m.panelMu.Lock()
	m.dirty = true
	m.panelMu.Unlock()
}
