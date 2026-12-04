package gamesubs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"gamerpal/internal/config"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type fakeFetcher struct {
	snap    *Snapshot
	err     error
	lastReq FetchRequest
	calls   int
}

func (f *fakeFetcher) FetchSnapshot(_ context.Context, req FetchRequest) (*Snapshot, error) {
	f.calls++
	f.lastReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.snap, nil
}

type sentMsg struct {
	channelID string
	msg       *discordgo.MessageSend
}

type harness struct {
	m         *Module
	db        *database.DB
	fetcher   *fakeFetcher
	sent      []sentMsg
	sendErrAt int // if > 0, fail on Nth SendMessage call (1-indexed)
	responses []*discordgo.InteractionResponse
	edits     []*discordgo.WebhookEdit
	followups []*discordgo.WebhookParams
	now       time.Time
}

func newHarness(t *testing.T, kv map[string]any, snap *Snapshot) *harness {
	t.Helper()
	db, err := database.NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	base := map[string]any{
		"gamerpals_server_id":          "guild1",
		"gamesubs_enabled":             true,
		"gamesubs_channel_id":          "subs-chan",
		"gamesubs_schedule":            "0 17 * * 2", // Tuesdays 17:00
		"gamesubs_timezone":            "UTC",
		"gamesubs_services":            ServiceBoth,
		"gamesubs_xbox_platforms":      config.GameSubsXboxPlatformsBoth,
		"gamesubs_xbox_tier":           TierFilterAny,
		"gamesubs_ps_tier":             TierFilterAny,
		"gamesubs_include_coming_soon": true,
		"gamesubs_include_leaving_soon": true,
		"gamesubs_include_ps_trials":   false,
		"gamesubs_multiplayer_only":    false,
		"gamesubs_market":              "US",
		"gamesubs_language":            "en-us",
		"gamesubs_max_items":           15,
	}
	for k, v := range kv {
		base[k] = v
	}

	cfg := config.NewMockConfig(base)
	cfg.SetGuildStore(db)

	h := &harness{
		db:      db,
		fetcher: &fakeFetcher{snap: snap},
		now:     time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), // Monday
	}
	sendCount := 0
	h.m = &Module{
		config:  cfg,
		store:   db,
		client:  h.fetcher,
		session: &discordgo.Session{},
		now:     func() time.Time { return h.now },
		ops: discordOps{
			Respond: func(_ *discordgo.Session, _ *discordgo.Interaction, resp *discordgo.InteractionResponse) error {
				h.responses = append(h.responses, resp)
				return nil
			},
			EditResponse: func(_ *discordgo.Session, _ *discordgo.Interaction, edit *discordgo.WebhookEdit) error {
				h.edits = append(h.edits, edit)
				return nil
			},
			FollowupCreate: func(_ *discordgo.Session, _ *discordgo.Interaction, params *discordgo.WebhookParams) error {
				h.followups = append(h.followups, params)
				return nil
			},
			SendMessage: func(_ *discordgo.Session, channelID string, msg *discordgo.MessageSend) error {
				sendCount++
				if h.sendErrAt > 0 && sendCount == h.sendErrAt {
					return errors.New("discord send failed")
				}
				h.sent = append(h.sent, sentMsg{channelID: channelID, msg: msg})
				return nil
			},
		},
	}
	h.m.service = &Service{m: h.m}
	return h
}

func sampleSnapshot() *Snapshot {
	return &Snapshot{
		Sections: map[string][]Game{
			SectionXboxAdded: {
				{
					Service: ServiceXbox, ItemID: "X1", ItemIDs: []string{"X1"}, Title: "ARC Raiders",
					OnPC: true, OnXbox: true, HasOnlineCoop: true,
					Tiers:    []string{XboxTierPremium, XboxTierUltimate, XboxTierPC},
					JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
					StoreURL: "https://www.xbox.com/games/store/-/X1",
				},
			},
			SectionXboxComing: {
				{
					Service: ServiceXbox, ItemID: "X2", ItemIDs: []string{"X2"}, Title: "The Precinct",
					OnPC: true, OnXbox: true,
					ComingDate: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
					StoreURL:   "https://www.xbox.com/games/store/-/X2",
				},
			},
			SectionXboxLeaving: {
				{
					Service: ServiceXbox, ItemID: "X3", ItemIDs: []string{"X3"}, Title: "Monster Sanctuary",
					OnXbox: true, Tiers: []string{XboxTierEssential, XboxTierPremium, XboxTierUltimate},
					LeaveDate: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
					StoreURL:  "https://www.xbox.com/games/store/-/X3",
				},
			},
			SectionXboxEAPlay: {
				{
					Service: ServiceXbox, ItemID: "EA1", ItemIDs: []string{"EA1"}, Title: "Battlefield 6",
					OnXbox: true, IsEAPlay: true, Tiers: []string{XboxTierEAPlay},
					StoreURL: "https://www.xbox.com/games/store/-/EA1",
				},
			},
			SectionPSMonthly: {
				{
					Service: ServicePlayStation, ItemID: "PS1", ItemIDs: []string{"PS1"}, Title: "Tony Hawk 3+4",
					OnPS5: true, OnPS4: true, Tiers: []string{PSTierEssential},
					StoreURL: "https://store.playstation.com/en-us/concept/10009018",
				},
			},
			SectionPSCatalog: {
				{
					Service: ServicePlayStation, ItemID: "PS2", ItemIDs: []string{"PS2"}, Title: "Death Stranding 2",
					OnPS5: true, Tiers: []string{PSTierExtra},
					StoreURL: "https://store.playstation.com/en-us/concept/10001538",
				},
			},
			SectionPSClassics: {
				{
					Service: ServicePlayStation, ItemID: "PS3", ItemIDs: []string{"PS3"}, Title: "Sly Cooper",
					OnPS5: true, OnPS4: true, Tiers: []string{PSTierPremium},
					StoreURL: "https://store.playstation.com/en-us/concept/200",
				},
			},
		},
	}
}

