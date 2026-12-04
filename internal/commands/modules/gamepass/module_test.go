package gamepass

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	responses []*discordgo.InteractionResponse
	edits     []*discordgo.WebhookEdit
	now       time.Time
}

func newHarness(t *testing.T, kv map[string]any, snap *Snapshot) *harness {
	t.Helper()
	db, err := database.NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	base := map[string]any{
		"gamerpals_server_id":          "guild1",
		"gamepass_enabled":             true,
		"gamepass_channel_id":          "gp-chan",
		"gamepass_schedule":            "0 17 * * 2", // Tuesdays 17:00
		"gamepass_timezone":            "UTC",
		"gamepass_platforms":           "both",
		"gamepass_include_coming_soon": true,
		"gamepass_include_leaving_soon": true,
		"gamepass_market":              "US",
		"gamepass_language":            "en-us",
		"gamepass_multiplayer_only":    false,
		"gamepass_max_items":           15,
	}
	for k, v := range kv {
		base[k] = v
	}

	cfg := config.NewMockConfig(base)
	cfg.SetGuildStore(db)

	h := &harness{
		db:      db,
		fetcher: &fakeFetcher{snap: snap},
		// Monday Dec 7, 2026 12:00 UTC (before Tuesday 17:00 UTC)
		now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
	}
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
			SendMessage: func(_ *discordgo.Session, channelID string, msg *discordgo.MessageSend) error {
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
			ListAdded: {
				{
					StoreID: "ID1", StoreIDs: []string{"ID1"}, Title: "ARC Raiders",
					OnPC: true, OnXbox: true, HasOnlineCoop: true,
					JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
				},
			},
			ListComing: {
				{
					StoreID: "ID2", StoreIDs: []string{"ID2"}, Title: "The Precinct",
					OnPC: true, OnXbox: true,
					ComingDate: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
				},
			},
			ListLeaving: {
				{
					StoreID: "ID3", StoreIDs: []string{"ID3"}, Title: "Monster Sanctuary",
					OnXbox:    true,
					LeaveDate: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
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
				Name: "gamepass",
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

func TestSchedulerSeedsSilentlyThenPostsOnlyNewOnCron(t *testing.T) {
	h := newHarness(t, nil, sampleSnapshot())

	// First tick on Monday seeds baseline without posting.
	require.NoError(t, h.m.tick())
	require.Empty(t, h.sent)
	require.Equal(t, 1, h.fetcher.calls)

	// Still before Tuesday 17:00: no fetch, no post.
	h.now = time.Date(2026, 12, 8, 16, 59, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Equal(t, 1, h.fetcher.calls)
	require.Empty(t, h.sent)

	// Add a new game and advance to Tuesday 17:00 UTC.
	nextSnap := sampleSnapshot()
	nextSnap.Sections[ListAdded] = append([]Game{{
		StoreID: "NEW1", StoreIDs: []string{"NEW1"}, Title: "Hela: of Mice & Magic",
		OnPC: true, OnXbox: true, HasOnlineCoop: true,
		JoinDate: time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC),
	}}, nextSnap.Sections[ListAdded]...)
	h.fetcher.snap = nextSnap

	h.now = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Len(t, h.sent, 1)
	require.Equal(t, "gp-chan", h.sent[0].channelID)
	require.Contains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "Hela: of Mice & Magic")
	require.NotContains(t, h.sent[0].msg.Embeds[0].Fields[0].Value, "ARC Raiders")

	// Next minute does not re-fire.
	h.now = h.now.Add(time.Minute)
	require.NoError(t, h.m.tick())
	require.Len(t, h.sent, 1)

	// Following Tuesday with no new games: checks catalog, posts nothing.
	h.now = time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
	require.NoError(t, h.m.tick())
	require.Equal(t, 3, h.fetcher.calls)
	require.Len(t, h.sent, 1)
}

func TestSchedulerRespectsDisabledAndErrorBackoff(t *testing.T) {
	h := newHarness(t, map[string]any{"gamepass_enabled": false}, sampleSnapshot())
	require.NoError(t, h.m.tick())
	require.Equal(t, 0, h.fetcher.calls)

	h = newHarness(t, nil, sampleSnapshot())
	h.fetcher.err = errors.New("boom")
	require.Error(t, h.m.tick())
	require.Equal(t, 1, h.fetcher.calls)

	// Within 15m error backoff, does not spam retries.
	h.now = h.now.Add(5 * time.Minute)
	require.NoError(t, h.m.tick())
	require.Equal(t, 1, h.fetcher.calls)

	// After backoff passes, retries and succeeds.
	h.fetcher.err = nil
	h.now = h.now.Add(15 * time.Minute)
	require.NoError(t, h.m.tick())
	require.Equal(t, 2, h.fetcher.calls)
}

func TestManualRunPreviewAndPost(t *testing.T) {
	h := newHarness(t, nil, sampleSnapshot())

	// Non-mod rejected.
	unauth := modInteraction("run")
	unauth.Member.Permissions = 0
	h.m.handleCommand(nil, unauth)
	require.Len(t, h.responses, 1)
	require.Contains(t, h.responses[0].Data.Content, "moderator permissions")

	// Conflicting days + since rejected before deferring.
	bad := modInteraction("run",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "days", Type: discordgo.ApplicationCommandOptionInteger, Value: float64(7)},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "since", Type: discordgo.ApplicationCommandOptionString, Value: "2026-12-01"},
	)
	h.m.handleCommand(nil, bad)
	require.Len(t, h.responses, 2)
	require.Contains(t, h.responses[1].Data.Content, "not both")

	// Ephemeral preview with market/language/since criteria.
	preview := modInteraction("run",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "list", Type: discordgo.ApplicationCommandOptionString, Value: ListAdded},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "since", Type: discordgo.ApplicationCommandOptionString, Value: "2026-12-01"},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "market", Type: discordgo.ApplicationCommandOptionString, Value: "gb"},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "language", Type: discordgo.ApplicationCommandOptionString, Value: "en-gb"},
	)
	h.m.handleCommand(nil, preview)
	require.Equal(t, "GB", h.fetcher.lastReq.Market)
	require.Equal(t, "en-gb", h.fetcher.lastReq.Language)
	require.Empty(t, h.sent)
	require.Len(t, h.edits, 1)
	require.NotNil(t, h.edits[0].Embeds)
	require.Contains(t, (*h.edits[0].Embeds)[0].Fields[0].Value, "ARC Raiders")

	// Public post to explicit channel.
	post := modInteraction("run",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "list", Type: discordgo.ApplicationCommandOptionString, Value: ListAdded},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "post", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "channel", Type: discordgo.ApplicationCommandOptionChannel, Value: "target-ch"},
		&discordgo.ApplicationCommandInteractionDataOption{Name: "mark_seen", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
	)
	h.m.handleCommand(nil, post)
	require.Len(t, h.sent, 1)
	require.Equal(t, "target-ch", h.sent[0].channelID)
	seen, err := h.db.GamePassSeenIDs("guild1", ListAdded)
	require.NoError(t, err)
	require.True(t, seen["ID1"])
}

