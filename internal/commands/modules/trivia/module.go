package trivia

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

const (
	customIDPrefix = "trivia:"

	minOptions = 2
	maxOptions = 10
	maxTeams   = 10
)

type hostVoteTracker struct {
	AppID     string
	Token     string
	ExpiresAt time.Time
}

// Module implements the /trivia slash command and interactive trivia rounds.
type Module struct {
	config  *config.Config
	db      *database.DB
	service *Service

	wizMu    sync.Mutex
	drafts   map[string]*triviaDraft
	draftSeq uint64
	nowFn    func() time.Time

	trackerMu    sync.Mutex
	hostTrackers map[int64]*hostVoteTracker

	roundLockMu sync.Mutex
	roundLocks  map[int64]*sync.Mutex

	gameLockMu sync.Mutex
	gameLocks  map[int64]*sync.Mutex
}

// Service closes expired rounds and retries queued questions and Discord updates.
type Service struct {
	types.BaseService
	module *Module
}

// New creates a new trivia command module.
func New(deps *types.Dependencies) *Module {
	m := &Module{
		config:       deps.Config,
		db:           deps.DB,
		drafts:       make(map[string]*triviaDraft),
		hostTrackers: make(map[int64]*hostVoteTracker),
		roundLocks:   make(map[int64]*sync.Mutex),
		gameLocks:    make(map[int64]*sync.Mutex),
		nowFn:        func() time.Time { return time.Now().UTC() },
	}
	m.service = &Service{module: m}
	return m
}

func (m *Module) roundMutex(roundID int64) *sync.Mutex {
	m.roundLockMu.Lock()
	defer m.roundLockMu.Unlock()
	if m.roundLocks == nil {
		m.roundLocks = make(map[int64]*sync.Mutex)
	}
	mu := m.roundLocks[roundID]
	if mu == nil {
		mu = &sync.Mutex{}
		m.roundLocks[roundID] = mu
	}
	return mu
}

func (m *Module) gameMutex(gameID int64) *sync.Mutex {
	m.gameLockMu.Lock()
	defer m.gameLockMu.Unlock()
	if m.gameLocks == nil {
		m.gameLocks = make(map[int64]*sync.Mutex)
	}
	mu := m.gameLocks[gameID]
	if mu == nil {
		mu = &sync.Mutex{}
		m.gameLocks[gameID] = mu
	}
	return mu
}

func (m *Module) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now().UTC()
}

// Register adds the /trivia slash command.
func (m *Module) Register(cmds map[string]*types.Command, deps *types.Dependencies) {
	minOpt := float64(minOptions)
	maxOpt := float64(maxOptions)

	cmds["trivia"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:        "trivia",
			Description: "Start a trivia round (individual or team game)",
			Contexts:    &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "title",
					Description: "Name for a new trivia game (or choose an active game in setup)",
					Required:    false,
					MaxLength:   60,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "question",
					Description: "The trivia question (can also be edited in setup)",
					Required:    false,
					MaxLength:   500,
				},
				{
					Type:        discordgo.ApplicationCommandOptionInteger,
					Name:        "options",
					Description: "How many answer options (2-10, default 4)",
					Required:    false,
					MinValue:    &minOpt,
					MaxValue:    maxOpt,
				},
				{
					Type:        discordgo.ApplicationCommandOptionAttachment,
					Name:        "photo",
					Description: "Optional photo attachment for the question",
					Required:    false,
				},
			},
		},
		HandlerFunc: m.handleTriviaCommand,
	}

	cmds["trivia-end"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:        "trivia-end",
			Description: "Choose an active trivia game to end",
			Contexts:    &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionUser,
					Name:        "host",
					Description: "(Moderators) Choose another host's trivia game",
					Required:    false,
				},
			},
		},
		HandlerFunc: m.handleTriviaEndCommand,
	}
	cmds["trivia-leaderboard"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name: "trivia-leaderboard", Description: "View or post the points leaderboard for an active trivia game",
			Contexts: &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
		},
		HandlerFunc: m.handleTriviaLeaderboardCommand,
	}
	cmds["trivia-queue"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name: "trivia-queue", Description: "Review, edit, or cancel queued trivia questions",
			Contexts: &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild},
		},
		HandlerFunc: m.handleTriviaQueueCommand,
	}
}

