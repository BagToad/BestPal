package trivia

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func (h *triviaTestHTTP) channelEdit(t *testing.T, messageID string) triviaTestPayload {
	t.Helper()
	for idx := len(h.requests) - 1; idx >= 0; idx-- {
		request := h.requests[idx]
		if request.method == http.MethodPatch && strings.HasSuffix(request.path, "/channels/2/messages/"+messageID) {
			var payload triviaTestPayload
			require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
			return payload
		}
	}
	t.Fatal("no channel message edit")
	return triviaTestPayload{}
}

func TestTriviaRejectedQuestionRemainsEditable(t *testing.T) {
	for _, asset := range []string{"emoji", "image"} {
		t.Run(asset, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
			d := testTriviaDraft(m, game, "Rejected question")
			if asset == "emoji" {
				h.invalidEmoji = "555555555555555555"
				d.Options[0].Emoji = "<:missing:" + h.invalidEmoji + ">"
			} else {
				h.invalidImage = "https://example.com/missing.png"
				d.PhotoURL = h.invalidImage
			}
			m.HandleComponent(s, triviaComponent("3", d.id(wizPostID)))
			var roundID int64
			var status string
			require.NoError(t, m.db.SQLDB().QueryRow(`SELECT id, status FROM trivia_rounds WHERE game_id = ?`, game.ID).Scan(&roundID, &status))
			require.Equal(t, "failed", status)
			require.Same(t, d, m.getDraft("1", "2", "3", ""), "validation failures must keep the editable setup")
			require.False(t, d.done)
			require.Equal(t, 1, h.rejectedAssets, "the recovery editor must not reuse rejected assets in its controls or preview")
			require.Contains(t, h.reply(t).Embeds[0].Description, "Discord rejected")
			if asset == "emoji" {
				d.Options[0].Emoji = ""
			} else {
				d.PhotoURL = ""
			}
			m.HandleComponent(s, triviaComponent("3", d.id(wizPostID)))
			stored, err := m.db.GetTriviaRound(roundID)
			require.NoError(t, err)
			require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
			require.NotEmpty(t, stored.MessageID)
			var rounds int
			require.NoError(t, m.db.SQLDB().QueryRow(`SELECT COUNT(*) FROM trivia_rounds WHERE game_id = ?`, game.ID).Scan(&rounds))
			require.Equal(t, 1, rounds, "retry must update the saved question rather than create a duplicate")
		})
	}
}

func TestTriviaRejectedQueuedQuestionCanBeCancelled(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
	require.NoError(t, err)
	h.invalidEmoji = "555555555555555555"
	d := testTriviaDraft(m, game, "Rejected")
	d.Options[0].Emoji = "<:missing:" + h.invalidEmoji + ">"
	rejected, err := m.postTriviaRound(s, d)
	require.NoError(t, err)
	next, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Next"))
	require.NoError(t, err)
	require.Error(t, m.finalizeRound(s, first.ID))
	require.NoError(t, m.sweepQueuedRounds(s))
	require.NoError(t, m.sweepQueuedRounds(s))
	require.Equal(t, 1, h.rejectedAssets, "permanent validation failures must not be retried every sweep")
	editID := fmt.Sprintf("trivia:game:questionedit:%d:%d", game.ID, rejected.ID)
	var controls []string
	for _, row := range h.channelEdit(t, "10").Components {
		for _, component := range row.Components {
			controls = append(controls, component.CustomID)
		}
	}
	require.Contains(t, controls, editID)
	m.HandleComponent(s, triviaComponent("8", editID))
	require.Contains(t, h.reply(t).Content, "Only")
	m.handleTriviaCommand(s, triviaCommand("3", "trivia"))
	reopened := m.getDraft("1", "2", "3", "")
	require.NotNil(t, reopened)
	m.HandleComponent(s, triviaComponent("3", reopened.id(wizTeamSelectID), strconv.FormatInt(game.ID, 10)))
	require.Equal(t, rejected.ID, reopened.SavedRoundID)
	require.Equal(t, "Rejected", reopened.Question)
	m.HandleComponent(s, triviaComponent("3", editID))
	d = m.getDraft("1", "2", "3", "")
	require.NotNil(t, d)
	require.Equal(t, "Rejected", d.Question)
	require.Contains(t, d.Options[0].Emoji, h.invalidEmoji)
	m.HandleComponent(s, triviaComponent("3", d.id(wizCancelID)))
	stored, err := m.db.GetTriviaRound(rejected.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusCancelled, stored.Status)
	stored, err = m.db.GetTriviaRound(next.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
}

func TestTriviaRenameKeepsPersistedEnrollmentClosed(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Teams", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	game.LobbyMessageID = "10"
	d := testTriviaDraft(m, game, "Question")
	d.CreatingNewGame = false
	require.NoError(t, m.db.CloseTriviaEnrollment(game.ID))
	i := triviaComponent("3", "")
	i.Type = discordgo.InteractionModalSubmit
	i.Data = discordgo.ModalSubmitInteractionData{
		CustomID: d.id(wizModalTeamNameID),
		Components: []discordgo.MessageComponent{&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			&discordgo.TextInput{CustomID: "game_name", Value: "Renamed"},
		}}},
	}
	m.HandleModalSubmit(s, i)
	lobby := h.channelEdit(t, "10")
	require.Contains(t, lobby.Embeds[0].Description, "enrollment is closed")
	for _, component := range lobby.Components[0].Components {
		require.True(t, component.Disabled, "renaming through an older setup must not reopen join buttons")
	}
}

