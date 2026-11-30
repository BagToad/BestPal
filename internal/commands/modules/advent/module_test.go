package advent

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gamerpal/internal/config"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capture struct {
	responses     []*discordgo.InteractionResponse
	sent          []*discordgo.MessageSend
	sentTo        []string
	edits         []*discordgo.MessageEdit
	deleted       []string
	nextID        int
	responseEdits []*discordgo.WebhookEdit
	members       []*discordgo.Member
}

// testNow is Day 5 at noon UTC with the default 2026-12-01 start.
var testNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func newTestModule(t *testing.T, kv map[string]any) (*Module, *capture, *database.DB) {
	t.Helper()
	db, err := database.NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	base := map[string]any{
		"gamerpals_server_id":     "guild1",
		config.KeyAdventEnabled:   true,
		config.KeyAdventChannelID: "advchan",
	}
	for k, v := range kv {
		base[k] = v
	}
	c := &capture{nextID: 1000}
	m := &Module{
		config:    config.NewMockConfig(base),
		store:     db,
		session:   &discordgo.Session{},
		now:       func() time.Time { return testNow },
		randN:     func(int) int { return 0 },
		randFloat: func() float64 { return 0.5 },
		ops: discordOps{
			Respond: func(_ *discordgo.Session, _ *discordgo.Interaction, resp *discordgo.InteractionResponse) error {
				c.responses = append(c.responses, resp)
				return nil
			},
			GetResponse: func(_ *discordgo.Session, _ *discordgo.Interaction) (*discordgo.Message, error) {
				c.nextID++
				return &discordgo.Message{ID: fmt.Sprint(c.nextID), ChannelID: "chan1"}, nil
			},
			SendMessage: func(_ *discordgo.Session, channelID string, msg *discordgo.MessageSend) (*discordgo.Message, error) {
				c.nextID++
				c.sent = append(c.sent, msg)
				c.sentTo = append(c.sentTo, channelID)
				return &discordgo.Message{ID: fmt.Sprint(c.nextID), ChannelID: channelID}, nil
			},
			EditMessage: func(_ *discordgo.Session, edit *discordgo.MessageEdit) error {
				c.edits = append(c.edits, edit)
				return nil
			},
			DeleteMessage: func(_ *discordgo.Session, _, messageID string) error {
				c.deleted = append(c.deleted, messageID)
				return nil
			},
			EditResponse: func(_ *discordgo.Session, _ *discordgo.Interaction, edit *discordgo.WebhookEdit) error {
				c.responseEdits = append(c.responseEdits, edit)
				return nil
			},
			GuildMembers: func(_ *discordgo.Session, _, after string, limit int) ([]*discordgo.Member, error) {
				var page []*discordgo.Member
				for _, mem := range c.members {
					if mem.User.ID > after && len(page) < limit {
						page = append(page, mem)
					}
				}
				return page, nil
			},
		},
	}
	m.service = &Service{m: m}
	return m, c, db
}

const modPerms = discordgo.PermissionBanMembers

func click(customID, userID string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent, GuildID: "guild1", ChannelID: "chan1",
		Member: &discordgo.Member{User: &discordgo.User{ID: userID}},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID},
	}}
}

// pick is a select-menu choice.
func pick(customID, userID string, values ...string) *discordgo.InteractionCreate {
	i := click(customID, userID)
	data := i.Data.(discordgo.MessageComponentInteractionData)
	data.Values = values
	i.Data = data
	return i
}

// componentText joins every text display in a components-v2 message.
func componentText(cs []discordgo.MessageComponent) string {
	var out []string
	for _, c := range cs {
		switch v := c.(type) {
		case discordgo.TextDisplay:
			out = append(out, v.Content)
		case discordgo.Container:
			out = append(out, componentText(v.Components))
		}
	}
	return strings.Join(out, "\n")
}

// findComponent finds a select or button by custom ID.
func findComponent(t *testing.T, cs []discordgo.MessageComponent, id string) discordgo.MessageComponent {
	t.Helper()
	for _, c := range cs {
		if row, ok := c.(discordgo.ActionsRow); ok {
			for _, x := range row.Components {
				var cid string
				if x.Type() == discordgo.ButtonComponent {
					cid = x.(discordgo.Button).CustomID
				} else {
					cid = x.(discordgo.SelectMenu).CustomID
				}
				// Wizard IDs carry a draft token after the base ID.
				if cid == id || strings.HasPrefix(cid, id+":") {
					return x
				}
			}
		}
	}
	t.Fatalf("no component %q", id)
	return nil
}

// tw binds a wizard component ID to the user's current draft.
func tw(m *Module, userID, base string) string {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	if d := m.drafts[draftKey("guild1", userID)]; d != nil {
		return d.id(base)
	}
	return base
}

// offerTrade sends an offer through the /trade wizard.
func offerTrade(t *testing.T, m *Module, from, to string, gives, wants []string) {
	t.Helper()
	m.handleTrade(m.session, command("trade", from, 0))
	m.HandleComponent(m.session, pick(tw(m, from, wizardUserID), from, to))
	for _, g := range gives {
		m.HandleComponent(m.session, pick(tw(m, from, wizardGiveSetID), from, lookupItem(g).Set.ID))
		m.HandleComponent(m.session, pick(tw(m, from, wizardGiveID), from, g))
	}
	m.HandleComponent(m.session, click(tw(m, from, wizardNextID), from))
	for _, w := range wants {
		m.HandleComponent(m.session, pick(tw(m, from, wizardWantSetID), from, lookupItem(w).Set.ID))
		m.HandleComponent(m.session, pick(tw(m, from, wizardWantID), from, w))
	}
	m.HandleComponent(m.session, click(tw(m, from, wizardSendID), from))
}

func command(name, userID string, perms int64, opts ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionApplicationCommand, GuildID: "guild1", ChannelID: "chan1",
		Member: &discordgo.Member{User: &discordgo.User{ID: userID, Username: userID}, Permissions: perms},
		Data:   discordgo.ApplicationCommandInteractionData{Name: name, Options: opts},
	}}
}

func strOpt(name, v string) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionString, Value: v}
}

func userOpt(name, id string) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionUser, Value: id}
}

func intOpt(name string, v int) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionInteger, Value: float64(v)}
}

func boolOpt(name string, v bool) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionBoolean, Value: v}
}

func subcommand(name string, opts ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionSubCommand, Options: opts}
}

func lastResponse(t *testing.T, c *capture) *discordgo.InteractionResponse {
	t.Helper()
	require.NotEmpty(t, c.responses)
	return c.responses[len(c.responses)-1]
}

