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
	msg, err := sendTriviaMessage(s, round.ChannelID, &discordgo.MessageSend{
		Embeds:          renderOpenRoundEmbeds(round, 0),
		Components:      renderOpenRoundComponents(round),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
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
				if !errors.Is(err, database.ErrTriviaRoundClosed) {
					m.logError("Close timed trivia question", err)
				}
			}
		})
	}
	rmu := m.roundMutex(round.ID)
	rmu.Lock()
	err = m.notifyRoundPlayers(s, round)
	rmu.Unlock()
	return round, err
}

func buildQuestionNotifications(round *database.TriviaRound) []*discordgo.MessageSend {
	if len(round.NotificationUserIDs) == 0 {
		return nil
	}
	link := fmt.Sprintf("https://discord.com/channels/%s/%s/%s", round.GuildID, round.ChannelID, round.MessageID)
	prefix := fmt.Sprintf("🧠 **%s**: [Next question](%s)\n", truncate(roundGameLabel(round), 100), link)
	var messages []*discordgo.MessageSend
	for idx := 0; idx < len(round.NotificationUserIDs); {
		var content strings.Builder
		content.WriteString(prefix)
		var users []string
		for idx < len(round.NotificationUserIDs) && len(users) < maxAllowedMentionUsers {
			uid := round.NotificationUserIDs[idx]
			mention := "<@" + uid + "> "
			if content.Len()+len(mention) > maxDiscordMessageLen {
				break
			}
			content.WriteString(mention)
			users = append(users, uid)
			idx++
		}
		messages = append(messages, &discordgo.MessageSend{
			Content:         strings.TrimSpace(content.String()),
			AllowedMentions: &discordgo.MessageAllowedMentions{Users: users},
		})
	}
	return messages
}

func (m *Module) notifyRoundPlayers(s *discordgo.Session, round *database.TriviaRound) error {
	if round.NotificationSentChunks < 0 || round.Status != database.TriviaRoundStatusOpen || round.MessageID == "" {
		return nil
	}
	if round.NotificationSentChunks == 0 && round.EndsAt != nil {
		if err := m.refreshOpenRoundMessage(s, round); err != nil {
			return fmt.Errorf("show trivia deadline after posting: %w", err)
		}
	}
	payload := round.NotificationPayload
	if payload == "" {
		messages := buildQuestionNotifications(round)
		chunks := make([]triviaAnnouncementChunk, 0, len(messages))
		for _, message := range messages {
			chunks = append(chunks, triviaAnnouncementChunk{Content: message.Content, Users: message.AllowedMentions.Users})
		}
		raw, err := json.Marshal(chunks)
		if err != nil {
			return err
		}
		payload, err = m.db.EnsureTriviaNotificationPayload(round.ID, string(raw))
		if err != nil {
			return fmt.Errorf("save trivia notification payload: %w", err)
		}
	}
	var chunks []triviaAnnouncementChunk
	if err := json.Unmarshal([]byte(payload), &chunks); err != nil {
		return fmt.Errorf("decode trivia notification payload: %w", err)
	}
	round.NotificationPayload = payload
	if round.NotificationSentChunks > len(chunks) {
		return errors.New("trivia notification progress exceeds its saved payload")
	}
	for idx := round.NotificationSentChunks; idx < len(chunks); idx++ {
		message := &discordgo.MessageSend{
			Content: chunks[idx].Content, AllowedMentions: &discordgo.MessageAllowedMentions{Users: chunks[idx].Users},
		}
		if _, err := sendTriviaMessage(s, round.ChannelID, message, fmt.Sprintf("tn-%x-%x", round.ID, idx)); err != nil {
			return fmt.Errorf("notify trivia players: %w", err)
		}
		if err := m.db.SaveTriviaNotificationProgress(round.ID, idx+1); err != nil {
			return err
		}
		round.NotificationSentChunks = idx + 1
	}
	if err := m.db.SaveTriviaNotificationProgress(round.ID, -1); err != nil {
		return err
	}
	round.NotificationSentChunks = -1
	return nil
}

func (m *Module) cancelFailedQuestion(s *discordgo.Session, gameID, roundID int64) error {
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()
	if err := m.db.CancelFailedTriviaRound(gameID, roundID); err != nil {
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
	return err
}

func (m *Module) syncTriviaPin(s *discordgo.Session, pin database.TriviaPin) error {
	var err error
	if pin.Pin {
		err = s.ChannelMessagePin(pin.ChannelID, pin.MessageID)
	} else {
		err = s.ChannelMessageUnpin(pin.ChannelID, pin.MessageID)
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
	m.logError("Update trivia question pin", m.syncTriviaPin(s, database.TriviaPin{
		RoundID: round.ID, GameID: gameID, ChannelID: round.ChannelID, MessageID: round.MessageID,
		Status: round.Status, Pin: round.Status == database.TriviaRoundStatusOpen,
	}))
}

func (m *Module) syncGamePin(s *discordgo.Session, game *database.TriviaGame) {
	if game.LobbyMessageID == "" {
		return
	}
	m.logError("Update trivia game pin", m.syncTriviaPin(s, database.TriviaPin{
		GameID: game.ID, ChannelID: game.ChannelID, MessageID: game.LobbyMessageID,
		Status: game.Status, Pin: game.Status == database.TriviaGameStatusActive,
	}))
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
	roundIDs, err := m.db.ListUnnotifiedTriviaRoundIDs()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, id := range roundIDs {
		mu := m.roundMutex(id)
		mu.Lock()
		round, err := m.db.GetTriviaRound(id)
		if err == nil {
			err = m.notifyRoundPlayers(s, round)
		}
		mu.Unlock()
		if err != nil {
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
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
