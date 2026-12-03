package trivia

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

func (m *Module) postTriviaRound(s *discordgo.Session, d *triviaDraft) (*database.TriviaRound, error) {
	var endsAt *time.Time
	dur := durationByKey(d.DurationKey)
	if dur.Dur > 0 {
		t := m.now().Add(dur.Dur)
		endsAt = &t
	}

	var gameID *int64
	var gameName string
	if d.TeamMode && d.ActiveGame != nil {
		id := d.ActiveGame.ID
		gameID = &id
		gameName = strings.TrimSpace(d.ActiveGame.Name)
	}

	dbOpts := make([]database.TriviaOption, 0, d.OptionCount)
	for idx := 0; idx < d.OptionCount; idx++ {
		o := d.Options[idx]
		dbOpts = append(dbOpts, database.TriviaOption{
			Position:  idx + 1,
			Label:     strings.TrimSpace(o.Label),
			Emoji:     strings.TrimSpace(o.Emoji),
			ImageURL:  strings.TrimSpace(o.ImageURL),
			IsCorrect: o.IsCorrect,
		})
	}

	round, err := m.db.CreateTriviaRound(&database.TriviaRound{
		GuildID:     d.GuildID,
		ChannelID:   d.ChannelID,
		CreatorID:   d.CreatorID,
		GameID:      gameID,
		GameName:    gameName,
		Title:       strings.TrimSpace(d.Title),
		Question:    strings.TrimSpace(d.Question),
		PhotoURL:    strings.TrimSpace(d.PhotoURL),
		MultiSelect: d.MultiSelect,
		EndsAt:      endsAt,
		CreatedAt:   m.now(),
	}, dbOpts)
	if err != nil {
		return nil, err
	}

	msg, err := s.ChannelMessageSendComplex(d.ChannelID, &discordgo.MessageSend{
		Embeds:     renderOpenRoundEmbeds(round, 0),
		Components: renderOpenRoundComponents(round),
	})
	if err != nil {
		_, _ = m.db.CloseTriviaRound(round.ID, m.now())
		_ = m.db.MarkTriviaRoundAnnouncementSent(round.ID)
		return nil, err
	}

	if err := m.db.SetTriviaRoundMessageID(round.ID, msg.ID); err != nil {
		return nil, err
	}
	round.MessageID = msg.ID

	// Schedule exact-time closure in memory (the 15s cron sweeper is the durable fallback).
	if endsAt != nil {
		delay := time.Until(*endsAt)
		if delay < 0 {
			delay = 0
		}
		roundID := round.ID
		time.AfterFunc(delay, func() {
			if m.service != nil && m.service.Session != nil {
				_ = m.finalizeRound(m.service.Session, roundID)
			}
		})
	}
	return round, nil
}

// renderOpenRoundEmbeds builds the public embeds for an open round.
// Individual vote counts, voter identities, and correct answers are strictly hidden;
// only the total number of people who have voted is displayed.
func renderOpenRoundEmbeds(round *database.TriviaRound, totalVoters int) []*discordgo.MessageEmbed {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("**%s**\n\n", round.Question))

	// Discord supports up to 10 embeds per message (1 main + up to 9 option image embeds).
	// If more than 9 options have pictures, link the overflow image directly in the option line.
	imageEmbedCount := 0
	var optionEmbeds []*discordgo.MessageEmbed
	for _, opt := range round.Options {
		line := fmt.Sprintf("%s **%s**", formatOptionPrefix(opt.Position, opt.Emoji), opt.Label)
		if opt.ImageURL != "" {
			if imageEmbedCount < 9 {
				imageEmbedCount++
				prefix := optionLetter(opt.Position) + "."
				if strings.TrimSpace(opt.Emoji) != "" {
					prefix += " " + strings.TrimSpace(opt.Emoji)
				}
				optionEmbeds = append(optionEmbeds, &discordgo.MessageEmbed{
					Title: truncate(fmt.Sprintf("%s %s", prefix, opt.Label), 256),
					Image: &discordgo.MessageEmbedImage{URL: opt.ImageURL},
					Color: utils.Colors.Info(),
				})
			} else {
				line += fmt.Sprintf(" ([image](%s))", opt.ImageURL)
			}
		}
		sb.WriteString(line + "\n")
	}

	modeLine := "Single choice"
	if round.MultiSelect {
		modeLine = "Multi-select (pick all that apply)"
	}
	endsLine := "Manually (no timer)"
	if round.EndsAt != nil {
		endsLine = fmt.Sprintf("<t:%d:R> (<t:%d:t>)", round.EndsAt.Unix(), round.EndsAt.Unix())
	}
	voterWord := "people have voted"
	if totalVoters == 1 {
		voterWord = "person has voted"
	}

	sb.WriteString(fmt.Sprintf("\n**Mode:** %s\n**Ends:** %s\n**Votes:** %d %s", modeLine, endsLine, totalVoters, voterWord))
	if round.GameID != nil {
		if gLabel := roundGameLabel(round); gLabel != "" {
			sb.WriteString(fmt.Sprintf("\n**Game:** %s (correct answers earn points for your team)", gLabel))
		} else {
			sb.WriteString("\n**Team Game:** Active (correct answers earn points for your team)")
		}
	}

	mainEmbed := &discordgo.MessageEmbed{
		Title:       "🧠 Trivia",
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Info(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Once you vote, your answer is locked in • Results stay hidden until the round ends",
		},
	}
	if gLabel := roundGameLabel(round); gLabel != "" {
		mainEmbed.Author = &discordgo.MessageEmbedAuthor{Name: "🏷️ " + truncate(gLabel, 240)}
	}
	if round.PhotoURL != "" {
		mainEmbed.Image = &discordgo.MessageEmbedImage{URL: round.PhotoURL}
	}

	embeds := make([]*discordgo.MessageEmbed, 0, 1+len(optionEmbeds))
	embeds = append(embeds, mainEmbed)
	embeds = append(embeds, optionEmbeds...)
	return embeds
}