func give(t *testing.T, db *database.DB, user string, items ...string) {
	t.Helper()
	for _, it := range items {
		_, err := db.GiveAdventItem("guild1", user, config.AdventDefaultCollection, it, 1)
		require.NoError(t, err)
	}
}

func holdings(t *testing.T, db *database.DB, user string) Holdings {
	t.Helper()
	h, err := db.AdventUserHoldings("guild1", user, config.AdventDefaultCollection)
	require.NoError(t, err)
	return h
}

// Schedule
// -----

func TestSchedule(t *testing.T) {
	m, _, _ := newTestModule(t, map[string]any{
		config.KeyAdventStartDate:      "2026-12-01",
		config.KeyAdventTotalDays:      3,
		config.KeyAdventResetTimezone:  "America/Edmonton",
		config.KeyAdventResetHour:      6,
		config.KeyAdventPostTradeHours: 48,
	})
	gc := m.config.ForGuild("guild1")
	sc := scheduleFor(gc, 0)
	edm, err := time.LoadLocation("America/Edmonton")
	require.NoError(t, err)
	day1 := time.Date(2026, 12, 1, 6, 0, 0, 0, edm)
	assert.True(t, sc.day1.Equal(day1))

	cases := []struct {
		at    time.Time
		day   int
		phase CalendarPhase
		open  []int
	}{
		{day1.Add(-time.Second), 0, PhasePre, nil},
		{day1, 1, PhaseActive, []int{1}},
		{day1.Add(day + time.Hour), 2, PhaseActive, []int{1, 2}},
		// Day 1's 48h window closes exactly at Day 3's start.
		{day1.Add(2*day - time.Second), 2, PhaseActive, []int{1, 2}},
		{day1.Add(2 * day), 3, PhaseActive, []int{2, 3}},
		// Wrap-up: Day 3 keeps its grace for 24h; no new door.
		{day1.Add(3 * day), 4, PhaseWrapUp, []int{3}},
		{day1.Add(4 * day), 5, PhaseWrapUp, nil},
		{day1.Add(5*day - time.Second), 5, PhaseWrapUp, nil},
		{day1.Add(5 * day), 6, PhaseFrozen, nil},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.day, sc.day(tc.at), "day at %v", tc.at)
		assert.Equal(t, tc.phase, sc.phase(tc.at), "phase at %v", tc.at)
		assert.Equal(t, tc.open, sc.openDays(tc.at), "open at %v", tc.at)
	}
	assert.Equal(t, 3, sc.logDay(day1.Add(4*day)))
	assert.True(t, sc.nextDoorAt(day1).Equal(day1.Add(day)))
	assert.True(t, sc.nextDoorAt(day1.Add(2*day)).IsZero())

	shifted := scheduleFor(gc, 2)
	assert.Equal(t, 3, shifted.day(day1), "debug offset moves the calendar forward")
}

func TestScheduleKeepsResetHourAcrossDST(t *testing.T) {
	m, _, _ := newTestModule(t, map[string]any{
		config.KeyAdventStartDate:     "2026-10-30",
		config.KeyAdventTotalDays:     5,
		config.KeyAdventResetTimezone: "America/New_York",
		config.KeyAdventResetHour:     6,
	})
	sc := scheduleFor(m.config.ForGuild("guild1"), 0)
	nyc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	// DST ends 2026-11-01, so Day 3 starts 25h after Day 2.
	day4 := time.Date(2026, 11, 2, 6, 0, 0, 0, nyc)
	require.Equal(t, 25*time.Hour, sc.dayStart(3).Sub(sc.dayStart(2)))
	assert.True(t, sc.dayStart(4).Equal(day4))
	assert.Equal(t, 3, sc.day(day4.Add(-time.Second)))
	assert.Equal(t, 4, sc.day(day4))
	assert.Equal(t, 4, sc.day(day4.Add(day-time.Second)))
	assert.Equal(t, 5, sc.day(day4.Add(day)))
	// Day 2 opened 2026-10-31 06:00 EDT; its 48h window ends at 05:00 EST.
	day2End := time.Date(2026, 10, 31, 6, 0, 0, 0, nyc).Add(48 * time.Hour)
	assert.Equal(t, []int{2, 3}, sc.openDays(day2End.Add(-time.Second)))
	assert.Equal(t, []int{3}, sc.openDays(day2End))
	assert.Equal(t, 3, sc.day(day2End), "still Day 3 until 06:00")
}

// Doors and panel
// -----

