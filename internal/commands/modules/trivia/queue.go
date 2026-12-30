package trivia

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

var errTriviaMessageRetired = errors.New("missing trivia message retired")

func isDiscordUnknownMessage(err error) bool {
	var restErr *discordgo.RESTError
	return errors.As(err, &restErr) && restErr.Response != nil &&
		restErr.Response.StatusCode == http.StatusNotFound && restErr.Message != nil && restErr.Message.Code == 10008
}

func (m *Module) retireMissingTriviaMessage(s *discordgo.Session, pin database.TriviaPin) error {
	changed, err := m.db.RetireMissingTriviaMessage(pin, m.now())
	if err != nil {
		return fmt.Errorf("retire missing trivia message %s/%s: %w", pin.ChannelID, pin.MessageID, err)
	}
	if changed && m.config != nil && m.config.Logger != nil {
		m.config.Logger.Warnf("Retired missing trivia message %s/%s; saved votes and scores retained", pin.ChannelID, pin.MessageID)
	}
	if changed && pin.RoundID != 0 {
		m.refreshHostTracker(s, pin.RoundID, nil)
		m.clearHostTracker(pin.RoundID)
	}
	return errTriviaMessageRetired
}

func (m *Module) logError(action string, err error) {
	if err != nil && m.config != nil && m.config.Logger != nil {
		m.config.Logger.Errorf("%s: %v", action, err)
	}
}

// discordgo's MessageSend does not expose Discord's duplicate-message protection.
func sendTriviaMessage(s *discordgo.Session, channelID string, message *discordgo.MessageSend, nonce string) (*discordgo.Message, error) {
	payload := struct {
		*discordgo.MessageSend
		Nonce        string `json:"nonce"`
		EnforceNonce bool   `json:"enforce_nonce"`
	}{message, nonce, true}
	endpoint := discordgo.EndpointChannelMessages(channelID)
	raw, err := s.RequestWithBucketID(http.MethodPost, endpoint, payload, endpoint)
	if err != nil {
		return nil, err
	}
	var result discordgo.Message
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result.ID == "" {
		return nil, errors.New("Discord returned a trivia message without an ID")
	}
	return &result, nil
}

// The caller holds the game mutex, including when advancing after a closed round.
func (m *Module) postNextQueuedRound(s *discordgo.Session, gameID int64) (*database.TriviaRound, error) {
	round, err := m.db.ClaimNextTriviaRound(gameID)
	if err != nil || round == nil {
		return nil, err
	}
	postedAt := m.now()
	if round.DurationSeconds > 0 {
		ends := postedAt.Add(time.Duration(round.DurationSeconds) * time.Second)
		round.EndsAt = &ends
	}
	recipients := round.NotificationUserIDs
	if len(recipients) > database.MaxTriviaPlayers {
		recipients = recipients[:database.MaxTriviaPlayers]
	}
	content := questionMentionContent(recipients)
	if len(recipients) < len(round.NotificationUserIDs) {
		content += fmt.Sprintf("\n\nThis older game has %d saved players. Player pings on this post are limited to %d.", len(round.NotificationUserIDs), database.MaxTriviaPlayers)
	}
	msg, err := sendTriviaMessage(s, round.ChannelID, &discordgo.MessageSend{
		Content:         content,
		Embeds:          renderOpenRoundEmbeds(round, 0),
		Components:      renderOpenRoundComponents(round),
		AllowedMentions: &discordgo.MessageAllowedMentions{Users: recipients},
	}, fmt.Sprintf("tq-%x", round.ID))
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == http.StatusBadRequest {
			if saveErr := m.db.MarkTriviaRoundFailed(round.ID); saveErr != nil {
				return nil, errors.Join(err, saveErr)
			}
			m.logError("Show rejected trivia question", m.refreshGameLobby(s, &database.TriviaGame{ID: gameID}))
		}
		return nil, fmt.Errorf("post saved trivia question: %w", err)
	}
	postedAt = m.now()
	if !msg.Timestamp.IsZero() {
		postedAt = msg.Timestamp
	}
	round, err = m.db.PublishTriviaRound(round.ID, msg.ID, postedAt)
	if err != nil {
		return nil, fmt.Errorf("save posted trivia question: %w", err)
	}
	m.syncRoundPin(s, round)
	if round.EndsAt != nil {
		time.AfterFunc(max(0, round.EndsAt.Sub(m.now())), func() {
			if m.service != nil && m.service.Session != nil {
				err := m.finalizeRound(m.service.Session, round.ID)
				if !errors.Is(err, database.ErrTriviaRoundClosed) && !errors.Is(err, errTriviaMessageRetired) {
					m.logError("Close timed trivia question", err)
				}
			}
		})
	}
	rmu := m.roundMutex(round.ID)
	rmu.Lock()
	err = m.finishRoundPosting(s, round)
	rmu.Unlock()
	return round, err
}