func renderOpenRoundComponents(round *database.TriviaRound) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent

	if round.MultiSelect {
		menuOpts := make([]discordgo.SelectMenuOption, 0, len(round.Options))
		for _, opt := range round.Options {
			menuOpts = append(menuOpts, discordgo.SelectMenuOption{
				Label: truncate(fmt.Sprintf("%s. %s", optionLetter(opt.Position), opt.Label), 100),
				Value: strconv.FormatInt(opt.ID, 10),
				Emoji: parseComponentEmoji(opt.Emoji),
			})
		}
		minVal := 1
		rows = append(rows, discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{
					MenuType:    discordgo.StringSelectMenu,
					CustomID:    fmt.Sprintf("trivia:mvote:%d", round.ID),
					Placeholder: "Select your answer(s) — locks in immediately!",
					MinValues:   &minVal,
					MaxValues:   len(round.Options),
					Options:     menuOpts,
				},
			},
		})
	} else {
		var currentRow []discordgo.MessageComponent
		for _, opt := range round.Options {
			btn := discordgo.Button{
				Label:    optionLetter(opt.Position),
				Style:    discordgo.PrimaryButton,
				CustomID: fmt.Sprintf("trivia:vote:%d:%d", round.ID, opt.ID),
				Emoji:    parseComponentEmoji(opt.Emoji),
			}
			currentRow = append(currentRow, btn)
			if len(currentRow) == 5 {
				rows = append(rows, discordgo.ActionsRow{Components: currentRow})
				currentRow = nil
			}
		}
		if len(currentRow) > 0 {
			rows = append(rows, discordgo.ActionsRow{Components: currentRow})
		}
	}

	rows = append(rows, discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "End Round",
				Style:    discordgo.DangerButton,
				CustomID: fmt.Sprintf("trivia:end:%d", round.ID),
				Emoji:    &discordgo.ComponentEmoji{Name: "🛑"},
			},
			discordgo.Button{
				Label:    "Host Votes",
				Style:    discordgo.SecondaryButton,
				CustomID: fmt.Sprintf("trivia:hostview:%d", round.ID),
				Emoji:    &discordgo.ComponentEmoji{Name: "👁️"},
			},
		},
	})
	return rows
}

func computePerOptionVoterBudget(headerLen, footerLen int, baseLines []string, maxDescLen int) int {
	if len(baseLines) == 0 {
		return 0
	}
	fixedLen := headerLen + footerLen
	for _, line := range baseLines {
		fixedLen += utf8.RuneCountInString(line) + 1 // +1 for trailing newline
	}
	remaining := maxDescLen - fixedLen
	if remaining <= 0 {
		return 0
	}
	return remaining / len(baseLines)
}

func renderClosedRoundEmbeds(res *database.TriviaRoundResults) []*discordgo.MessageEmbed {
	round := res.Round
	header := fmt.Sprintf("**%s**\n\n", round.Question)
	footerLine := fmt.Sprintf("\n**Final Voters:** %d • **Correct:** %d", res.TotalVoters, len(res.CorrectUserIDs))

	baseLines := make([]string, len(round.Options))
	for i, opt := range round.Options {
		votes := res.OptionVoteCounts[opt.ID]
		pct := 0
		if res.TotalVoters > 0 {
			pct = (votes * 100) / res.TotalVoters
		}
		bar := renderVoteBar(votes, res.TotalVoters)
		correctTag := ""
		if opt.IsCorrect {
			correctTag = " ✅"
		}
		baseLines[i] = fmt.Sprintf("%s **%s**%s\n%s `%d` (%d%%) — ", formatOptionPrefix(opt.Position, opt.Emoji), opt.Label, correctTag, bar, votes, pct)
	}
	perOptVoterBudget := computePerOptionVoterBudget(utf8.RuneCountInString(header), utf8.RuneCountInString(footerLine), baseLines, 4096)

	var sb strings.Builder
	sb.WriteString(header)
	for i, opt := range round.Options {
		votersStr := formatVoterMentions(res.OptionVoters[opt.ID], perOptVoterBudget)
		sb.WriteString(baseLines[i])
		sb.WriteString(votersStr)
		sb.WriteByte('\n')
	}
	sb.WriteString(footerLine)

	mainEmbed := &discordgo.MessageEmbed{
		Title:       "🏁 Trivia Ended",
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Ok(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Round closed",
		},
	}
	if gLabel := roundGameLabel(round); gLabel != "" {
		mainEmbed.Author = &discordgo.MessageEmbedAuthor{Name: "🏷️ " + truncate(gLabel, 240)}
	}
	if round.PhotoURL != "" {
		mainEmbed.Image = &discordgo.MessageEmbedImage{URL: round.PhotoURL}
	}
	return []*discordgo.MessageEmbed{mainEmbed}
}

func roundGameLabel(round *database.TriviaRound) string {
	if round == nil {
		return ""
	}
	if title := strings.TrimSpace(round.Title); title != "" {
		return title
	}
	if round.GameID == nil {
		return ""
	}
	if name := strings.TrimSpace(round.GameName); name != "" {
		return name
	}
	return fmt.Sprintf("Game #%d", *round.GameID)
}