func TestDoorFlow(t *testing.T) {
	m, c, db := newTestModule(t, nil)

	// Panel isn't posted until setup.
	m.handleAdmin(m.session, command("advent-admin", "admin", modPerms, subcommand("setup-panel")))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Manage Server")
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionManageGuild, subcommand("setup-panel")))
	require.Len(t, c.sent, 2, "log then panel")
	assert.Equal(t, "📜 Day 5 Activity Log", c.sent[0].Embeds[0].Title)
	assert.Equal(t, emptyLogText, c.sent[0].Embeds[0].Description)
	panel := c.sent[1]
	require.Len(t, panel.Files, 1)
	assert.Equal(t, "calendar.png", panel.Files[0].Name)
	assert.Contains(t, panel.Embeds[0].Description, "\n\n**Buttons:** \"📊 My Progress\" your sets · \"🎒 My Inventory\" all your items\n\n**Commands:** `/trade` swap pieces · `/advent-leaderboard` standings")
	assert.NotContains(t, panel.Embeds[0].Description, "`/advent`")
	row := panel.Components[0].(discordgo.ActionsRow).Components
	require.Len(t, row, 3)
	assert.Equal(t, openDoorID, row[0].(discordgo.Button).CustomID)
	assert.Equal(t, "My Progress", row[1].(discordgo.Button).Label)
	assert.Equal(t, progressID, row[1].(discordgo.Button).CustomID)
	assert.Equal(t, "My Inventory", row[2].(discordgo.Button).Label)
	assert.Equal(t, inventoryID, row[2].(discordgo.Button).CustomID)
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	logID, panelID := st.LogMessageID, st.PanelMessageID

	// Yesterday's grace door first, then today's, then nothing.
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	reveal := lastResponse(t, c).Data
	assert.Equal(t, discordgo.MessageFlagsEphemeral, reveal.Flags)
	assert.Contains(t, reveal.Content, "**Day 4** *(catch-up)*")
	assert.Contains(t, reveal.Content, "You also have **Day 5** ready")
	logEdit := c.edits[len(c.edits)-1]
	assert.Equal(t, logID, logEdit.ID)
	line := (*logEdit.Embeds)[0].Description
	assert.Contains(t, line, "<@alice> opened **Day 4** *(catch-up)*: ")
	assert.Contains(t, line, "🥑 *Empty Gift Card*")
	assert.NotContains(t, line, "Candy", "set pieces show as colours only")
	assert.NotNil(t, logEdit.AllowedMentions)

	m.HandleComponent(m.session, click(openDoorID, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "**Day 5**!")
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "You've opened every door available")

	h := holdings(t, db, "alice")
	assert.EqualValues(t, 8, h[itemKey("Candy Cane")])
	assert.EqualValues(t, 2, h[itemKey("Empty Gift Card")])
	u, err := db.GetAdventUser("guild1", "alice")
	require.NoError(t, err)
	assert.EqualValues(t, 2, u.DoorsOpened)

	// Panel image re-renders only after the throttle.
	editsBefore := len(c.edits)
	now := testNow.Add(imageThrottle)
	m.now = func() time.Time { return now }
	require.NoError(t, m.tick())
	require.Greater(t, len(c.edits), editsBefore)
	assert.Equal(t, panelID, c.edits[len(c.edits)-1].ID)
	assert.Len(t, c.edits[len(c.edits)-1].Files, 1)

	// Rollover: new log, panel reposted beneath it.
	sentBefore := len(c.sent)
	now = time.Date(2026, 12, 6, 0, 0, 1, 0, time.UTC)
	require.NoError(t, m.tick())
	require.Len(t, c.sent, sentBefore+2)
	assert.Equal(t, "📜 Day 6 Activity Log", c.sent[sentBefore].Embeds[0].Title)
	assert.Contains(t, c.deleted, panelID)

	// Mystery bonus door: queued for the next click.
	rolls := []float64{0.5, 0.5, 0.5, 0.5, 0.95}
	m.randFloat = func() float64 { v := rolls[0]; rolls = rolls[1:]; return v }
	m.HandleComponent(m.session, click(openDoorID, "bob"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Free Bonus Door")
	m.randFloat = func() float64 { return 0.5 }
	m.HandleComponent(m.session, click(openDoorID, "bob"))
	m.HandleComponent(m.session, click(openDoorID, "bob"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "You opened a **Bonus Door**")
	assert.NotContains(t, lastResponse(t, c).Data.Content, "You now have")
	entries, err := db.AdventLogEntries("guild1", 6)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	assert.Contains(t, entries[0].Text, "🎁 **Bonus Door!**")
	assert.Contains(t, entries[2].Text, "opened a **Bonus Door**")
}

func TestDoorGates(t *testing.T) {
	m, c, _ := newTestModule(t, map[string]any{config.KeyAdventEnabled: false})
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "paused")

	m, c, _ = newTestModule(t, map[string]any{config.KeyAdventStartDate: "2026-12-10"})
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Day 1 opens <t:")

	m, c, _ = newTestModule(t, map[string]any{config.KeyAdventTotalDays: 2, config.KeyAdventPostTradeHours: 0})
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "concluded")
}

func TestLogSpillsIntoParts(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	firstPanel := st.PanelMessageID

	for k := range 120 {
		m.HandleComponent(m.session, click(openDoorID, fmt.Sprintf("user%03d", k)))
	}
	st, err = db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.Greater(t, st.LogPart, 1)
	var titles []string
	for _, s := range c.sent {
		if len(s.Embeds) > 0 && strings.HasPrefix(s.Embeds[0].Title, "📜") {
			titles = append(titles, s.Embeds[0].Title)
		}
	}
	assert.Contains(t, titles, "📜 Day 5 Activity Log (Part 2)")
	assert.Contains(t, c.deleted, firstPanel, "panel moves below the continuation")
	for _, e := range c.edits {
		if e.Embeds != nil && len(*e.Embeds) > 0 {
			assert.LessOrEqual(t, len([]rune((*e.Embeds)[0].Description)), logCharLimit)
		}
	}
	entries, err := db.AdventLogEntries("guild1", 5)
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotZero(t, e.Part, "every line was flushed")
	}
}

func TestPanelRepostRetriesAfterSendFailure(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	oldPanel := st.PanelMessageID
	require.NotEmpty(t, oldPanel)

	send := m.ops.SendMessage
	failing := true
	m.ops.SendMessage = func(s *discordgo.Session, ch string, msg *discordgo.MessageSend) (*discordgo.Message, error) {
		if failing && len(msg.Files) > 0 {
			return nil, fmt.Errorf("discord 500")
		}
		return send(s, ch, msg)
	}
	// Next day's rollover posts the log but the panel repost fails.
	m.now = func() time.Time { return testNow.Add(day) }
	require.Error(t, m.ensureCurrent(m.session, "guild1", false))
	st, err = db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.Equal(t, oldPanel, st.PanelMessageID, "old panel kept until a repost works")
	assert.NotContains(t, c.deleted, oldPanel)

	failing = false
	require.NoError(t, m.ensureCurrent(m.session, "guild1", false))
	st, err = db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.NotEqual(t, oldPanel, st.PanelMessageID)
	assert.Contains(t, c.deleted, oldPanel, "retry reposts below the log")
	assert.Equal(t, "advchan", c.sentTo[len(c.sentTo)-1])
}

func TestDeletedLogMessageIsReplaced(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	deadLog := st.LogMessageID
	edit := m.ops.EditMessage
	m.ops.EditMessage = func(s *discordgo.Session, e *discordgo.MessageEdit) error {
		if e.ID == deadLog {
			return &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownMessage}}
		}
		return edit(s, e)
	}
	panels := len(c.sent)
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	st, err = db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.NotEqual(t, deadLog, st.LogMessageID)
	require.Greater(t, len(c.sent), panels+1, "replacement log plus a reposted panel")
	assert.Contains(t, c.sent[panels].Embeds[0].Description, "<@alice>")
	entries, err := db.AdventLogEntries("guild1", 5)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.NotZero(t, entries[0].Part)
}

func TestSetupPanelReanchorsLog(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	m.HandleComponent(m.session, click(openDoorID, "alice"))
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	oldLog := st.LogMessageID

	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	st, err = db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.NotEqual(t, oldLog, st.LogMessageID)
	assert.Contains(t, c.deleted, oldLog)
	last := c.edits[len(c.edits)-1]
	require.NotNil(t, last.Embeds)
	assert.Contains(t, (*last.Embeds)[0].Description, "<@alice>", "the re-anchored log keeps today's lines")
}