func TestTriviaStaleLeaderboardEntryPointsRejectEndedGames(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Teams", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	d := testTriviaDraft(m, game, "Question")
	_, err = m.db.EndTriviaGame(game.ID, time.Now())
	require.NoError(t, err)
	m.HandleComponent(s, triviaComponent("3", d.id(wizLeaderboardID)))
	require.Contains(t, h.reply(t).Content, "game has ended")
	require.Empty(t, h.reply(t).Components)
	m.HandleComponent(s, triviaComponent("3", "trivia:game:leaderboardpick:", strconv.FormatInt(game.ID, 10)))
	require.Contains(t, h.reply(t).Content, "game has ended")
	require.Empty(t, h.reply(t).Components)
	require.Empty(t, h.messages)
}

func TestTriviaQuestionRetryKeepsOriginalRecipientsAfterRename(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Q", nil)
	require.NoError(t, err)
	var expected []string
	for idx := range 50 {
		id := fmt.Sprintf("100000000000000%03d", idx)
		expected = append(expected, id)
		require.NoError(t, m.db.JoinTriviaGame(game.ID, id))
	}
	h.failQuestion = true
	round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Question"))
	require.Error(t, err)
	require.NotNil(t, round)
	require.NoError(t, m.db.RenameTriviaGame(game.ID, strings.Repeat("X", 60)))
	stored, err := m.db.GetTriviaRound(round.ID)
	require.NoError(t, err)
	require.Equal(t, expected, stored.NotificationUserIDs)
	restarted := New(&types.Dependencies{DB: m.db})
	require.NoError(t, restarted.sweepQueuedRounds(s))
	var notified []string
	for _, message := range h.messages {
		if strings.HasPrefix(message.Nonce, "tq-") {
			notified = append(notified, message.AllowedMentions.Users...)
		}
	}
	require.Equal(t, expected, notified)
	require.Len(t, h.messages, 1)
}