func renderHostTrackerEmbed(res *database.TriviaRoundResults) *discordgo.MessageEmbed {
	round := res.Round
	var hdr strings.Builder
	if gLabel := roundGameLabel(round); gLabel != "" {
		hdr.WriteString(fmt.Sprintf("**Game:** %s\n", gLabel))
	}
	hdr.WriteString(fmt.Sprintf("**Question:** %s\n", round.Question))
	if round.Status == database.TriviaRoundStatusOpen {
		hdr.WriteString(fmt.Sprintf("**Status:** Open • **Total Voters:** %d\n\n", res.TotalVoters))
	} else {
		hdr.WriteString(fmt.Sprintf("**Status:** Closed • **Final Voters:** %d • **Correct:** %d\n\n", res.TotalVoters, len(res.CorrectUserIDs)))
	}
	header := hdr.String()

	baseLines := make([]string, len(round.Options))
	for i, opt := range round.Options {
		votes := res.OptionVoteCounts[opt.ID]
		pct := 0
		if res.TotalVoters > 0 {
			pct = (votes * 100) / res.TotalVoters
		}
		bar := renderVoteBar(votes, res.TotalVoters)
		correctTag := ""
		if opt.IsCorrect {
			correctTag = " ✅"
		}
		baseLines[i] = fmt.Sprintf("%s **%s**%s\n%s `%d` (%d%%) — ", formatOptionPrefix(opt.Position, opt.Emoji), opt.Label, correctTag, bar, votes, pct)
	}
	perOptVoterBudget := computePerOptionVoterBudget(utf8.RuneCountInString(header), 0, baseLines, 4096)

	var sb strings.Builder
	sb.WriteString(header)
	for i, opt := range round.Options {
		votersStr := formatVoterMentions(res.OptionVoters[opt.ID], perOptVoterBudget)
		sb.WriteString(baseLines[i])
		sb.WriteString(votersStr)
		sb.WriteByte('\n')
	}

	title := "👁️ Host Live Votes"
	footer := "Only visible to you • Auto-updates as people vote (click Refresh if inactive >15m)"
	color := utils.Colors.Info()
	if round.Status != database.TriviaRoundStatusOpen {
		title = "🏁 Host Vote Summary (Ended)"
		footer = "Round closed"
		color = utils.Colors.Ok()
	}

	return &discordgo.MessageEmbed{
		Title:       title,
		Description: truncate(sb.String(), 4096),
		Color:       color,
		Footer:      &discordgo.MessageEmbedFooter{Text: footer},
	}
}

func renderHostTrackerComponents(round *database.TriviaRound) []discordgo.MessageComponent {
	if round.Status != database.TriviaRoundStatusOpen {
		return []discordgo.MessageComponent{}
	}
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "Refresh",
					Style:    discordgo.SecondaryButton,
					CustomID: fmt.Sprintf("trivia:hostrefresh:%d", round.ID),
					Emoji:    &discordgo.ComponentEmoji{Name: "🔄"},
				},
				discordgo.Button{
					Label:    "End Round",
					Style:    discordgo.DangerButton,
					CustomID: fmt.Sprintf("trivia:end:%d", round.ID),
					Emoji:    &discordgo.ComponentEmoji{Name: "🛑"},
				},
			},
		},
	}
}

func (m *Module) registerHostTracker(roundID int64, ix *discordgo.Interaction) {
	if ix == nil || ix.AppID == "" || ix.Token == "" {
		return
	}
	m.trackerMu.Lock()
	defer m.trackerMu.Unlock()
	if m.hostTrackers == nil {
		m.hostTrackers = make(map[int64]*hostVoteTracker)
	}
	// Discord interaction tokens remain valid for 15 minutes.
	m.hostTrackers[roundID] = &hostVoteTracker{
		AppID:     ix.AppID,
		Token:     ix.Token,
		ExpiresAt: m.now().Add(14*time.Minute + 30*time.Second),
	}
}

func (m *Module) clearHostTracker(roundID int64) {
	m.trackerMu.Lock()
	defer m.trackerMu.Unlock()
	delete(m.hostTrackers, roundID)
}

func (m *Module) refreshHostTracker(s *discordgo.Session, roundID int64, finalRes *database.TriviaRoundResults) {
	if s == nil {
		return
	}
	m.trackerMu.Lock()
	tr := m.hostTrackers[roundID]
	m.trackerMu.Unlock()
	if tr == nil || !m.now().Before(tr.ExpiresAt) {
		return
	}

	res := finalRes
	if res == nil {
		var err error
		res, err = m.db.GetTriviaRoundResults(roundID)
		if err != nil {
			return
		}
	}

	embeds := []*discordgo.MessageEmbed{renderHostTrackerEmbed(res)}
	comps := renderHostTrackerComponents(res.Round)
	content := "👁️ Live votes (only visible to you):"
	if res.Round.Status != database.TriviaRoundStatusOpen {
		content = "🏁 Trivia round ended — final breakdown:"
	}
	_, _ = s.InteractionResponseEdit(&discordgo.Interaction{
		AppID: tr.AppID,
		Token: tr.Token,
	}, &discordgo.WebhookEdit{
		Content:    &content,
		Embeds:     &embeds,
		Components: &comps,
	})
}

func (m *Module) handleHostViewButton(s *discordgo.Session, i *discordgo.InteractionCreate, updateInPlace bool) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 3 {
		m.respondEphemeral(s, i, "❌ Invalid host votes button.")
		return
	}
	roundID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid host votes button.")
		return
	}
	res, err := m.db.GetTriviaRoundResults(roundID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not find that trivia round.")
		return
	}
	if !m.canManageTrivia(i, res.Round.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only the host who started this round or a moderator can view live votes.")
		return
	}

	if res.Round.Status == database.TriviaRoundStatusOpen {
		m.registerHostTracker(roundID, i.Interaction)
	}

	respType := discordgo.InteractionResponseChannelMessageWithSource
	if updateInPlace {
		respType = discordgo.InteractionResponseUpdateMessage
	}
	content := "👁️ Live votes (only visible to you):"
	if res.Round.Status != database.TriviaRoundStatusOpen {
		content = "🏁 Trivia round ended — final breakdown:"
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: respType,
		Data: &discordgo.InteractionResponseData{
			Content:    content,
			Embeds:     []*discordgo.MessageEmbed{renderHostTrackerEmbed(res)},
			Components: renderHostTrackerComponents(res.Round),
			Flags:      discordgo.MessageFlagsEphemeral,
		},
	})
}

