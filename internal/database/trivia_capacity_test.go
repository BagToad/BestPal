package database

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTriviaCapacityAcrossEnrollmentPaths(t *testing.T) {
	for _, path := range []string{"individual join", "individual vote", "team join", "host assignment"} {
		t.Run(path, func(t *testing.T) {
			db, err := NewDB(":memory:")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			teamMode := path == "team join" || path == "host assignment"
			var initialTeams []TriviaTeam
			if teamMode {
				initialTeams = []TriviaTeam{{Name: "Red"}, {Name: "Blue"}}
			}
			game, teams, err := db.CreateTriviaGame("g", "c", "host", "Quiz", initialTeams)
			require.NoError(t, err)
			for idx := range 50 {
				id := fmt.Sprintf("player-%d", idx)
				if teamMode {
					require.NoError(t, db.JoinTriviaTeam(game.ID, teams[idx%2].ID, id))
				} else {
					require.NoError(t, db.JoinTriviaGame(game.ID, id))
				}
			}
			switch path {
			case "individual join":
				require.ErrorIs(t, db.JoinTriviaGame(game.ID, "extra"), ErrTriviaGameFull)
				require.NoError(t, db.JoinTriviaGame(game.ID, "player-0"))
			case "individual vote":
				round, err := db.CreateTriviaRound(&TriviaRound{
					GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID, Question: "Question",
				}, []TriviaOption{{Label: "A", IsCorrect: true}, {Label: "B"}})
				require.NoError(t, err)
				_, err = db.RecordTriviaVote(round.ID, "extra", []int64{round.Options[0].ID}, true)
				require.ErrorIs(t, err, ErrTriviaGameFull)
				_, err = db.RecordTriviaVote(round.ID, "player-0", []int64{round.Options[0].ID}, true)
				require.NoError(t, err)
				count, err := db.CountTriviaVoters(round.ID)
				require.NoError(t, err)
				require.Equal(t, 1, count)
			case "team join":
				require.ErrorIs(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "extra"), ErrTriviaGameFull)
				require.NoError(t, db.JoinTriviaTeam(game.ID, teams[0].ID, "player-0"))
			case "host assignment":
				require.ErrorIs(t, db.MoveTriviaTeamMember(game.ID, teams[0].ID, "extra"), ErrTriviaGameFull)
				require.NoError(t, db.MoveTriviaTeamMember(game.ID, teams[1].ID, "player-0"))
			}
			players, err := db.GetTriviaPlayers(game.ID)
			require.NoError(t, err)
			require.Len(t, players, 50)
			if teamMode {
				stored, err := db.GetTriviaTeams(game.ID)
				require.NoError(t, err)
				require.Equal(t, 50, len(stored[0].MemberIDs)+len(stored[1].MemberIDs), "rejected joins must not leave a team membership behind")
			}
			other, _, err := db.CreateTriviaGame("g", "c", "host", "Other", nil)
			require.NoError(t, err)
			require.NoError(t, db.JoinTriviaGame(other.ID, "extra"), "the limit is per game")
		})
	}
}

func TestTriviaCapacityWithConcurrentJoins(t *testing.T) {
	db, err := NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	game, _, err := db.CreateTriviaGame("g", "c", "host", "Quiz", nil)
	require.NoError(t, err)
	results := make(chan error, 60)
	var wg sync.WaitGroup
	for idx := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- db.JoinTriviaGame(game.ID, fmt.Sprintf("player-%d", idx))
		}()
	}
	wg.Wait()
	close(results)
	joined := 0
	for err := range results {
		if err == nil {
			joined++
		} else {
			require.ErrorIs(t, err, ErrTriviaGameFull)
		}
	}
	require.Equal(t, 50, joined)
}
