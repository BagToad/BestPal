package trivia

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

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

// Module implements the /trivia slash command and interactive trivia rounds.
type Module struct {
	config  *config.Config
	db      *database.DB
	service *Service

	wizMu    sync.Mutex
	drafts   map[string]*triviaDraft
	draftSeq uint64
	nowFn    func() time.Time
}

// Service implements types.ModuleService to periodically close expired rounds.
type Service struct {
	types.BaseService
	module *Module
}

// New creates a new trivia command module.
func New(deps *types.Dependencies) *Module {
	m := &Module{
		config: deps.Config,
		db:     deps.DB,
		drafts: make(map[string]*triviaDraft),
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
	m.service = &Service{module: m}
	return m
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
					Name:        "question",
					Description: "The trivia question (can also be edited in setup)",
					Required:    false,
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
}

// Service returns the background service for closing expired trivia rounds.
func (m *Module) Service() types.ModuleService {
	return m.service
}

// ScheduledFuncs checks for expired open trivia rounds every 15 seconds.
func (s *Service) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{
		"@every 15s": s.sweepExpiredRounds,
	}
}

func (s *Service) sweepExpiredRounds() error {
	if s.module == nil || s.module.db == nil || s.Session == nil {
		return nil
	}
	ids, err := s.module.db.ListExpiredTriviaRoundIDs(s.module.now())
	if err != nil {
		return fmt.Errorf("list expired trivia rounds: %w", err)
	}
	for _, id := range ids {
		if err := s.module.finalizeRound(s.Session, id); err != nil {
			if s.module.config != nil && s.module.config.Logger != nil {
				s.module.config.Logger.Errorf("Failed to finalize expired trivia round %d: %v", id, err)
			}
		}
	}
	return nil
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
	case strings.HasPrefix(cid, "trivia:team:join:"):
		m.handleJoinTeamButton(s, i)
	case strings.HasPrefix(cid, "trivia:game:end:"):
		m.handleEndGameButton(s, i)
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
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: msg,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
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
	// Reject plain ASCII words so Discord doesn't error on invalid component emoji.
	hasNonASCII := false
	for _, r := range raw {
		if r > 127 {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII {
		return nil
	}
	return &discordgo.ComponentEmoji{Name: raw}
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

func defaultOptionEmoji(pos int) string {
	emojis := []string{"1️⃣", "2️⃣", "3️⃣", "4️⃣", "5️⃣", "6️⃣", "7️⃣", "8️⃣", "9️⃣", "🔟"}
	if pos >= 1 && pos <= len(emojis) {
		return emojis[pos-1]
	}
	return fmt.Sprintf("%d.", pos)
}

func sortedUniqueInt64(vals []int64) []int64 {
	out := slices.Clone(vals)
	slices.Sort(out)
	return slices.Compact(out)
}
