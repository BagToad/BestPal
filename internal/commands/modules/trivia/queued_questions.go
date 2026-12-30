package trivia

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

func (m *Module) handleTriviaQueueCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.db == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	m.showGamePicker(s, i, "queue", "", 0, false)
}

func (m *Module) showQuestionQueue(s *discordgo.Session, i *discordgo.InteractionCreate, gameID int64, page int) {
	if !m.deferEphemeral(s, i) {
		return
	}
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	game, err := m.db.GetTriviaGame(gameID)
	var rounds []database.TriviaRound
	if err == nil {
		if game.Status != database.TriviaGameStatusActive {
			err = database.ErrTriviaGameEnded
		} else {
			rounds, err = m.db.ListQueuedTriviaRounds(gameID)
		}
	}
	gmu.Unlock()
	if err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			m.editEphemeral(s, i, "🏁 This trivia game has ended.")
		} else {
			m.editEphemeral(s, i, "❌ Could not load the question queue.")
			m.logError("Load trivia queue", err)
		}
		return
	}
	components := []discordgo.MessageComponent{}
	var description strings.Builder
	if len(rounds) == 0 {
		description.WriteString("No questions are queued.")
	} else {
		const pageSize = 23
		lastPage := (len(rounds) - 1) / pageSize
		page = min(max(0, page), lastPage)
		var options []discordgo.SelectMenuOption
		for idx := page * pageSize; idx < min(len(rounds), (page+1)*pageSize); idx++ {
			round := rounds[idx]
			status := "Queued"
			if round.Status == database.TriviaRoundStatusFailed {
				status = "Needs correction"
			}
			fmt.Fprintf(&description, "**%d. %s**\n%s\n\n", idx+1, truncate(round.Question, 60), status)
			options = append(options, discordgo.SelectMenuOption{
				Label: truncate(round.Question, 100), Value: strconv.FormatInt(round.ID, 10),
				Description: fmt.Sprintf("Question %d: %s", idx+1, status),
			})
		}
		if page > 0 {
			options = append(options, discordgo.SelectMenuOption{Label: "Previous questions", Value: fmt.Sprintf("page:%d", page-1)})
		}
		if page < lastPage {
			options = append(options, discordgo.SelectMenuOption{Label: "More questions", Value: fmt.Sprintf("page:%d", page+1)})
		}
		components = []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: fmt.Sprintf("trivia:game:queueedit:%d", gameID),
			Placeholder: "Choose a question to review or edit...", Options: options,
		}}}}
	}
	embeds := []*discordgo.MessageEmbed{{
		Title: truncate("🧠 Question Queue: "+displayGameName(game), 256), Description: description.String(),
		Color: utils.Colors.Info(), Footer: &discordgo.MessageEmbedFooter{Text: "Only visible to you"},
	}}
	content := ""
	_, err = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &content, Embeds: &embeds, Components: &components, AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	m.logError("Show trivia question queue", err)
}

func (m *Module) handleQuestionQueuePick(s *discordgo.Session, i *discordgo.InteractionCreate, game *database.TriviaGame) {
	values := i.MessageComponentData().Values
	if len(values) != 1 {
		m.respondEphemeral(s, i, "❌ Choose one question.")
		return
	}
	if strings.HasPrefix(values[0], "page:") {
		page, err := strconv.Atoi(strings.TrimPrefix(values[0], "page:"))
		if err != nil {
			m.respondEphemeral(s, i, "❌ Invalid queue page.")
			return
		}
		m.showQuestionQueue(s, i, game.ID, page)
		return
	}
	roundID, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid question selection.")
		return
	}
	m.handleSavedQuestionControl(s, i, game, "questionedit", roundID)
}
