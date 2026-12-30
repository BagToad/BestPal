package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTriviaRetiredMessagesStayRetiredAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trivia.db")
	db, err := NewDB(path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if db != nil {
			require.NoError(t, db.Close())
		}
	})
	game, _, err := db.CreateTriviaGame("g", "c", "host", "Quiz", nil)
	require.NoError(t, err)
	require.NoError(t, db.SetTriviaGameLobbyMessageID(game.ID, "missing-lobby"))
	round, err := db.CreateTriviaRound(&TriviaRound{
		GuildID: "g", ChannelID: "c", CreatorID: "host", GameID: &game.ID,
		Question: "Question", MessageID: "missing-question",
	}, []TriviaOption{{Label: "A", IsCorrect: true}, {Label: "B"}})
	require.NoError(t, err)
	_, err = db.RecordTriviaVote(round.ID, "player", []int64{round.Options[0].ID}, true)
	require.NoError(t, err)
	for _, target := range []TriviaPin{
		{GameID: game.ID, MessageID: "missing-lobby"},
		{GameID: game.ID, RoundID: round.ID, MessageID: "missing-question"},
	} {
		changed, err := db.RetireMissingTriviaMessage(target, time.Now())
		require.NoError(t, err)
		require.True(t, changed)
	}
	require.NoError(t, db.Close())
	db, err = NewDB(path)
	require.NoError(t, err)
	pending, err := db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Empty(t, pending)
	open, err := db.ListOpenTriviaRoundIDs(game.ID)
	require.NoError(t, err)
	require.Empty(t, open)
	count, err := db.CountTriviaVoters(round.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, db.SetTriviaGameLobbyMessageID(game.ID, "replacement"))
	changed, err := db.RetireMissingTriviaMessage(TriviaPin{GameID: game.ID, MessageID: "missing-lobby"}, time.Now())
	require.NoError(t, err)
	require.False(t, changed, "a stale failure must not clear a replacement message")
	stored, err := db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement", stored.LobbyMessageID)
}
