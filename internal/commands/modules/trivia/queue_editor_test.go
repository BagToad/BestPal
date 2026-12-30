package trivia

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestTriviaQuestionPostContainsEveryPlayerPing(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	var players []string
	for idx := range 50 {
		id := fmt.Sprintf("10000000000000000%03d", idx)
		players = append(players, id)
		require.NoError(t, m.db.JoinTriviaGame(game.ID, id))
	}
	round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Question"))
	require.NoError(t, err)
	require.Len(t, h.messages, 1)
	message := h.messages[0]
	require.Equal(t, fmt.Sprintf("tq-%x", round.ID), message.Nonce)
	require.Equal(t, players, message.AllowedMentions.Users)
	require.Empty(t, message.AllowedMentions.Parse)
	require.Contains(t, message.Embeds[0].Description, "Question")
	require.LessOrEqual(t, len(message.Content), 2000)
	for _, player := range players {
		require.Equal(t, 1, strings.Count(message.Content, "<@"+player+">"))
	}
	m.service.Session = s
	require.NoError(t, m.service.sweepExpiredRounds())
	require.NoError(t, m.service.sweepExpiredRounds())
	require.Len(t, h.messages, 1, "posting updates must not send separate notification messages")
	m.HandleComponent(s, triviaComponent("extra", fmt.Sprintf("trivia:game:join:%d", game.ID)))
	require.Contains(t, h.reply(t).Content, "full (50 players)")
}

func TestTriviaQueueCommandEditsWithoutPostingOrReordering(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
	require.NoError(t, err)
	second, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Second"))
	require.NoError(t, err)
	third, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Third"))
	require.NoError(t, err)
	original, err := m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	commands := make(map[string]*types.Command)
	m.Register(commands, &types.Dependencies{DB: m.db})
	command := commands["trivia-queue"]
	require.NotNil(t, command)
	command.HandlerFunc(s, triviaCommand("3", "trivia-queue"))
	require.Equal(t, discordgo.MessageFlagsEphemeral, h.reply(t).Flags)
	pickerID := h.reply(t).Components[0].Components[0].CustomID
	m.HandleComponent(s, triviaComponent("3", pickerID, strconv.FormatInt(game.ID, 10)))
	queue := h.reply(t)
	require.Contains(t, queue.Embeds[0].Description, "Second")
	require.Contains(t, queue.Embeds[0].Description, "Third")
	require.NotContains(t, queue.Embeds[0].Description, "First")
	selectID := queue.Components[0].Components[0].CustomID
	m.HandleComponent(s, triviaComponent("3", selectID, strconv.FormatInt(second.ID, 10)))
	d := m.getDraft("1", "2", "3", "")
	require.NotNil(t, d)
	require.Equal(t, second.ID, d.SavedRoundID)
	require.Equal(t, database.TriviaRoundStatusQueued, d.SavedRoundStatus)
	for _, row := range h.reply(t).Components {
		for _, component := range row.Components {
			if strings.HasPrefix(component.CustomID, wizPostID) {
				require.Equal(t, "Save Changes", component.Label)
			}
		}
	}
	i := triviaComponent("3", "")
	i.Type = discordgo.InteractionModalSubmit
	i.Data = discordgo.ModalSubmitInteractionData{
		CustomID: d.id(wizModalQID),
		Components: []discordgo.MessageComponent{
			&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "question", Value: "Edited question"}}},
			&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "photo_url", Value: ""}}},
		},
	}
	m.HandleModalSubmit(s, i)
	m.HandleComponent(s, triviaComponent("3", d.id(wizDurationID), "1h"))
	m.HandleComponent(s, triviaComponent("3", d.id(wizCorrectID), "1"))
	m.HandleComponent(s, triviaComponent("3", d.id(wizPostID)))
	require.Equal(t, "Queued question saved.", h.reply(t).Content)
	require.Len(t, h.messages, 1)
	stored, err := m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusQueued, stored.Status)
	require.Equal(t, "Edited question", stored.Question)
	require.Equal(t, 3600, stored.DurationSeconds)
	require.Equal(t, original.CreatedAt, stored.CreatedAt)
	require.False(t, stored.Options[0].IsCorrect)
	require.True(t, stored.Options[1].IsCorrect)
	queueRows, err := m.db.ListQueuedTriviaRounds(game.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{second.ID, third.ID}, []int64{queueRows[0].ID, queueRows[1].ID})
	require.NoError(t, m.finalizeRound(s, first.ID))
	stored, err = m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
	require.WithinDuration(t, m.now().Add(time.Hour), *stored.EndsAt, 2*time.Second)
	m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:queueedit:%d", game.ID), strconv.FormatInt(third.ID, 10)))
	d = m.getDraft("1", "2", "3", "")
	require.NotNil(t, d)
	m.HandleComponent(s, triviaComponent("3", d.id(wizCancelID)))
	stored, err = m.db.GetTriviaRound(third.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusCancelled, stored.Status)
}

