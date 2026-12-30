package database

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTriviaTeamBallots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		multi   bool
		ballots [2][][]int
		points  [2]int
		tied    bool
	}{
		{name: "uneven teams each earn one point", ballots: [2][][]int{{{0}, {0}, {0}}, {{0}}}, points: [2]int{1, 1}},
		{name: "correct minority earns nothing", ballots: [2][][]int{{{1}, {1}, {0}}, {{0}}}, points: [2]int{0, 1}},
		{name: "no votes earns nothing", ballots: [2][][]int{{{0}}, nil}, points: [2]int{1, 0}},
		{name: "tied answers are saved", ballots: [2][][]int{{{0}, {1}}, {{1}}}, tied: true},
		{name: "multi select uses complete ballots", multi: true, ballots: [2][][]int{{{0, 2}, {0, 2}, {0}}, {{0}}}, points: [2]int{1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := NewDB(":memory:")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			game, teams, err := db.CreateTriviaGame("g", "c", "host", "Quiz", []TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
			require.NoError(t, err)
			round, err := db.CreateTriviaRound(&TriviaRound{
				GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID, Question: "Question", MultiSelect: tc.multi,
			}, []TriviaOption{{Label: "A", IsCorrect: true}, {Label: "B"}, {Label: "C", IsCorrect: tc.multi}})
			require.NoError(t, err)
			for teamIdx, ballots := range tc.ballots {
				for playerIdx, selection := range ballots {
					userID := fmt.Sprintf("team-%d-player-%d", teamIdx, playerIdx)
					require.NoError(t, db.MoveTriviaTeamMember(game.ID, teams[teamIdx].ID, userID))
					var ids []int64
					for _, idx := range selection {
						ids = append(ids, round.Options[idx].ID)
					}
					correct := len(selection) == 1 && selection[0] == 0
					if tc.multi {
						correct = len(selection) == 2 && selection[0] == 0 && selection[1] == 2
					}
					_, err := db.RecordTriviaVote(round.ID, userID, ids, correct)
					require.NoError(t, err)
				}
			}
			live, err := db.GetTriviaRoundResults(round.ID)
			require.NoError(t, err)
			require.Len(t, live.TeamResults, 2)
			require.Equal(t, len(tc.ballots[0]), live.TeamResults[0].VoterCount)
			require.Equal(t, len(tc.ballots[1]), live.TeamResults[1].MemberCount)

			closed, err := db.CloseTriviaRound(round.ID, time.Now())
			require.NoError(t, err)
			require.Equal(t, tc.tied, closed.TeamResults[0].Tied)
			if tc.tied {
				require.Len(t, closed.TeamResults[0].OptionIDs, 1)
				require.Contains(t, []int64{round.Options[0].ID, round.Options[1].ID}, closed.TeamResults[0].OptionIDs[0])
				require.Equal(t, closed.TeamResults[0].OptionIDs[0] == round.Options[0].ID, closed.TeamResults[0].IsCorrect)
			} else {
				for idx, points := range tc.points {
					require.Equal(t, points, closed.TeamPointsAdded[teams[idx].ID])
				}
			}
			reloaded, err := db.GetTriviaRoundResults(round.ID)
			require.NoError(t, err)
			require.Equal(t, closed.TeamResults, reloaded.TeamResults)
			require.Equal(t, closed.TeamPointsAdded, reloaded.TeamPointsAdded)
			_, err = db.CloseTriviaRound(round.ID, time.Now())
			require.ErrorIs(t, err, ErrTriviaRoundClosed)
			scoredTeams, err := db.GetTriviaTeams(game.ID)
			require.NoError(t, err)
			for idx, team := range scoredTeams {
				require.Equal(t, closed.TeamPointsAdded[teams[idx].ID], team.Score)
			}
		})
	}
}

