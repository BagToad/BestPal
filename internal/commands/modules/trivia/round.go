package trivia

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	if d.ActiveGame == nil || strings.TrimSpace(d.ActiveGame.Name) == "" {
		return nil, database.ErrTriviaGameNameRequired
	}
	gmu := m.gameMutex(d.ActiveGame.ID)
	gmu.Lock()
	defer gmu.Unlock()

	dur := durationByKey(d.DurationKey)
	gameID := d.ActiveGame.ID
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

	candidate := &database.TriviaRound{
		ID:              d.SavedRoundID,
		GuildID:         d.GuildID,
		ChannelID:       d.ChannelID,
		CreatorID:       d.CreatorID,
		GameID:          &gameID,
		Question:        strings.TrimSpace(d.Question),
		PhotoURL:        strings.TrimSpace(d.PhotoURL),
		MultiSelect:     d.MultiSelect,
		Status:          database.TriviaRoundStatusQueued,
		DurationSeconds: int(dur.Dur / time.Second),
		CreatedAt:       m.now(),
	}
	var round *database.TriviaRound
	var err error
	if d.SavedRoundID != 0 {
		candidate.CreatorID = d.ActiveGame.CreatorID
		round, err = m.db.UpdateQueuedTriviaRound(candidate, dbOpts)
	} else {
		round, err = m.db.CreateTriviaRound(candidate, dbOpts)
	}
	if err != nil {
		return nil, err
	}
	if d.SavedRoundID != 0 {
		m.logError("Refresh saved trivia question", m.refreshGameLobby(s, &database.TriviaGame{ID: gameID}))
		if d.SavedRoundStatus == database.TriviaRoundStatusQueued {
			return round, nil
		}
	}

	posted, err := m.postNextQueuedRound(s, gameID)
	if posted != nil && posted.ID == round.ID {
		return posted, err
	}
	if err != nil {
		saved, loadErr := m.db.GetTriviaRound(round.ID)
		if loadErr != nil {
			return round, errors.Join(err, loadErr)
		}
		return saved, err
	}
	return round, err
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
	mainEmbed := &discordgo.MessageEmbed{
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Info(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Once you vote, your answer is locked in • Results stay hidden until the round ends",
		},
	}
	if round.TeamMode {
		mainEmbed.Footer.Text += "\nYour team's most-voted answer counts as one answer. Ties are randomly resolved. A correct team answer earns 1 point."
	}
	if gLabel := roundGameLabel(round); gLabel != "" {
		mainEmbed.Author = &discordgo.MessageEmbedAuthor{Name: "🧠 " + truncate(gLabel, 240)}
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
		mainEmbed.Author = &discordgo.MessageEmbedAuthor{Name: "🧠 " + truncate(gLabel, 240)}
	}
	for _, team := range res.TeamResults {
		mainEmbed.Fields = append(mainEmbed.Fields, &discordgo.MessageEmbedField{
			Name: "Team answer: " + team.Name, Value: teamAnswerText(round, team),
		})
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
	if name := strings.TrimSpace(round.GameName); name != "" {
		return name
	}
	if title := strings.TrimSpace(round.Title); title != "" {
		return title
	}
	if round.GameID == nil {
		return ""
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
	} else if round.Status == database.TriviaRoundStatusCancelled {
		hdr.WriteString(fmt.Sprintf("**Status:** Cancelled • **Total Voters:** %d\n\n", res.TotalVoters))
	} else {
		hdr.WriteString(fmt.Sprintf("**Status:** Closed • **Final Voters:** %d • **Correct:** %d\n\n", res.TotalVoters, len(res.CorrectUserIDs)))
	}
	for _, team := range res.TeamResults {
		hdr.WriteString(fmt.Sprintf("**%s:** %d/%d team members have voted\n", team.Name, team.VoterCount, team.MemberCount))
	}
	if len(res.TeamResults) > 0 {
		hdr.WriteByte('\n')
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
	if round.Status == database.TriviaRoundStatusCancelled {
		title = "Trivia Question Cancelled"
		footer = "Question cancelled. Saved votes were not scored."
	} else if round.Status != database.TriviaRoundStatusOpen {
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
			m.logError("Load trivia host vote tracker", err)
			return
		}
	}

	embeds := []*discordgo.MessageEmbed{renderHostTrackerEmbed(res)}
	comps := renderHostTrackerComponents(res.Round)
	content := "👁️ Live votes (only visible to you):"
	if res.Round.Status == database.TriviaRoundStatusCancelled {
		content = "Trivia question cancelled. Saved votes were not scored."
	} else if res.Round.Status != database.TriviaRoundStatusOpen {
		content = "🏁 Trivia round ended — final breakdown:"
	}
	_, err := s.InteractionResponseEdit(&discordgo.Interaction{
		AppID: tr.AppID,
		Token: tr.Token,
	}, &discordgo.WebhookEdit{
		Content:    &content,
		Embeds:     &embeds,
		Components: &comps,
	})
	m.logError("Refresh trivia host vote tracker", err)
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
		m.respondEphemeral(s, i, "⌛ Time's up! This trivia round has ended.")
		err := m.finalizeRound(s, round.ID)
		if !errors.Is(err, database.ErrTriviaRoundClosed) && !errors.Is(err, errTriviaMessageRetired) {
			m.logError("Finalize expired trivia vote", err)
		}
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
	if errors.Is(err, database.ErrTriviaGameFull) {
		m.respondEphemeral(s, i, "❌ This game is full (50 players).")
		return
	}
	if errors.Is(err, database.ErrTriviaNotOnTeam) || errors.Is(err, database.ErrTriviaEnrollmentClosed) {
		msg := "❌ Team enrollment is closed. Please wait for the next trivia game."
		if errors.Is(err, database.ErrTriviaNotOnTeam) {
			msg = "❌ Join a team before voting."
			if round.GameID != nil {
				if game, lookupErr := m.db.GetTriviaGame(*round.GameID); lookupErr == nil && game.LobbyMessageID != "" {
					msg += fmt.Sprintf(" [Choose your team](https://discord.com/channels/%s/%s/%s).", game.GuildID, game.ChannelID, game.LobbyMessageID)
				} else if lookupErr != nil {
					m.logError("Find trivia team lobby", lookupErr)
				}
			}
		}
		m.respondEphemeral(s, i, msg)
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
		if err := m.refreshOpenRoundMessage(s, latest); !errors.Is(err, errTriviaMessageRetired) {
			m.logError("Refresh trivia question votes", err)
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
		if errors.Is(err, errTriviaMessageRetired) {
			msg = "This question was cancelled because its message was deleted. Saved votes were not scored."
		} else if errors.Is(err, database.ErrTriviaRoundClosed) {
			msg = "This trivia round was already closed."
		} else if latest, lookupErr := m.db.GetTriviaRound(roundID); lookupErr == nil && latest.Status == database.TriviaRoundStatusClosed {
			msg = "The question closed. Some Discord updates are pending and will be retried."
		}
		_, _ = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &msg})
		return
	}

	okMsg := "🏁 Trivia round closed and results posted!"
	_, _ = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &okMsg})
}