func renderVoteBar(votes, total int) string {
	const width = 10
	filled := 0
	if total > 0 && votes > 0 {
		filled = (votes * width) / total
		if filled == 0 {
			filled = 1
		}
		if filled > width {
			filled = width
		}
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func (m *Module) handleSingleVote(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 4 {
		m.respondEphemeral(s, i, "❌ Invalid trivia vote.")
		return
	}
	roundID, err1 := strconv.ParseInt(parts[2], 10, 64)
	optID, err2 := strconv.ParseInt(parts[3], 10, 64)
	if err1 != nil || err2 != nil {
		m.respondEphemeral(s, i, "❌ Invalid trivia vote.")
		return
	}
	m.recordAndAckVote(s, i, roundID, []int64{optID})
}

func (m *Module) handleMultiVote(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 3 {
		m.respondEphemeral(s, i, "❌ Invalid trivia vote.")
		return
	}
	roundID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid trivia vote.")
		return
	}
	vals := i.MessageComponentData().Values
	if len(vals) == 0 {
		m.respondEphemeral(s, i, "❌ Pick at least one option.")
		return
	}
	optIDs := make([]int64, 0, len(vals))
	for _, v := range vals {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			m.respondEphemeral(s, i, "❌ Invalid option selection.")
			return
		}
		optIDs = append(optIDs, id)
	}
	m.recordAndAckVote(s, i, roundID, sortedUniqueInt64(optIDs))
}

func (m *Module) recordAndAckVote(s *discordgo.Session, i *discordgo.InteractionCreate, roundID int64, selectedIDs []int64) {
	userID := interactionUserID(i)
	round, err := m.db.GetTriviaRound(roundID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not find that trivia round.")
		return
	}
	if round.Status != database.TriviaRoundStatusOpen {
		m.respondEphemeral(s, i, "🏁 This trivia round has already ended.")
		return
	}
	if round.EndsAt != nil && !m.now().Before(*round.EndsAt) {
		_ = m.finalizeRound(s, round.ID)
		m.respondEphemeral(s, i, "⌛ Time's up! This trivia round has ended.")
		return
	}

	// Validate all selected IDs belong to this round and collect labels.
	optByID := make(map[int64]database.TriviaOption, len(round.Options))
	for _, o := range round.Options {
		optByID[o.ID] = o
	}
	chosenLabels := make([]string, 0, len(selectedIDs))
	for _, id := range selectedIDs {
		opt, ok := optByID[id]
		if !ok {
			m.respondEphemeral(s, i, "❌ Invalid option for this round.")
			return
		}
		chosenLabels = append(chosenLabels, fmt.Sprintf("**%s** (%s)", optionLetter(opt.Position), opt.Label))
	}

	correct := isVoteCorrect(round.Options, selectedIDs, round.MultiSelect)
	_, err = m.db.RecordTriviaVote(roundID, userID, selectedIDs, correct)
	if errors.Is(err, database.ErrTriviaAlreadyVoted) {
		m.respondEphemeral(s, i, "🔒 Your answer is already locked in and can't be changed!")
		return
	}
	if errors.Is(err, database.ErrTriviaRoundClosed) {
		m.respondEphemeral(s, i, "🏁 This trivia round has already ended.")
		return
	}
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to record your vote. Please try again.")
		return
	}

	m.respondEphemeral(s, i, fmt.Sprintf("🔒 Your answer is locked in: %s", strings.Join(chosenLabels, ", ")))

	// Serialize public message updates & host tracker refresh against round finalization.
	rmu := m.roundMutex(roundID)
	rmu.Lock()
	defer rmu.Unlock()

	latest, err := m.db.GetTriviaRound(roundID)
	if err == nil && latest.Status == database.TriviaRoundStatusOpen && latest.MessageID != "" {
		if latestCount, countErr := m.db.CountTriviaVoters(roundID); countErr == nil {
			embeds := renderOpenRoundEmbeds(latest, latestCount)
			comps := renderOpenRoundComponents(latest)
			_, _ = s.ChannelMessageEditComplex(&discordgo.MessageEdit{
				Channel:    latest.ChannelID,
				ID:         latest.MessageID,
				Embeds:     &embeds,
				Components: &comps,
			})
		}
		m.refreshHostTracker(s, roundID, nil)
	}
}

func (m *Module) handleEndRoundButton(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 3 {
		m.respondEphemeral(s, i, "❌ Invalid End Round button.")
		return
	}
	roundID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid End Round button.")
		return
	}
	round, err := m.db.GetTriviaRound(roundID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not find that trivia round.")
		return
	}
	if !m.canManageTrivia(i, round.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only the host who started this round or a moderator can end it.")
		return
	}
	if round.Status != database.TriviaRoundStatusOpen {
		m.respondEphemeral(s, i, "This trivia round is already closed.")
		return
	}

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})

	if err := m.finalizeRound(s, roundID); err != nil {
		msg := "❌ Failed to close trivia round."
		if errors.Is(err, database.ErrTriviaRoundClosed) {
			msg = "This trivia round was already closed."
		}
		_, _ = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &msg})
		return
	}

	okMsg := "🏁 Trivia round closed and results posted!"
	_, _ = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &okMsg})
}

// finalizeRound atomically closes a round, updates the round message with the reveal
// and vote counts, and posts channel announcement(s) pinging everyone who got it right.
func (m *Module) finalizeRound(s *discordgo.Session, roundID int64) error {
	rmu := m.roundMutex(roundID)
	rmu.Lock()
	defer rmu.Unlock()

	res, err := m.db.CloseTriviaRound(roundID, m.now())
	if err != nil {
		return err
	}
	return m.deliverClosedRound(s, res)
}

type triviaAnnouncementChunk struct {
	Content string   `json:"content"`
	Users   []string `json:"users,omitempty"`
}

