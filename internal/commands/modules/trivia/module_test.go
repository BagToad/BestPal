package trivia

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	gid := int64(9)
	round := &database.TriviaRound{
		ID:        42,
		GameID:    &gid,
		GameName:  "Pokemon Trivia",
		TeamMode:  true,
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
	if embeds[0].Author == nil || !strings.Contains(embeds[0].Author.Name, "Pokemon Trivia") {
		t.Fatalf("expected game title label on open round embed author, got %+v", embeds[0].Author)
	}
	mainDesc := embeds[0].Description
	if embeds[0].Title != "" || embeds[0].Author.Name != "🧠 Pokemon Trivia" || strings.Contains(mainDesc, "**Game:**") {
		t.Fatalf("the game name should appear once with the brain emoji, got %+v", embeds[0])
	}
	if !strings.Contains(embeds[0].Footer.Text, "most-voted answer") || !strings.Contains(embeds[0].Footer.Text, "Ties are randomly resolved") {
		t.Fatalf("team questions must explain collective voting and tie-breaks")
	}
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
	if !strings.Contains(mainDesc, "**A.**") || !strings.Contains(mainDesc, "**B.**") {
		t.Fatalf("expected lettered options A/B in open embed, got:\n%s", mainDesc)
	}

	// Single-select vote buttons should only be the letters (no option text).
	comps := renderOpenRoundComponents(round)
	if len(comps) < 2 {
		t.Fatalf("expected vote row + control row, got %d rows", len(comps))
	}
	voteRow, ok := comps[0].(discordgo.ActionsRow)
	if !ok || len(voteRow.Components) != 2 {
		t.Fatalf("expected 2 vote buttons in first row, got %+v", comps[0])
	}
	btnA := voteRow.Components[0].(discordgo.Button)
	btnB := voteRow.Components[1].(discordgo.Button)
	if btnA.Label != "A" || btnB.Label != "B" {
		t.Fatalf("expected letter-only vote buttons A and B, got %q and %q", btnA.Label, btnB.Label)
	}
}

func TestClosedRoundRevealsAnswersCountsAndVoters(t *testing.T) {
	db, err := database.NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	m := New(&types.Dependencies{DB: db})

	round, err := db.CreateTriviaRound(&database.TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "host-1", Title: "Quick Math", Question: "2 + 2?",
	}, []database.TriviaOption{
		{Position: 1, Label: "3", IsCorrect: false},
		{Position: 2, Label: "4", IsCorrect: true},
	})
	if err != nil {
		t.Fatalf("CreateTriviaRound: %v", err)
	}

	_, _ = db.RecordTriviaVote(round.ID, "winner-1", []int64{round.Options[1].ID}, true)
	_, _ = db.RecordTriviaVote(round.ID, "loser-1", []int64{round.Options[0].ID}, false)

	// Host live view while open should show who voted for what.
	liveRes, err := db.GetTriviaRoundResults(round.ID)
	if err != nil {
		t.Fatalf("GetTriviaRoundResults: %v", err)
	}
	hostEmbed := renderHostTrackerEmbed(liveRes)
	if !strings.Contains(hostEmbed.Description, "<@winner-1>") || !strings.Contains(hostEmbed.Description, "<@loser-1>") {
		t.Fatalf("host live tracker should show all voters while open:\n%s", hostEmbed.Description)
	}
	if !strings.Contains(hostEmbed.Description, "**A.**") || !strings.Contains(hostEmbed.Description, "**B.**") {
		t.Fatalf("host live tracker should use lettered options:\n%s", hostEmbed.Description)
	}

	res, err := db.CloseTriviaRound(round.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("CloseTriviaRound: %v", err)
	}

	closedEmbeds := renderClosedRoundEmbeds(res)
	if len(closedEmbeds) != 1 {
		t.Fatalf("expected 1 closed embed, got %d", len(closedEmbeds))
	}
	if closedEmbeds[0].Author == nil || !strings.Contains(closedEmbeds[0].Author.Name, "Quick Math") {
		t.Fatalf("closed embed should show individual round title badge, got %+v", closedEmbeds[0].Author)
	}
	if !strings.Contains(closedEmbeds[0].Description, "**B.** **4** ✅") {
		t.Fatalf("closed embed should mark correct lettered option:\n%s", closedEmbeds[0].Description)
	}
	if !strings.Contains(closedEmbeds[0].Description, "`1` (50%)") {
		t.Fatalf("closed embed should show final vote counts:\n%s", closedEmbeds[0].Description)
	}
	if !strings.Contains(closedEmbeds[0].Description, "<@winner-1>") || !strings.Contains(closedEmbeds[0].Description, "<@loser-1>") {
		t.Fatalf("closed embed should show who voted for what:\n%s", closedEmbeds[0].Description)
	}

	announcement := m.buildRevealAnnouncement(res)
	if !strings.Contains(announcement, "**A.** 3 (`1`): <@loser-1>") {
		t.Fatalf("announcement should show who voted for A:\n%s", announcement)
	}
	if !strings.Contains(announcement, "**B.** 4 ✅ (`1`): <@winner-1>") {
		t.Fatalf("announcement should show who voted for B:\n%s", announcement)
	}
	if !strings.Contains(announcement, "🎉 **Got it right (1):** <@winner-1>") {
		t.Fatalf("announcement should highlight winner-1 in Got it right section:\n%s", announcement)
	}
}