func TestTriviaGameEndRetriesResumeAtUnsentLeaderboardPage(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Solo", nil)
	require.NoError(t, err)
	for idx := range 235 {
		// Existing games can predate the participant limit.
		_, err := m.db.SQLDB().Exec(`INSERT INTO trivia_game_players (game_id, user_id, joined_at) VALUES (?, ?, 0)`, game.ID, fmt.Sprintf("100000000000000%03d", idx))
		require.NoError(t, err)
	}
	players, err := m.db.GetTriviaPlayers(game.ID)
	require.NoError(t, err)
	pages := buildLeaderboardEmbeds(game, nil, players)
	require.Greater(t, len(pages), 1)
	h.failEndPage = true
	_, err = m.endTeamGameAndAnnounce(s, game)
	require.Error(t, err)
	require.Len(t, h.messages, 1)
	pending, err := m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.Equal(t, 1, pending.EndedAnnouncementSentChunks)
	require.False(t, pending.EndedAnnouncementSent)
	restarted := New(&types.Dependencies{DB: m.db})
	require.NoError(t, restarted.retryPendingGameEndDelivery(s, game.ID))
	require.NoError(t, restarted.retryPendingGameEndDelivery(s, game.ID))
	require.Len(t, h.messages, len(pages), "completed leaderboard pages must not be posted again")
	var standings string
	for _, message := range h.messages {
		standings += message.Embeds[0].Description
	}
	for _, player := range players {
		require.Equal(t, 1, strings.Count(standings, "<@"+player.UserID+">"))
	}
}

func TestTriviaModeratorCanRecoverRejectedQuestion(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	h.invalidEmoji = "555555555555555555"
	d := testTriviaDraft(m, game, "Rejected")
	d.Options[0].Emoji = "<:missing:" + h.invalidEmoji + ">"
	round, err := m.postTriviaRound(s, d)
	require.Error(t, err)
	i := triviaComponent("4", fmt.Sprintf("trivia:game:questionedit:%d:%d", game.ID, round.ID))
	i.Member.Permissions = discordgo.PermissionBanMembers
	m.HandleComponent(s, i)
	d = m.getDraft("1", "2", "4", "")
	require.NotNil(t, d)
	d.Options[0].Emoji = ""
	i = triviaComponent("4", d.id(wizPostID))
	i.Member.Permissions = discordgo.PermissionBanMembers
	m.HandleComponent(s, i)
	stored, err := m.db.GetTriviaRound(round.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
	require.Equal(t, "3", stored.CreatorID)
}

func TestTriviaEndedLobbyRecoveryCanChooseReplacementMode(t *testing.T) {
	m, s, _ := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Old", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	d := testTriviaDraft(m, game, "Question")
	d.CreatingNewGame = false
	_, err = m.db.EndTriviaGame(game.ID, time.Now())
	require.NoError(t, err)
	m.HandleComponent(s, triviaComponent("3", d.id(wizPostID)))
	require.Nil(t, d.ActiveGame)
	require.True(t, d.CreatingNewGame)
	require.True(t, d.TeamMode)
	m.HandleComponent(s, triviaComponent("3", d.id(wizTeamIndividualID)))
	require.False(t, d.TeamMode)
	d.GameName = "Replacement"
	m.HandleComponent(s, triviaComponent("3", d.id(wizTeamLaunchID)))
	require.NotNil(t, d.ActiveGame)
	require.False(t, d.ActiveGame.TeamMode)
}

func TestTriviaLongRevealFallbackStillNotifiesHost(t *testing.T) {
	m, _, _ := newTriviaInteractionTest(t)
	round := &database.TriviaRound{CreatorID: "3", GameName: "Quiz", Question: strings.Repeat("é", 500)}
	for idx := range 10 {
		round.Options = append(round.Options, database.TriviaOption{
			ID: int64(idx + 1), Position: idx + 1, Label: strings.Repeat("é", 100), IsCorrect: idx == 0,
		})
	}
	messages := m.buildRevealAnnouncementMessages(&database.TriviaRoundResults{
		Round: round, TotalVoters: 1, CorrectUserIDs: []string{"4"},
		OptionVoteCounts: map[int64]int{1: 1}, OptionVoters: map[int64][]string{1: {"4"}},
	})
	require.GreaterOrEqual(t, len(messages), 2)
	require.Contains(t, messages[0].Content, "<@3>")
	require.Contains(t, messages[0].AllowedMentions.Users, "3")
	var notified []string
	for _, message := range messages {
		require.LessOrEqual(t, utf8.RuneCountInString(message.Content), 2000)
		notified = append(notified, message.AllowedMentions.Users...)
	}
	require.Contains(t, notified, "4")
}
