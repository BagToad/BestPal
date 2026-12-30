package trivia

import (
	"errors"
	"fmt"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

const rejectedQuestionNotice = "Discord rejected this question. Check its emojis, images, or options, then retry or cancel it."

func (d *triviaDraft) restoreSavedQuestion(game *database.TriviaGame, round *database.TriviaRound) error {
	if (round.Status != database.TriviaRoundStatusFailed && round.Status != database.TriviaRoundStatusQueued) || round.GameID == nil || *round.GameID != game.ID {
		return database.ErrTriviaRoundClosed
	}
	if len(round.Options) < minOptions || len(round.Options) > maxOptions {
		return errors.New("the saved question has an unsupported number of options")
	}
	durationKey := ""
	for _, choice := range durationChoices {
		if int(choice.Dur/time.Second) == round.DurationSeconds {
			durationKey = choice.Key
			break
		}
	}
	if durationKey == "" {
		return errors.New("the saved question has an unsupported duration")
	}
	d.ActiveGame = game
	d.TeamMode = game.TeamMode
	d.CreatingNewGame = false
	d.Page = pageMain
	d.SavedRoundID = round.ID
	d.SavedRoundStatus = round.Status
	d.Question = round.Question
	d.PhotoURL = round.PhotoURL
	d.MultiSelect = round.MultiSelect
	d.DurationKey = durationKey
	d.OptionCount = len(round.Options)
	d.Options = make([]optionDraft, maxOptions)
	for idx, option := range round.Options {
		d.Options[idx] = optionDraft{Label: option.Label, Emoji: option.Emoji, ImageURL: option.ImageURL, IsCorrect: option.IsCorrect}
	}
	d.Notice = rejectedQuestionNotice
	if round.Status == database.TriviaRoundStatusQueued {
		d.Notice = "Editing a queued question. Saving keeps its position in the queue."
	}
	return nil
}

func (d *triviaDraft) optionComponentEmoji(raw string) *discordgo.ComponentEmoji {
	emoji := parseComponentEmoji(raw)
	if d.SavedRoundID != 0 && emoji != nil && emoji.ID != "" {
		return nil
	}
	return emoji
}

func (m *Module) restoreFailedQuestionForGame(d *triviaDraft, game *database.TriviaGame) error {
	gmu := m.gameMutex(game.ID)
	gmu.Lock()
	defer gmu.Unlock()
	round, err := m.db.GetFailedTriviaRound(game.ID)
	if err != nil || round == nil {
		return err
	}
	return d.restoreSavedQuestion(game, round)
}

func (m *Module) handleSavedQuestionControl(s *discordgo.Session, i *discordgo.InteractionCreate, game *database.TriviaGame, action string, roundID int64) {
	if !m.deferEphemeral(s, i) {
		return
	}
	if action == "questioncancel" {
		if err := m.cancelSavedQuestion(s, game.ID, roundID); err != nil {
			if errors.Is(err, database.ErrTriviaRoundClosed) {
				m.editEphemeral(s, i, "This saved question has already been handled.")
			} else {
				m.editEphemeral(s, i, "❌ Could not cancel this question.")
				m.logError("Cancel rejected trivia question", err)
			}
			return
		}
		m.editEphemeral(s, i, "Question cancelled.")
		return
	}
	gmu := m.gameMutex(game.ID)
	gmu.Lock()
	game, err := m.db.GetTriviaGame(game.ID)
	var round *database.TriviaRound
	if err == nil {
		if game.Status != database.TriviaGameStatusActive {
			err = database.ErrTriviaGameEnded
		} else {
			round, err = m.db.GetTriviaRound(roundID)
		}
	}
	if err == nil && ((round.Status != database.TriviaRoundStatusFailed && round.Status != database.TriviaRoundStatusQueued) || round.GameID == nil || *round.GameID != game.ID) {
		err = database.ErrTriviaRoundClosed
	}
	gmu.Unlock()
	if err != nil {
		m.editEphemeral(s, i, "This saved question is no longer available for editing.")
		m.logError("Load saved trivia question", err)
		return
	}
	d := m.newDraft(i.GuildID, i.ChannelID, interactionUserID(i))
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.restoreSavedQuestion(game, round); err != nil {
		m.dropDraft(d)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Could not restore this question: %v", err))
		return
	}
	d.responseDeferred = true
	m.updateWizardMessage(s, i, d)
}