func TestEndedTeamGamePingsPlayersAndKeepsTrophyOnlyThere(t *testing.T) {
	game := &database.TriviaGame{ID: 7, Name: "Pokemon Trivia"}
	teams := []database.TriviaTeam{
		{ID: 1, Name: "Red", Emoji: "🔴", Score: 4, MemberIDs: []string{"u1", "u2"}},
		{ID: 2, Name: "Blue", Emoji: "🔵", Score: 2, MemberIDs: []string{"u3"}},
	}

	embed := buildEndedTeamGameEmbed(game, teams)
	if !strings.Contains(embed.Title, "🏆 Team Trivia Ended: Pokemon Trivia") {
		t.Fatalf("expected trophy on ended game title, got %q", embed.Title)
	}
	for _, want := range []string{"<@u1>", "<@u2>", "<@u3>"} {
		if !strings.Contains(embed.Description, want) {
			t.Fatalf("ended embed should mention %s:\n%s", want, embed.Description)
		}
	}

	ping := buildEndedTeamGamePingContent(teams)
	if ping != "<@u1> <@u2> <@u3>" {
		t.Fatalf("expected ping content with all team players, got %q", ping)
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
	d.ActiveGame = &database.TriviaGame{ID: 1, Name: "Geography", Status: database.TriviaGameStatusActive}
	if msg := d.validateForPost(); msg != "" {
		t.Fatalf("expected valid draft, got error: %s", msg)
	}
	d.ActiveGame.Name = ""
	if msg := d.validateForPost(); msg == "" {
		t.Fatal("expected an unnamed active game to be rejected")
	}

	d.TeamMode = true
	d.ActiveGame = nil
	if msg := d.validateForPost(); msg == "" {
		t.Fatal("expected team mode without active game to fail validation")
	}
}

func TestParseComponentEmojiValidation(t *testing.T) {
	valid := []string{"🔥", "❤️", "1️⃣", "🇺🇸", "<:pepe:123456>", "<a:dance:789012>"}
	for _, raw := range valid {
		if parseComponentEmoji(raw) == nil {
			t.Errorf("expected %q to be accepted as a component emoji", raw)
		}
	}
	invalid := []string{"", "hello", "é", "🔥 hello", "café", "123"}
	for _, raw := range invalid {
		if parseComponentEmoji(raw) != nil {
			t.Errorf("expected %q to be rejected as a component emoji", raw)
		}
	}
}

func TestOpenRoundFullQuestionAndTenthOptionImageLink(t *testing.T) {
	longQ := strings.Repeat("Long question text ", 22) + "END_MARKER?"
	opts := make([]database.TriviaOption, 10)
	for i := 0; i < 10; i++ {
		opts[i] = database.TriviaOption{
			ID:       int64(i + 1),
			Position: i + 1,
			Label:    fmt.Sprintf("Opt %d", i+1),
			ImageURL: fmt.Sprintf("https://example.com/img%d.png", i+1),
		}
	}
	round := &database.TriviaRound{
		ID:       1,
		Question: longQ,
		Options:  opts,
	}

	embeds := renderOpenRoundEmbeds(round, 0)
	if len(embeds) != 10 {
		t.Fatalf("expected 10 embeds (1 main + 9 option images), got %d", len(embeds))
	}
	if !strings.Contains(embeds[0].Description, "END_MARKER?") {
		t.Fatalf("expected full untruncated question in open embed description")
	}
	if !strings.Contains(embeds[0].Description, "https://example.com/img10.png") {
		t.Fatalf("expected 10th option image URL to be linked in main embed description:\n%s", embeds[0].Description)
	}
}

func TestRevealAnnouncementChunksMentionsAndLength(t *testing.T) {
	m := New(&types.Dependencies{})
	winners := make([]string, 135)
	for i := range winners {
		winners[i] = fmt.Sprintf("100000000000000%03d", i)
	}
	res := &database.TriviaRoundResults{
		Round: &database.TriviaRound{
			ID:       9,
			Question: "Who wins?",
			Options: []database.TriviaOption{
				{ID: 1, Position: 1, Label: "Everyone", IsCorrect: true},
			},
		},
		TotalVoters:      len(winners),
		OptionVoteCounts: map[int64]int{1: len(winners)},
		OptionVoters:     map[int64][]string{1: winners},
		CorrectUserIDs:   winners,
	}

	msgs := m.buildRevealAnnouncementMessages(res)
	if len(msgs) < 2 {
		t.Fatalf("expected at least 2 chunked messages for 135 winners, got %d", len(msgs))
	}
	totalMentioned := 0
	for idx, msg := range msgs {
		if len(msg.Content) > 2000 {
			t.Errorf("chunk %d exceeds 2000 chars (%d)", idx, len(msg.Content))
		}
		if msg.AllowedMentions != nil && len(msg.AllowedMentions.Users) > 100 {
			t.Errorf("chunk %d exceeds 100 allowed mention users (%d)", idx, len(msg.AllowedMentions.Users))
		}
		if msg.AllowedMentions != nil {
			totalMentioned += len(msg.AllowedMentions.Users)
		}
	}
	if totalMentioned != len(winners) {
		t.Fatalf("expected %d total mentioned winners across chunks, got %d", len(winners), totalMentioned)
	}
}

func TestClosedRoundAndHostTrackerPreserveAllOptionsWithLargeVoters(t *testing.T) {
	longQ := strings.Repeat("Q", 500)
	opts := make([]database.TriviaOption, 10)
	counts := make(map[int64]int)
	voters := make(map[int64][]string)
	for i := 0; i < 10; i++ {
		id := int64(i + 1)
		opts[i] = database.TriviaOption{
			ID:        id,
			Position:  i + 1,
			Label:     fmt.Sprintf("Option-%d-%s", i+1, strings.Repeat("x", 60)),
			IsCorrect: i == 9,
		}
		counts[id] = 40
		for v := 0; v < 40; v++ {
			voters[id] = append(voters[id], fmt.Sprintf("10000000000000%02d%02d", i, v))
		}
	}
	res := &database.TriviaRoundResults{
		Round: &database.TriviaRound{
			ID:       42,
			Question: longQ,
			Status:   database.TriviaRoundStatusClosed,
			Options:  opts,
		},
		TotalVoters:      400,
		OptionVoteCounts: counts,
		OptionVoters:     voters,
		CorrectUserIDs:   voters[10],
	}

	closed := renderClosedRoundEmbeds(res)[0]
	if utf8.RuneCountInString(closed.Description) > 4096 {
		t.Fatalf("closed embed description exceeds 4096 chars: %d", utf8.RuneCountInString(closed.Description))
	}
	if !strings.Contains(closed.Description, "Option-10-") || !strings.Contains(closed.Description, "**Final Voters:** 400") {
		t.Fatalf("closed embed truncated final option or totals")
	}

	host := renderHostTrackerEmbed(res)
	if utf8.RuneCountInString(host.Description) > 4096 {
		t.Fatalf("host tracker embed description exceeds 4096 chars: %d", utf8.RuneCountInString(host.Description))
	}
	if !strings.Contains(host.Description, "Option-10-") {
		t.Fatalf("host tracker embed truncated final option")
	}
}

func TestEndedTeamGameEmbedBoundsLargeRosters(t *testing.T) {
	bigRoster := make([]string, 220)
	for i := range bigRoster {
		bigRoster[i] = fmt.Sprintf("200000000000000%03d", i)
	}
	teams := []database.TriviaTeam{
		{ID: 1, Name: "Giant Team", Emoji: "🔴", Score: 10, MemberIDs: bigRoster},
		{ID: 2, Name: "Second Team", Emoji: "🔵", Score: 5, MemberIDs: []string{"300000000000000001"}},
	}
	embed := buildEndedTeamGameEmbed(&database.TriviaGame{ID: 1, CreatorID: "host-1", Name: "Big Game"}, teams)
	if len(embed.Description) > 4096 {
		t.Fatalf("ended team embed exceeds 4096: %d", len(embed.Description))
	}
	if !strings.Contains(embed.Description, "Second Team") || !strings.Contains(embed.Description, "🥈") {
		t.Fatalf("second team standings were truncated by first team's roster:\n%s", embed.Description)
	}
}

func TestFormatVoterMentionsZeroBudgetReturnsEmpty(t *testing.T) {
	if got := formatVoterMentions([]string{"u1", "u2"}, 0); got != "" {
		t.Fatalf("expected empty string for zero mention budget, got %q", got)
	}
	if got := formatVoterMentions([]string{"u1", "u2"}, -5); got != "" {
		t.Fatalf("expected empty string for negative mention budget, got %q", got)
	}
}
