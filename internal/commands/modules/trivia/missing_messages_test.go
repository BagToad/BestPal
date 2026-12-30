package trivia

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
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
	for _, pending := range []string{"pin", "initial update", "fully delivered timed", "fully delivered untimed"} {
		t.Run(pending, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			draft := testTriviaDraft(m, game, "First")
			if pending == "fully delivered untimed" {
				draft.DurationKey = "never"
			}
			first, err := m.postTriviaRound(s, draft)
			require.NoError(t, err)
			_, err = m.db.RecordTriviaVote(first.ID, "4", []int64{first.Options[0].ID}, true)
			require.NoError(t, err)
			next, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Next"))
			require.NoError(t, err)
			beforeMissing := len(h.requests)
			h.missingMessages = map[string]bool{first.MessageID: true}
			switch pending {
			case "pin":
				_, err = m.db.SQLDB().Exec(`UPDATE trivia_rounds SET pin_pending = 1 WHERE id = ?`, first.ID)
			case "initial update":
				_, err = m.db.SQLDB().Exec(`UPDATE trivia_rounds SET notification_sent_chunks = 0 WHERE id = ?`, first.ID)
			default:
				pins, lookupErr := m.db.ListPendingTriviaPins()
				require.NoError(t, lookupErr)
				require.Empty(t, pins)
				deliveries, lookupErr := m.db.ListPendingTriviaRoundDeliveryIDs()
				require.NoError(t, lookupErr)
				require.Empty(t, deliveries)
			}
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

func TestTriviaDeletedDeliveredQuestionIsNotScored(t *testing.T) {
	for _, closeBy := range []string{"expiry", "direct finalization"} {
		t.Run(closeBy, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Deleted"))
			require.NoError(t, err)
			require.Equal(t, -1, round.NotificationSentChunks)
			_, err = m.db.RecordTriviaVote(round.ID, "4", []int64{round.Options[0].ID}, true)
			require.NoError(t, err)
			h.missingMessages = map[string]bool{round.MessageID: true}
			if closeBy == "expiry" {
				_, err = m.db.SQLDB().Exec(`UPDATE trivia_rounds SET ends_at = ? WHERE id = ?`, m.now().Add(-time.Second).Unix(), round.ID)
				require.NoError(t, err)
				m.service.Session = s
				require.NoError(t, m.service.sweepExpiredRounds())
			} else {
				require.ErrorIs(t, m.finalizeRound(s, round.ID), errTriviaMessageRetired)
			}
			stored, err := m.db.GetTriviaRound(round.ID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaRoundStatusCancelled, stored.Status)
			require.Empty(t, stored.MessageID)
			players, err := m.db.GetTriviaPlayers(game.ID)
			require.NoError(t, err)
			require.Equal(t, []database.TriviaPlayer{{UserID: "4", Score: 0}}, players)
			require.Len(t, h.messages, 1, "deleted questions must not post scored reveals")
		})
	}
}

func TestTriviaQuestionReadFailureDoesNotScore(t *testing.T) {
	for _, action := range []string{"sweep", "finalize", "end game"} {
		t.Run(action, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Question"))
			require.NoError(t, err)
			_, err = m.db.RecordTriviaVote(round.ID, "4", []int64{round.Options[0].ID}, true)
			require.NoError(t, err)
			m.service.Session = s
			h.failRead = true
			switch action {
			case "sweep":
				require.Error(t, m.service.sweepExpiredRounds())
			case "finalize":
				require.Error(t, m.finalizeRound(s, round.ID))
			case "end game":
				_, err = m.endTeamGameAndAnnounce(s, game)
				require.Error(t, err)
			}
			stored, err := m.db.GetTriviaRound(round.ID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
			require.Equal(t, round.MessageID, stored.MessageID)
			players, err := m.db.GetTriviaPlayers(game.ID)
			require.NoError(t, err)
			require.Equal(t, []database.TriviaPlayer{{UserID: "4", Score: 0}}, players)
			require.NoError(t, m.finalizeRound(s, round.ID), "permission failures must leave the round retryable")
			players, err = m.db.GetTriviaPlayers(game.ID)
			require.NoError(t, err)
			require.Equal(t, []database.TriviaPlayer{{UserID: "4", Score: 1}}, players)
		})
	}
}

func TestTriviaEndingGameDoesNotScoreDeletedQuestion(t *testing.T) {
	for _, mode := range []string{"individual", "teams"} {
		t.Run(mode, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			var teams []database.TriviaTeam
			if mode == "teams" {
				teams = []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}}
			}
			game, teams, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", teams)
			require.NoError(t, err)
			if game.TeamMode {
				require.NoError(t, m.db.JoinTriviaTeam(game.ID, teams[0].ID, "4"))
				_, err = m.db.SQLDB().Exec(`UPDATE trivia_teams SET score = 7 WHERE id = ?`, teams[0].ID)
				require.NoError(t, err)
			}
			round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Deleted"))
			require.NoError(t, err)
			_, err = m.db.RecordTriviaVote(round.ID, "4", []int64{round.Options[0].ID}, true)
			require.NoError(t, err)
			h.missingMessages = map[string]bool{round.MessageID: true}
			_, err = m.endTeamGameAndAnnounce(s, game)
			require.NoError(t, err)
			stored, err := m.db.GetTriviaRound(round.ID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaRoundStatusCancelled, stored.Status)
			count, err := m.db.CountTriviaVoters(round.ID)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			ended, err := m.db.GetTriviaGame(game.ID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaGameStatusEnded, ended.Status)
			if game.TeamMode {
				standings, err := database.ParseFinalStandings(ended.FinalStandingsJSON)
				require.NoError(t, err)
				require.Equal(t, 7, standings[0].Score, "previous points must remain without scoring the deleted question")
			} else {
				players, err := m.db.GetTriviaPlayers(game.ID)
				require.NoError(t, err)
				require.Equal(t, []database.TriviaPlayer{{UserID: "4", Score: 0}}, players)
			}
			require.Len(t, h.messages, 2, "only the question and final game leaderboard should be posted")
			for _, message := range h.messages {
				require.NotContains(t, message.Content, "Trivia Round Ended")
			}
		})
	}
}