func TestRolloverFlushesPreviousDay(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	day5Log := st.LogMessageID
	// A line recorded on Day 5 that never got flushed before midnight.
	_, err = db.OpenAdventDoor(database.AdventOpenRequest{
		GuildID: "guild1", UserID: "late", Collection: config.AdventDefaultCollection,
		Days: []int{5}, LogDay: 5, Now: testNow,
		Roll: func(database.AdventDoor, database.AdventHoldings) (database.AdventPack, error) {
			return database.AdventPack{Items: []string{"Candy Cane"}, LogText: "late line"}, nil
		},
	})
	require.NoError(t, err)
	m.now = func() time.Time { return testNow.Add(day) }
	require.NoError(t, m.ensureCurrent(m.session, "guild1", false))
	flushed := func(text string) bool {
		for _, e := range c.edits {
			if e.ID == day5Log && e.Embeds != nil && strings.Contains((*e.Embeds)[0].Description, text) {
				return true
			}
		}
		return false
	}
	assert.True(t, flushed("late line"))

	// A Day 5 line committed after the rollover still reaches Day 5's log.
	_, err = db.OpenAdventDoor(database.AdventOpenRequest{
		GuildID: "guild1", UserID: "later", Collection: config.AdventDefaultCollection,
		Days: []int{5}, LogDay: 5, Now: testNow,
		Roll: func(database.AdventDoor, database.AdventHoldings) (database.AdventPack, error) {
			return database.AdventPack{Items: []string{"Eggnog"}, LogText: "even later line"}, nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, m.ensureCurrent(m.session, "guild1", false))
	assert.True(t, flushed("even later line"))
}

func TestFreezeRemovesButtonAndExpiresTrades(t *testing.T) {
	m, c, db := newTestModule(t, map[string]any{config.KeyAdventTotalDays: 5, config.KeyAdventPostTradeHours: 12})
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("setup-panel")))
	give(t, db, "alice", "Candy Cane")
	give(t, db, "bob", "Eggnog")
	offerTrade(t, m, "alice", "bob", []string{"Candy Cane"}, []string{"Eggnog"})

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	require.NoError(t, m.tick())
	last := c.edits[len(c.edits)-1]
	frozenRow := (*last.Components)[0].(discordgo.ActionsRow).Components
	require.Len(t, frozenRow, 2, "frozen panel has no Open Door button")
	assert.Equal(t, progressID, frozenRow[0].(discordgo.Button).CustomID)
	assert.Equal(t, inventoryID, frozenRow[1].(discordgo.Button).CustomID)
	trades, err := db.ExpireAdventTrades(now)
	require.NoError(t, err)
	assert.Empty(t, trades, "pending trade already expired at freeze")
	var sawExpired bool
	for _, e := range c.edits {
		if e.Embeds != nil && len(*e.Embeds) > 0 && (*e.Embeds)[0].Title == "⌛ Trade Expired" {
			sawExpired = true
		}
	}
	assert.True(t, sawExpired)
}

// Trades
// -----

func TestTradeValidation(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane", "Wet Mitten")
	give(t, db, "bob", "Eggnog")
	m.handleTrade(m.session, command("trade", "alice", 0))

	notice := func() string {
		r := lastResponse(t, c)
		require.Equal(t, discordgo.InteractionResponseUpdateMessage, r.Type)
		return componentText(r.Data.Components)
	}
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardUserID), "alice", "alice"))
	assert.Contains(t, notice(), "yourself")
	bot := pick(tw(m, "alice", wizardUserID), "alice", "botty")
	data := bot.Data.(discordgo.MessageComponentInteractionData)
	data.Resolved.Users = map[string]*discordgo.User{"botty": {ID: "botty", Bot: true}}
	bot.Data = data
	m.HandleComponent(m.session, bot)
	assert.Contains(t, notice(), "Bots")
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardGiveID), "alice", "Wet Mitten"))
	assert.Contains(t, notice(), "can't be traded")
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardWantID), "alice", "Golden Toenail"))
	assert.Contains(t, notice(), "can't be traded")
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardGiveID), "alice", "Candy Cane"))
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardGiveID), "alice", "Candy Cane"))
	assert.Contains(t, notice(), "You don't have another Candy Cane")
	m.HandleComponent(m.session, click(tw(m, "alice", wizardNextID), "alice"))
	assert.Contains(t, notice(), "Pick a player")
	m.HandleComponent(m.session, click(tw(m, "alice", wizardSendID), "alice"))
	assert.Contains(t, notice(), "Pick a player")
	assert.Empty(t, c.sent)

	// Wants aren't checked against bob, so the form can't probe what he has;
	// bob is told privately when he tries to accept.
	offerTrade(t, m, "alice", "bob", []string{"Candy Cane"}, []string{"Glass Bauble"})
	require.Len(t, c.sent, 1)
	m.HandleComponent(m.session, click(tradeAcceptPfx+"1", "bob"))
	r := lastResponse(t, c)
	assert.Equal(t, discordgo.MessageFlagsEphemeral, r.Data.Flags)
	assert.Contains(t, r.Data.Content, "You don't have: Glass Bauble")
	tr, _, err := db.GetAdventTrade(1)
	require.NoError(t, err)
	assert.Equal(t, database.AdventTradePending, tr.Status)
}