// Service returns the background service for trivia game delivery and timers.
func (m *Module) Service() types.ModuleService {
	return m.service
}

// ScheduledFuncs checks trivia timers and pending delivery every 15 seconds.
func (s *Service) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{
		"@every 15s": s.sweepExpiredRounds,
	}
}

func (s *Service) sweepExpiredRounds() error {
	if s.module == nil || s.module.db == nil || s.Session == nil {
		return nil
	}
	var failures []error
	ids, err := s.module.db.ListExpiredTriviaRoundIDs(s.module.now())
	if err != nil {
		return fmt.Errorf("list expired trivia rounds: %w", err)
	}
	for _, id := range ids {
		if err := s.module.finalizeRound(s.Session, id); err != nil && !errors.Is(err, database.ErrTriviaRoundClosed) && !errors.Is(err, errTriviaMessageRetired) {
			failures = append(failures, err)
			if s.module.config != nil && s.module.config.Logger != nil {
				s.module.config.Logger.Errorf("Failed to finalize expired trivia round %d: %v", id, err)
			}
		}
	}
	pendingIDs, err := s.module.db.ListPendingAnnouncementTriviaRoundIDs()
	if err != nil {
		return fmt.Errorf("list pending trivia announcements: %w", err)
	}
	for _, id := range pendingIDs {
		if err := s.module.retryPendingRoundDelivery(s.Session, id); err != nil {
			failures = append(failures, err)
			if s.module.config != nil && s.module.config.Logger != nil {
				s.module.config.Logger.Errorf("Failed to retry trivia round %d announcement: %v", id, err)
			}
		}
	}
	pendingGameIDs, err := s.module.db.ListPendingEndedTriviaGameIDs()
	if err != nil {
		return fmt.Errorf("list pending ended trivia games: %w", err)
	}
	for _, gid := range pendingGameIDs {
		if err := s.module.retryPendingGameEndDelivery(s.Session, gid); err != nil {
			failures = append(failures, err)
			if s.module.config != nil && s.module.config.Logger != nil {
				s.module.config.Logger.Errorf("Failed to retry ended trivia game %d announcement: %v", gid, err)
			}
		}
	}
	return errors.Join(append(failures,
		s.module.sweepQueuedRounds(s.Session),
		s.module.sweepTriviaPins(s.Session),
		s.module.sweepOpenRoundMessages(s.Session),
	)...)
}

// HandleComponent routes trivia:* button and select-menu interactions.
func (m *Module) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	cid := i.MessageComponentData().CustomID
	switch {
	case strings.HasPrefix(cid, wizardPfx):
		m.handleWizardComponent(s, i)
	case strings.HasPrefix(cid, "trivia:vote:"):
		m.handleSingleVote(s, i)
	case strings.HasPrefix(cid, "trivia:mvote:"):
		m.handleMultiVote(s, i)
	case strings.HasPrefix(cid, "trivia:end:"):
		m.handleEndRoundButton(s, i)
	case strings.HasPrefix(cid, "trivia:hostview:"):
		m.handleHostViewButton(s, i, false)
	case strings.HasPrefix(cid, "trivia:hostrefresh:"):
		m.handleHostViewButton(s, i, true)
	case strings.HasPrefix(cid, "trivia:team:join:"):
		m.handleJoinTeamButton(s, i)
	case strings.HasPrefix(cid, "trivia:game:end:"):
		m.handleEndGameButton(s, i)
	case strings.HasPrefix(cid, "trivia:game:endpick"):
		m.handleEndGamePick(s, i)
	case strings.HasPrefix(cid, "trivia:game:leaderboardpick"):
		if game := m.pickGame(s, i, "leaderboard"); game != nil {
			m.showLeaderboard(s, i, game, 0, false)
		}
	case strings.HasPrefix(cid, "trivia:game:queuepick"):
		if game := m.pickGame(s, i, "queue"); game != nil {
			m.showQuestionQueue(s, i, game.ID, 0)
		}
	case strings.HasPrefix(cid, "trivia:game:"):
		m.handleGameControl(s, i)
	default:
		m.respondEphemeral(s, i, "❌ Unknown trivia interaction.")
	}
}