func TestTriviaEnrollmentAndTeamBalance(t *testing.T) {
	db, err := NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	game, teams, err := db.CreateTriviaGame("g", "c", "host", "Quiz", []TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "one"))
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "two"))
	require.ErrorIs(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "three"), ErrTriviaTeamFull)
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[1].ID, "three"))
	require.ErrorIs(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "three"), ErrTriviaTeamFull, "a switch must account for leaving the smaller team")
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[1].ID, "four"))
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "five"))
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "six"))
	require.ErrorIs(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "seven"), ErrTriviaTeamFull)

	other, otherTeams, err := db.CreateTriviaGame("g", "c", "other", "Other", []TriviaTeam{{Name: "Other A"}, {Name: "Other B"}})
	require.NoError(t, err)
	require.NotEqual(t, game.ID, other.ID)
	require.ErrorIs(t, db.JoinTriviaTeam(game.ID, otherTeams[0].ID, "outsider"), ErrTriviaTeamNotFound)
	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID, Question: "Question",
	}, []TriviaOption{{Label: "Right", IsCorrect: true}, {Label: "Wrong"}})
	require.NoError(t, err)
	_, err = db.RecordTriviaVote(round.ID, "outsider", []int64{round.Options[0].ID}, true)
	require.ErrorIs(t, err, ErrTriviaNotOnTeam)
	require.NoError(t, db.CloseTriviaEnrollment(game.ID))
	require.ErrorIs(t, db.JoinTriviaTeam(game.ID, teams[1].ID, "late"), ErrTriviaEnrollmentClosed)
	_, err = db.RecordTriviaVote(round.ID, "outsider", []int64{round.Options[0].ID}, true)
	require.ErrorIs(t, err, ErrTriviaEnrollmentClosed)
	require.NoError(t, db.MoveTriviaTeamMember(game.ID, teams[0].ID, "late"), "host can override enrollment and balance")
	_, err = db.RecordTriviaVote(round.ID, "late", []int64{round.Options[0].ID}, true)
	require.NoError(t, err)
	stored, err := db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.True(t, stored.EnrollmentClosed)
	_, err = db.EndTriviaGame(game.ID, time.Now())
	require.ErrorIs(t, err, ErrTriviaGameHasOpenRound)
}

func TestTriviaIndividualQueueSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trivia.db")
	db, err := NewDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, _, err = db.CreateTriviaGame("g", "c", "host", "  ", nil)
	require.ErrorIs(t, err, ErrTriviaGameNameRequired)
	game, _, err := db.CreateTriviaGame("g", "c", "host", "Solo", nil)
	require.NoError(t, err)
	require.False(t, game.TeamMode)
	require.NoError(t, db.JoinTriviaGame(game.ID, "watcher"))
	queue := func(question string) *TriviaRound {
		t.Helper()
		round, err := db.CreateTriviaRound(&TriviaRound{
			GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID,
			Question: question, Status: TriviaRoundStatusQueued, DurationSeconds: 43200,
		}, []TriviaOption{{Label: "Right", IsCorrect: true}, {Label: "Wrong"}})
		require.NoError(t, err)
		return round
	}
	first := queue("First")
	second := queue("Second")
	third := queue("Third")
	claimed, err := db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, claimed.ID)
	require.Equal(t, TriviaRoundStatusPosting, claimed.Status)
	require.Nil(t, claimed.EndsAt)
	require.Equal(t, []string{"watcher"}, claimed.NotificationUserIDs)
	again, err := db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)
	_, err = db.RecordTriviaVote(first.ID, "too-early", []int64{first.Options[0].ID}, true)
	require.ErrorIs(t, err, ErrTriviaRoundClosed)
	require.NoError(t, db.Close())
	db, err = NewDB(path)
	require.NoError(t, err)
	claimed, err = db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, claimed.ID)
	now := time.Now().UTC().Truncate(time.Second)
	published, err := db.PublishTriviaRound(first.ID, "message-1", now)
	require.NoError(t, err)
	require.Equal(t, now.Add(12*time.Hour), *published.EndsAt)
	next, err := db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Nil(t, next)
	_, err = db.RecordTriviaVote(first.ID, "winner", []int64{first.Options[0].ID}, true)
	require.NoError(t, err)
	_, err = db.CloseTriviaRound(first.ID, now)
	require.NoError(t, err)
	next, err = db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Nil(t, next, "reveal delivery precedes the next question")
	require.NoError(t, db.MarkTriviaRoundAnnouncementSent(first.ID))
	next, err = db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.Equal(t, second.ID, next.ID)
	require.ElementsMatch(t, []string{"watcher", "winner"}, next.NotificationUserIDs)
	_, err = db.PublishTriviaRound(second.ID, "message-2", now.Add(24*time.Hour))
	require.NoError(t, err)
	_, err = db.CloseTriviaRound(second.ID, now.Add(24*time.Hour))
	require.NoError(t, err)
	_, err = db.EndTriviaGame(game.ID, now.Add(24*time.Hour))
	require.NoError(t, err)
	cancelled, err := db.GetTriviaRound(third.ID)
	require.NoError(t, err)
	require.Equal(t, TriviaRoundStatusCancelled, cancelled.Status)
	players, err := db.GetTriviaPlayers(game.ID)
	require.NoError(t, err)
	require.Equal(t, []TriviaPlayer{{UserID: "winner", Score: 1}, {UserID: "watcher", Score: 0}}, players)
	_, err = db.ClaimNextTriviaRound(game.ID)
	require.ErrorIs(t, err, ErrTriviaGameEnded)
	require.ErrorIs(t, db.JoinTriviaGame(game.ID, "late"), ErrTriviaGameEnded)
}