func TestTradeWizard(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane", "Candy Cane", "Eggnog", "Spiced Apple Cider", "Peppermint Mocha")
	assert.Empty(t, tradeCommand().Options, "/trade takes no input")

	m.handleTrade(m.session, command("trade", "alice", 0))
	r := lastResponse(t, c)
	assert.Equal(t, discordgo.MessageFlagsEphemeral|discordgo.MessageFlagsIsComponentsV2, r.Data.Flags)
	desc := componentText(r.Data.Components)
	assert.Contains(t, desc, "❤️ Holiday Candies: ❤️🩶🩶🩶\n-# Collected: Candy Cane\n-# *Missing: Chocolate Orange, Peppermint Bark, Ribbon Candy*")
	assert.Contains(t, desc, "🤎 Cozy Hot Drinks: 🤎🤎🤎🩶\n-# Collected: Spiced Apple Cider, Eggnog, Peppermint Mocha\n-# *Missing: Hot Cocoa with Marshmallows*")
	assert.Contains(t, desc, "💚 Tree Ornaments: 🩶🩶🩶🩶🩶\n-# *Missing: Glass Bauble, ")
	assert.LessOrEqual(t, len([]rune(desc)), 4000, "components v2 text limit")
	sel := func(id string) discordgo.SelectMenu {
		return findComponent(t, lastResponse(t, c).Data.Components, id).(discordgo.SelectMenu)
	}
	button := func(id string) discordgo.Button {
		return findComponent(t, lastResponse(t, c).Data.Components, id).(discordgo.Button)
	}
	text := func() string { return componentText(lastResponse(t, c).Data.Components) }

	// Step 1: who, then a set and a piece to give.
	assert.Contains(t, text(), "Step 1 of 2")
	assert.Contains(t, text(), wizardHint)
	assert.Equal(t, discordgo.UserSelectMenu, sel(wizardUserID).MenuType)
	require.Len(t, sel(wizardGiveSetID).Options, 2, "only sets alice can give from")
	assert.Equal(t, "Holiday Candies", sel(wizardGiveSetID).Options[0].Label)
	assert.Equal(t, "You have 2 to give", sel(wizardGiveSetID).Options[0].Description)
	assert.True(t, sel(wizardGiveID).Disabled, "pieces wait for a set")
	assert.True(t, button(wizardNextID).Disabled, "next waits for a player and a give")

	m.HandleComponent(m.session, pick(tw(m, "alice", wizardUserID), "alice", "bob"))
	assert.Equal(t, "bob", sel(wizardUserID).DefaultValues[0].ID)
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardGiveSetID), "alice", "cozy_hot_drinks"))
	assert.True(t, sel(wizardGiveSetID).Options[1].Default, "the chosen set stays selected")
	var gives []string
	for _, o := range sel(wizardGiveID).Options {
		gives = append(gives, o.Value)
	}
	assert.Equal(t, []string{"Spiced Apple Cider", "Eggnog", "Peppermint Mocha"}, gives)
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardGiveID), "alice", "Eggnog"))
	assert.Len(t, sel(wizardGiveID).Options, 2, "a given piece leaves the list")
	assert.False(t, button(wizardNextID).Disabled)

	// Step 2: wants come from the full catalog, a set at a time.
	m.HandleComponent(m.session, click(tw(m, "alice", wizardNextID), "alice"))
	assert.Contains(t, text(), "Step 2 of 2")
	assert.Contains(t, text(), wizardHint)
	assert.Len(t, sel(wizardWantSetID).Options, len(sets))
	assert.True(t, sel(wizardWantID).Disabled)
	assert.True(t, button(wizardSendID).Disabled, "send waits for a want")
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardWantSetID), "alice", "tree_ornaments"))
	var wants []string
	for _, o := range sel(wizardWantID).Options {
		wants = append(wants, o.Value)
	}
	assert.Equal(t, []string{"Glass Bauble", "Tinsel Garland", "Popcorn String", "Wooden Nutcracker", "Star Tree Topper"}, wants)
	for range 4 {
		m.HandleComponent(m.session, pick(tw(m, "alice", wizardWantID), "alice", "Glass Bauble"))
	}
	assert.Contains(t, text(), "up to 3")
	assert.True(t, sel(wizardWantID).Disabled)
	m.HandleComponent(m.session, click(tw(m, "alice", wizardClrWantID), "alice"))
	assert.True(t, button(wizardSendID).Disabled)
	m.HandleComponent(m.session, click(tw(m, "alice", wizardBackID), "alice"))
	assert.Contains(t, text(), "Step 1 of 2", "back to step 1")
	assert.Contains(t, text(), "**Eggnog**", "picks kept")
	m.HandleComponent(m.session, click(tw(m, "alice", wizardNextID), "alice"))
	m.HandleComponent(m.session, pick(tw(m, "alice", wizardWantID), "alice", "Glass Bauble"))

	sendID := tw(m, "alice", wizardSendID)
	m.HandleComponent(m.session, click(sendID, "alice"))
	assert.Contains(t, text(), "Offer sent to <@bob>")
	require.Len(t, c.sent, 1)
	assert.Equal(t, "chan1", c.sentTo[0])
	tr, _, err := db.GetAdventTrade(1)
	require.NoError(t, err)
	assert.Equal(t, []database.AdventTradeItem{{Name: "Glass Bauble", Count: 1}}, tr.Want)

	// The draft is gone once sent, so a repeat Send Offer click can't post again.
	m.HandleComponent(m.session, click(sendID, "alice"))
	assert.Contains(t, text(), "expired")
	assert.Len(t, c.sent, 1, "no duplicate offer")

	// A form replaced by a newer /trade can't touch the new draft.
	m.handleTrade(m.session, command("trade", "alice", 0))
	oldCancel := tw(m, "alice", wizardCancelID)
	m.handleTrade(m.session, command("trade", "alice", 0))
	require.NotEqual(t, oldCancel, tw(m, "alice", wizardCancelID))
	m.HandleComponent(m.session, click(oldCancel, "alice"))
	assert.Contains(t, text(), "replaced")
	assert.NotNil(t, m.draft("guild1", "alice"), "the newer draft survives")
	m.HandleComponent(m.session, click(tw(m, "alice", wizardCancelID), "alice"))
	assert.Contains(t, text(), "discarded")
	assert.Nil(t, m.draft("guild1", "alice"))

	// Base IDs without a draft token (forms from before this change) are stale.
	m.handleTrade(m.session, command("trade", "alice", 0))
	m.HandleComponent(m.session, click(wizardCancelID, "alice"))
	assert.Contains(t, text(), "expired")
	assert.NotNil(t, m.draft("guild1", "alice"))
}