// The caller holds the round mutex.
func (m *Module) closeRoundForScoring(s *discordgo.Session, roundID int64) (*database.TriviaRoundResults, error) {
	round, err := m.db.GetTriviaRound(roundID)
	if err != nil {
		return nil, err
	}
	if round.Status != database.TriviaRoundStatusOpen {
		return nil, database.ErrTriviaRoundClosed
	}
	if err := m.checkOpenRoundMessage(s, round); err != nil {
		return nil, err
	}
	return m.db.CloseTriviaRound(roundID, m.now())
}

// finalizeRound atomically closes a round, updates the round message with the reveal
// and vote counts, and posts channel announcement(s) pinging everyone who got it right.
func (m *Module) finalizeRound(s *discordgo.Session, roundID int64) error {
	round, err := m.db.GetTriviaRound(roundID)
	if err != nil {
		return err
	}
	if round.GameID != nil {
		gmu := m.gameMutex(*round.GameID)
		gmu.Lock()
		defer gmu.Unlock()
	}
	rmu := m.roundMutex(roundID)
	rmu.Lock()
	defer rmu.Unlock()

	res, err := m.closeRoundForScoring(s, roundID)
	if err != nil {
		return err
	}
	if err := m.deliverClosedRound(s, res); err != nil {
		return err
	}
	if round.GameID != nil {
		_, err = m.postNextQueuedRound(s, *round.GameID)
	}
	return err
}

type triviaAnnouncementChunk struct {
	Content string   `json:"content"`
	Users   []string `json:"users,omitempty"`
}