func TestTriviaRoundLifecycleAndVoteLocking(t *testing.T) {
	db, err := NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	endsAt := time.Now().UTC().Add(5 * time.Minute)
	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID:     "guild-1",
		ChannelID:   "chan-1",
		CreatorID:   "host-1",
		Question:    "Which planet is known as the Red Planet?",
		PhotoURL:    "https://example.com/mars.png",
		MultiSelect: false,
		EndsAt:      &endsAt,
	}, []TriviaOption{
		{Position: 1, Label: "Venus", Emoji: "💛", IsCorrect: false},
		{Position: 2, Label: "Mars", Emoji: "🔴", ImageURL: "https://example.com/opt-mars.png", IsCorrect: true},
		{Position: 3, Label: "Jupiter", Emoji: "🟠", IsCorrect: false},
	})
	if err != nil {
		t.Fatalf("CreateTriviaRound: %v", err)
	}
	if len(round.Options) != 3 {
		t.Fatalf("expected 3 options, got %d", len(round.Options))
	}

	if err := db.SetTriviaRoundMessageID(round.ID, "msg-123"); err != nil {
		t.Fatalf("SetTriviaRoundMessageID: %v", err)
	}

	// User 1 locks in correct option (Mars).
	total, err := db.RecordTriviaVote(round.ID, "user-1", []int64{round.Options[1].ID}, true)
	if err != nil {
		t.Fatalf("RecordTriviaVote user-1: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected total voters 1, got %d", total)
	}

	// User 1 cannot change or re-submit their vote.
	_, err = db.RecordTriviaVote(round.ID, "user-1", []int64{round.Options[0].ID}, false)
	if !errors.Is(err, ErrTriviaAlreadyVoted) {
		t.Fatalf("expected ErrTriviaAlreadyVoted, got %v", err)
	}

	// User 2 locks in wrong option (Venus).
	total, err = db.RecordTriviaVote(round.ID, "user-2", []int64{round.Options[0].ID}, false)
	if err != nil {
		t.Fatalf("RecordTriviaVote user-2: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected total voters 2, got %d", total)
	}

	// Close the round atomically.
	res, err := db.CloseTriviaRound(round.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("CloseTriviaRound: %v", err)
	}
	if res.TotalVoters != 2 {
		t.Fatalf("expected TotalVoters=2, got %d", res.TotalVoters)
	}
	if res.OptionVoteCounts[round.Options[1].ID] != 1 || res.OptionVoteCounts[round.Options[0].ID] != 1 {
		t.Fatalf("unexpected option counts: %+v", res.OptionVoteCounts)
	}
	if len(res.CorrectUserIDs) != 1 || res.CorrectUserIDs[0] != "user-1" {
		t.Fatalf("unexpected correct users: %+v", res.CorrectUserIDs)
	}

	// Closing a second time must return ErrTriviaRoundClosed (prevents double-announcements).
	_, err = db.CloseTriviaRound(round.ID, time.Now().UTC())
	if !errors.Is(err, ErrTriviaRoundClosed) {
		t.Fatalf("expected ErrTriviaRoundClosed on second close, got %v", err)
	}

	// Voting after close must fail with ErrTriviaRoundClosed.
	_, err = db.RecordTriviaVote(round.ID, "user-3", []int64{round.Options[1].ID}, true)
	if !errors.Is(err, ErrTriviaRoundClosed) {
		t.Fatalf("expected ErrTriviaRoundClosed after close, got %v", err)
	}
}