func TestTradeAcceptAndConfirm(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane", "Candy Cane", "Eggnog")
	give(t, db, "bob", "Chocolate Orange", "Peppermint Bark", "Ribbon Candy", "13-Inch CRT Television")
	give(t, db, "bob", "Candy Cane") // bob has a full Holiday Candies set

	// 2-for-1 that breaks bob's set if he gives Ribbon Candy.
	offerTrade(t, m, "alice", "bob", []string{"Candy Cane", "Eggnog"}, []string{"Ribbon Candy"})
	card := c.sent[len(c.sent)-1]
	assert.Equal(t, []string{"bob"}, card.AllowedMentions.Users)
	assert.NotContains(t, card.Embeds[0].Description, "<@bob>'s", "the card doesn't reveal bob's sets")
	accept := card.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.Button).CustomID
	assert.Equal(t, tradeAcceptPfx+"1", accept)

	// Only bob can accept; alice can only cancel.
	m.HandleComponent(m.session, click(accept, "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Only the person this trade was offered to")

	m.HandleComponent(m.session, click(accept, "bob"))
	prompt := lastResponse(t, c).Data
	assert.Contains(t, prompt.Content, "break your ❤️ **Holiday Candies**")
	confirm := prompt.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.Button).CustomID
	assert.Equal(t, tradeConfirmPfx+"1", confirm)
	assert.EqualValues(t, 1, holdings(t, db, "bob")[itemKey("Ribbon Candy")], "nothing moved yet")

	m.HandleComponent(m.session, click(confirm, "bob"))
	r := lastResponse(t, c)
	assert.Equal(t, discordgo.InteractionResponseUpdateMessage, r.Type)
	assert.Contains(t, r.Data.Content, "Trade complete")
	cardEdit := c.edits[len(c.edits)-1]
	assert.Equal(t, "✅ Trade Accepted", (*cardEdit.Embeds)[0].Title)
	assert.NotContains(t, (*cardEdit.Embeds)[0].Description, "broke", "public card must not reveal set breaks")
	assert.Empty(t, *cardEdit.Components)

	tr, _, err := db.GetAdventTrade(1)
	require.NoError(t, err)
	assert.Equal(t, config.AdventDefaultCollection, tr.Collection, "offers remember their collection")
	assert.EqualValues(t, 1, holdings(t, db, "alice")[itemKey("Candy Cane")])
	assert.EqualValues(t, 1, holdings(t, db, "alice")[itemKey("Ribbon Candy")])
	assert.EqualValues(t, 2, holdings(t, db, "bob")[itemKey("Candy Cane")])
	assert.EqualValues(t, 1, holdings(t, db, "bob")[itemKey("Eggnog")])

	// Clicking again reports it's resolved without wiping the card's notes.
	edits := len(c.edits)
	m.HandleComponent(m.session, click(confirm, "bob"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "already accepted")
	m.HandleComponent(m.session, click(accept, "bob"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "already accepted")
	assert.Len(t, c.edits, edits, "resolved card left alone")
}

func TestTradeOneClickAndDoubleSpend(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane")
	give(t, db, "bob", "Eggnog")
	give(t, db, "carol", "Snickerdoodle")
	offerTrade(t, m, "alice", "bob", []string{"Candy Cane"}, []string{"Eggnog"})
	offerTrade(t, m, "alice", "carol", []string{"Candy Cane"}, []string{"Snickerdoodle"})

	m.HandleComponent(m.session, click(tradeAcceptPfx+"1", "bob"))
	r := lastResponse(t, c)
	assert.Equal(t, discordgo.InteractionResponseUpdateMessage, r.Type, "no break, so one click")
	assert.Equal(t, "✅ Trade Accepted", r.Data.Embeds[0].Title)

	m.HandleComponent(m.session, click(tradeAcceptPfx+"2", "carol"))
	r = lastResponse(t, c)
	assert.Equal(t, "⚠️ Trade Failed - items no longer available", r.Data.Embeds[0].Title)
	assert.EqualValues(t, 1, holdings(t, db, "carol")[itemKey("Snickerdoodle")])
}

func TestTradeDeclineCancelExpire(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane")
	give(t, db, "bob", "Eggnog")
	offer := func() {
		offerTrade(t, m, "alice", "bob", []string{"Candy Cane"}, []string{"Eggnog"})
	}
	offer()
	offer()
	offer()

	m.HandleComponent(m.session, click(tradeDeclinePfx+"1", "alice"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Only the person this trade was offered to")
	m.HandleComponent(m.session, click(tradeDeclinePfx+"1", "bob"))
	assert.Equal(t, "❌ Trade Declined", lastResponse(t, c).Data.Embeds[0].Title)

	m.HandleComponent(m.session, click(tradeCancelPfx+"2", "bob"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Only the person who proposed")
	m.HandleComponent(m.session, click(tradeCancelPfx+"2", "alice"))
	assert.Equal(t, "🚫 Trade Cancelled", lastResponse(t, c).Data.Embeds[0].Title)

	tr, _, err := db.GetAdventTrade(3)
	require.NoError(t, err)
	assert.True(t, tr.ExpiresAt.Equal(testNow.Add(tradeTTL)))
	now := testNow.Add(tradeTTL)
	m.now = func() time.Time { return now }
	m.HandleComponent(m.session, click(tradeAcceptPfx+"3", "bob"))
	assert.Equal(t, "⌛ Trade Expired", lastResponse(t, c).Data.Embeds[0].Title)
}

// Admin & player commands
// -----

func TestGrantAndBonusDrop(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("grant-door", userOpt("user", "alice"), intOpt("count", 2))))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Gave <@alice> 2 bonus doors")
	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("grant-door")))
	assert.Contains(t, lastResponse(t, c).Data.Content, "exactly one")

	c.members = []*discordgo.Member{
		{User: &discordgo.User{ID: "u1"}, Roles: []string{"r"}},
		{User: &discordgo.User{ID: "u2"}, Roles: []string{"x"}},
		{User: &discordgo.User{ID: "u3", Bot: true}, Roles: []string{"r"}},
	}
	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("grant-door",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "role", Type: discordgo.ApplicationCommandOptionRole, Value: "r"})))
	assert.Contains(t, *c.responseEdits[len(c.responseEdits)-1].Content, "Gave 1 member 1 bonus door each")
	u, err := db.GetAdventUser("guild1", "u1")
	require.NoError(t, err)
	assert.EqualValues(t, 1, u.BonusDoorsAvailable)

	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("drop-bonus", strOpt("label", "Trivia Night"),
		&discordgo.ApplicationCommandInteractionDataOption{Name: "role", Type: discordgo.ApplicationCommandOptionRole, Value: "r"})))
	drop := c.sent[len(c.sent)-1]
	assert.Equal(t, "🎁 Trivia Night", drop.Embeds[0].Title)
	cid := drop.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.Button).CustomID
	assert.Equal(t, bonusClaimPfx+"1", cid)

	m.HandleComponent(m.session, click(cid, "u2"))
	assert.Contains(t, lastResponse(t, c).Data.Content, "only for members with")
	ci := click(cid, "u1")
	ci.Member.Roles = []string{"r"}
	m.HandleComponent(m.session, ci)
	assert.Contains(t, lastResponse(t, c).Data.Content, "You opened a **Bonus Door**", "claiming opens the door right away")
	m.HandleComponent(m.session, ci)
	assert.Contains(t, lastResponse(t, c).Data.Content, "already claimed")
	u, err = db.GetAdventUser("guild1", "u1")
	require.NoError(t, err)
	assert.EqualValues(t, 1, u.BonusDoorsOpened)
	assert.EqualValues(t, 0, u.DoorsOpened-u.BonusDoorsOpened, "no daily door was used")

	// The sweep removes the button once it expires.
	now := testNow.Add(time.Hour)
	m.now = func() time.Time { return now }
	require.NoError(t, m.tick())
	last := c.edits[len(c.edits)-1]
	assert.Empty(t, *last.Components)
}

