package trivia

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

func (m *Module) postTriviaRound(s *discordgo.Session, d *triviaDraft) error {
	var endsAt *time.Time
	dur := durationByKey(d.DurationKey)
	if dur.Dur > 0 {
		t := m.now().Add(dur.Dur)
		endsAt = &t
	}

	var gameID *int64
	if d.TeamMode && d.ActiveGame != nil {
		id := d.ActiveGame.ID
		gameID = &id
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
		Question:    strings.TrimSpace(d.Question),
		PhotoURL:    strings.TrimSpace(d.PhotoURL),
		MultiSelect: d.MultiSelect,
		EndsAt:      endsAt,
		CreatedAt:   m.now(),
	}, dbOpts)
	if err != nil {
		return err
	}

	msg, err := s.ChannelMessageSendComplex(d.ChannelID, &discordgo.MessageSend{
		Embeds:     renderOpenRoundEmbeds(round, 0),
		Components: renderOpenRoundComponents(round),
	})
	if err != nil {
		return err
	}

	if err := m.db.SetTriviaRoundMessageID(round.ID, msg.ID); err != nil {
		return err
	}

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
	return nil
}

// renderOpenRoundEmbeds builds the public embeds for an open round.
// Individual vote counts, voter identities, and correct answers are strictly hidden;
// only the total number of people who have voted is displayed.
func renderOpenRoundEmbeds(round *database.TriviaRound, totalVoters int) []*discordgo.MessageEmbed {
	var sb strings.Builder
	for _, opt := range round.Options {
		emoji := opt.Emoji
		if emoji == "" {
			emoji = defaultOptionEmoji(opt.Position)
		}
		sb.WriteString(fmt.Sprintf("%s **%s**\n", emoji, opt.Label))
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
		sb.WriteString("\n**Team Game:** Active (correct answers earn points for your team)")
	}

	mainEmbed := &discordgo.MessageEmbed{
		Title:       "🧠 Trivia: " + truncate(round.Question, 240),
		Description: sb.String(),
		Color:       utils.Colors.Info(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Once you vote, your answer is locked in • Results stay hidden until the round ends",
		},
	}
	if round.PhotoURL != "" {
		mainEmbed.Image = &discordgo.MessageEmbedImage{URL: round.PhotoURL}
	}

	embeds := []*discordgo.MessageEmbed{mainEmbed}
	// Discord supports up to 10 embeds per message; attach option pictures cleanly.
	for _, opt := range round.Options {
		if opt.ImageURL == "" || len(embeds) >= 10 {
			continue
		}
		emoji := opt.Emoji
		if emoji == "" {
			emoji = defaultOptionEmoji(opt.Position)
		}
		embeds = append(embeds, &discordgo.MessageEmbed{
			Title: truncate(fmt.Sprintf("%s %s", emoji, opt.Label), 256),
			Image: &discordgo.MessageEmbedImage{URL: opt.ImageURL},
			Color: utils.Colors.Info(),
		})
	}
	return embeds
}