func TestTriviaExpiredRoundDiscovery(t *testing.T) {
	db, err := NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	now := time.Now().UTC()
	past := now.Add(-1 * time.Minute)
	future := now.Add(10 * time.Minute)

	rPast, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "u1", Question: "Past?", EndsAt: &past,
	}, []TriviaOption{{Position: 1, Label: "A", IsCorrect: true}, {Position: 2, Label: "B"}})
	if err != nil {
		t.Fatalf("create past round: %v", err)
	}

	_, err = db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "u1", Question: "Future?", EndsAt: &future,
	}, []TriviaOption{{Position: 1, Label: "A", IsCorrect: true}, {Position: 2, Label: "B"}})
	if err != nil {
		t.Fatalf("create future round: %v", err)
	}

	_, err = db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "u1", Question: "Never?", EndsAt: nil,
	}, []TriviaOption{{Position: 1, Label: "A", IsCorrect: true}, {Position: 2, Label: "B"}})
	if err != nil {
		t.Fatalf("create never round: %v", err)
	}

	expired, err := db.ListExpiredTriviaRoundIDs(now)
	if err != nil {
		t.Fatalf("ListExpiredTriviaRoundIDs: %v", err)
	}
	if len(expired) != 1 || expired[0] != rPast.ID {
		t.Fatalf("expected only past round %d, got %+v", rPast.ID, expired)
	}
}

