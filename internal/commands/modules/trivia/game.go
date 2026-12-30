package trivia

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

func teamAnswerText(round *database.TriviaRound, team database.TriviaTeamResult) string {
	var labels []string
	for _, option := range round.Options {
		if slices.Contains(team.OptionIDs, option.ID) {
			labels = append(labels, optionLetter(option.Position))
		}
	}
	answer := strings.Join(labels, ", ")
	if answer == "" {
		answer = "No votes"
	}
	if team.Tied {
		answer += " (tied vote; randomly selected)"
	}
	if team.IsCorrect {
		answer += " ✅ +1 point"
	}
	return answer
}

func teamAnswerMessages(res *database.TriviaRoundResults) []*discordgo.MessageSend {
	if len(res.TeamResults) == 0 {
		return nil
	}
	var messages []*discordgo.MessageSend
	content := "**Team answers:**\n"
	for _, team := range res.TeamResults {
		line := fmt.Sprintf("**%s:** %s\n", team.Name, teamAnswerText(res.Round, team))
		if len(content)+len(line) > maxDiscordMessageLen {
			messages = append(messages, &discordgo.MessageSend{Content: content, AllowedMentions: &discordgo.MessageAllowedMentions{}})
			content = "**Team answers (continued):**\n"
		}
		content += line
	}
	return append(messages, &discordgo.MessageSend{Content: content, AllowedMentions: &discordgo.MessageAllowedMentions{}})
}

func gamePickerOptions(games []database.TriviaGame, page int, includeNew bool) []discordgo.SelectMenuOption {
	size := 23
	if includeNew {
		size--
	}
	lastPage := max(0, (len(games)-1)/size)
	page = min(max(0, page), lastPage)
	var options []discordgo.SelectMenuOption
	for _, game := range games[page*size : min(len(games), (page+1)*size)] {
		mode := "Individual"
		if game.TeamMode {
			mode = "Teams"
		}
		options = append(options, discordgo.SelectMenuOption{
			Label: truncate(displayGameName(&game), 100), Value: strconv.FormatInt(game.ID, 10),
			Description: fmt.Sprintf("%s • Game #%d", mode, game.ID),
		})
	}
	if page > 0 {
		options = append(options, discordgo.SelectMenuOption{Label: "Previous games", Value: fmt.Sprintf("page:%d", page-1)})
	}
	if page < lastPage {
		options = append(options, discordgo.SelectMenuOption{Label: "More games", Value: fmt.Sprintf("page:%d", page+1)})
	}
	if includeNew {
		options = append(options, discordgo.SelectMenuOption{Label: "Start a New Game", Value: "new", Emoji: &discordgo.ComponentEmoji{Name: "➕"}})
	}
	return options
}

func (m *Module) gameForInteraction(s *discordgo.Session, i *discordgo.InteractionCreate, gameID int64, manage bool) *database.TriviaGame {
	game, err := m.db.GetTriviaGame(gameID)
	if err != nil || game.GuildID != i.GuildID || game.ChannelID != i.ChannelID {
		m.respondEphemeral(s, i, "❌ Could not find that trivia game in this channel.")
		return nil
	}
	if manage && !m.canManageTrivia(i, game.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only this game's host or a moderator can do that.")
		return nil
	}
	return game
}

