package trivia

import (
	"strings"
	"testing"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/stretchr/testify/require"
)

func TestTriviaMissingLobbyIsRetiredWithoutRepeatedSchedulerErrors(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, teams, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	require.NoError(t, m.db.JoinTriviaTeam(game.ID, teams[0].ID, "4"))
	_, err = m.db.SQLDB().Exec(`UPDATE trivia_teams SET score = 7 WHERE id = ?`, teams[0].ID)
	require.NoError(t, err)
	h.missingMessages = map[string]bool{"10": true}
	m.service.Session = s
	require.NoError(t, m.service.sweepExpiredRounds(), "an expected deleted message must not reach the channel error reporter")
	requests := len(h.requests)
	require.NoError(t, m.service.sweepExpiredRounds())
	restarted := New(&types.Dependencies{DB: m.db})
	restarted.service.Session = s
	require.NoError(t, restarted.service.sweepExpiredRounds())
	require.Len(t, h.requests, requests, "deleted targets must not be retried on later ticks")
	require.Empty(t, h.messages)
	stored, err := m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.Empty(t, stored.LobbyMessageID)
	require.Equal(t, database.TriviaGameStatusActive, stored.Status)
	storedTeams, err := m.db.GetTriviaTeams(game.ID)
	require.NoError(t, err)
	require.Equal(t, 7, storedTeams[0].Score)
	require.Equal(t, []string{"4"}, storedTeams[0].MemberIDs)
}

func TestTriviaMissingQuestionCancelsSafelyAndQueueContinues(t *testing.T) {
	for _, pending := range []string{"pin", "initial update"} {
		t.Run(pending, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
			require.NoError(t, err)
			_, err = m.db.RecordTriviaVote(first.ID, "4", []int64{first.Options[0].ID}, true)
			require.NoError(t, err)
			next, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Next"))
			require.NoError(t, err)
			beforeMissing := len(h.requests)
			h.missingMessages = map[string]bool{first.MessageID: true}
			query := `UPDATE trivia_rounds SET pin_pending = 1 WHERE id = ?`
			if pending == "initial update" {
				query = `UPDATE trivia_rounds SET notification_sent_chunks = 0 WHERE id = ?`
			}
			_, err = m.db.SQLDB().Exec(query, first.ID)
			require.NoError(t, err)
			m.service.Session = s
			require.NoError(t, m.service.sweepExpiredRounds())
			stored, err := m.db.GetTriviaRound(first.ID)
			require.NoError(t, err)
			require.Empty(t, stored.MessageID)
			require.Equal(t, database.TriviaRoundStatusCancelled, stored.Status)
			require.NoError(t, m.service.sweepExpiredRounds())
			require.NoError(t, m.service.sweepExpiredRounds())
			stored, err = m.db.GetTriviaRound(next.ID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
			count, err := m.db.CountTriviaVoters(first.ID)
			require.NoError(t, err)
			require.Equal(t, 1, count, "retiring the missing message must preserve votes")
			players, err := m.db.GetTriviaPlayers(game.ID)
			require.NoError(t, err)
			require.Equal(t, []database.TriviaPlayer{{UserID: "4", Score: 0}}, players)
			missingRequests := 0
			for _, request := range h.requests[beforeMissing:] {
				if strings.HasSuffix(request.path, "/"+first.MessageID) {
					missingRequests++
				}
			}
			require.Equal(t, 1, missingRequests)
			require.Len(t, h.messages, 2, "only the original and next question should be posted")
			results, err := m.db.GetTriviaRoundResults(first.ID)
			require.NoError(t, err)
			require.Contains(t, renderHostTrackerEmbed(results).Description, "**Status:** Cancelled")
		})
	}
}

func TestTriviaPermissionErrorsAreStillReportedAndRetried(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	h.failPin = true
	m.service.Session = s
	require.Error(t, m.service.sweepExpiredRounds())
	pending, err := m.db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	stored, err := m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.Equal(t, "10", stored.LobbyMessageID)
	require.NoError(t, m.service.sweepExpiredRounds())
}

func TestTriviaMessageDeletedBeforePinIsRetired(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	game.LobbyMessageID = "10"
	h.missingMessages = map[string]bool{"10": true}
	m.syncGamePin(s, game)
	stored, err := m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.Empty(t, stored.LobbyMessageID)
	requests := len(h.requests)
	m.service.Session = s
	require.NoError(t, m.service.sweepExpiredRounds())
	require.Len(t, h.requests, requests)
}