func TestAdjustItemAndCollection(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane", "Chocolate Orange", "Peppermint Bark")
	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("adjust-item",
		strOpt("action", "add"), userOpt("user", "alice"), strOpt("item", "ribbon candy"), intOpt("count", 2))))
	msg := lastResponse(t, c).Data.Content
	assert.Contains(t, msg, "now has 2× Ribbon Candy")
	assert.Contains(t, msg, "🎉 Completed ❤️ **Holiday Candies** (+1 pt)")

	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("adjust-item",
		strOpt("action", "remove"), userOpt("user", "alice"), strOpt("item", "Eggnog"))))
	assert.Contains(t, lastResponse(t, c).Data.Content, "only has 0× Eggnog")

	m.handleAdmin(m.session, command("advent-admin", "alice", 0, subcommand("adjust-item",
		strOpt("action", "add"), userOpt("user", "alice"), strOpt("item", "Eggnog"))))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Ban Members")

	give(t, db, "alice", "Wet Mitten")
	give(t, db, "bob", "Wet Mitten", "Wet Mitten")
	// Only duds live in the things collection; a set-piece name given there
	// directly doesn't count toward sets.
	things, err := db.GetScoreItemsInCollection("guild1", "alice", config.AdventDefaultCollection)
	require.NoError(t, err)
	assert.Equal(t, []database.ScoreItem{{Name: "Wet Mitten", Count: 1}}, things)
	_, err = db.GiveScoreItemInCollection("guild1", "alice", config.AdventDefaultCollection, "Eggnog", 1)
	require.NoError(t, err)
	require.NoError(t, db.GrantAdventBonusDoors("guild1", []string{"alice"}, 1, testNow))
	m.handleCollection(m.session, command("advent", "alice", 0))
	e := lastResponse(t, c).Data.Embeds[0]
	assert.Equal(t, "🎄 Set Progress", e.Title)
	assert.NotContains(t, e.Description, "<@alice>")
	assert.NotContains(t, e.Description, "Rank")
	assert.NotContains(t, e.Description, "pt")
	require.Len(t, e.Fields, 1)
	assert.Equal(t, "Legend", e.Fields[0].Name)
	assert.True(t, strings.HasPrefix(e.Description, "❤️ Holiday Candies: ❤️🩶🩶🩶\n"), "sets lead the embed with no heading")
	assert.Contains(t, e.Description, "🤎 Cozy Hot Drinks: 🩶🩶🩶🩶", "pieces outside advent_pieces don't count")
	assert.Contains(t, e.Description, "💜✨ Grandma's Vintage Heirlooms: 🩶🩶🩶")
	assert.Contains(t, e.Fields[0].Value, "🩶 = uncollected")
	assert.NotContains(t, e.Description+e.Fields[0].Value, "✅")
	assert.NotContains(t, e.Description, "Candy Cane", "missing pieces aren't named")
	assert.Contains(t, e.Fields[0].Value, "❤️🩷🤎🧡 4 pieces · 1 pt per set")
	assert.Contains(t, e.Fields[0].Value, "💚🩵💙💛 5 pieces · 2 pts per set")
	assert.Contains(t, e.Fields[0].Value, "💜🖤🤍✨ 3 pieces · 4 pts per set")
	assert.Contains(t, e.Fields[0].Value, "different")
	assert.NotContains(t, e.Title+e.Description+e.Fields[0].Value+e.Footer.Text, "🥑", "progress doesn't mention duds")
	assert.NotContains(t, strings.ToLower(e.Description+e.Fields[0].Value), "dud")
	assert.LessOrEqual(t, len([]rune(e.Description)), 4096)
	assert.Equal(t, "Run /advent detailed: True OR click \"My Inventory\" to see every item you have", e.Footer.Text)
	for _, f := range e.Fields {
		assert.LessOrEqual(t, len([]rune(f.Value)), maxFieldLen)
	}

	assert.Equal(t, discordgo.MessageFlagsEphemeral, lastResponse(t, c).Data.Flags)

	give(t, db, "alice", "Candy Cane", "Candy Cane", "Eggnog")
	m.handleCollection(m.session, command("advent", "alice", 0, boolOpt("detailed", true)))
	inv := lastResponse(t, c).Data
	assert.Equal(t, discordgo.MessageFlagsEphemeral, inv.Flags)
	ie := inv.Embeds[0]
	assert.Equal(t, "🎒 Holiday Inventory", ie.Title)
	assert.Empty(t, ie.Description, "no mention or points line")
	assert.Equal(t, "❤️ Holiday Candies · Sets completed: 1", ie.Fields[0].Name)
	assert.Equal(t, "3x - Candy Cane\n1x - Chocolate Orange\n1x - Peppermint Bark\n2x - Ribbon Candy", ie.Fields[0].Value)
	assert.Equal(t, "🤎 Cozy Hot Drinks · Sets completed: 0", ie.Fields[1].Name)
	assert.Equal(t, "1x - Eggnog", ie.Fields[1].Value)
	assert.Equal(t, "Not started", ie.Fields[2].Name)
	assert.Contains(t, ie.Fields[2].Value, "💜✨")
	assert.Equal(t, "🥑 Duds", ie.Fields[3].Name)
	assert.Equal(t, "1x - Wet Mitten", ie.Fields[3].Value)

	m.HandleComponent(m.session, click(inventoryID, "alice"))
	btnInv := lastResponse(t, c).Data
	assert.Equal(t, discordgo.MessageFlagsEphemeral, btnInv.Flags)
	assert.Equal(t, ie, btnInv.Embeds[0], "My Inventory matches /advent detailed")
	m.HandleComponent(m.session, click(progressID, "alice"))
	btnProg := lastResponse(t, c).Data
	assert.Equal(t, discordgo.MessageFlagsEphemeral, btnProg.Flags)
	assert.Equal(t, "🎄 Set Progress", btnProg.Embeds[0].Title, "My Progress matches /advent")

	m.handleLeaderboard(m.session, command("advent-leaderboard", "bob", 0))
	lb := lastResponse(t, c).Data.Embeds[0]
	assert.Contains(t, lb.Description, "1\\. <@alice>\n")
	assert.NotContains(t, lb.Description, "pt")
	assert.Contains(t, lb.Description, "Points are secret until the event concludes")
	assert.Contains(t, lb.Description, "Top Dud Collector:** <@bob> (2 duds)")
	assert.Contains(t, lb.Footer.Text, "Server Totals:")
}