func questionMentionContent(userIDs []string) string {
	mentions := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		mentions = append(mentions, "<@"+id+">")
	}
	return strings.Join(mentions, " ")
}

func (m *Module) finishRoundPosting(s *discordgo.Session, round *database.TriviaRound) error {
	if round.NotificationSentChunks < 0 || round.Status != database.TriviaRoundStatusOpen || round.MessageID == "" {
		return nil
	}
	if round.EndsAt != nil {
		if err := m.refreshOpenRoundMessage(s, round); err != nil {
			if errors.Is(err, errTriviaMessageRetired) {
				return nil
			}
			return fmt.Errorf("show trivia deadline after posting: %w", err)
		}
	}
	if err := m.db.MarkTriviaRoundDeliveryComplete(round.ID); err != nil {
		return err
	}
	round.NotificationSentChunks = -1
	return nil
}

func (m *Module) cancelSavedQuestion(s *discordgo.Session, gameID, roundID int64) error {
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()
	if err := m.db.CancelQueuedTriviaRound(gameID, roundID); err != nil {
		return err
	}
	m.logError("Refresh cancelled trivia question", m.refreshGameLobby(s, &database.TriviaGame{ID: gameID}))
	_, err := m.postNextQueuedRound(s, gameID)
	m.logError("Advance trivia queue after cancellation", err)
	return nil
}