func (m *Module) refreshGameLobby(s *discordgo.Session, game *database.TriviaGame) error {
	game, err := m.db.GetTriviaGame(game.ID)
	if err != nil {
		return err
	}
	if game.Status != database.TriviaGameStatusActive {
		return database.ErrTriviaGameEnded
	}
	if game.LobbyMessageID == "" {
		return nil
	}
	failed, err := m.db.GetFailedTriviaRound(game.ID)
	if err != nil {
		return err
	}
	if failed != nil {
		game.FailedRoundID = failed.ID
	}
	teams, err := m.db.GetTriviaTeams(game.ID)
	if err != nil {
		return err
	}
	embeds := []*discordgo.MessageEmbed{renderTeamLobbyEmbed(game, teams)}
	components := renderTeamLobbyComponents(game, teams)
	_, err = s.ChannelMessageEditComplex(&discordgo.MessageEdit{
		Channel: game.ChannelID, ID: game.LobbyMessageID, Embeds: &embeds, Components: &components,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if isDiscordUnknownMessage(err) {
		return m.retireMissingTriviaMessage(s, database.TriviaPin{
			GameID: game.ID, ChannelID: game.ChannelID, MessageID: game.LobbyMessageID,
		})
	}
	return err
}

func (m *Module) refreshGameHostTrackers(s *discordgo.Session, gameID int64) {
	ids, err := m.db.ListOpenTriviaRoundIDs(gameID)
	if err != nil {
		m.logError("Refresh trivia team vote counts", err)
		return
	}
	for _, id := range ids {
		m.refreshHostTracker(s, id, nil)
	}
}

func (m *Module) handleGameControl(s *discordgo.Session, i *discordgo.InteractionCreate) {
	parts := strings.Split(i.MessageComponentData().CustomID, ":")
	if len(parts) < 4 {
		m.respondEphemeral(s, i, "❌ Invalid game control.")
		return
	}
	gameID, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid game control.")
		return
	}
	action := parts[2]
	game := m.gameForInteraction(s, i, gameID, action != "join")
	if game == nil {
		return
	}
	if game.Status != database.TriviaGameStatusActive {
		m.respondEphemeral(s, i, "🏁 This trivia game has ended.")
		return
	}
	if action == "questionedit" || action == "questioncancel" {
		if len(parts) != 5 {
			m.respondEphemeral(s, i, "❌ Invalid saved question.")
			return
		}
		roundID, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil {
			m.respondEphemeral(s, i, "❌ Invalid saved question.")
			return
		}
		m.handleSavedQuestionControl(s, i, game, action, roundID)
		return
	}
	if action == "queue" {
		page := 0
		if len(parts) > 4 {
			page, err = strconv.Atoi(parts[4])
			if err != nil {
				m.respondEphemeral(s, i, "❌ Invalid queue page.")
				return
			}
		}
		m.showQuestionQueue(s, i, game.ID, page)
		return
	}
	if action == "queueedit" {
		m.handleQuestionQueuePick(s, i, game)
		return
	}
	if action == "leaderboard" || action == "leaderboardpost" {
		page := 0
		if len(parts) > 4 {
			page, err = strconv.Atoi(parts[4])
			if err != nil {
				m.respondEphemeral(s, i, "❌ Invalid leaderboard page.")
				return
			}
		}
		m.showLeaderboard(s, i, game, page, action == "leaderboardpost")
		return
	}
	switch action {
	case "join":
		if !m.deferEphemeral(s, i) {
			return
		}
		mu := m.gameMutex(gameID)
		mu.Lock()
		defer mu.Unlock()
		if err := m.db.JoinTriviaGame(gameID, interactionUserID(i)); err != nil {
			if errors.Is(err, database.ErrTriviaGameFull) {
				m.editEphemeral(s, i, "❌ This game is full (50 players).")
				return
			}
			m.editEphemeral(s, i, "❌ Could not join this game. Team games require joining a team.")
			m.logError("Join trivia game", err)
			return
		}
		m.editEphemeral(s, i, "✅ You joined! You'll be mentioned here when the next questions are posted.")
	case "enrollment":
		if !m.deferEphemeral(s, i) {
			return
		}
		mu := m.gameMutex(gameID)
		mu.Lock()
		defer mu.Unlock()
		if err := m.db.CloseTriviaEnrollment(gameID); err != nil {
			m.editEphemeral(s, i, "❌ Could not close team enrollment.")
			m.logError("Close trivia enrollment", err)
			return
		}
		game.EnrollmentClosed = true
		if err := m.refreshGameLobby(s, game); err != nil {
			m.editEphemeral(s, i, "Enrollment is closed, but the lobby could not be updated.")
			m.logError("Refresh closed trivia enrollment", err)
			return
		}
		m.editEphemeral(s, i, "🔒 Team enrollment is closed. You can still assign players with Manage Teams.")
	case "manage", "member":
		if !game.TeamMode {
			m.respondEphemeral(s, i, "❌ This is an individual game.")
			return
		}
		userID := ""
		if action == "member" {
			if len(i.MessageComponentData().Values) != 1 {
				m.respondEphemeral(s, i, "❌ Choose one member.")
				return
			}
			userID = i.MessageComponentData().Values[0]
		}
		responseType := discordgo.InteractionResponseChannelMessageWithSource
		if action == "member" {
			responseType = discordgo.InteractionResponseUpdateMessage
		}
		m.showTeamManager(s, i, game, userID, responseType)
	case "move":
		if len(parts) != 5 || len(i.MessageComponentData().Values) != 1 {
			m.respondEphemeral(s, i, "❌ Choose a member and a team.")
			return
		}
		teamID, err := strconv.ParseInt(i.MessageComponentData().Values[0], 10, 64)
		if err != nil {
			m.respondEphemeral(s, i, "❌ Invalid team selection.")
			return
		}
		if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}); err != nil {
			m.logError("Acknowledge team assignment", err)
			return
		}
		mu := m.gameMutex(gameID)
		mu.Lock()
		defer mu.Unlock()
		if err := m.db.MoveTriviaTeamMember(gameID, teamID, parts[4]); err != nil {
			if errors.Is(err, database.ErrTriviaGameFull) {
				m.editEphemeral(s, i, "❌ This game is full (50 players).")
				return
			}
			m.editEphemeral(s, i, "❌ Could not assign that player to the team.")
			m.logError("Assign trivia player", err)
			return
		}
		if err := m.refreshGameLobby(s, game); err != nil {
			m.editEphemeral(s, i, "The team assignment was saved, but the lobby could not be updated.")
			m.logError("Refresh managed trivia teams", err)
			return
		}
		m.refreshGameHostTrackers(s, gameID)
		m.showTeamManager(s, i, game, parts[4], discordgo.InteractionResponseDeferredMessageUpdate)
	default:
		m.respondEphemeral(s, i, "❌ Unknown game control.")
	}
}