func TestLeaderboardTiesAndCallerRank(t *testing.T) {
	all := []standing{}
	for k := range 12 {
		all = append(all, standing{UserID: fmt.Sprintf("u%02d", k), Score: Score{Points: int64(20 - k)}, Rank: k + 1})
	}
	all[1].Rank = 1
	e := leaderboardEmbed(all, "u11", serverTotals{Doors: 1234})
	assert.Contains(t, e.Description, "1\\. <@u00>")
	assert.Contains(t, e.Description, "1\\. <@u01>")
	assert.Contains(t, e.Description, "…\n12\\. <@u11>\n")
	assert.Contains(t, e.Footer.Text, "1,234 Doors Opened")
}

func TestDebugAdvanceAndReset(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	m.handleAdmin(m.session, command("advent-admin", "mod", modPerms, subcommand("debug-advance-day")))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Administrator")
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("debug-advance-day", intOpt("days", 2))))
	assert.Contains(t, *c.responseEdits[len(c.responseEdits)-1].Content, "day 7 of 25")

	give(t, db, "alice", "Candy Cane")
	_, err := db.GiveScoreItem("guild1", "alice", "Rock", 1)
	require.NoError(t, err)
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("debug-reset", boolOpt("confirm", false))))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Nothing wiped")
	m.handleAdmin(m.session, command("advent-admin", "admin", discordgo.PermissionAdministrator, subcommand("debug-reset", boolOpt("confirm", true))))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Wiped")
	assert.Empty(t, holdings(t, db, "alice"))
	general, err := db.GetScoreItems("guild1", "alice")
	require.NoError(t, err)
	assert.Len(t, general, 1, "general things survive a reset")
	st, err := db.GetAdventState("guild1")
	require.NoError(t, err)
	assert.Zero(t, st.DayOffset)
}

func TestMemberRemoveCancelsTrades(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane")
	give(t, db, "bob", "Eggnog")
	offerTrade(t, m, "alice", "bob", []string{"Candy Cane"}, []string{"Eggnog"})
	m.OnGuildMemberRemove(m.session, &discordgo.GuildMemberRemove{Member: &discordgo.Member{GuildID: "guild1", User: &discordgo.User{ID: "bob"}}})
	e := (*c.edits[len(c.edits)-1].Embeds)[0]
	assert.Equal(t, "🚫 Trade Cancelled", e.Title)
	assert.Contains(t, e.Description, "<@bob> left the server.")
}

func TestExportCSV(t *testing.T) {
	m, c, db := newTestModule(t, nil)
	give(t, db, "alice", "Candy Cane", "Chocolate Orange", "Peppermint Bark", "Ribbon Candy", "Wet Mitten")
	give(t, db, "dave", "Eggnog")
	require.NoError(t, db.GrantAdventBonusDoors("guild1", []string{"carol"}, 1, testNow))
	c.members = []*discordgo.Member{{User: &discordgo.User{ID: "alice", Username: "alice", GlobalName: "=Alice"}}}

	m.handleExport(m.session, command("advent-export", "mod", 0))
	assert.Contains(t, lastResponse(t, c).Data.Content, "Ban Members")
	m.handleExport(m.session, command("advent-export", "mod", modPerms))
	edit := c.responseEdits[len(c.responseEdits)-1]
	require.Len(t, edit.Files, 1)
	assert.True(t, strings.HasPrefix(edit.Files[0].Name, "advent-export-"))
	body, err := io.ReadAll(edit.Files[0].Reader)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 4)
	assert.True(t, strings.HasPrefix(lines[0], "rank,user_id,username,display_name,in_server,points,total_completed_sets,small_sets_completed,large_sets_completed,high_value_sets_completed,total_duds,doors_opened,bonus_doors_opened,bonus_doors_unused,trades_completed,Holiday Candies,"))
	assert.True(t, strings.HasSuffix(lines[0], ",first_seen_utc"))
	assert.True(t, strings.HasPrefix(lines[1], "1,alice,alice,'=Alice,yes,1,1,1,0,0,1,0,0,0,0,1,"))
	assert.Contains(t, lines[3], "carol")
	assert.Contains(t, lines[3], ",no,0,")
}

func TestDropEmbedDoesNotPointElsewhere(t *testing.T) {
	e := dropEmbed(database.AdventBonusDrop{Label: "Bonus Door", Active: true, ExpiresAt: testNow.Add(time.Hour)})
	assert.Contains(t, e.Description, "Claim Bonus Door")
	assert.NotContains(t, e.Description, "<#")
}

func TestRevealMessageNoPointTotal(t *testing.T) {
	before := Holdings{itemKey("Candy Cane"): 1, itemKey("Chocolate Orange"): 1, itemKey("Peppermint Bark"): 1}
	after := Holdings{itemKey("Candy Cane"): 1, itemKey("Chocolate Orange"): 1, itemKey("Peppermint Bark"): 1, itemKey("Ribbon Candy"): 1}
	res := database.AdventOpenResult{Door: database.AdventDoor{Kind: database.AdventDoorDaily, Day: 3}, Claimed: map[int]bool{}}
	roll := Roll{Items: []*Item{lookupItem("Ribbon Candy")}}

	msg := revealMessage(res, roll, 3, before, after)
	assert.Contains(t, msg, "Ribbon Candy")
	assert.Contains(t, msg, "\n\n🎉 Completed ❤️ **Holiday Candies**!", "set completions sit apart from the items")
	assert.NotContains(t, msg, "You now have")
	assert.NotContains(t, msg, "pt")

	msg = revealMessage(res, roll, 3, after, after)
	assert.NotContains(t, msg, "Completed")
	assert.NotContains(t, msg, "pt")
}

func TestTradeNotesNoPoints(t *testing.T) {
	partial := Holdings{itemKey("Candy Cane"): 1, itemKey("Chocolate Orange"): 1, itemKey("Peppermint Bark"): 1}
	full := Holdings{itemKey("Candy Cane"): 1, itemKey("Chocolate Orange"): 1, itemKey("Peppermint Bark"): 1, itemKey("Ribbon Candy"): 1}

	assert.Equal(t, []string{"🎉 <@u> completed ❤️ **Holiday Candies**!"}, tradeNotes("u", partial, full))
	assert.Empty(t, tradeNotes("u", full, partial), "breaks are not announced on the public card")
}