// retryPendingRoundDelivery retries Discord delivery for a round that was closed
// in the database but whose reveal/announcement did not yet complete.
func (m *Module) retryPendingRoundDelivery(s *discordgo.Session, roundID int64) error {
	rmu := m.roundMutex(roundID)
	rmu.Lock()
	defer rmu.Unlock()

	res, err := m.db.GetTriviaRoundResults(roundID)
	if err != nil {
		return err
	}
	if res.Round.Status != database.TriviaRoundStatusClosed || res.Round.AnnouncementSent {
		return nil
	}
	return m.deliverClosedRound(s, res)
}

func (m *Module) deliverClosedRound(s *discordgo.Session, res *database.TriviaRoundResults) error {
	round := res.Round
	if round.AnnouncementSent {
		return nil
	}

	if round.MessageID != "" && round.AnnouncementSentChunks == 0 {
		embeds := renderClosedRoundEmbeds(res)
		emptyComps := []discordgo.MessageComponent{}
		if _, err := s.ChannelMessageEditComplex(&discordgo.MessageEdit{
			Channel:    round.ChannelID,
			ID:         round.MessageID,
			Embeds:     &embeds,
			Components: &emptyComps,
		}); err != nil && !isDiscordNotFound(err) {
			return fmt.Errorf("edit closed trivia round message: %w", err)
		}
	}

	m.refreshHostTracker(s, round.ID, res)
	m.clearHostTracker(round.ID)

	var chunks []triviaAnnouncementChunk
	payloadJSON := round.AnnouncementPayload
	if payloadJSON != "" {
		if err := json.Unmarshal([]byte(payloadJSON), &chunks); err != nil {
			chunks = nil
			payloadJSON = ""
		}
	}
	if len(chunks) == 0 {
		msgs := m.buildRevealAnnouncementMessages(res)
		chunks = make([]triviaAnnouncementChunk, 0, len(msgs))
		for _, msg := range msgs {
			var users []string
			if msg.AllowedMentions != nil {
				users = msg.AllowedMentions.Users
			}
			chunks = append(chunks, triviaAnnouncementChunk{
				Content: msg.Content,
				Users:   users,
			})
		}
		raw, err := json.Marshal(chunks)
		if err != nil {
			return fmt.Errorf("marshal trivia reveal payload: %w", err)
		}
		payloadJSON = string(raw)
		if err := m.db.SaveTriviaRoundAnnouncementProgress(round.ID, payloadJSON, round.AnnouncementSentChunks, false); err != nil {
			return fmt.Errorf("persist trivia reveal payload: %w", err)
		}
	}

	sent := round.AnnouncementSentChunks
	if sent < 0 {
		sent = 0
	}
	for idx := sent; idx < len(chunks); idx++ {
		c := chunks[idx]
		if _, err := s.ChannelMessageSendComplex(round.ChannelID, &discordgo.MessageSend{
			Content: c.Content,
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Users: c.Users,
			},
		}); err != nil {
			return fmt.Errorf("send trivia reveal announcement chunk %d: %w", idx, err)
		}
		sent = idx + 1
		done := sent >= len(chunks)
		if err := m.db.SaveTriviaRoundAnnouncementProgress(round.ID, payloadJSON, sent, done); err != nil {
			return fmt.Errorf("save trivia reveal progress: %w", err)
		}
	}
	return m.db.MarkTriviaRoundAnnouncementSent(round.ID)
}

func isDiscordNotFound(err error) bool {
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == 404 {
		return true
	}
	return false
}

const (
	maxDiscordMessageLen   = 2000
	maxAllowedMentionUsers = 100
)