// HandleModalSubmit routes trivia:* modal submissions.
func (m *Module) HandleModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	cid := i.ModalSubmitData().CustomID
	if strings.HasPrefix(cid, wizardPfx) {
		m.handleWizardModalSubmit(s, i)
		return
	}
	m.respondEphemeral(s, i, "❌ Unknown trivia form.")
}

func (m *Module) respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, msg string) {
	m.logError("Respond to trivia interaction", s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: msg,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	}))
}

func (m *Module) deferEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate) bool {
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		m.logError("Acknowledge trivia interaction", err)
		return false
	}
	return true
}

func (m *Module) editEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	_, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &content})
	m.logError("Update trivia interaction", err)
}

func interactionUserID(i *discordgo.InteractionCreate) string {
	if i == nil {
		return ""
	}
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

// canManageTrivia reports whether the interaction user is the host/creator or a moderator.
func (m *Module) canManageTrivia(i *discordgo.InteractionCreate, creatorID string) bool {
	uid := interactionUserID(i)
	if uid == "" {
		return false
	}
	if uid == creatorID {
		return true
	}
	if utils.HasBanPermissions(i) {
		return true
	}
	return utils.IsSuperAdmin(uid, m.config)
}

var customEmojiRe = regexp.MustCompile(`^<(a?):([a-zA-Z0-9_]+):(\d+)>$`)

// parseComponentEmoji converts a user-entered unicode emoji or custom Discord
// emoji (<:name:id> / <a:name:id>) into a discordgo.ComponentEmoji.
// Returns nil if the input is empty or not a valid component emoji.
func parseComponentEmoji(raw string) *discordgo.ComponentEmoji {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if matches := customEmojiRe.FindStringSubmatch(raw); len(matches) == 4 {
		return &discordgo.ComponentEmoji{
			Animated: matches[1] == "a",
			Name:     matches[2],
			ID:       matches[3],
		}
	}
	if !isValidUnicodeEmoji(raw) {
		return nil
	}
	return &discordgo.ComponentEmoji{Name: raw}
}

// isValidUnicodeEmoji checks that raw is a single Unicode emoji (or ZWJ/keycap/flag
// sequence) with no whitespace or plain text characters like "é" or "🔥 hello".
func isValidUnicodeEmoji(raw string) bool {
	runes := []rune(raw)
	if len(runes) == 0 || len(runes) > 16 {
		return false
	}
	// Keycap sequences: [0-9#*]\ufe0f?\u20e3
	if len(runes) == 2 && (runes[0] == '#' || runes[0] == '*' || (runes[0] >= '0' && runes[0] <= '9')) && runes[1] == '\u20e3' {
		return true
	}
	if len(runes) == 3 && (runes[0] == '#' || runes[0] == '*' || (runes[0] >= '0' && runes[0] <= '9')) && runes[1] == '\ufe0f' && runes[2] == '\u20e3' {
		return true
	}

	hasEmojiBase := false
	for _, r := range runes {
		if unicode.IsSpace(r) {
			return false
		}
		if isEmojiRune(r) {
			hasEmojiBase = true
			continue
		}
		// Allow ZWJ, variation selectors, skin-tone modifiers, and tag characters used in flag sequences.
		if r == '\u200d' || r == '\ufe0f' || r == '\ufe0e' ||
			(r >= 0x1F3FB && r <= 0x1F3FF) ||
			(r >= 0xE0020 && r <= 0xE007F) {
			continue
		}
		return false
	}
	return hasEmojiBase
}

func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F300 && r <= 0x1FAFF: // Misc Symbols & Pictographs, Emoticons, Transport, Supplemental, Extended-A
		return true
	case r >= 0x2600 && r <= 0x27BF: // Misc Symbols & Dingbats
		return true
	case r >= 0x1F1E6 && r <= 0x1F1FF: // Regional Indicator Symbols (flags)
		return true
	case r >= 0x2300 && r <= 0x23FF: // Misc Technical (watches, hourglass, playback, etc.)
		return true
	case r >= 0x2B00 && r <= 0x2BFF: // Misc Symbols & Arrows (stars, squares)
		return true
	case r == 0x00A9 || r == 0x00AE || r == 0x203C || r == 0x2049 ||
		r == 0x2122 || r == 0x2139 || (r >= 0x2194 && r <= 0x21AA) ||
		r == 0x24C2 || r == 0x25AA || r == 0x25AB || r == 0x25B6 || r == 0x25C0 ||
		(r >= 0x25FB && r <= 0x25FE) || r == 0x3030 || r == 0x303D || r == 0x3297 || r == 0x3299:
		return true
	default:
		return false
	}
}