// retryPendingRoundDelivery retries Discord delivery for a round that was closed
// in the database but whose reveal/announcement did not yet complete.
func (m *Module) retryPendingRoundDelivery(s *discordgo.Session, roundID int64) error {
	round, err := m.db.GetTriviaRound(roundID)
	if err != nil {
		return err
	}
	if round.GameID != nil {
		gmu := m.gameMutex(*round.GameID)
		gmu.Lock()
		defer gmu.Unlock()
	}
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
	if err := m.deliverClosedRound(s, res); err != nil {
		return err
	}
	if round.GameID != nil {
		game, err := m.db.GetTriviaGame(*round.GameID)
		if err != nil {
			return err
		}
		if game.Status == database.TriviaGameStatusActive {
			_, err = m.postNextQueuedRound(s, game.ID)
			return err
		}
	}
	return nil
}

func (m *Module) deliverClosedRound(s *discordgo.Session, res *database.TriviaRoundResults) error {
	round := res.Round
	if round.AnnouncementSent {
		return nil
	}
	m.syncRoundPin(s, round)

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
		} else if err != nil {
			m.logError("Load trivia team standings", err)
		}
	}

	hostContent := ""
	hostUsers := []string{}
	if res.Round.CreatorID != "" {
		hostContent = fmt.Sprintf("**Host:** <@%s>\n", res.Round.CreatorID)
		hostUsers = append(hostUsers, res.Round.CreatorID)
	}
	baseText := hostContent + truncate(header.String(), maxDiscordMessageLen-160-len(hostContent))
	if len(res.CorrectUserIDs) == 0 {
		content := baseText + "\nNobody got it right this round!"
		if len(content)+len(standings) <= maxDiscordMessageLen {
			return append([]*discordgo.MessageSend{{
				Content:         content + standings,
				AllowedMentions: &discordgo.MessageAllowedMentions{Users: hostUsers},
			}}, teamAnswerMessages(res)...)
		}
		msgs := []*discordgo.MessageSend{{
			Content:         truncate(content, maxDiscordMessageLen),
			AllowedMentions: &discordgo.MessageAllowedMentions{Users: hostUsers},
		}}
		if strings.TrimSpace(standings) != "" {
			msgs = append(msgs, &discordgo.MessageSend{
				Content:         truncate(strings.TrimSpace(standings), maxDiscordMessageLen),
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			})
		}
		return append(msgs, teamAnswerMessages(res)...)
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
			chunkUsers = append(chunkUsers, hostUsers...)
		} else {
			cur.WriteString(contPrefix)
		}
		chunkStart := idx
		for idx < len(res.CorrectUserIDs) && len(chunkUsers) < maxAllowedMentionUsers {
			mention := fmt.Sprintf("<@%s>", res.CorrectUserIDs[idx])
			sep := ""
			if idx > chunkStart {
				sep = " "
			}
			if cur.Len()+len(sep)+len(mention) > maxDiscordMessageLen {
				break
			}
			cur.WriteString(sep)
			cur.WriteString(mention)
			if !slices.Contains(chunkUsers, res.CorrectUserIDs[idx]) {
				chunkUsers = append(chunkUsers, res.CorrectUserIDs[idx])
			}
			idx++
		}
		// Safety guard if baseText itself left no room for even one mention.
		if idx == chunkStart {
			msgs = append(msgs, &discordgo.MessageSend{
				Content:         truncate(baseText, maxDiscordMessageLen),
				AllowedMentions: &discordgo.MessageAllowedMentions{Users: hostUsers},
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
	return append(msgs, teamAnswerMessages(res)...)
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
	sb.WriteString(fmt.Sprintf("**Host:** <@%s>\n", game.CreatorID))
	if !game.TeamMode {
		sb.WriteString("Click **Join Game** or answer a question to join. Each correct answer earns **1 point**. You'll get an @mention on each new question posted for this game.\n")
	} else if game.EnrollmentClosed {
		sb.WriteString("🔒 **Team enrollment is closed.** Please wait for the next game if you haven't joined a team.\n\n")
	} else {
		sb.WriteString("Click a team button to join. You can't join a team that already has 2 more players than another team.\n\n")
	}
	if game.TeamMode {
		sb.WriteString("Team members get an @mention on each new question posted for this game.\n\nYour team's most-voted answer counts once. Tied answers are randomly resolved. A correct team answer earns **1 point**.\n\n")
	}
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
	title := "🧠 Trivia: " + displayGameName(game)
	if game.TeamMode {
		title = "👥 Team Trivia: " + displayGameName(game)
	}
	embed := &discordgo.MessageEmbed{
		Title:       truncate(title, 256),
		Description: truncate(sb.String(), 4096),
		Color:       utils.Colors.Fancy(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Host can end this game anytime with /trivia-end or the button below",
		},
	}
	if game.FailedRoundID != 0 {
		embed.Fields = []*discordgo.MessageEmbedField{{
			Name:  "A question couldn't be posted",
			Value: "The host can edit the rejected question or cancel it to continue the queue.",
		}}
	}
	return embed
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
			Disabled: game.EnrollmentClosed,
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
	if !game.TeamMode {
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.Button{
			Label: "Join Game", Style: discordgo.PrimaryButton, CustomID: fmt.Sprintf("trivia:game:join:%d", game.ID),
		}}})
	}
	var controls []discordgo.MessageComponent
	if game.TeamMode {
		label := "Close Team Enrollment"
		if game.EnrollmentClosed {
			label = "Enrollment Closed"
		}
		controls = append(controls,
			discordgo.Button{Label: label, Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("trivia:game:enrollment:%d", game.ID), Disabled: game.EnrollmentClosed},
			discordgo.Button{Label: "Manage Teams", Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("trivia:game:manage:%d", game.ID)},
		)
	}
	controls = append(controls, discordgo.Button{
		Label: "Leaderboard", Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("trivia:game:leaderboard:%d", game.ID),
	})
	controls = append(controls, discordgo.Button{
		Label: "End Trivia Game", Style: discordgo.DangerButton, CustomID: fmt.Sprintf("trivia:game:end:%d", game.ID),
		Emoji: &discordgo.ComponentEmoji{Name: "🏁"},
	})
	rows = append(rows, discordgo.ActionsRow{
		Components: controls,
	})
	if game.FailedRoundID != 0 {
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Edit Question", Style: discordgo.PrimaryButton, CustomID: fmt.Sprintf("trivia:game:questionedit:%d:%d", game.ID, game.FailedRoundID)},
			discordgo.Button{Label: "Cancel Question", Style: discordgo.DangerButton, CustomID: fmt.Sprintf("trivia:game:questioncancel:%d:%d", game.ID, game.FailedRoundID)},
		}})
	}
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
	if game := m.gameForInteraction(s, i, gameID, false); game == nil {
		return
	}
	if !m.deferEphemeral(s, i) {
		return
	}

	userID := interactionUserID(i)
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()

	if err := m.db.JoinTriviaTeam(gameID, teamID, userID); err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			m.editEphemeral(s, i, "🏁 This team trivia game has already ended.")
			return
		}
		if errors.Is(err, database.ErrTriviaEnrollmentClosed) {
			m.editEphemeral(s, i, "🔒 Team enrollment is closed. Please wait for the next trivia game.")
			return
		}
		if errors.Is(err, database.ErrTriviaTeamFull) {
			m.editEphemeral(s, i, "❌ That team already has at least 2 more players than another team. Choose a smaller team.")
			return
		}
		if errors.Is(err, database.ErrTriviaGameFull) {
			m.editEphemeral(s, i, "❌ This game is full (50 players).")
			return
		}
		m.editEphemeral(s, i, "❌ Could not join team.")
		m.logError("Join trivia team", err)
		return
	}

	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		m.editEphemeral(s, i, "Your team was saved, but I couldn't refresh the lobby.")
		m.logError("Load joined trivia game", err)
		return
	}
	if game.Status != database.TriviaGameStatusActive {
		m.editEphemeral(s, i, "🏁 This team trivia game has already ended.")
		return
	}
	teams, err := m.db.GetTriviaTeams(gameID)
	if err != nil {
		m.editEphemeral(s, i, "Your team was saved, but I couldn't refresh the lobby.")
		m.logError("Load joined trivia teams", err)
		return
	}

	teamName := "your team"
	for _, t := range teams {
		if t.ID == teamID {
			teamName = t.Name
			break
		}
	}

	if err := m.refreshGameLobby(s, game); err != nil {
		m.editEphemeral(s, i, "Your team was saved, but I couldn't refresh the lobby.")
		m.logError("Refresh joined trivia team", err)
		return
	}
	m.editEphemeral(s, i, fmt.Sprintf("✅ You joined **%s**! You'll be mentioned here for the next questions.", teamName))
	m.refreshGameHostTrackers(s, gameID)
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

	ids, err := m.db.ListOpenTriviaRoundIDs(game.ID)
	if err != nil {
		return nil, err
	}
	var closed []*database.TriviaRoundResults
	for _, id := range ids {
		rmu := m.roundMutex(id)
		rmu.Lock()
		result, err := m.closeRoundForScoring(s, id)
		rmu.Unlock()
		if errors.Is(err, errTriviaMessageRetired) || errors.Is(err, database.ErrTriviaRoundClosed) {
			continue
		}
		if err != nil {
			return nil, err
		}
		closed = append(closed, result)
	}
	finalTeams, err := m.db.EndTriviaGame(game.ID, m.now())
	if err != nil {
		return nil, err
	}
	game.Status = database.TriviaGameStatusEnded
	for _, result := range closed {
		if err := m.deliverClosedRound(s, result); err != nil {
			return nil, fmt.Errorf("game ended; question results are pending delivery: %w", err)
		}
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
	embedsToPost := []*discordgo.MessageEmbed{endedEmbed}
	if !game.TeamMode {
		players, err := m.db.GetTriviaPlayers(game.ID)
		if err != nil {
			return nil, err
		}
		embedsToPost = buildLeaderboardEmbeds(game, nil, players)
		for _, embed := range embedsToPost {
			embed.Title = truncate("🏆 Trivia Ended: "+displayGameName(game), 256)
		}
		endedEmbed = embedsToPost[0]
	}
	game.Status = database.TriviaGameStatusEnded
	m.syncGamePin(s, game)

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
	if game.EndedAnnouncementSentChunks < 0 || game.EndedAnnouncementSentChunks > len(embedsToPost) {
		return endedEmbed, errors.New("trivia game announcement progress exceeds its final leaderboard")
	}
	for idx := game.EndedAnnouncementSentChunks; idx < len(embedsToPost); idx++ {
		embed := embedsToPost[idx]
		content := ""
		if idx == 0 {
			content = pingContent
		}
		if _, err := sendTriviaMessage(s, game.ChannelID, &discordgo.MessageSend{
			Content: content, Embeds: []*discordgo.MessageEmbed{embed},
			AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeUsers}},
		}, fmt.Sprintf("te-%x-%x", game.ID, idx)); err != nil {
			return endedEmbed, fmt.Errorf("send ended trivia game announcement: %w", err)
		}
		if err := m.db.SaveTriviaGameEndProgress(game.ID, idx+1); err != nil {
			return endedEmbed, fmt.Errorf("save ended trivia game announcement progress: %w", err)
		}
		game.EndedAnnouncementSentChunks = idx + 1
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

	var targetHostID string
	for _, opt := range i.ApplicationCommandData().Options {
		if opt.Name == "host" {
			if u := opt.UserValue(s); u != nil {
				targetHostID = u.ID
			}
		}
	}

	if targetHostID != "" && targetHostID != callerID && !m.canManageTrivia(i, targetHostID) {
		m.respondEphemeral(s, i, "❌ Only moderators can end someone else's trivia game.")
		return
	}
	m.showGamePicker(s, i, "end", targetHostID, 0, false)
}