func (m *Module) buildRevealAnnouncementMessages(res *database.TriviaRoundResults) []*discordgo.MessageSend {
	var correctLabels []string
	for _, opt := range res.Round.Options {
		if opt.IsCorrect {
			correctLabels = append(correctLabels, fmt.Sprintf("%s **%s**", formatOptionPrefix(opt.Position, opt.Emoji), opt.Label))
		}
	}

	var header strings.Builder
	if gLabel := roundGameLabel(res.Round); gLabel != "" {
		header.WriteString(fmt.Sprintf("🏁 **Trivia Round Ended — %s!**\n**Question:** %s\n**Correct Answer(s):** %s\n", gLabel, res.Round.Question, strings.Join(correctLabels, ", ")))
	} else {
		header.WriteString(fmt.Sprintf("🏁 **Trivia Round Ended!**\n**Question:** %s\n**Correct Answer(s):** %s\n", res.Round.Question, strings.Join(correctLabels, ", ")))
	}

	header.WriteString("\n**Votes:**\n")
	perOptBudget := 160
	if len(res.Round.Options) > 0 {
		perOptBudget = max(60, 700/len(res.Round.Options))
	}
	for _, opt := range res.Round.Options {
		correctTag := ""
		if opt.IsCorrect {
			correctTag = " ✅"
		}
		voters := res.OptionVoters[opt.ID]
		header.WriteString(fmt.Sprintf("%s %s%s (`%d`): %s\n", formatOptionPrefix(opt.Position, opt.Emoji), opt.Label, correctTag, len(voters), formatVoterMentions(voters, perOptBudget)))
	}

	var standings string
	if res.Round.GameID != nil && m.db != nil {
		if teams, err := m.db.GetTriviaTeams(*res.Round.GameID); err == nil && len(teams) > 0 {
			sort.Slice(teams, func(i, j int) bool {
				if teams[i].Score != teams[j].Score {
					return teams[i].Score > teams[j].Score
				}
				return teams[i].ID < teams[j].ID
			})
			standingsHeader := "**Team Standings:**"
			if g, gErr := m.db.GetTriviaGame(*res.Round.GameID); gErr == nil && g != nil && strings.TrimSpace(g.Name) != "" {
				standingsHeader = fmt.Sprintf("**Team Standings (%s):**", g.Name)
			}
			var st strings.Builder
			st.WriteString("\n\n" + standingsHeader + "\n")
			for idx, t := range teams {
				prefix := ""
				if t.Emoji != "" {
					prefix = t.Emoji + " "
				}
				delta := ""
				if added := res.TeamPointsAdded[t.ID]; added > 0 {
					delta = fmt.Sprintf(" (+%d)", added)
				}
				st.WriteString(fmt.Sprintf("%d. %s**%s** — %d pts%s\n", idx+1, prefix, t.Name, t.Score, delta))
			}
			standings = st.String()
		}
	}

	baseText := truncate(header.String(), maxDiscordMessageLen-120)
	if len(res.CorrectUserIDs) == 0 {
		content := baseText + "\nNobody got it right this round!"
		if len(content)+len(standings) <= maxDiscordMessageLen {
			return []*discordgo.MessageSend{{
				Content:         content + standings,
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			}}
		}
		msgs := []*discordgo.MessageSend{{
			Content:         truncate(content, maxDiscordMessageLen),
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		}}
		if strings.TrimSpace(standings) != "" {
			msgs = append(msgs, &discordgo.MessageSend{
				Content:         truncate(strings.TrimSpace(standings), maxDiscordMessageLen),
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
		}
		return msgs
	}

	var msgs []*discordgo.MessageSend
	winnerPrefix := fmt.Sprintf("\n🎉 **Got it right (%d):** ", len(res.CorrectUserIDs))
	contPrefix := "🎉 **Got it right (cont.):** "

	idx := 0
	for idx < len(res.CorrectUserIDs) {
		var cur strings.Builder
		var chunkUsers []string
		if len(msgs) == 0 {
			cur.WriteString(baseText)
			cur.WriteString(winnerPrefix)
		} else {
			cur.WriteString(contPrefix)
		}
		for idx < len(res.CorrectUserIDs) && len(chunkUsers) < maxAllowedMentionUsers {
			mention := fmt.Sprintf("<@%s>", res.CorrectUserIDs[idx])
			sep := ""
			if len(chunkUsers) > 0 {
				sep = " "
			}
			if cur.Len()+len(sep)+len(mention) > maxDiscordMessageLen {
				break
			}
			cur.WriteString(sep)
			cur.WriteString(mention)
			chunkUsers = append(chunkUsers, res.CorrectUserIDs[idx])
			idx++
		}
		// Safety guard if baseText itself left no room for even one mention.
		if len(chunkUsers) == 0 {
			msgs = append(msgs, &discordgo.MessageSend{
				Content:         truncate(baseText, maxDiscordMessageLen),
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
			continue
		}
		msgs = append(msgs, &discordgo.MessageSend{
			Content: cur.String(),
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Users: chunkUsers,
			},
		})
	}

	if strings.TrimSpace(standings) != "" {
		last := msgs[len(msgs)-1]
		if len(last.Content)+len(standings) <= maxDiscordMessageLen {
			last.Content += standings
		} else {
			msgs = append(msgs, &discordgo.MessageSend{
				Content:         truncate(strings.TrimSpace(standings), maxDiscordMessageLen),
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
		}
	}
	return msgs
}

func (m *Module) buildRevealAnnouncement(res *database.TriviaRoundResults) string {
	msgs := m.buildRevealAnnouncementMessages(res)
	if len(msgs) == 0 {
		return ""
	}
	return msgs[0].Content
}

// --- Team Lobby UI & Handlers ---

func displayGameName(g *database.TriviaGame) string {
	if g != nil && strings.TrimSpace(g.Name) != "" {
		return strings.TrimSpace(g.Name)
	}
	if g != nil {
		return fmt.Sprintf("Game #%d", g.ID)
	}
	return "Trivia Game"
}

func renderTeamLobbyEmbed(game *database.TriviaGame, teams []database.TriviaTeam) *discordgo.MessageEmbed {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("**Host:** <@%s>\nClick a team button below to join! Every correct answer in <@%s>'s trivia rounds earns **+1 point** for your team.\n\n", game.CreatorID, game.CreatorID))
	for _, t := range teams {
		prefix := ""
		if t.Emoji != "" {
			prefix = t.Emoji + " "
		}
		members := "_(empty)_"
		if len(t.MemberIDs) > 0 {
			members = formatVoterMentions(t.MemberIDs, 300)
		}
		sb.WriteString(fmt.Sprintf("%s**%s** (%d pts): %s\n", prefix, t.Name, t.Score, members))
	}
	title := "👥 Team Trivia Game Lobby"
	if strings.TrimSpace(game.Name) != "" {
		title = truncate("👥 Team Trivia: "+strings.TrimSpace(game.Name), 256)
	}
	return &discordgo.MessageEmbed{
		Title:       title,
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Fancy(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Host can end this game anytime with /trivia-end or the button below",
		},
	}
}

func renderTeamLobbyComponents(game *database.TriviaGame, teams []database.TriviaTeam) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent
	var cur []discordgo.MessageComponent
	for _, t := range teams {
		btn := discordgo.Button{
			Label:    truncate("Join "+t.Name, 80),
			Style:    discordgo.PrimaryButton,
			CustomID: fmt.Sprintf("trivia:team:join:%d:%d", game.ID, t.ID),
			Emoji:    parseComponentEmoji(t.Emoji),
		}
		cur = append(cur, btn)
		if len(cur) == 5 {
			rows = append(rows, discordgo.ActionsRow{Components: cur})
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, discordgo.ActionsRow{Components: cur})
	}
	rows = append(rows, discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "End Trivia Game",
				Style:    discordgo.DangerButton,
				CustomID: fmt.Sprintf("trivia:game:end:%d", game.ID),
				Emoji:    &discordgo.ComponentEmoji{Name: "🏁"},
			},
		},
	})
	return rows
}