func (m *Module) showTeamManager(s *discordgo.Session, i *discordgo.InteractionCreate, game *database.TriviaGame, userID string, responseType discordgo.InteractionResponseType) {
	teams, err := m.db.GetTriviaTeams(game.ID)
	if err != nil {
		if responseType == discordgo.InteractionResponseDeferredMessageUpdate {
			m.editEphemeral(s, i, "❌ Could not load the teams.")
		} else {
			m.respondEphemeral(s, i, "❌ Could not load the teams.")
		}
		return
	}
	content := "**Manage Teams: " + displayGameName(game) + "**\nChoose a member, then their team. Host assignments can override enrollment and team size limits."
	userMenu := discordgo.SelectMenu{
		MenuType: discordgo.UserSelectMenu, CustomID: fmt.Sprintf("trivia:game:member:%d", game.ID),
		Placeholder: "Choose a member to add or move", MaxValues: 1,
	}
	if userID != "" {
		content += fmt.Sprintf("\nSelected: <@%s>. Choose their destination team below. An existing vote follows their team until the question closes.", userID)
		userMenu.DefaultValues = []discordgo.SelectMenuDefaultValue{{ID: userID, Type: discordgo.SelectMenuDefaultValueUser}}
	}
	components := []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{userMenu}}}
	if userID != "" {
		var options []discordgo.SelectMenuOption
		for _, team := range teams {
			options = append(options, discordgo.SelectMenuOption{
				Label: truncate(team.Name, 100), Value: strconv.FormatInt(team.ID, 10),
				Description: fmt.Sprintf("%d members", len(team.MemberIDs)), Emoji: parseComponentEmoji(team.Emoji),
				Default: slices.Contains(team.MemberIDs, userID),
			})
		}
		components = append(components, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: fmt.Sprintf("trivia:game:move:%d:%s", game.ID, userID),
			Placeholder: "Assign this member to a team", Options: options,
		}}})
	}
	if responseType == discordgo.InteractionResponseDeferredMessageUpdate {
		_, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: &content, Components: &components, AllowedMentions: &discordgo.MessageAllowedMentions{},
		})
		m.logError("Update trivia team manager", err)
		return
	}
	m.logError("Show trivia team manager", s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: responseType, Data: &discordgo.InteractionResponseData{
			Content: content, Components: components, Flags: discordgo.MessageFlagsEphemeral,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}))
}

