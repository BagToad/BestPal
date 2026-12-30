package trivia

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestTriviaAcknowledgesBeforeWaitingForGameLock(t *testing.T) {
	for _, action := range []string{"leaderboard preview", "leaderboard post", "wizard leaderboard", "wizard game selection"} {
		t.Run(action, func(t *testing.T) {
			m, s, h := newTriviaInteractionTest(t)
			game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
			require.NoError(t, err)
			d := testTriviaDraft(m, game, "Question")
			h.acknowledgments = make(chan discordgo.InteractionResponseType, 1)
			gmu := m.gameMutex(game.ID)
			gmu.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				switch action {
				case "leaderboard preview":
					m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:leaderboard:%d", game.ID)))
				case "leaderboard post":
					m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:leaderboardpost:%d", game.ID)))
				case "wizard leaderboard":
					m.HandleComponent(s, triviaComponent("3", d.id(wizLeaderboardID)))
				case "wizard game selection":
					m.HandleComponent(s, triviaComponent("3", d.id(wizTeamSelectID), strconv.FormatInt(game.ID, 10)))
				}
			}()
			acknowledged := false
			var responseType discordgo.InteractionResponseType
			select {
			case responseType = <-h.acknowledgments:
				acknowledged = true
			case <-time.After(time.Second):
			}
			gmu.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("interaction did not finish after releasing the game lock")
			}
			require.True(t, acknowledged, "the initial response must not wait on a game operation")
			expected := discordgo.InteractionResponseDeferredChannelMessageWithSource
			if action == "wizard game selection" {
				expected = discordgo.InteractionResponseDeferredMessageUpdate
			}
			require.Equal(t, expected, responseType)
		})
	}
}

func TestTriviaLegacyRosterMentionsAreBoundedWithoutDeletingPlayers(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, teams, err := m.db.CreateTriviaGame("1", "2", "3", "Legacy", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	for idx := range 100 {
		id := fmt.Sprintf("100000000000000%03d", idx)
		_, err := m.db.SQLDB().Exec(`INSERT INTO trivia_game_players (game_id, user_id, joined_at) VALUES (?, ?, ?)`, game.ID, id, idx)
		require.NoError(t, err)
		_, err = m.db.SQLDB().Exec(`INSERT INTO trivia_team_members (game_id, team_id, user_id, joined_at) VALUES (?, ?, ?, ?)`, game.ID, teams[idx%2].ID, id, idx)
		require.NoError(t, err)
	}
	round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Question"))
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, round.Status)
	require.Len(t, h.messages, 1)
	message := h.messages[0]
	require.LessOrEqual(t, len(message.Content), 2000)
	require.Len(t, message.AllowedMentions.Users, 50)
	require.Contains(t, message.Content, "older game")
	require.Contains(t, message.Content, "50")
	players, err := m.db.GetTriviaPlayers(game.ID)
	require.NoError(t, err)
	require.Len(t, players, 100)
	storedTeams, err := m.db.GetTriviaTeams(game.ID)
	require.NoError(t, err)
	require.Equal(t, 100, len(storedTeams[0].MemberIDs)+len(storedTeams[1].MemberIDs))
}

func TestTriviaBusyWizardAcknowledgesWithoutWaiting(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	d := testTriviaDraft(m, game, "Question")
	d.mu.Lock()
	h.acknowledgments = make(chan discordgo.InteractionResponseType, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.HandleComponent(s, triviaComponent("3", d.id(wizTeamSelectID), strconv.FormatInt(game.ID, 10)))
	}()
	acknowledged := false
	select {
	case <-h.acknowledgments:
		acknowledged = true
	case <-time.After(time.Second):
	}
	d.mu.Unlock()
	<-done
	require.True(t, acknowledged)
	require.Contains(t, h.reply(t).Content, "still running")
}