func renderOpenRoundComponents(round *database.TriviaRound) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent

	if round.MultiSelect {
		menuOpts := make([]discordgo.SelectMenuOption, 0, len(round.Options))
		for _, opt := range round.Options {
			ce := parseComponentEmoji(opt.Emoji)
			if ce == nil {
				ce = parseComponentEmoji(defaultOptionEmoji(opt.Position))
			}
			menuOpts = append(menuOpts, discordgo.SelectMenuOption{
				Label: truncate(opt.Label, 100),
				Value: strconv.FormatInt(opt.ID, 10),
				Emoji: ce,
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
			ce := parseComponentEmoji(opt.Emoji)
			if ce == nil {
				ce = parseComponentEmoji(defaultOptionEmoji(opt.Position))
			}
			btn := discordgo.Button{
				Label:    truncate(opt.Label, 80),
				Style:    discordgo.PrimaryButton,
				CustomID: fmt.Sprintf("trivia:vote:%d:%d", round.ID, opt.ID),
				Emoji:    ce,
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
		},
	})
	return rows
}

func renderClosedRoundEmbeds(res *database.TriviaRoundResults) []*discordgo.MessageEmbed {
	round := res.Round
	var sb strings.Builder

	for _, opt := range round.Options {
		emoji := opt.Emoji
		if emoji == "" {
			emoji = defaultOptionEmoji(opt.Position)
		}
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
		sb.WriteString(fmt.Sprintf("%s **%s**%s\n%s `%d` (%d%%)\n", emoji, opt.Label, correctTag, bar, votes, pct))
	}

	sb.WriteString(fmt.Sprintf("\n**Final Voters:** %d • **Correct:** %d", res.TotalVoters, len(res.CorrectUserIDs)))

	mainEmbed := &discordgo.MessageEmbed{
		Title:       "🏁 Trivia Ended: " + truncate(round.Question, 235),
		Description: sb.String(),
		Color:       utils.Colors.Ok(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Round closed",
		},
	}
	if round.PhotoURL != "" {
		mainEmbed.Image = &discordgo.MessageEmbedImage{URL: round.PhotoURL}
	}
	return []*discordgo.MessageEmbed{mainEmbed}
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
		chosenLabels = append(chosenLabels, opt.Label)
	}

	correct := isVoteCorrect(round.Options, selectedIDs, round.MultiSelect)
	totalVoters, err := m.db.RecordTriviaVote(roundID, userID, selectedIDs, correct)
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

	m.respondEphemeral(s, i, fmt.Sprintf("🔒 Your answer is locked in: **%s**", strings.Join(chosenLabels, ", ")))

	// Refresh the public message with the updated total voter count (still hiding per-option counts).
	if round.MessageID != "" {
		embeds := renderOpenRoundEmbeds(round, totalVoters)
		comps := renderOpenRoundComponents(round)
		_, _ = s.ChannelMessageEditComplex(&discordgo.MessageEdit{
			Channel:    round.ChannelID,
			ID:         round.MessageID,
			Embeds:     &embeds,
			Components: &comps,
		})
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
// and vote counts, and posts a channel announcement pinging everyone who got it right.
func (m *Module) finalizeRound(s *discordgo.Session, roundID int64) error {
	res, err := m.db.CloseTriviaRound(roundID, m.now())
	if err != nil {
		return err
	}

	round := res.Round
	if round.MessageID != "" {
		embeds := renderClosedRoundEmbeds(res)
		emptyComps := []discordgo.MessageComponent{}
		_, _ = s.ChannelMessageEditComplex(&discordgo.MessageEdit{
			Channel:    round.ChannelID,
			ID:         round.MessageID,
			Embeds:     &embeds,
			Components: &emptyComps,
		})
	}

	announcement := m.buildRevealAnnouncement(res)
	_, err = s.ChannelMessageSendComplex(round.ChannelID, &discordgo.MessageSend{
		Content: announcement,
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Users: res.CorrectUserIDs,
		},
	})
	return err
}

func (m *Module) buildRevealAnnouncement(res *database.TriviaRoundResults) string {
	var correctLabels []string
	for _, opt := range res.Round.Options {
		if opt.IsCorrect {
			emoji := opt.Emoji
			if emoji == "" {
				emoji = defaultOptionEmoji(opt.Position)
			}
			correctLabels = append(correctLabels, fmt.Sprintf("%s **%s**", emoji, opt.Label))
		}
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("🏁 **Trivia Round Ended!**\n**Question:** %s\n**Correct Answer(s):** %s\n", res.Round.Question, strings.Join(correctLabels, ", ")))

	if len(res.CorrectUserIDs) == 0 {
		sb.WriteString("\nNobody got it right this round!")
	} else {
		mentions := make([]string, 0, len(res.CorrectUserIDs))
		for _, uid := range res.CorrectUserIDs {
			mentions = append(mentions, fmt.Sprintf("<@%s>", uid))
		}
		sb.WriteString(fmt.Sprintf("\n🎉 **Got it right (%d):** %s", len(res.CorrectUserIDs), strings.Join(mentions, " ")))
	}

	if res.Round.GameID != nil && m.db != nil {
		if teams, err := m.db.GetTriviaTeams(*res.Round.GameID); err == nil && len(teams) > 0 {
			sort.Slice(teams, func(i, j int) bool {
				if teams[i].Score != teams[j].Score {
					return teams[i].Score > teams[j].Score
				}
				return teams[i].ID < teams[j].ID
			})
			sb.WriteString("\n\n**🏆 Team Standings:**\n")
			for idx, t := range teams {
				prefix := ""
				if t.Emoji != "" {
					prefix = t.Emoji + " "
				}
				delta := ""
				if added := res.TeamPointsAdded[t.ID]; added > 0 {
					delta = fmt.Sprintf(" (+%d)", added)
				}
				sb.WriteString(fmt.Sprintf("%d. %s**%s** — %d pts%s\n", idx+1, prefix, t.Name, t.Score, delta))
			}
		}
	}
	return sb.String()
}

// --- Team Lobby UI & Handlers ---

func renderTeamLobbyEmbed(game *database.TriviaGame, teams []database.TriviaTeam) *discordgo.MessageEmbed {
	var sb strings.Builder
	sb.WriteString("Click a team button below to join! Every correct answer in this channel's trivia rounds earns **+1 point** for your team.\n\n")
	for _, t := range teams {
		prefix := ""
		if t.Emoji != "" {
			prefix = t.Emoji + " "
		}
		members := "_(empty)_"
		if len(t.MemberIDs) > 0 {
			mList := make([]string, 0, len(t.MemberIDs))
			for _, uid := range t.MemberIDs {
				mList = append(mList, fmt.Sprintf("<@%s>", uid))
			}
			members = strings.Join(mList, ", ")
		}
		sb.WriteString(fmt.Sprintf("%s**%s** (%d pts): %s\n", prefix, t.Name, t.Score, members))
	}
	return &discordgo.MessageEmbed{
		Title:       "👥 Team Trivia Game Lobby",
		Description: sb.String(),
		Color:       utils.Colors.Fancy(),
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Host or moderators can click End Trivia Game to finish and clear teams",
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

	finalTeams, err := m.db.EndTriviaGame(gameID, m.now())
	if errors.Is(err, database.ErrTriviaGameEnded) {
		m.respondEphemeral(s, i, "This team trivia game has already ended.")
		return
	}
	if err != nil {
		m.respondEphemeral(s, i, "❌ Failed to end trivia game.")
		return
	}

	sort.Slice(finalTeams, func(a, b int) bool {
		if finalTeams[a].Score != finalTeams[b].Score {
			return finalTeams[a].Score > finalTeams[b].Score
		}
		return finalTeams[a].ID < finalTeams[b].ID
	})

	var sb strings.Builder
	sb.WriteString("Teams have been cleared! Here are the final standings:\n\n")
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
		sb.WriteString(fmt.Sprintf("%s %s**%s** — **%d** pts (%d players)\n", medal, prefix, t.Name, t.Score, len(t.MemberIDs)))
	}

	endedEmbed := &discordgo.MessageEmbed{
		Title:       "🏆 Team Trivia Game Ended!",
		Description: sb.String(),
		Color:       utils.Colors.Ok(),
	}

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{endedEmbed},
			Components: []discordgo.MessageComponent{},
		},
	})
	_, _ = s.ChannelMessageSendEmbed(game.ChannelID, endedEmbed)
}