func (m *Module) refreshOpenRoundMessage(s *discordgo.Session, round *database.TriviaRound) error {
	count, err := m.db.CountTriviaVoters(round.ID)
	if err != nil {
		return err
	}
	embeds := renderOpenRoundEmbeds(round, count)
	components := renderOpenRoundComponents(round)
	_, err = s.ChannelMessageEditComplex(&discordgo.MessageEdit{
		Channel: round.ChannelID, ID: round.MessageID, Embeds: &embeds, Components: &components,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if isDiscordUnknownMessage(err) {
		return m.retireMissingTriviaMessage(s, database.TriviaPin{
			RoundID: round.ID, ChannelID: round.ChannelID, MessageID: round.MessageID,
		})
	}
	return err
}

func (m *Module) checkOpenRoundMessage(s *discordgo.Session, round *database.TriviaRound) error {
	if round.Status != database.TriviaRoundStatusOpen || round.MessageID == "" {
		return nil
	}
	_, err := s.ChannelMessage(round.ChannelID, round.MessageID)
	if isDiscordUnknownMessage(err) {
		return m.retireMissingTriviaMessage(s, database.TriviaPin{
			RoundID: round.ID, ChannelID: round.ChannelID, MessageID: round.MessageID,
		})
	}
	if err != nil {
		return fmt.Errorf("check open trivia question %d: %w", round.ID, err)
	}
	return nil
}

func (m *Module) sweepOpenRoundMessages(s *discordgo.Session) error {
	ids, err := m.db.ListPostedOpenTriviaRoundIDs()
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		mu := m.roundMutex(id)
		mu.Lock()
		round, err := m.db.GetTriviaRound(id)
		if err == nil {
			err = m.checkOpenRoundMessage(s, round)
		}
		mu.Unlock()
		if err != nil && !errors.Is(err, errTriviaMessageRetired) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (m *Module) syncTriviaPin(s *discordgo.Session, pin database.TriviaPin) error {
	var err error
	if pin.Pin {
		err = s.ChannelMessagePin(pin.ChannelID, pin.MessageID)
	} else {
		err = s.ChannelMessageUnpin(pin.ChannelID, pin.MessageID)
	}
	if pin.Pin && isDiscordUnknownMessage(err) {
		return m.retireMissingTriviaMessage(s, pin)
	}
	if err != nil && (pin.Pin || !isDiscordNotFound(err)) {
		return fmt.Errorf("update trivia pin %s/%s (check the bot's Pin Messages permission): %w", pin.ChannelID, pin.MessageID, err)
	}
	return m.db.CompleteTriviaPin(pin)
}

func (m *Module) syncRoundPin(s *discordgo.Session, round *database.TriviaRound) {
	if round.MessageID == "" {
		return
	}
	gameID := int64(0)
	if round.GameID != nil {
		gameID = *round.GameID
	}
	err := m.syncTriviaPin(s, database.TriviaPin{
		RoundID: round.ID, GameID: gameID, ChannelID: round.ChannelID, MessageID: round.MessageID,
		Status: round.Status, Pin: round.Status == database.TriviaRoundStatusOpen,
	})
	if !errors.Is(err, errTriviaMessageRetired) {
		m.logError("Update trivia question pin", err)
	}
}

func (m *Module) syncGamePin(s *discordgo.Session, game *database.TriviaGame) {
	if game.LobbyMessageID == "" {
		return
	}
	err := m.syncTriviaPin(s, database.TriviaPin{
		GameID: game.ID, ChannelID: game.ChannelID, MessageID: game.LobbyMessageID,
		Status: game.Status, Pin: game.Status == database.TriviaGameStatusActive,
	})
	if !errors.Is(err, errTriviaMessageRetired) {
		m.logError("Update trivia game pin", err)
	}
}

func (m *Module) sweepQueuedRounds(s *discordgo.Session) error {
	ids, err := m.db.ListReadyTriviaGameIDs()
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		mu := m.gameMutex(id)
		mu.Lock()
		_, err := m.postNextQueuedRound(s, id)
		mu.Unlock()
		if err != nil && !errors.Is(err, database.ErrTriviaGameEnded) {
			failures = append(failures, err)
		}
	}
	roundIDs, err := m.db.ListPendingTriviaRoundDeliveryIDs()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, id := range roundIDs {
		mu := m.roundMutex(id)
		mu.Lock()
		round, err := m.db.GetTriviaRound(id)
		if err == nil {
			err = m.finishRoundPosting(s, round)
		}
		mu.Unlock()
		if err != nil && !errors.Is(err, errTriviaMessageRetired) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Startup marks active messages pending so existing games also gain new controls.
func (m *Module) sweepTriviaPins(s *discordgo.Session) error {
	pins, err := m.db.ListPendingTriviaPins()
	if err != nil {
		return err
	}
	var failures []error
	for _, pin := range pins {
		mu := m.gameMutex(pin.GameID)
		mu.Lock()
		var rmu *sync.Mutex
		if pin.RoundID != 0 {
			rmu = m.roundMutex(pin.RoundID)
			rmu.Lock()
		}
		if pin.RoundID == 0 {
			game, lookupErr := m.db.GetTriviaGame(pin.GameID)
			err = lookupErr
			if err == nil {
				pin.Status = game.Status
				pin.Pin = game.Status == database.TriviaGameStatusActive
				if pin.Pin {
					err = m.refreshGameLobby(s, game)
				}
			}
		} else {
			round, lookupErr := m.db.GetTriviaRound(pin.RoundID)
			err = lookupErr
			if err == nil {
				pin.Status = round.Status
				pin.Pin = round.Status == database.TriviaRoundStatusOpen
				if pin.Pin {
					err = m.refreshOpenRoundMessage(s, round)
				}
			}
		}
		if err == nil {
			err = m.syncTriviaPin(s, pin)
		}
		if rmu != nil {
			rmu.Unlock()
		}
		mu.Unlock()
		if err != nil && !errors.Is(err, errTriviaMessageRetired) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
