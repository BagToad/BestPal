package trivia

import (
	"strings"
	"testing"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

func TestIsVoteCorrect(t *testing.T) {
	opts := []database.TriviaOption{
		{ID: 10, Position: 1, Label: "A", IsCorrect: true},
		{ID: 20, Position: 2, Label: "B", IsCorrect: false},
		{ID: 30, Position: 3, Label: "C", IsCorrect: true},
	}

	// Single-select: any single correct option counts as right.
	if !isVoteCorrect(opts, []int64{10}, false) {
		t.Fatal("expected single-select option 10 to be correct")
	}
	if !isVoteCorrect(opts, []int64{30}, false) {
		t.Fatal("expected single-select option 30 to be correct")
	}
	if isVoteCorrect(opts, []int64{20}, false) {
		t.Fatal("expected single-select option 20 to be incorrect")
	}
	if isVoteCorrect(opts, []int64{10, 30}, false) {
		t.Fatal("expected single-select with 2 options to be rejected")
	}

	// Multi-select: must match the exact set of correct options.
	if !isVoteCorrect(opts, []int64{10, 30}, true) {
		t.Fatal("expected multi-select {10, 30} to be correct")
	}
	if isVoteCorrect(opts, []int64{10}, true) {
		t.Fatal("expected partial multi-select {10} to be incorrect")
	}
	if isVoteCorrect(opts, []int64{10, 20, 30}, true) {
		t.Fatal("expected superset multi-select {10, 20, 30} to be incorrect")
	}
}

func TestParseComponentEmoji(t *testing.T) {
	if e := parseComponentEmoji("🔥"); e == nil || e.Name != "🔥" || e.ID != "" {
		t.Fatalf("expected unicode emoji, got %+v", e)
	}
	if e := parseComponentEmoji("<:party:123456789>"); e == nil || e.Name != "party" || e.ID != "123456789" || e.Animated {
		t.Fatalf("expected custom static emoji, got %+v", e)
	}
	if e := parseComponentEmoji("<a:spin:987654321>"); e == nil || e.Name != "spin" || e.ID != "987654321" || !e.Animated {
		t.Fatalf("expected custom animated emoji, got %+v", e)
	}
	if e := parseComponentEmoji("plainword"); e != nil {
		t.Fatalf("expected nil for plain ASCII word, got %+v", e)
	}
	if e := parseComponentEmoji(""); e != nil {
		t.Fatalf("expected nil for empty string, got %+v", e)
	}
}

func TestOpenRoundHidesCountsAndCorrectAnswers(t *testing.T) {
	ends := time.Unix(1800000000, 0).UTC()
	round := &database.TriviaRound{
		ID:        42,
		Question:  "Best starter?",
		PhotoURL:  "https://example.com/q.png",
		EndsAt:    &ends,
		CreatorID: "host-1",
		Options: []database.TriviaOption{
			{ID: 1, Position: 1, Label: "Bulbasaur", Emoji: "🌿", ImageURL: "https://example.com/bulba.png", IsCorrect: true},
			{ID: 2, Position: 2, Label: "Charmander", Emoji: "🔥", IsCorrect: false},
		},
	}

	embeds := renderOpenRoundEmbeds(round, 7)
	if len(embeds) != 2 {
		t.Fatalf("expected 2 embeds (main + 1 option pic), got %d", len(embeds))
	}
	mainDesc := embeds[0].Description
	if !strings.Contains(mainDesc, "7 people have voted") {
		t.Fatalf("expected total voter count in open embed, got:\n%s", mainDesc)
	}
	if strings.Contains(mainDesc, "✅") {
		t.Fatalf("open round embed must not reveal correct answers:\n%s", mainDesc)
	}
	if embeds[0].Image == nil || embeds[0].Image.URL != "https://example.com/q.png" {
		t.Fatalf("expected question photo on main embed")
	}
	if embeds[1].Image == nil || embeds[1].Image.URL != "https://example.com/bulba.png" {
		t.Fatalf("expected option picture on secondary embed")
	}
}

func TestClosedRoundRevealsAnswersCountsAndPingsWinners(t *testing.T) {
	db, err := database.NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	m := New(&types.Dependencies{DB: db})

	round, err := db.CreateTriviaRound(&database.TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "host-1", Question: "2 + 2?",
	}, []database.TriviaOption{
		{Position: 1, Label: "3", IsCorrect: false},
		{Position: 2, Label: "4", IsCorrect: true},
	})
	if err != nil {
		t.Fatalf("CreateTriviaRound: %v", err)
	}

	_, _ = db.RecordTriviaVote(round.ID, "winner-1", []int64{round.Options[1].ID}, true)
	_, _ = db.RecordTriviaVote(round.ID, "loser-1", []int64{round.Options[0].ID}, false)

	res, err := db.CloseTriviaRound(round.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("CloseTriviaRound: %v", err)
	}

	closedEmbeds := renderClosedRoundEmbeds(res)
	if len(closedEmbeds) != 1 {
		t.Fatalf("expected 1 closed embed, got %d", len(closedEmbeds))
	}
	if !strings.Contains(closedEmbeds[0].Description, "**4** ✅") {
		t.Fatalf("closed embed should mark correct option:\n%s", closedEmbeds[0].Description)
	}
	if !strings.Contains(closedEmbeds[0].Description, "`1` (50%)") {
		t.Fatalf("closed embed should show final vote counts:\n%s", closedEmbeds[0].Description)
	}

	announcement := m.buildRevealAnnouncement(res)
	if !strings.Contains(announcement, "<@winner-1>") {
		t.Fatalf("announcement should ping winner-1:\n%s", announcement)
	}
	if strings.Contains(announcement, "<@loser-1>") {
		t.Fatalf("announcement must not ping loser-1:\n%s", announcement)
	}
}

func TestCanManageTriviaPermissions(t *testing.T) {
	m := New(&types.Dependencies{})

	creatorIx := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{User: &discordgo.User{ID: "host-1"}, Permissions: 0},
		},
	}
	if !m.canManageTrivia(creatorIx, "host-1") {
		t.Fatal("expected host to be allowed to manage trivia")
	}

	modIx := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{
				User:        &discordgo.User{ID: "mod-1"},
				Permissions: discordgo.PermissionBanMembers,
			},
		},
	}
	if !m.canManageTrivia(modIx, "host-1") {
		t.Fatal("expected moderator with BanMembers to be allowed to manage trivia")
	}

	randomIx := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{User: &discordgo.User{ID: "user-9"}, Permissions: 0},
		},
	}
	if m.canManageTrivia(randomIx, "host-1") {
		t.Fatal("expected regular user not to be allowed to end someone else's trivia round")
	}
}

func TestDraftValidation(t *testing.T) {
	m := New(&types.Dependencies{})
	d := m.newDraft("g1", "c1", "u1")

	if msg := d.validateForPost(); msg == "" {
		t.Fatal("expected blank draft to fail validation")
	}

	d.Question = "Capital of France?"
	d.OptionCount = 2
	d.Options[0] = optionDraft{Label: "Paris", IsCorrect: true}
	d.Options[1] = optionDraft{Label: "Lyon", IsCorrect: false}
	if msg := d.validateForPost(); msg != "" {
		t.Fatalf("expected valid draft, got error: %s", msg)
	}

	d.TeamMode = true
	if msg := d.validateForPost(); msg == "" {
		t.Fatal("expected team mode without active game to fail validation")
	}
}