func TestTriviaCancelledQuestionUpdatesHostView(t *testing.T) {
	for _, action := range []string{"sweep", "finalize", "end game", "host end button"} {
		t.Run(action, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Deleted"))
			require.NoError(t, err)
			m.registerHostTracker(round.ID, &discordgo.Interaction{AppID: "9", Token: "tracker-token"})
			h.missingMessages = map[string]bool{round.MessageID: true}
			switch action {
			case "sweep":
				m.service.Session = s
				require.NoError(t, m.service.sweepExpiredRounds())
			case "finalize":
				require.ErrorIs(t, m.finalizeRound(s, round.ID), errTriviaMessageRetired)
			case "end game":
				_, err = m.endTeamGameAndAnnounce(s, game)
				require.NoError(t, err)
			case "host end button":
				m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:end:%d", round.ID)))
				require.Contains(t, h.reply(t).Content, "cancelled")
				require.Contains(t, h.reply(t).Content, "not scored")
				require.NotContains(t, h.reply(t).Content, "results posted")
			}
			var trackerUpdate *triviaTestPayload
			for _, request := range h.requests {
				if strings.Contains(request.path, "/webhooks/9/tracker-token/") {
					trackerUpdate = &triviaTestPayload{}
					require.NoError(t, json.Unmarshal([]byte(request.body), trackerUpdate))
				}
			}
			require.NotNil(t, trackerUpdate, "retirement must update the registered host view")
			require.Contains(t, trackerUpdate.Embeds[0].Description, "**Status:** Cancelled")
			require.Contains(t, trackerUpdate.Content, "cancelled")
			require.Empty(t, trackerUpdate.Components, "cancelled questions must not retain an End Round button")
			require.NotContains(t, m.hostTrackers, round.ID)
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