func TestTriviaTeamGameScoringAndCleanup(t *testing.T) {
	db, err := NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	game, teams, err := db.CreateTriviaGame("g1", "c1", "host-1", "Movie Night", []TriviaTeam{
		{Name: "Red Team", Emoji: "🔴"},
		{Name: "Blue Team", Emoji: "🔵"},
	})
	if err != nil {
		t.Fatalf("CreateTriviaGame: %v", err)
	}
	if len(teams) != 2 {
		t.Fatalf("expected 2 teams, got %d", len(teams))
	}

	if err := db.JoinTriviaTeam(game.ID, teams[0].ID, "u1"); err != nil {
		t.Fatalf("JoinTriviaTeam u1: %v", err)
	}
	if err := db.JoinTriviaTeam(game.ID, teams[1].ID, "u2"); err != nil {
		t.Fatalf("JoinTriviaTeam u2: %v", err)
	}
	// Switching teams moves u2 to Red Team.
	if err := db.JoinTriviaTeam(game.ID, teams[0].ID, "u2"); err != nil {
		t.Fatalf("switch team u2: %v", err)
	}

	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "host-1", GameID: &game.ID,
		Question: "Team Q?",
	}, []TriviaOption{
		{Position: 1, Label: "Right", IsCorrect: true},
		{Position: 2, Label: "Wrong", IsCorrect: false},
	})
	if err != nil {
		t.Fatalf("CreateTriviaRound: %v", err)
	}

	if _, err := db.RecordTriviaVote(round.ID, "u1", []int64{round.Options[0].ID}, true); err != nil {
		t.Fatalf("vote u1: %v", err)
	}
	if _, err := db.RecordTriviaVote(round.ID, "u2", []int64{round.Options[0].ID}, true); err != nil {
		t.Fatalf("vote u2: %v", err)
	}

	res, err := db.CloseTriviaRound(round.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("CloseTriviaRound: %v", err)
	}
	if res.TeamPointsAdded[teams[0].ID] != 1 {
		t.Fatalf("expected Red Team +1 point, got %+v", res.TeamPointsAdded)
	}

	// Same host can run multiple active team games in the same channel simultaneously.
	game1b, _, err := db.CreateTriviaGame("g1", "c1", "host-1", "Pokemon Trivia", []TriviaTeam{
		{Name: "Pikachu", Emoji: "⚡"},
		{Name: "Eevee", Emoji: "🦊"},
	})
	if err != nil {
		t.Fatalf("CreateTriviaGame host-1 second game: %v", err)
	}
	host1Games, err := db.ListActiveTriviaGamesByCreator("c1", "host-1")
	if err != nil || len(host1Games) != 2 {
		t.Fatalf("expected 2 active games for host-1, got %d (err=%v)", len(host1Games), err)
	}
	if game1b.Name != "Pokemon Trivia" {
		t.Fatalf("expected Pokemon Trivia name, got %q", game1b.Name)
	}

	// A second host can also run their own team game in the same channel simultaneously.
	game2, _, err := db.CreateTriviaGame("g1", "c1", "host-2", "Gaming Trivia", []TriviaTeam{
		{Name: "Green Team", Emoji: "🟢"},
		{Name: "Yellow Team", Emoji: "🟡"},
	})
	if err != nil {
		t.Fatalf("CreateTriviaGame host-2: %v", err)
	}
	got2, err := db.GetActiveTriviaGameByCreator("c1", "host-2")
	if err != nil || got2 == nil || got2.ID != game2.ID || got2.Name != "Gaming Trivia" {
		t.Fatalf("expected host-2 active game %d (Gaming Trivia), got %+v (err=%v)", game2.ID, got2, err)
	}
	allActive, err := db.ListActiveTriviaGamesByChannel("c1")
	if err != nil || len(allActive) != 3 {
		t.Fatalf("expected 3 active games in channel, got %d (err=%v)", len(allActive), err)
	}

	finalTeams, err := db.EndTriviaGame(game.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("EndTriviaGame: %v", err)
	}
	if finalTeams[0].Score != 1 || len(finalTeams[0].MemberIDs) != 2 {
		t.Fatalf("unexpected final Red Team state: %+v", finalTeams[0])
	}

	// Verify host-1's first game was cleared while host-1's second game and host-2's game remain active.
	host1Remaining, err := db.ListActiveTriviaGamesByCreator("c1", "host-1")
	if err != nil || len(host1Remaining) != 1 || host1Remaining[0].ID != game1b.ID {
		t.Fatalf("expected only host-1's second game to remain active, got %+v (err=%v)", host1Remaining, err)
	}
	stillActive2, err := db.GetActiveTriviaGameByCreator("c1", "host-2")
	if err != nil || stillActive2 == nil || stillActive2.ID != game2.ID {
		t.Fatalf("expected host-2 game to remain active, got %+v (err=%v)", stillActive2, err)
	}
	remainingTeams, err := db.GetTriviaTeams(game.ID)
	if err != nil {
		t.Fatalf("GetTriviaTeams after end: %v", err)
	}
	if len(remainingTeams) != 0 {
		t.Fatalf("expected 0 teams after game end cleanup, got %d", len(remainingTeams))
	}

	// Creating a round linked to an already-ended game must be rejected.
	_, err = db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "host-1", GameID: &game.ID, Question: "Too late?",
	}, []TriviaOption{
		{Position: 1, Label: "Yes", IsCorrect: true},
		{Position: 2, Label: "No", IsCorrect: false},
	})
	if err != ErrTriviaGameEnded {
		t.Fatalf("expected ErrTriviaGameEnded when creating round for ended game, got %v", err)
	}

	// Closed rounds remain in the pending announcement queue until marked sent.
	rPending, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g1", ChannelID: "c1", CreatorID: "host-1", Question: "Retry me?",
	}, []TriviaOption{
		{Position: 1, Label: "A", IsCorrect: true},
		{Position: 2, Label: "B", IsCorrect: false},
	})
	if err != nil {
		t.Fatalf("CreateTriviaRound pending: %v", err)
	}
	if _, err := db.CloseTriviaRound(rPending.ID, time.Now().UTC()); err != nil {
		t.Fatalf("CloseTriviaRound pending: %v", err)
	}
	pendingIDs, err := db.ListPendingAnnouncementTriviaRoundIDs()
	if err != nil || len(pendingIDs) == 0 || pendingIDs[len(pendingIDs)-1] != rPending.ID {
		t.Fatalf("expected round %d in pending announcements, got %v (err=%v)", rPending.ID, pendingIDs, err)
	}
	if err := db.MarkTriviaRoundAnnouncementSent(rPending.ID); err != nil {
		t.Fatalf("MarkTriviaRoundAnnouncementSent: %v", err)
	}
	pendingAfter, err := db.ListPendingAnnouncementTriviaRoundIDs()
	if err != nil {
		t.Fatalf("ListPendingAnnouncementTriviaRoundIDs after mark: %v", err)
	}
	for _, id := range pendingAfter {
		if id == rPending.ID {
			t.Fatalf("round %d should no longer be pending after marking sent", rPending.ID)
		}
	}

	// Verify ended team game persists final standings snapshot and pending delivery flag.
	endedGameRow, err := db.GetTriviaGame(game.ID)
	if err != nil {
		t.Fatalf("GetTriviaGame ended: %v", err)
	}
	if endedGameRow.EndedAnnouncementSent {
		t.Fatalf("expected ended game %d to start with EndedAnnouncementSent=false", game.ID)
	}
	snapTeams, err := ParseFinalStandings(endedGameRow.FinalStandingsJSON)
	if err != nil || len(snapTeams) != 2 || snapTeams[0].Score != 1 {
		t.Fatalf("unexpected persisted final standings snapshot: %+v (err=%v)", snapTeams, err)
	}
	pendingGames, err := db.ListPendingEndedTriviaGameIDs()
	if err != nil || len(pendingGames) == 0 || pendingGames[0] != game.ID {
		t.Fatalf("expected ended game %d in pending ended games, got %v (err=%v)", game.ID, pendingGames, err)
	}
	if err := db.MarkTriviaGameEndedAnnouncementSent(game.ID); err != nil {
		t.Fatalf("MarkTriviaGameEndedAnnouncementSent: %v", err)
	}
	pendingGamesAfter, err := db.ListPendingEndedTriviaGameIDs()
	if err != nil {
		t.Fatalf("ListPendingEndedTriviaGameIDs after mark: %v", err)
	}
	for _, gid := range pendingGamesAfter {
		if gid == game.ID {
			t.Fatalf("game %d should no longer be pending after marking sent", game.ID)
		}
	}
}