func (m *Module) handleJoinTeamButton(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 5 {
		m.respondEphemeral(s, i, "❌ Invalid team button.")
		return
	}
	gameID, err1 := strconv.ParseInt(parts[3], 10, 64)
	teamID, err2 := strconv.ParseInt(parts[4], 10, 64)
	if err1 != nil || err2 != nil {
		m.respondEphemeral(s, i, "❌ Invalid team button.")
		return
	}

	userID := interactionUserID(i)
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()

	if err := m.db.JoinTriviaTeam(gameID, teamID, userID); err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			m.respondEphemeral(s, i, "🏁 This team trivia game has already ended.")
			return
		}
		m.respondEphemeral(s, i, "❌ Could not join team.")
		return
	}

	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		m.respondEphemeral(s, i, "✅ Joined team!")
		return
	}
	if game.Status != database.TriviaGameStatusActive {
		m.respondEphemeral(s, i, "🏁 This team trivia game has already ended.")
		return
	}
	teams, err := m.db.GetTriviaTeams(gameID)
	if err != nil {
		m.respondEphemeral(s, i, "✅ Joined team!")
		return
	}

	teamName := "your team"
	for _, t := range teams {
		if t.ID == teamID {
			teamName = t.Name
			break
		}
	}

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{renderTeamLobbyEmbed(game, teams)},
			Components: renderTeamLobbyComponents(game, teams),
		},
	})
	_, _ = s.FollowupMessageCreate(i.Interaction, false, &discordgo.WebhookParams{
		Content: fmt.Sprintf("✅ You joined **%s**!", teamName),
		Flags:   discordgo.MessageFlagsEphemeral,
	})
}

func buildEndedTeamGameEmbed(game *database.TriviaGame, finalTeams []database.TriviaTeam) *discordgo.MessageEmbed {
	sort.Slice(finalTeams, func(a, b int) bool {
		if finalTeams[a].Score != finalTeams[b].Score {
			return finalTeams[a].Score > finalTeams[b].Score
		}
		return finalTeams[a].ID < finalTeams[b].ID
	})

	header := fmt.Sprintf("**Host:** <@%s>\nTeams have been cleared! Here are the final standings:\n\n", game.CreatorID)
	scoreLines := make([]string, len(finalTeams))
	for idx, t := range finalTeams {
		prefix := ""
		if t.Emoji != "" {
			prefix = t.Emoji + " "
		}
		medal := fmt.Sprintf("%d.", idx+1)
		switch idx {
		case 0:
			medal = "🥇"
		case 1:
			medal = "🥈"
		case 2:
			medal = "🥉"
		}
		scoreLines[idx] = fmt.Sprintf("%s %s**%s** — **%d** pts (%d players)", medal, prefix, t.Name, t.Score, len(t.MemberIDs))
	}
	// Reserve space for header and all team score lines + roster line prefixes before allocating roster mentions.
	rosterLinePrefixes := make([]string, len(finalTeams))
	for idx := range finalTeams {
		rosterLinePrefixes[idx] = scoreLines[idx] + "\n   "
	}
	perTeamRosterBudget := computePerOptionVoterBudget(utf8.RuneCountInString(header), 0, rosterLinePrefixes, 4096)

	var sb strings.Builder
	sb.WriteString(header)
	for idx, t := range finalTeams {
		sb.WriteString(scoreLines[idx])
		sb.WriteByte('\n')
		if len(t.MemberIDs) > 0 && perTeamRosterBudget > 0 {
			sb.WriteString(fmt.Sprintf("   %s\n", formatVoterMentions(t.MemberIDs, perTeamRosterBudget)))
		}
	}

	title := "🏆 Team Trivia Game Ended!"
	if strings.TrimSpace(game.Name) != "" {
		title = truncate("🏆 Team Trivia Ended: "+strings.TrimSpace(game.Name), 256)
	}
	return &discordgo.MessageEmbed{
		Title:       title,
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Ok(),
	}
}

func buildEndedTeamGamePingContent(finalTeams []database.TriviaTeam) string {
	seen := make(map[string]struct{})
	var mentions []string
	for _, t := range finalTeams {
		for _, uid := range t.MemberIDs {
			if uid == "" {
				continue
			}
			if _, ok := seen[uid]; ok {
				continue
			}
			seen[uid] = struct{}{}
			mentions = append(mentions, fmt.Sprintf("<@%s>", uid))
		}
	}
	if len(mentions) == 0 {
		return ""
	}
	return truncate(strings.Join(mentions, " "), 2000)
}

func (m *Module) endTeamGameAndAnnounce(s *discordgo.Session, game *database.TriviaGame) (*discordgo.MessageEmbed, error) {
	gmu := m.gameMutex(game.ID)
	gmu.Lock()
	defer gmu.Unlock()

	finalTeams, err := m.db.EndTriviaGame(game.ID, m.now())
	if err != nil {
		return nil, err
	}
	return m.deliverEndedTeamGame(s, game, finalTeams, true)
}

func (m *Module) retryPendingGameEndDelivery(s *discordgo.Session, gameID int64) error {
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()

	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		return err
	}
	if game.Status != database.TriviaGameStatusEnded || game.EndedAnnouncementSent {
		return nil
	}
	finalTeams, err := database.ParseFinalStandings(game.FinalStandingsJSON)
	if err != nil {
		return fmt.Errorf("parse final standings for game %d: %w", gameID, err)
	}
	_, err = m.deliverEndedTeamGame(s, game, finalTeams, true)
	return err
}