func (m *Module) showGamePicker(s *discordgo.Session, i *discordgo.InteractionCreate, action, hostID string, page int, update bool) {
	games, err := m.db.ListActiveTriviaGamesByChannel(i.ChannelID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not load active trivia games.")
		return
	}
	var candidates []database.TriviaGame
	for _, game := range games {
		if game.GuildID == i.GuildID && (hostID == "" || game.CreatorID == hostID) && m.canManageTrivia(i, game.CreatorID) {
			candidates = append(candidates, game)
		}
	}
	if len(candidates) == 0 {
		m.respondEphemeral(s, i, "There are no active trivia games you can manage in this channel.")
		return
	}
	responseType := discordgo.InteractionResponseChannelMessageWithSource
	if update {
		responseType = discordgo.InteractionResponseUpdateMessage
	}
	verb := "view the leaderboard for"
	if action == "end" {
		verb = "end"
	} else if action == "queue" {
		verb = "review queued questions in"
	}
	m.logError("Show trivia game picker", s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: responseType, Data: &discordgo.InteractionResponseData{
			Content: "Choose the game to " + verb + ":",
			Flags:   discordgo.MessageFlagsEphemeral,
			Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
				MenuType: discordgo.StringSelectMenu, CustomID: "trivia:game:" + action + "pick:" + hostID,
				Placeholder: "Choose a trivia game...", Options: gamePickerOptions(candidates, page, false),
			}}}},
		},
	}))
}

func (m *Module) pickGame(s *discordgo.Session, i *discordgo.InteractionCreate, action string) *database.TriviaGame {
	values := i.MessageComponentData().Values
	if len(values) != 1 {
		m.respondEphemeral(s, i, "❌ Choose one game.")
		return nil
	}
	hostID := strings.TrimPrefix(strings.TrimPrefix(i.MessageComponentData().CustomID, "trivia:game:"+action+"pick"), ":")
	if strings.HasPrefix(values[0], "page:") {
		page, err := strconv.Atoi(strings.TrimPrefix(values[0], "page:"))
		if err != nil {
			m.respondEphemeral(s, i, "❌ Invalid game page.")
			return nil
		}
		m.showGamePicker(s, i, action, hostID, page, true)
		return nil
	}
	id, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Invalid game selection.")
		return nil
	}
	game := m.gameForInteraction(s, i, id, true)
	if game != nil && hostID != "" && game.CreatorID != hostID {
		m.respondEphemeral(s, i, "❌ That game belongs to a different host.")
		return nil
	}
	return game
}