func TestTriviaQueueRejectsUnauthorizedAndStaleEditors(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
	require.NoError(t, err)
	second, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Second"))
	require.NoError(t, err)
	selectID := fmt.Sprintf("trivia:game:queueedit:%d", game.ID)
	m.HandleComponent(s, triviaComponent("8", selectID, strconv.FormatInt(second.ID, 10)))
	require.Contains(t, h.reply(t).Content, "Only")
	require.Nil(t, m.getDraft("1", "2", "8", ""))
	m.HandleComponent(s, triviaComponent("3", selectID, strconv.FormatInt(second.ID, 10)))
	d := m.getDraft("1", "2", "3", "")
	require.NotNil(t, d)
	require.NoError(t, m.finalizeRound(s, first.ID))
	d.Question = "Must not overwrite the live question"
	m.HandleComponent(s, triviaComponent("3", d.id(wizPostID)))
	require.Contains(t, h.reply(t).Content, "already been handled")
	stored, err := m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, "Second", stored.Question)
	require.Equal(t, database.TriviaRoundStatusOpen, stored.Status)
	_, err = m.endTeamGameAndAnnounce(s, game)
	require.NoError(t, err)
	m.HandleComponent(s, triviaComponent("3", "trivia:game:queuepick:", strconv.FormatInt(game.ID, 10)))
	require.Contains(t, h.reply(t).Content, "game has ended")
}

func TestTriviaQuestionQueuePagination(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Quiz", nil)
	require.NoError(t, err)
	_, err = m.postTriviaRound(s, testTriviaDraft(m, game, "Current"))
	require.NoError(t, err)
	var ids []string
	for idx := range 26 {
		round, err := m.postTriviaRound(s, testTriviaDraft(m, game, fmt.Sprintf("Queued %d", idx)))
		require.NoError(t, err)
		ids = append(ids, strconv.FormatInt(round.ID, 10))
	}
	m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:queue:%d:0", game.ID)))
	menu := h.reply(t).Components[0].Components[0]
	require.LessOrEqual(t, len(menu.Options), 25)
	require.Equal(t, ids[0], menu.Options[0].Value)
	m.HandleComponent(s, triviaComponent("3", menu.CustomID, "page:1"))
	menu = h.reply(t).Components[0].Components[0]
	require.LessOrEqual(t, len(menu.Options), 25)
	require.Equal(t, ids[23], menu.Options[0].Value)
	require.Equal(t, ids[25], menu.Options[2].Value)
}

func TestTriviaLobbyExplainsQuestionMentions(t *testing.T) {
	game := &database.TriviaGame{Name: "Teams", TeamMode: true}
	embed := renderTeamLobbyEmbed(game, nil)
	require.Contains(t, embed.Description, "Team members get an @mention on each new question posted for this game.")
	require.NotContains(t, embed.Description, "Joined players are mentioned here")
}