func TestStatusAndSeedCommands(t *testing.T) {
	h := newHarness(t, nil, sampleSnapshot())

	h.m.handleCommand(nil, modInteraction("seed"))
	require.Len(t, h.edits, 1)
	require.Contains(t, *h.edits[0].Content, "Seeded Game Pass baseline")

	h.m.handleCommand(nil, modInteraction("status"))
	require.GreaterOrEqual(t, len(h.responses), 2)
	lastResp := h.responses[len(h.responses)-1]
	require.Len(t, lastResp.Data.Embeds, 1)
	require.Equal(t, "🎮 Game Pass Feed Status", lastResp.Data.Embeds[0].Title)

	h.m.handleCommand(nil, modInteraction("seed",
		&discordgo.ApplicationCommandInteractionDataOption{Name: "clear", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
	))
	require.Len(t, h.edits, 2)
	require.Contains(t, *h.edits[1].Content, "Cleared tracked Game Pass history")
	st, err := h.db.GetGamePassState("guild1")
	require.NoError(t, err)
	require.True(t, st.SeededAt.IsZero())
}

func TestSchedulerRejectsImpossibleCron(t *testing.T) {
	h := newHarness(t, map[string]any{"gamepass_schedule": "0 0 31 2 *"}, sampleSnapshot())

	// Initial tick seeds baseline.
	require.NoError(t, h.m.tick())
	require.Equal(t, 1, h.fetcher.calls)

	// Impossible cron falls back to default schedule instead of firing every minute.
	h.now = h.now.Add(time.Minute)
	require.NoError(t, h.m.tick())
	require.Equal(t, 1, h.fetcher.calls)
}

func TestRenderDigestEmbedSplitsLongSectionAcrossFields(t *testing.T) {
	games := make([]Game, 0, 15)
	for i := 1; i <= 15; i++ {
		games = append(games, Game{
			StoreID:       fmt.Sprintf("9NBLGGH%05d", i),
			StoreIDs:      []string{fmt.Sprintf("9NBLGGH%05d", i)},
			Title:         fmt.Sprintf("Awesome Game Pass Title Number %02d", i),
			OnPC:          true,
			OnXbox:        true,
			Cloud:         true,
			Categories:    []string{"Role playing"},
			HasOnlineCoop: true,
			JoinDate:      time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		})
	}

	embed := RenderDigestEmbed(FilteredDigest{
		Criteria: FilterCriteria{List: ListAdded, Platforms: config.GamePassPlatformsBoth, Market: "US"},
		Sections: []DigestSection{{Kind: ListAdded, Games: games, TotalMatched: 18}},
	}, true)

	require.Greater(t, len(embed.Fields), 1, "15 games should split across continuation fields instead of truncating into one field")
	require.Equal(t, "Added Recently (18)", embed.Fields[0].Name)
	require.Equal(t, "Added Recently (cont.)", embed.Fields[1].Name)

	var combined strings.Builder
	for _, f := range embed.Fields {
		require.LessOrEqual(t, utf8.RuneCountInString(f.Value), maxEmbedFieldLen)
		combined.WriteString(f.Value)
		combined.WriteByte('\n')
	}
	allText := combined.String()
	for i := 1; i <= 15; i++ {
		require.Contains(t, allText, fmt.Sprintf("Awesome Game Pass Title Number %02d", i))
	}
	require.Contains(t, allText, "*+3 more...*")
}