func buildLeaderboardEmbeds(game *database.TriviaGame, teams []database.TriviaTeam, players []database.TriviaPlayer) []*discordgo.MessageEmbed {
	var lines []string
	if game.TeamMode {
		teams = slices.Clone(teams)
		sort.Slice(teams, func(a, b int) bool {
			if teams[a].Score != teams[b].Score {
				return teams[a].Score > teams[b].Score
			}
			return teams[a].ID < teams[b].ID
		})
		rank := 0
		for idx, team := range teams {
			if idx == 0 || team.Score != teams[idx-1].Score {
				rank = idx + 1
			}
			lines = append(lines, fmt.Sprintf("%d. %s **%s**: **%d** pts", rank, team.Emoji, team.Name, team.Score))
		}
	} else {
		rank := 0
		for idx, player := range players {
			if idx == 0 || player.Score != players[idx-1].Score {
				rank = idx + 1
			}
			lines = append(lines, fmt.Sprintf("%d. <@%s>: **%d** pts", rank, player.UserID, player.Score))
		}
	}
	if len(lines) == 0 {
		lines = []string{"No players have joined yet."}
	}
	var embeds []*discordgo.MessageEmbed
	description := ""
	for _, line := range lines {
		if utf8.RuneCountInString(description)+utf8.RuneCountInString(line)+1 > 3500 {
			embeds = append(embeds, &discordgo.MessageEmbed{Title: truncate("🧠 "+displayGameName(game)+" Leaderboard", 256), Description: description, Color: utils.Colors.Info()})
			description = ""
		}
		description += line + "\n"
	}
	return append(embeds, &discordgo.MessageEmbed{Title: truncate("🧠 "+displayGameName(game)+" Leaderboard", 256), Description: description, Color: utils.Colors.Info()})
}

func (m *Module) leaderboardEmbeds(gameID int64) (*database.TriviaGame, []*discordgo.MessageEmbed, error) {
	gmu := m.gameMutex(gameID)
	gmu.Lock()
	defer gmu.Unlock()
	game, err := m.db.GetTriviaGame(gameID)
	if err != nil {
		return nil, nil, err
	}
	if game.Status != database.TriviaGameStatusActive {
		return nil, nil, database.ErrTriviaGameEnded
	}
	teams, err := m.db.GetTriviaTeams(game.ID)
	if err != nil {
		return nil, nil, err
	}
	players, err := m.db.GetTriviaPlayers(game.ID)
	if err != nil {
		return nil, nil, err
	}
	return game, buildLeaderboardEmbeds(game, teams, players), nil
}

func (m *Module) showLeaderboard(s *discordgo.Session, i *discordgo.InteractionCreate, game *database.TriviaGame, page int, post bool) {
	if !m.deferEphemeral(s, i) {
		return
	}
	game, embeds, err := m.leaderboardEmbeds(game.ID)
	if err != nil {
		if errors.Is(err, database.ErrTriviaGameEnded) {
			m.editEphemeral(s, i, "🏁 This trivia game has ended.")
		} else {
			m.editEphemeral(s, i, "❌ Could not load the leaderboard.")
			m.logError("Load trivia leaderboard", err)
		}
		return
	}
	if post {
		content := "Leaderboard posted."
		for _, embed := range embeds {
			if _, err := s.ChannelMessageSendComplex(game.ChannelID, &discordgo.MessageSend{
				Embeds: []*discordgo.MessageEmbed{embed}, AllowedMentions: &discordgo.MessageAllowedMentions{},
			}); err != nil {
				content = "❌ Could not finish posting the leaderboard."
				m.logError("Post trivia leaderboard", err)
				break
			}
		}
		_, err = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &content})
		m.logError("Confirm trivia leaderboard", err)
		return
	}
	page = min(max(0, page), len(embeds)-1)
	buttons := []discordgo.MessageComponent{discordgo.Button{
		Label: "Post Leaderboard", Style: discordgo.PrimaryButton, CustomID: fmt.Sprintf("trivia:game:leaderboardpost:%d", game.ID),
	}}
	for _, step := range []struct {
		label string
		page  int
	}{{"Previous", page - 1}, {"Next", page + 1}} {
		if step.page >= 0 && step.page < len(embeds) {
			buttons = append(buttons, discordgo.Button{
				Label: step.label, Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("trivia:game:leaderboard:%d:%d", game.ID, step.page),
			})
		}
	}
	content := ""
	preview := []*discordgo.MessageEmbed{embeds[page]}
	components := []discordgo.MessageComponent{discordgo.ActionsRow{Components: buttons}}
	_, err = s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &content, Embeds: &preview, Components: &components,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	m.logError("Show trivia leaderboard", err)
}