func (m *Module) deliverEndedTeamGame(s *discordgo.Session, game *database.TriviaGame, finalTeams []database.TriviaTeam, editLobby bool) (*discordgo.MessageEmbed, error) {
	endedEmbed := buildEndedTeamGameEmbed(game, finalTeams)

	if editLobby && game.LobbyMessageID != "" {
		embeds := []*discordgo.MessageEmbed{endedEmbed}
		emptyComps := []discordgo.MessageComponent{}
		if _, err := s.ChannelMessageEditComplex(&discordgo.MessageEdit{
			Channel:    game.ChannelID,
			ID:         game.LobbyMessageID,
			Embeds:     &embeds,
			Components: &emptyComps,
		}); err != nil && !isDiscordNotFound(err) {
			return endedEmbed, fmt.Errorf("edit ended trivia lobby message: %w", err)
		}
	}
	pingContent := buildEndedTeamGamePingContent(finalTeams)
	if _, err := s.ChannelMessageSendComplex(game.ChannelID, &discordgo.MessageSend{
		Content: pingContent,
		Embeds:  []*discordgo.MessageEmbed{endedEmbed},
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Parse: []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeUsers},
		},
	}); err != nil {
		return endedEmbed, fmt.Errorf("send ended trivia game announcement: %w", err)
	}
	if err := m.db.MarkTriviaGameEndedAnnouncementSent(game.ID); err != nil {
		return endedEmbed, err
	}
	return endedEmbed, nil
}

func (m *Module) handleTriviaEndCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.db == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	callerID := interactionUserID(i)
	if callerID == "" {
		m.respondEphemeral(s, i, "❌ Could not identify user.")
		return
	}

	var gameNameFilter string
	var targetHostID string
	for _, opt := range i.ApplicationCommandData().Options {
		switch opt.Name {
		case "game":
			gameNameFilter = strings.TrimSpace(opt.StringValue())
		case "host":
			if u := opt.UserValue(s); u != nil {
				targetHostID = u.ID
			}
		}
	}

	if targetHostID != "" && targetHostID != callerID && !m.canManageTrivia(i, targetHostID) {
		m.respondEphemeral(s, i, "❌ Only moderators can end someone else's team trivia game.")
		return
	}

	// Collect active games this caller is permitted to end in this channel.
	allGames, err := m.db.ListActiveTriviaGamesByChannel(i.ChannelID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to look up active team trivia games.")
		return
	}

	var candidates []database.TriviaGame
	for _, g := range allGames {
		if targetHostID != "" && g.CreatorID != targetHostID {
			continue
		}
		if !m.canManageTrivia(i, g.CreatorID) {
			continue
		}
		if gameNameFilter != "" && !strings.EqualFold(strings.TrimSpace(g.Name), gameNameFilter) && !strings.EqualFold(displayGameName(&g), gameNameFilter) {
			continue
		}
		candidates = append(candidates, g)
	}

	if len(candidates) == 0 {
		if gameNameFilter != "" {
			m.respondEphemeral(s, i, fmt.Sprintf("❌ No active team trivia game named **%s** found that you can end in this channel.", gameNameFilter))
			return
		}
		if targetHostID != "" && targetHostID != callerID {
			m.respondEphemeral(s, i, fmt.Sprintf("<@%s> doesn't have an active team trivia game in this channel.", targetHostID))
			return
		}
		m.respondEphemeral(s, i, "You don't have an active team trivia game in this channel.")
		return
	}

	// If multiple active games match (e.g. a moderator ending in a channel with several games),
	// let them pick which game by name.
	if len(candidates) > 1 {
		opts := make([]discordgo.SelectMenuOption, 0, min(len(candidates), 25))
		for _, g := range candidates {
			if len(opts) >= 25 {
				break
			}
			opts = append(opts, discordgo.SelectMenuOption{
				Label:       truncate(displayGameName(&g), 100),
				Value:       strconv.FormatInt(g.ID, 10),
				Description: fmt.Sprintf("Game #%d", g.ID),
			})
		}
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "Multiple team trivia games are active in this channel — pick which one to end:",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.SelectMenu{
								MenuType:    discordgo.StringSelectMenu,
								CustomID:    "trivia:game:endpick",
								Placeholder: "Choose a trivia game to end...",
								Options:     opts,
							},
						},
					},
				},
				Flags: discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	game := candidates[0]
	if _, err := m.endTeamGameAndAnnounce(s, &game); err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			m.respondEphemeral(s, i, "That team trivia game has already ended.")
			return
		}
		m.respondEphemeral(s, i, "❌ Failed to end team trivia game.")
		return
	}
	m.respondEphemeral(s, i, fmt.Sprintf("🏁 Ended **%s** and cleared teams!", displayGameName(&game)))
}

func (m *Module) handleEndGamePick(s *discordgo.Session, i *discordgo.InteractionCreate) {
	vals := i.MessageComponentData().Values
	if len(vals) == 0 {
		m.respondEphemeral(s, i, "❌ No game selected.")
		return
	}
	gameID, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid game selection.")
		return
	}
	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not find that trivia game.")
		return
	}
	if !m.canManageTrivia(i, game.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only the host who started this team game or a moderator can end it.")
		return
	}
	if _, err := m.endTeamGameAndAnnounce(s, game); err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseUpdateMessage,
				Data: &discordgo.InteractionResponseData{
					Content:    "That team trivia game has already ended.",
					Components: []discordgo.MessageComponent{},
				},
			})
			return
		}
		m.respondEphemeral(s, i, "❌ Failed to end team trivia game.")
		return
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    fmt.Sprintf("🏁 Ended **%s** and cleared teams!", displayGameName(game)),
			Components: []discordgo.MessageComponent{},
		},
	})
}

func (m *Module) handleEndGameButton(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) != 4 {
		m.respondEphemeral(s, i, "❌ Invalid End Game button.")
		return
	}
	gameID, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid End Game button.")
		return
	}

	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not find that trivia game.")
		return
	}
	if !m.canManageTrivia(i, game.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only the host who started this team game or a moderator can end it.")
		return
	}

	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()

	finalTeams, err := m.db.EndTriviaGame(gameID, m.now())
	if errors.Is(err, database.ErrTriviaGameEnded) {
		m.respondEphemeral(s, i, "This team trivia game has already ended.")
		return
	}
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to end trivia game.")
		return
	}

	endedEmbed := buildEndedTeamGameEmbed(game, finalTeams)

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{endedEmbed},
			Components: []discordgo.MessageComponent{},
		},
	})
	_, _ = m.deliverEndedTeamGame(s, game, finalTeams, false)
}