func modInteraction(sub string, opts ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			GuildID:   "guild1",
			ChannelID: "cmd-chan",
			Member: &discordgo.Member{
				Permissions: discordgo.PermissionBanMembers,
				User:        &discordgo.User{ID: "mod1"},
			},
			Type: discordgo.InteractionApplicationCommand,
			Data: discordgo.ApplicationCommandInteractionData{
				Name: "gamesubs",
				Options: []*discordgo.ApplicationCommandInteractionDataOption{
					{
						Name:    sub,
						Type:    discordgo.ApplicationCommandOptionSubCommand,
						Options: opts,
					},
				},
			},
		},
	}
}

func TestSchedulerPerServiceSeedingAndCombinedDigest(t *testing.T) {
	// Start with Xbox only enabled.
	h := newHarness(t, map[string]any{"gamesubs_services": ServiceXbox}, sampleSnapshot())

	// First tick seeds Xbox silently.
	require.NoError(t, h.m.tick())
	require.Empty(t, h.sent)

	// Admin later enables both Xbox & PlayStation.
	require.NoError(t, h.m.config.ForGuild("guild1").SetOverride(config.KeyGameSubsServices, ServiceBoth, "mod1"))

	// Next tick seeds PlayStation silently (without dumping all existing PS games!) and doesn't fire before Tuesday 17:00.
	h.now = time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Empty(t, h.sent)

	// Add 1 new Xbox game + 1 new PS Monthly game and hit Tuesday 17:00 UTC.
	nextSnap := sampleSnapshot()
	nextSnap.Sections[SectionXboxAdded] = append([]Game{{
		Service: ServiceXbox, ItemID: "XNEW", ItemIDs: []string{"XNEW"}, Title: "Hela: of Mice & Magic",
		OnPC: true, OnXbox: true, Tiers: []string{XboxTierUltimate, XboxTierPC},
		JoinDate: time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC),
		StoreURL: "https://www.xbox.com/games/store/-/XNEW",
	}}, nextSnap.Sections[SectionXboxAdded]...)
	nextSnap.Sections[SectionPSMonthly] = append([]Game{{
		Service: ServicePlayStation, ItemID: "PSNEW", ItemIDs: []string{"PSNEW"}, Title: "New PS Monthly",
		OnPS5: true, Tiers: []string{PSTierEssential},
		StoreURL: "https://store.playstation.com/en-us/concept/999",
	}}, nextSnap.Sections[SectionPSMonthly]...)
	h.fetcher.snap = nextSnap

	h.now = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Len(t, h.sent, 1)
	require.Equal(t, "subs-chan", h.sent[0].channelID)
	require.Len(t, h.sent[0].msg.Embeds, 2, "both Xbox and PlayStation updates should appear in the scheduled digest")
	require.Contains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "Hela: of Mice & Magic")
	require.Contains(t, h.sent[0].msg.Embeds[1].Fields[0].Value, "New PS Monthly")
	require.NotContains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "ARC Raiders")
	require.NotContains(t, h.sent[0].msg.Embeds[1].Fields[0].Value, "Tony Hawk 3+4")
}

