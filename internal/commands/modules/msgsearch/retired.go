package msgsearch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bwmarrin/discordgo"
)

const retiredBoardFile = "puzzle.jpg"

// The retired game stored only its most recent board. Older resets left
// copies behind, so also check the bot's board attachments once per migration.
func (m *Module) HydrateServiceDiscordSession(s *discordgo.Session) error {
	m.session = s
	go func() {
		if err := m.cleanup(); err != nil {
			m.config.Logger.Errorf("Retired board cleanup: %v", err)
		}
	}()
	return nil
}

func (m *Module) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{"@hourly": m.cleanup}
}

func (m *Module) cleanup() error {
	guild := m.config.GetGamerPalsServerID()
	if _, started := m.running.LoadOrStore(guild, struct{}{}); started {
		return nil
	}
	defer m.running.Delete(guild)
	channel, id, pending, err := m.db.RetiredPanel(guild)
	if err != nil || !pending {
		return err
	}
	if err := m.removeBoards(m.session, guild, channel, id); err != nil {
		return fmt.Errorf("retired boards: %w", err)
	}
	m.config.Logger.Info("Retired board cleanup complete")
	return nil
}

func retiredBoard(msg *discordgo.Message, botID string) bool {
	if msg == nil || msg.Author == nil || msg.Author.ID != botID || msg.WebhookID != "" {
		return false
	}
	return len(msg.Embeds) == 1 && msg.Embeds[0] != nil && msg.Embeds[0].Title == "🧩 Community Slide Puzzle" &&
		len(msg.Attachments) == 1 && msg.Attachments[0] != nil && msg.Attachments[0].Filename == retiredBoardFile
}

func (m *Module) removeBoards(s *discordgo.Session, guild, channel, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if s == nil || s.State == nil || s.State.User == nil || s.State.User.ID == "" {
		return errors.New("bot identity not available")
	}
	bot := s.State.User.ID
	missing := func(err error) bool {
		var rest *discordgo.RESTError
		return errors.As(err, &rest) && rest.Message != nil &&
			(rest.Message.Code == discordgo.ErrCodeUnknownMessage || rest.Message.Code == discordgo.ErrCodeUnknownChannel)
	}
	remove := func(msg *discordgo.Message) error {
		if !retiredBoard(msg, bot) || (msg.GuildID != "" && msg.GuildID != guild) {
			return fmt.Errorf("unexpected retired board identity")
		}
		err := s.ChannelMessageDelete(msg.ChannelID, msg.ID, discordgo.WithContext(ctx))
		if missing(err) {
			return nil
		}
		return err
	}
	if id != "" {
		msg, err := s.ChannelMessage(channel, id, discordgo.WithContext(ctx))
		if err != nil && !missing(err) {
			return err
		}
		if err == nil {
			if err := remove(msg); err != nil {
				return err
			}
		}
	}
	fetcher := pageFetcher{search: discordSearch(s), sleep: sleepCtx}
	// Searching every image can exhaust the deadline or Discord's offset limit before reaching a board.
	params := searchParams{AuthorID: bot, Filename: retiredBoardFile}
	result, err := fetcher.collect(ctx, guild, params, 1, 0, func(msgs []*discordgo.Message, _ []*discordgo.Channel) []*discordgo.Message {
		var boards []*discordgo.Message
		for _, msg := range msgs {
			if msg.ID != id && retiredBoard(msg, bot) {
				boards = append(boards, msg)
			}
		}
		return boards
	}, nil)
	if err != nil {
		return err
	}
	for _, msg := range result.Messages {
		if err := remove(msg); err != nil {
			return err
		}
	}
	if result.Truncated || result.TotalResults > MaxOffset+PageSize {
		return fmt.Errorf("incomplete search for retired boards")
	}
	return m.db.FinishPanelCleanup(guild)
}