func TestTriviaMigrationPreservesLegacyTeamGames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := NewDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	game, teams, err := db.CreateTriviaGame("g", "c", "host", "Legacy", []TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "player"))
	require.NoError(t, db.SetTriviaGameLobbyMessageID(game.ID, "lobby"))
	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID, Question: "Legacy question",
	}, []TriviaOption{{Label: "Right", IsCorrect: true}, {Label: "Wrong"}})
	require.NoError(t, err)
	require.NoError(t, db.SetTriviaRoundMessageID(round.ID, "question"))
	_, err = db.conn.Exec(`
		DROP TABLE trivia_game_players;
		ALTER TABLE trivia_games DROP COLUMN team_mode;
		ALTER TABLE trivia_games DROP COLUMN enrollment_closed;
		ALTER TABLE trivia_games DROP COLUMN pin_pending;
		ALTER TABLE trivia_games DROP COLUMN ended_announcement_sent_chunks;
		ALTER TABLE trivia_rounds DROP COLUMN duration_seconds;
		ALTER TABLE trivia_rounds DROP COLUMN team_results_json;
		ALTER TABLE trivia_rounds DROP COLUMN notification_user_ids;
		ALTER TABLE trivia_rounds DROP COLUMN notification_sent_chunks;
		ALTER TABLE trivia_rounds DROP COLUMN notification_payload;
		ALTER TABLE trivia_rounds DROP COLUMN pin_pending;
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = NewDB(path)
	require.NoError(t, err)
	migrated, err := db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.True(t, migrated.TeamMode)
	require.False(t, migrated.EnrollmentClosed)
	players, err := db.GetTriviaPlayers(game.ID)
	require.NoError(t, err)
	require.Equal(t, []TriviaPlayer{{UserID: "player"}}, players)
	loadedRound, err := db.GetTriviaRound(round.ID)
	require.NoError(t, err)
	require.True(t, loadedRound.TeamMode)
	require.Equal(t, "question", loadedRound.MessageID)
	require.Equal(t, round.Options, loadedRound.Options)
	pins, err := db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Len(t, pins, 2)
	for _, pin := range pins {
		require.True(t, pin.Pin)
	}
}

func TestTriviaFailedQuestionRetryPreservesIdentityAndProtectsOpenVotes(t *testing.T) {
	db, err := NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	game, _, err := db.CreateTriviaGame("g", "c", "host", "Quiz", nil)
	require.NoError(t, err)
	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID,
		Question: "Rejected", Status: TriviaRoundStatusQueued, DurationSeconds: 300,
	}, []TriviaOption{{Label: "A", IsCorrect: true}, {Label: "B"}})
	require.NoError(t, err)
	_, err = db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	require.NoError(t, db.MarkTriviaRoundFailed(round.ID))
	candidate := *round
	candidate.Question = "Corrected"
	retried, err := db.UpdateQueuedTriviaRound(&candidate, []TriviaOption{{Label: "C", IsCorrect: true}, {Label: "D"}})
	require.NoError(t, err)
	require.Equal(t, round.ID, retried.ID)
	require.NotEqual(t, round.Options[0].ID, retried.Options[0].ID)
	_, err = db.ClaimNextTriviaRound(game.ID)
	require.NoError(t, err)
	_, err = db.PublishTriviaRound(round.ID, "message", time.Now())
	require.NoError(t, err)
	_, err = db.RecordTriviaVote(round.ID, "player", []int64{retried.Options[0].ID}, true)
	require.NoError(t, err)
	_, err = db.UpdateQueuedTriviaRound(&candidate, round.Options)
	require.ErrorIs(t, err, ErrTriviaRoundClosed)
	require.ErrorIs(t, db.CancelQueuedTriviaRound(game.ID, round.ID), ErrTriviaRoundClosed)
	stored, err := db.GetTriviaRound(round.ID)
	require.NoError(t, err)
	require.Equal(t, "Corrected", stored.Question)
	count, err := db.CountTriviaVoters(round.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}