func TestSchedulerRetainsUnseenStatusForOmittedTitles(t *testing.T) {
	// Cap at 1 item per section so the 2nd new game is omitted and must remain unseen.
	h := newHarness(t, map[string]any{
		"gamesubs_services":  ServiceXbox,
		"gamesubs_max_items": 1,
	}, sampleSnapshot())

	require.NoError(t, h.m.tick()) // seeds baseline

	nextSnap := sampleSnapshot()
	nextSnap.Sections[SectionXboxAdded] = append([]Game{
		{
			Service: ServiceXbox, ItemID: "NEW1", ItemIDs: []string{"NEW1"}, Title: "First New Game",
			OnPC: true, Tiers: []string{XboxTierPC}, StoreURL: "https://www.xbox.com/games/store/-/NEW1",
		},
		{
			Service: ServiceXbox, ItemID: "NEW2", ItemIDs: []string{"NEW2"}, Title: "Second New Game",
			OnPC: true, Tiers: []string{XboxTierPC}, StoreURL: "https://www.xbox.com/games/store/-/NEW2",
		},
	}, nextSnap.Sections[SectionXboxAdded]...)
	h.fetcher.snap = nextSnap

	// Tuesday 17:00 posts NEW1; NEW2 is capped and must NOT be marked seen.
	h.now = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Len(t, h.sent, 1)
	require.Contains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "First New Game")
	require.NotContains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "Second New Game")

	seen, err := h.db.GameSubsSeenIDs("guild1", SectionXboxAdded)
	require.NoError(t, err)
	require.True(t, seen["NEW1"])
	require.False(t, seen["NEW2"], "omitted title must remain unseen for next run")

	// Next Tuesday picks up NEW2!
	h.now = time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Len(t, h.sent, 2)
	require.Contains(t, h.sent[1].msg.Embeds[0].Fields[0].Value, "Second New Game")
}

func TestManualRunMultiMessagePreviewAndEAPlayUnseenTracking(t *testing.T) {
	// Build a big snapshot that forces multi-message output for preview.
	bigSnap := sampleSnapshot()
	var many []Game
	for i := 1; i <= 45; i++ {
		many = append(many, Game{
			Service: ServiceXbox, ItemID: fmt.Sprintf("BIG%02d", i), ItemIDs: []string{fmt.Sprintf("BIG%02d", i)},
			Title:         fmt.Sprintf("Large Digest Game Entry Number %02d", i),
			OnPC:          true, OnXbox: true, Cloud: true,
			Tiers:         []string{XboxTierPremium, XboxTierUltimate, XboxTierPC},
			Categories:    []string{"Role playing"},
			HasOnlineCoop: true, HasCrossPlay: true,
			JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			StoreURL: fmt.Sprintf("https://www.xbox.com/games/store/-/BIG%02d", i),
		})
	}
	bigSnap.Sections[SectionXboxAdded] = many

	h := newHarness(t, nil, bigSnap)

	// Ephemeral preview with max_items:45 sends part 1 via EditResponse and part 2+ via ephemeral FollowupCreate.
	h.m.handleCommand(nil, modInteraction("run",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "service", Type: discordgo.ApplicationCommandOptionString, Value: ServiceXbox},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "list", Type: discordgo.ApplicationCommandOptionString, Value: ListXboxAdded},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "max_items", Type: discordgo.ApplicationCommandOptionInteger, Value: float64(45)},
	))
	require.Len(t, h.edits, 1)
	require.NotEmpty(t, h.followups, "multi-message preview must deliver continuation parts via ephemeral follow-ups")
	for _, fu := range h.followups {
		require.NotZero(t, fu.Flags&discordgo.MessageFlagsEphemeral)
	}

	// EA Play only_unseen + post:true tracks seen history properly (no repeated posts).
	eaPost := modInteraction("run",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "list", Type: discordgo.ApplicationCommandOptionString, Value: ListXboxEAPlay},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "only_unseen", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "post", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
	)
	h.m.handleCommand(nil, eaPost)
	require.Len(t, h.sent, 1)

	// Second identical EA Play unseen run posts nothing because EA1 was marked seen!
	h.m.handleCommand(nil, eaPost)
	require.Len(t, h.sent, 1)
	require.Contains(t, *h.edits[len(h.edits)-1].Content, "nothing was posted")
}

func TestSeedDeferredAndStatus(t *testing.T) {
	h := newHarness(t, nil, sampleSnapshot())

	h.m.handleCommand(nil, modInteraction("seed",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "service", Type: discordgo.ApplicationCommandOptionString, Value: ServiceBoth},
	))
	require.Len(t, h.edits, 1)
	require.Contains(t, *h.edits[0].Content, "Seeded baseline")

	h.m.handleCommand(nil, modInteraction("status"))
	lastResp := h.responses[len(h.responses)-1]
	require.Len(t, lastResp.Data.Embeds, 1)
	require.Equal(t, "🎮 Game Subscriptions Feed Status", lastResp.Data.Embeds[0].Title)

	// Clear defers before acquiring lock and edits response cleanly.
	h.m.handleCommand(nil, modInteraction("seed",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "service", Type: discordgo.ApplicationCommandOptionString, Value: ServicePlayStation},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "clear", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
	))
	require.Len(t, h.edits, 2)
	require.Contains(t, *h.edits[1].Content, "Cleared tracked history (playstation)")

	st, err := h.db.GetGameSubsState("guild1")
	require.NoError(t, err)
	require.False(t, st.ServiceSeededAt[ServiceXbox].IsZero())
	require.True(t, st.ServiceSeededAt[ServicePlayStation].IsZero())
}