func (m *Module) handleEndGamePick(s *discordgo.Session, i *discordgo.InteractionCreate) {
	game := m.pickGame(s, i, "end")
	if game == nil {
		return
	}
	m.finishGameInteraction(s, i, game)
}

func (m *Module) handleTriviaLeaderboardCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.db == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	m.showGamePicker(s, i, "leaderboard", "", 0, false)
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

	game := m.gameForInteraction(s, i, gameID, true)
	if game == nil {
		return
	}
	m.finishGameInteraction(s, i, game)
}

func (m *Module) finishGameInteraction(s *discordgo.Session, i *discordgo.InteractionCreate, game *database.TriviaGame) {
	if !m.deferEphemeral(s, i) {
		return
	}
	content := fmt.Sprintf("🏁 Ended **%s**. Queued questions have been cancelled.", displayGameName(game))
	if _, err := m.endTeamGameAndAnnounce(s, game); err != nil {
		switch {
		case errors.Is(err, database.ErrTriviaGameEnded):
			content = "This trivia game has already ended."
		case game.Status == database.TriviaGameStatusEnded:
			content = "The game ended. Some Discord updates are pending and will be retried."
		default:
			content = "❌ Could not end this trivia game."
		}
		m.logError("End trivia game", err)
	}
	_, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &content})
	m.logError("Confirm trivia game ended", err)
}