// validImageURL returns true if raw is empty or an http/https URL.
func validImageURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// isVoteCorrect evaluates whether selected option IDs match the round's correct answers.
// - Single-select: the selected option must be marked IsCorrect.
// - Multi-select: the selected set must exactly match the set of all IsCorrect options.
func isVoteCorrect(options []database.TriviaOption, selectedIDs []int64, multiSelect bool) bool {
	if len(selectedIDs) == 0 {
		return false
	}
	correctSet := make(map[int64]bool)
	for _, opt := range options {
		if opt.IsCorrect {
			correctSet[opt.ID] = true
		}
	}
	if len(correctSet) == 0 {
		return false
	}
	if !multiSelect {
		return len(selectedIDs) == 1 && correctSet[selectedIDs[0]]
	}
	uniqueSelected := make(map[int64]bool, len(selectedIDs))
	for _, id := range selectedIDs {
		uniqueSelected[id] = true
	}
	if len(uniqueSelected) != len(correctSet) {
		return false
	}
	for id := range uniqueSelected {
		if !correctSet[id] {
			return false
		}
	}
	return true
}

func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-1]) + "…"
}

// optionLetter returns A..Z for 1-based option positions.
func optionLetter(pos int) string {
	if pos >= 1 && pos <= 26 {
		return string(rune('A' + pos - 1))
	}
	return fmt.Sprintf("%d", pos)
}

// formatOptionPrefix returns "**A.**" or "**A.** 🔥" when an option has a custom emoji.
func formatOptionPrefix(pos int, emoji string) string {
	letter := optionLetter(pos)
	emoji = strings.TrimSpace(emoji)
	if emoji != "" {
		return fmt.Sprintf("**%s.** %s", letter, emoji)
	}
	return fmt.Sprintf("**%s.**", letter)
}

// formatVoterMentions formats user IDs as comma-separated mentions, truncating gracefully
// with "+N more" if it would exceed maxChars. A budget <= 0 returns no mentions.
func formatVoterMentions(userIDs []string, maxChars int) string {
	if len(userIDs) == 0 {
		return "_(none)_"
	}
	if maxChars <= 0 {
		return ""
	}
	var sb strings.Builder
	for idx, uid := range userIDs {
		part := fmt.Sprintf("<@%s>", uid)
		if idx > 0 {
			part = ", " + part
		}
		remaining := len(userIDs) - idx - 1
		reserve := 0
		if remaining > 0 {
			reserve = len(fmt.Sprintf(" +%d more", remaining))
		}
		if sb.Len()+len(part)+reserve > maxChars {
			if idx == 0 {
				overflow := fmt.Sprintf("+%d voters", len(userIDs))
				if len(overflow) > maxChars {
					return ""
				}
				return overflow
			}
			sb.WriteString(fmt.Sprintf(" +%d more", len(userIDs)-idx))
			break
		}
		sb.WriteString(part)
	}
	return sb.String()
}

func sortedUniqueInt64(vals []int64) []int64 {
	out := slices.Clone(vals)
	slices.Sort(out)
	return slices.Compact(out)
}
