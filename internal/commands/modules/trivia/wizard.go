package trivia

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

const (
	wizardPfx = "trivia:wiz:"

	wizEditQID       = wizardPfx + "editq"
	wizEditOpts1ID   = wizardPfx + "opts1"
	wizEditOpts2ID   = wizardPfx + "opts2"
	wizMediaPageID   = wizardPfx + "media"
	wizMediaPickID   = wizardPfx + "mediapick"
	wizMediaModalID  = wizardPfx + "mediamodal"
	wizCorrectID     = wizardPfx + "correct"
	wizDurationID    = wizardPfx + "dur"
	wizOptCountID    = wizardPfx + "count"
	wizMultiToggleID = wizardPfx + "multi"
	wizModeToggleID  = wizardPfx + "mode"
	wizPostID        = wizardPfx + "post"
	wizCancelID      = wizardPfx + "cancel"
	wizBackID        = wizardPfx + "back"

	// Team game setup controls within the wizard.
	wizTeamSelectID     = wizardPfx + "teamsel"
	wizTeamIndividualID = wizardPfx + "teamind"
	wizTeamAddID        = wizardPfx + "teamadd"
	wizTeamRemoveID     = wizardPfx + "teamrem"
	wizTeamLaunchID     = wizardPfx + "teamlaunch"
	wizTeamNameID       = wizardPfx + "teamname"
	wizTeamEndID        = wizardPfx + "teamend"
	wizLeaderboardID    = wizardPfx + "leaderboard"

	// Modal custom IDs.
	wizModalQID        = wizardPfx + "mq"
	wizModalOpts1ID    = wizardPfx + "mopts1"
	wizModalOpts2ID    = wizardPfx + "mopts2"
	wizModalTeamAddID  = wizardPfx + "mteamadd"
	wizModalTeamNameID = wizardPfx + "mteamname"

	draftTTL = 45 * time.Minute
)

type wizardPage string

const (
	pageMain  wizardPage = "main"
	pageMedia wizardPage = "media"
	pageTeams wizardPage = "teams"
)

type optionDraft struct {
	Label     string
	Emoji     string
	ImageURL  string
	IsCorrect bool
}

type teamDraft struct {
	Name  string
	Emoji string
}

type triviaDraft struct {
	mu               sync.Mutex
	done             bool
	token            string
	GuildID          string
	ChannelID        string
	CreatorID        string
	Page             wizardPage
	Title            string
	Question         string
	PhotoURL         string
	OptionCount      int
	Options          []optionDraft
	MultiSelect      bool
	DurationKey      string // "1m", "5m", "15m", "30m", "1h", "6h", "12h", "24h", "never"
	TeamMode         bool
	ActiveGame       *database.TriviaGame
	ActiveGames      []database.TriviaGame
	CreatingNewGame  bool
	GamePage         int
	responseDeferred bool
	GameName         string
	PendingTeam      []teamDraft
	Notice           string
	SavedRoundID     int64
	SavedRoundStatus string
	touched          time.Time
}

type durationChoice struct {
	Key   string
	Label string
	Dur   time.Duration // 0 means never (manual close)
}

var durationChoices = []durationChoice{
	{Key: "1m", Label: "1 minute", Dur: 1 * time.Minute},
	{Key: "5m", Label: "5 minutes", Dur: 5 * time.Minute},
	{Key: "15m", Label: "15 minutes", Dur: 15 * time.Minute},
	{Key: "30m", Label: "30 minutes", Dur: 30 * time.Minute},
	{Key: "1h", Label: "1 hour", Dur: 1 * time.Hour},
	{Key: "6h", Label: "6 hours", Dur: 6 * time.Hour},
	{Key: "12h", Label: "12 hours", Dur: 12 * time.Hour},
	{Key: "24h", Label: "24 hours", Dur: 24 * time.Hour},
	{Key: "never", Label: "Never (close manually)", Dur: 0},
}

func durationByKey(key string) durationChoice {
	for _, c := range durationChoices {
		if c.Key == key {
			return c
		}
	}
	return durationChoices[1] // 5 minutes default
}

func draftKey(guildID, channelID, userID string) string {
	return guildID + ":" + channelID + ":" + userID
}

func (d *triviaDraft) id(base string) string {
	return base + ":" + d.token
}

func splitWizardID(cid string) (base, token string) {
	rest := strings.TrimPrefix(cid, wizardPfx)
	if k := strings.LastIndex(rest, ":"); k >= 0 {
		return wizardPfx + rest[:k], rest[k+1:]
	}
	return cid, ""
}

func (m *Module) newDraft(guildID, channelID, userID string) *triviaDraft {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	now := m.now()
	if m.drafts == nil {
		m.drafts = make(map[string]*triviaDraft)
	}
	for k, existing := range m.drafts {
		if now.Sub(existing.touched) > draftTTL {
			delete(m.drafts, k)
		}
	}
	m.draftSeq++
	d := &triviaDraft{
		token:           strconv.FormatInt(now.UnixNano(), 36) + "-" + strconv.FormatUint(m.draftSeq, 36),
		GuildID:         guildID,
		ChannelID:       channelID,
		CreatorID:       userID,
		Page:            pageTeams,
		CreatingNewGame: true,
		OptionCount:     4,
		Options:         make([]optionDraft, maxOptions),
		DurationKey:     "5m",
		PendingTeam: []teamDraft{
			{Name: "Team Red", Emoji: "🔴"},
			{Name: "Team Blue", Emoji: "🔵"},
		},
		touched: now,
	}
	m.drafts[draftKey(guildID, channelID, userID)] = d
	return d
}

func (m *Module) getDraft(guildID, channelID, userID, token string) *triviaDraft {
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	d := m.drafts[draftKey(guildID, channelID, userID)]
	if d == nil || m.now().Sub(d.touched) > draftTTL {
		return nil
	}
	if token != "" && d.token != token {
		return nil
	}
	d.touched = m.now()
	return d
}

func (m *Module) dropDraft(d *triviaDraft) {
	d.done = true
	m.wizMu.Lock()
	defer m.wizMu.Unlock()
	k := draftKey(d.GuildID, d.ChannelID, d.CreatorID)
	if m.drafts[k] == d {
		delete(m.drafts, k)
	}
}

func (d *triviaDraft) validateForPost() string {
	if d.ActiveGame == nil {
		return "Choose an active game or open a named game lobby first."
	}
	if strings.TrimSpace(d.ActiveGame.Name) == "" {
		return "Name your active trivia game before posting a question. Open Games to set its name."
	}
	if d.ActiveGame.Status != database.TriviaGameStatusActive {
		return "That game has ended. Choose another active game."
	}
	if strings.TrimSpace(d.Question) == "" {
		return "Enter a question first."
	}
	if !validImageURL(d.PhotoURL) {
		return "The question photo URL must start with http:// or https://."
	}
	if d.OptionCount < minOptions || d.OptionCount > maxOptions {
		return fmt.Sprintf("Option count must be between %d and %d.", minOptions, maxOptions)
	}
	correctCount := 0
	for idx := 0; idx < d.OptionCount; idx++ {
		opt := d.Options[idx]
		if strings.TrimSpace(opt.Label) == "" {
			return fmt.Sprintf("Option %s is blank — fill in all %d options (or reduce option count).", optionLetter(idx+1), d.OptionCount)
		}
		if !validImageURL(opt.ImageURL) {
			return fmt.Sprintf("Option %s has an invalid image URL.", optionLetter(idx+1))
		}
		if opt.IsCorrect {
			correctCount++
		}
	}
	if correctCount == 0 {
		return "Select at least one correct answer."
	}
	return ""
}

func (m *Module) handleTriviaCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.db == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	userID := interactionUserID(i)
	if userID == "" {
		m.respondEphemeral(s, i, "❌ Could not identify user.")
		return
	}

	d := m.newDraft(i.GuildID, i.ChannelID, userID)
	data := i.ApplicationCommandData()
	for _, opt := range data.Options {
		switch opt.Name {
		case "title":
			d.Title = strings.TrimSpace(opt.StringValue())
		case "question":
			d.Question = strings.TrimSpace(opt.StringValue())
		case "options":
			v := int(opt.IntValue())
			if v >= minOptions && v <= maxOptions {
				d.OptionCount = v
			}
		case "photo":
			if data.Resolved != nil && data.Resolved.Attachments != nil {
				if att, ok := data.Resolved.Attachments[opt.Value.(string)]; ok && att != nil {
					d.PhotoURL = att.URL
				}
			}
		}
	}

	d.GameName = d.Title
	games, err := m.db.ListActiveTriviaGamesByCreator(i.ChannelID, userID)
	if err != nil {
		m.respondEphemeral(s, i, "❌ Could not load your active trivia games.")
		m.logError("Load trivia games for setup", err)
		return
	}
	d.ActiveGames = games
	d.CreatingNewGame = len(games) == 0

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{m.renderWizardEmbed(d)},
			Components: m.renderWizardComponents(d),
			Flags:      discordgo.MessageFlagsEphemeral,
		},
	})
}

func (m *Module) renderWizardEmbed(d *triviaDraft) *discordgo.MessageEmbed {
	switch d.Page {
	case pageMedia:
		var lines []string
		for idx := 0; idx < d.OptionCount; idx++ {
			opt := d.Options[idx]
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				label = "_(not set)_"
			}
			imgStatus := "none"
			if strings.TrimSpace(opt.ImageURL) != "" {
				imgStatus = "set 🖼️"
			}
			lines = append(lines, fmt.Sprintf("%s %s • Pic: %s", formatOptionPrefix(idx+1, opt.Emoji), label, imgStatus))
		}
		desc := "Pick an option below to set its text, custom emoji, or image URL.\n\n" + strings.Join(lines, "\n")
		if d.Notice != "" {
			desc = d.Notice + "\n\n" + desc
		}
		return &discordgo.MessageEmbed{
			Title:       "🎨 Option Emoji & Pictures",
			Description: desc,
			Color:       utils.Colors.Info(),
		}

	case pageTeams:
		var desc strings.Builder
		if d.Notice != "" {
			desc.WriteString(d.Notice + "\n\n")
		}
		if d.ActiveGame != nil && !d.CreatingNewGame {
			desc.WriteString(fmt.Sprintf("Selected game: **%s**\n\n", displayGameName(d.ActiveGame)))
			if d.ActiveGame.TeamMode {
				teams, err := m.db.GetTriviaTeams(d.ActiveGame.ID)
				if err != nil {
					desc.WriteString("❌ Could not load team standings.\n")
					m.logError("Load trivia setup standings", err)
				} else {
					for _, t := range teams {
						desc.WriteString(fmt.Sprintf("• %s **%s**: %d pts (%d players)\n", t.Emoji, t.Name, t.Score, len(t.MemberIDs)))
					}
				}
			} else {
				desc.WriteString("Individual game. Each correct answer earns its player 1 point.\n")
			}
			desc.WriteString("\nUse the dropdown to switch games or start a new one. You can also view or post this game's leaderboard.")
		} else if !d.CreatingNewGame && len(d.ActiveGames) > 0 {
			desc.WriteString("Choose the game for your question from the dropdown, or choose **Start a New Game**. Each game has its own questions, players and points.")
		} else {
			gName := strings.TrimSpace(d.GameName)
			if gName == "" {
				gName = "_(required before opening the lobby)_"
			} else {
				gName = "**" + gName + "**"
			}
			mode := "Individual"
			if d.TeamMode {
				mode = "Teams"
			}
			desc.WriteString(fmt.Sprintf("Create a named, multi-round trivia game with its own leaderboard.\n\n**Game Name:** %s\n**Mode:** %s\n", gName, mode))
			if d.TeamMode {
				desc.WriteString("\n**Teams:**\n")
				if len(d.PendingTeam) == 0 {
					desc.WriteString("_(add at least 2 teams)_\n")
				}
				for idx, t := range d.PendingTeam {
					desc.WriteString(fmt.Sprintf("%d. %s **%s**\n", idx+1, t.Emoji, t.Name))
				}
			}
		}
		return &discordgo.MessageEmbed{
			Title:       "🧠 Trivia Games",
			Description: desc.String(),
			Color:       utils.Colors.Fancy(),
		}

	default: // pageMain
		var sb strings.Builder
		if d.Notice != "" {
			sb.WriteString(d.Notice + "\n\n")
		}
		titleText := "_(choose a game first)_"
		if d.ActiveGame != nil {
			titleText = displayGameName(d.ActiveGame)
		}
		sb.WriteString(fmt.Sprintf("**Game:** %s\n", titleText))
		qText := strings.TrimSpace(d.Question)
		if qText == "" {
			qText = "_(not set yet: click Question & Photo)_"
		}
		sb.WriteString(fmt.Sprintf("**Question:** %s\n", qText))
		if d.PhotoURL != "" {
			sb.WriteString(fmt.Sprintf("**Question Photo:** [attached](%s)\n", d.PhotoURL))
		}

		modeText := "Individual"
		if d.TeamMode {
			if d.ActiveGame != nil {
				modeText = "Teams"
			} else {
				modeText = "Team Game (not launched yet)"
			}
		}
		multiText := "OFF (single answer)"
		if d.MultiSelect {
			multiText = "ON (multiple answers)"
		}
		dur := durationByKey(d.DurationKey)
		sb.WriteString(fmt.Sprintf("**Mode:** %s • **Multi-select:** %s\n", modeText, multiText))
		sb.WriteString(fmt.Sprintf("**Ends:** %s\n", dur.Label))
		if d.SavedRoundStatus == database.TriviaRoundStatusQueued {
			sb.WriteString("Saving keeps this question in its current queue position.\n\n")
		} else {
			sb.WriteString("Questions queue automatically if this game already has an open question.\n\n")
		}

		sb.WriteString(fmt.Sprintf("**Options (%d):**\n", d.OptionCount))
		for idx := 0; idx < d.OptionCount; idx++ {
			opt := d.Options[idx]
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				label = "_(blank)_"
			}
			mark := ""
			if opt.IsCorrect {
				mark = " ✅"
			}
			picTag := ""
			if strings.TrimSpace(opt.ImageURL) != "" {
				picTag = " 🖼️"
			}
			sb.WriteString(fmt.Sprintf("%s %s%s%s\n", formatOptionPrefix(idx+1, opt.Emoji), label, picTag, mark))
		}

		embed := &discordgo.MessageEmbed{
			Title:       "🧠 Trivia Round Setup",
			Description: sb.String(),
			Color:       utils.Colors.Info(),
			Footer: &discordgo.MessageEmbedFooter{
				Text: "Answers are locked once cast • Vote counts stay hidden until the round ends",
			},
		}
		if d.SavedRoundID == 0 && d.PhotoURL != "" && validImageURL(d.PhotoURL) {
			embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: d.PhotoURL}
		}
		return embed
	}
}

func (m *Module) renderWizardComponents(d *triviaDraft) []discordgo.MessageComponent {
	switch d.Page {
	case pageMedia:
		var opts []discordgo.SelectMenuOption
		for idx := 0; idx < d.OptionCount; idx++ {
			opt := d.Options[idx]
			letter := optionLetter(idx + 1)
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				label = fmt.Sprintf("Option %s (blank)", letter)
			} else {
				label = fmt.Sprintf("%s. %s", letter, label)
			}
			desc := "Click to set emoji or image URL"
			if opt.ImageURL != "" {
				desc = "Has image • click to edit"
			}
			menuOpt := discordgo.SelectMenuOption{
				Label:       truncate(label, 100),
				Value:       strconv.Itoa(idx),
				Description: desc,
				Emoji:       d.optionComponentEmoji(opt.Emoji),
			}
			opts = append(opts, menuOpt)
		}
		return []discordgo.MessageComponent{
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizMediaPickID),
						Placeholder: "Choose an option to edit emoji / picture...",
						Options:     opts,
					},
				},
			},
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    "Back to Setup",
						Style:    discordgo.SecondaryButton,
						CustomID: d.id(wizBackID),
						Emoji:    &discordgo.ComponentEmoji{Name: "⬅️"},
					},
				},
			},
		}

	case pageTeams:
		return m.renderGameWizardComponents(d)

	default: // pageMain
		// Row 1: Content editing buttons.
		lastFirstBatch := optionLetter(min(5, d.OptionCount))
		row1Btns := []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Question & Photo",
				Style:    discordgo.SecondaryButton,
				CustomID: d.id(wizEditQID),
				Emoji:    &discordgo.ComponentEmoji{Name: "📝"},
			},
			discordgo.Button{
				Label:    fmt.Sprintf("Options A–%s", lastFirstBatch),
				Style:    discordgo.SecondaryButton,
				CustomID: d.id(wizEditOpts1ID),
				Emoji:    &discordgo.ComponentEmoji{Name: "✏️"},
			},
		}
		if d.OptionCount > 5 {
			row1Btns = append(row1Btns, discordgo.Button{
				Label:    fmt.Sprintf("Options F–%s", optionLetter(d.OptionCount)),
				Style:    discordgo.SecondaryButton,
				CustomID: d.id(wizEditOpts2ID),
				Emoji:    &discordgo.ComponentEmoji{Name: "✏️"},
			})
		}
		row1Btns = append(row1Btns, discordgo.Button{
			Label:    "Emoji / Pic",
			Style:    discordgo.SecondaryButton,
			CustomID: d.id(wizMediaPageID),
			Emoji:    &discordgo.ComponentEmoji{Name: "🎨"},
		})

		// Row 2: Correct answer(s) multi-select.
		correctOpts := make([]discordgo.SelectMenuOption, 0, d.OptionCount)
		for idx := 0; idx < d.OptionCount; idx++ {
			opt := d.Options[idx]
			letter := optionLetter(idx + 1)
			lbl := strings.TrimSpace(opt.Label)
			if lbl == "" {
				lbl = fmt.Sprintf("Option %s", letter)
			} else {
				lbl = fmt.Sprintf("%s. %s", letter, lbl)
			}
			correctOpts = append(correctOpts, discordgo.SelectMenuOption{
				Label:   truncate(lbl, 100),
				Value:   strconv.Itoa(idx),
				Default: opt.IsCorrect,
				Emoji:   d.optionComponentEmoji(opt.Emoji),
			})
		}
		minCorrect := 1
		maxCorrect := d.OptionCount

		// Row 3: Round duration select.
		durOpts := make([]discordgo.SelectMenuOption, 0, len(durationChoices))
		for _, c := range durationChoices {
			durOpts = append(durOpts, discordgo.SelectMenuOption{
				Label:   "Ends: " + c.Label,
				Value:   c.Key,
				Default: d.DurationKey == c.Key,
			})
		}

		// Row 4: Option count select (2..10).
		countOpts := make([]discordgo.SelectMenuOption, 0, maxOptions-minOptions+1)
		for n := minOptions; n <= maxOptions; n++ {
			countOpts = append(countOpts, discordgo.SelectMenuOption{
				Label:   fmt.Sprintf("%d options", n),
				Value:   strconv.Itoa(n),
				Default: d.OptionCount == n,
			})
		}

		// Row 5: Toggles & Post/Cancel.
		multiLabel := "Multi-select: OFF"
		multiStyle := discordgo.SecondaryButton
		if d.MultiSelect {
			multiLabel = "Multi-select: ON"
			multiStyle = discordgo.PrimaryButton
		}
		modeLabel := "Games"
		modeStyle := discordgo.SecondaryButton
		if d.TeamMode {
			modeStyle = discordgo.PrimaryButton
		}
		postLabel, cancelLabel := "Post / Queue Question", "Cancel"
		if d.SavedRoundID != 0 {
			postLabel, cancelLabel = "Retry Question", "Cancel Question"
			if d.SavedRoundStatus == database.TriviaRoundStatusQueued {
				postLabel = "Save Changes"
			}
		}

		return []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: row1Btns},
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizCorrectID),
						Placeholder: "Pick correct answer(s)...",
						MinValues:   &minCorrect,
						MaxValues:   maxCorrect,
						Options:     correctOpts,
					},
				},
			},
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizDurationID),
						Placeholder: "When does the round end?",
						Options:     durOpts,
					},
				},
			},
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizOptCountID),
						Placeholder: "Number of options...",
						Options:     countOpts,
					},
				},
			},
			discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    multiLabel,
						Style:    multiStyle,
						CustomID: d.id(wizMultiToggleID),
					},
					discordgo.Button{
						Label:    modeLabel,
						Style:    modeStyle,
						CustomID: d.id(wizModeToggleID),
						Emoji:    &discordgo.ComponentEmoji{Name: "👥"},
						Disabled: d.SavedRoundID != 0,
					},
					discordgo.Button{
						Label:    postLabel,
						Style:    discordgo.SuccessButton,
						CustomID: d.id(wizPostID),
						Emoji:    &discordgo.ComponentEmoji{Name: "🚀"},
					},
					discordgo.Button{
						Label:    cancelLabel,
						Style:    discordgo.DangerButton,
						CustomID: d.id(wizCancelID),
					},
				},
			},
		}
	}
}

func (m *Module) renderGameWizardComponents(d *triviaDraft) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent
	if len(d.ActiveGames) > 0 {
		options := gamePickerOptions(d.ActiveGames, d.GamePage, true)
		for idx := range options {
			options[idx].Default = !d.CreatingNewGame && d.ActiveGame != nil && options[idx].Value == strconv.FormatInt(d.ActiveGame.ID, 10)
		}
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: d.id(wizTeamSelectID),
			Placeholder: "Choose an active game or start a new one...", Options: options,
		}}})
	}
	if d.ActiveGame != nil && !d.CreatingNewGame {
		return append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Use This Game", Style: discordgo.SuccessButton, CustomID: d.id(wizBackID)},
			discordgo.Button{Label: "Game Name", Style: discordgo.SecondaryButton, CustomID: d.id(wizTeamNameID)},
			discordgo.Button{Label: "Leaderboard", Style: discordgo.SecondaryButton, CustomID: d.id(wizLeaderboardID)},
			discordgo.Button{Label: "End This Game", Style: discordgo.DangerButton, CustomID: d.id(wizTeamEndID)},
		}})
	}
	if !d.CreatingNewGame && len(d.ActiveGames) > 0 {
		return rows
	}
	if d.TeamMode && len(d.PendingTeam) > 0 {
		var options []discordgo.SelectMenuOption
		for idx, team := range d.PendingTeam {
			options = append(options, discordgo.SelectMenuOption{Label: truncate(team.Name, 100), Value: strconv.Itoa(idx), Emoji: parseComponentEmoji(team.Emoji)})
		}
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: d.id(wizTeamRemoveID), Placeholder: "Remove a team...", Options: options,
		}}})
	}
	mode := "Mode: Individual"
	if d.TeamMode {
		mode = "Mode: Teams"
	}
	buttons := []discordgo.MessageComponent{
		discordgo.Button{Label: "Game Name", Style: discordgo.SecondaryButton, CustomID: d.id(wizTeamNameID)},
		discordgo.Button{Label: mode, Style: discordgo.SecondaryButton, CustomID: d.id(wizTeamIndividualID)},
	}
	if d.TeamMode {
		buttons = append(buttons, discordgo.Button{
			Label: "Add Team", Style: discordgo.SecondaryButton, CustomID: d.id(wizTeamAddID), Disabled: len(d.PendingTeam) >= maxTeams,
		})
	}
	buttons = append(buttons,
		discordgo.Button{Label: "Open Game Lobby", Style: discordgo.SuccessButton, CustomID: d.id(wizTeamLaunchID), Disabled: d.TeamMode && len(d.PendingTeam) < 2},
		discordgo.Button{Label: "Cancel", Style: discordgo.DangerButton, CustomID: d.id(wizCancelID)},
	)
	return append(rows, discordgo.ActionsRow{Components: buttons})
}

func (m *Module) respondWizard(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft, data *discordgo.InteractionResponseData) {
	if d.responseDeferred {
		_, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
			Content: &data.Content, Embeds: &data.Embeds, Components: &data.Components,
		})
		m.logError("Update trivia setup", err)
		return
	}
	m.logError("Update trivia setup", s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage, Data: data,
	}))
}

func (m *Module) deferWizard(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft) bool {
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}); err != nil {
		m.logError("Acknowledge trivia setup", err)
		return false
	}
	d.responseDeferred = true
	return true
}

func (m *Module) updateWizardMessage(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft) {
	m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
		Embeds: []*discordgo.MessageEmbed{m.renderWizardEmbed(d)}, Components: m.renderWizardComponents(d),
	})
}

func (m *Module) handleWizardComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	base, token := splitWizardID(i.MessageComponentData().CustomID)
	userID := interactionUserID(i)
	d := m.getDraft(i.GuildID, i.ChannelID, userID, token)
	if d == nil {
		m.respondEphemeral(s, i, "⌛ This trivia setup session expired or was replaced. Run `/trivia` to start fresh.")
		return
	}

	if !d.mu.TryLock() {
		m.respondEphemeral(s, i, "A setup action is still running. Please try again.")
		return
	}
	defer d.mu.Unlock()
	if d.done {
		m.respondEphemeral(s, i, "This trivia setup is already finished.")
		return
	}
	if d.SavedRoundID != 0 && d.ActiveGame != nil && !m.canManageTrivia(i, d.ActiveGame.CreatorID) {
		m.respondEphemeral(s, i, "❌ Only this game's host or a moderator can edit the saved question.")
		return
	}
	d.Notice = ""
	d.responseDeferred = false

	switch base {
	case wizCancelID:
		content := "❌ Trivia setup cancelled."
		if d.SavedRoundID != 0 && d.ActiveGame != nil {
			if !m.deferWizard(s, i, d) {
				return
			}
			err := m.cancelSavedQuestion(s, d.ActiveGame.ID, d.SavedRoundID)
			if err != nil && !errors.Is(err, database.ErrTriviaRoundClosed) {
				d.Notice = "❌ Could not cancel the saved question. Please try again."
				m.logError("Cancel saved trivia question", err)
				m.updateWizardMessage(s, i, d)
				return
			}
			content = "Question cancelled."
			if errors.Is(err, database.ErrTriviaRoundClosed) {
				content = "This saved question has already been handled."
			}
		}
		m.dropDraft(d)
		m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
			Content:    content,
			Embeds:     []*discordgo.MessageEmbed{},
			Components: []discordgo.MessageComponent{},
		})
		return

	case wizBackID:
		if d.ActiveGame != nil {
			d.Page = pageMain
		} else {
			d.Page = pageTeams
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizMediaPageID:
		d.Page = pageMedia
		m.updateWizardMessage(s, i, d)
		return

	case wizMultiToggleID:
		d.MultiSelect = !d.MultiSelect
		m.updateWizardMessage(s, i, d)
		return

	case wizModeToggleID:
		if d.SavedRoundID != 0 {
			d.Notice = "Retry or cancel the saved question before changing games."
			m.updateWizardMessage(s, i, d)
			return
		}
		games, err := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID)
		if err != nil {
			d.Notice = "❌ Could not load active games."
			m.logError("Load trivia game selector", err)
		} else {
			d.ActiveGames = games
			d.CreatingNewGame = len(games) == 0
		}
		d.Page = pageTeams
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamSelectID:
		if d.SavedRoundID != 0 {
			d.Notice = "Retry or cancel the saved question before changing games."
			d.Page = pageMain
			m.updateWizardMessage(s, i, d)
			return
		}
		vals := i.MessageComponentData().Values
		if len(vals) > 0 {
			if strings.HasPrefix(vals[0], "page:") {
				page, err := strconv.Atoi(strings.TrimPrefix(vals[0], "page:"))
				if err != nil {
					d.Notice = "❌ Invalid game page."
				} else {
					d.GamePage = page
				}
			} else if vals[0] == "new" {
				d.CreatingNewGame = true
				d.ActiveGame = nil
				d.GameName = d.Title
			} else if gid, err := strconv.ParseInt(vals[0], 10, 64); err == nil {
				if !m.deferWizard(s, i, d) {
					return
				}
				game, err := m.db.GetTriviaGame(gid)
				if err != nil || game.Status != database.TriviaGameStatusActive || game.CreatorID != d.CreatorID || game.ChannelID != d.ChannelID || game.GuildID != d.GuildID {
					d.Notice = "❌ That game is no longer available."
				} else {
					d.ActiveGame = game
					d.TeamMode = game.TeamMode
					d.CreatingNewGame = false
					d.Page = pageMain
					if err := m.restoreFailedQuestionForGame(d, game); err != nil {
						d.Notice = "❌ Could not restore the game's rejected question."
						m.logError("Restore rejected trivia question", err)
					}
				}
			}
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamIndividualID:
		if d.CreatingNewGame {
			d.TeamMode = !d.TeamMode
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizLeaderboardID:
		if d.ActiveGame == nil {
			m.respondEphemeral(s, i, "❌ Choose a game first.")
			return
		}
		m.showLeaderboard(s, i, d.ActiveGame, 0, false)
		return

	case wizTeamEndID:
		if d.ActiveGame == nil {
			d.Notice = "⚠️ You don't have an active team game selected."
			m.updateWizardMessage(s, i, d)
			return
		}
		endedName := displayGameName(d.ActiveGame)
		if !m.deferWizard(s, i, d) {
			return
		}
		if _, err := m.endTeamGameAndAnnounce(s, d.ActiveGame); err != nil {
			d.Notice = fmt.Sprintf("❌ Failed to end team game: %v", err)
			m.updateWizardMessage(s, i, d)
			return
		}
		if games, err := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); err == nil {
			d.ActiveGames = games
		} else {
			d.ActiveGames = nil
		}
		if len(d.ActiveGames) > 0 {
			g := d.ActiveGames[0]
			d.ActiveGame = &g
			d.TeamMode = g.TeamMode
			d.CreatingNewGame = false
		} else {
			d.ActiveGame = nil
			d.TeamMode = false
			d.CreatingNewGame = true
			d.Page = pageTeams
		}
		d.Notice = fmt.Sprintf("🏁 Ended **%s**.", endedName)
		m.updateWizardMessage(s, i, d)
		return

	case wizOptCountID:
		vals := i.MessageComponentData().Values
		if len(vals) > 0 {
			if n, err := strconv.Atoi(vals[0]); err == nil && n >= minOptions && n <= maxOptions {
				d.OptionCount = n
				for idx := n; idx < len(d.Options); idx++ {
					d.Options[idx].IsCorrect = false
				}
			}
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizDurationID:
		vals := i.MessageComponentData().Values
		if len(vals) > 0 {
			d.DurationKey = vals[0]
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizCorrectID:
		for idx := range d.Options {
			d.Options[idx].IsCorrect = false
		}
		for _, v := range i.MessageComponentData().Values {
			if idx, err := strconv.Atoi(v); err == nil && idx >= 0 && idx < d.OptionCount {
				d.Options[idx].IsCorrect = true
			}
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizEditQID:
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseModal,
			Data: &discordgo.InteractionResponseData{
				CustomID: d.id(wizModalQID),
				Title:    "Question & Photo",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "question",
								Label:       "Trivia Question",
								Style:       discordgo.TextInputParagraph,
								Placeholder: "What is your trivia question?",
								Value:       d.Question,
								Required:    boolPtr(true),
								MaxLength:   500,
							},
						},
					},
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "photo_url",
								Label:       "Question Photo URL (optional)",
								Style:       discordgo.TextInputShort,
								Placeholder: "https://... (or use /trivia photo: attachment)",
								Value:       d.PhotoURL,
								Required:    boolPtr(false),
								MaxLength:   500,
							},
						},
					},
				},
			},
		})
		return

	case wizEditOpts1ID:
		endIdx := min(5, d.OptionCount)
		m.openOptionsModal(s, i, d, 0, endIdx, d.id(wizModalOpts1ID), fmt.Sprintf("Options A–%s", optionLetter(endIdx)))
		return

	case wizEditOpts2ID:
		m.openOptionsModal(s, i, d, 5, d.OptionCount, d.id(wizModalOpts2ID), fmt.Sprintf("Options F–%s", optionLetter(d.OptionCount)))
		return

	case wizMediaPickID:
		vals := i.MessageComponentData().Values
		if len(vals) == 0 {
			m.updateWizardMessage(s, i, d)
			return
		}
		idx, err := strconv.Atoi(vals[0])
		if err != nil || idx < 0 || idx >= d.OptionCount {
			m.updateWizardMessage(s, i, d)
			return
		}
		opt := d.Options[idx]
		letter := optionLetter(idx + 1)
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseModal,
			Data: &discordgo.InteractionResponseData{
				CustomID: fmt.Sprintf("%s:%d:%s", wizMediaModalID, idx, d.token),
				Title:    fmt.Sprintf("Option %s Emoji & Picture", letter),
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "label",
								Label:       "Option Text",
								Style:       discordgo.TextInputShort,
								Placeholder: fmt.Sprintf("Option %s text", letter),
								Value:       opt.Label,
								Required:    boolPtr(true),
								MaxLength:   100,
							},
						},
					},
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "emoji",
								Label:       "Emoji (optional, unicode or <:name:id>)",
								Style:       discordgo.TextInputShort,
								Placeholder: "🔥 or <:custom:123456>",
								Value:       opt.Emoji,
								Required:    boolPtr(false),
								MaxLength:   64,
							},
						},
					},
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "image_url",
								Label:       "Option Picture URL (optional)",
								Style:       discordgo.TextInputShort,
								Placeholder: "https://...",
								Value:       opt.ImageURL,
								Required:    boolPtr(false),
								MaxLength:   500,
							},
						},
					},
				},
			},
		})
		return

	case wizTeamAddID:
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseModal,
			Data: &discordgo.InteractionResponseData{
				CustomID: d.id(wizModalTeamAddID),
				Title:    "Add Trivia Team",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "name",
								Label:       "Team Name",
								Style:       discordgo.TextInputShort,
								Placeholder: "Team Green",
								Required:    boolPtr(true),
								MaxLength:   40,
							},
						},
					},
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "emoji",
								Label:       "Team Emoji (optional)",
								Style:       discordgo.TextInputShort,
								Placeholder: "🟢",
								Required:    boolPtr(false),
								MaxLength:   64,
							},
						},
					},
				},
			},
		})
		return

	case wizTeamRemoveID:
		vals := i.MessageComponentData().Values
		if len(vals) > 0 {
			if idx, err := strconv.Atoi(vals[0]); err == nil && idx >= 0 && idx < len(d.PendingTeam) {
				d.PendingTeam = append(d.PendingTeam[:idx], d.PendingTeam[idx+1:]...)
			}
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamNameID:
		m.openGameNameModal(s, i, d, false)
		return

	case wizTeamLaunchID:
		if d.TeamMode && len(d.PendingTeam) < 2 {
			d.Notice = "⚠️ Add at least 2 teams before opening the lobby."
			m.updateWizardMessage(s, i, d)
			return
		}
		if strings.TrimSpace(d.GameName) == "" {
			if strings.TrimSpace(d.Title) != "" {
				d.GameName = strings.TrimSpace(d.Title)
			} else {
				m.openGameNameModal(s, i, d, true)
				return
			}
		}
		m.launchTeamLobby(s, i, d)
		return

	case wizPostID:
		if msg := d.validateForPost(); msg != "" {
			d.Notice = "⚠️ " + msg
			m.updateWizardMessage(s, i, d)
			return
		}
		if !m.deferWizard(s, i, d) {
			return
		}
		editingQueued := d.SavedRoundID != 0 && d.SavedRoundStatus == database.TriviaRoundStatusQueued
		round, err := m.postTriviaRound(s, d)
		if err != nil && round == nil {
			if d.SavedRoundID != 0 && errors.Is(err, database.ErrTriviaRoundClosed) {
				m.dropDraft(d)
				m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
					Content: "This saved question has already been handled.",
					Embeds:  []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{},
				})
				return
			}
			if errors.Is(err, database.ErrTriviaGameEnded) || errors.Is(err, database.ErrTriviaGameNotFound) {
				d.ActiveGame = nil
				d.SavedRoundID = 0
				d.SavedRoundStatus = ""
				d.Page = pageTeams
				if games, gErr := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); gErr == nil {
					d.ActiveGames = games
				} else {
					m.logError("Load trivia games after lobby recovery", gErr)
				}
				d.CreatingNewGame = len(d.ActiveGames) == 0
				d.Notice = "⚠️ The selected game has ended. Choose another active game or start a new one."
			} else {
				d.Notice = fmt.Sprintf("❌ Failed to post trivia round: %v", err)
			}
			m.updateWizardMessage(s, i, d)
			return
		}
		if round.Status == database.TriviaRoundStatusFailed {
			d.SavedRoundID = round.ID
			d.SavedRoundStatus = round.Status
			d.Notice = rejectedQuestionNotice
			m.logError("Post rejected trivia question", err)
			m.updateWizardMessage(s, i, d)
			return
		}
		m.dropDraft(d)
		if editingQueued {
			m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
				Content: "Queued question saved.", Embeds: []*discordgo.MessageEmbed{},
				Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.Button{Label: "View Queue", Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("trivia:game:queue:%d:0", d.ActiveGame.ID)},
				}}},
			})
			return
		}
		if round.Status != database.TriviaRoundStatusOpen {
			content := fmt.Sprintf("🕓 Question saved in **%s**'s queue. It posts automatically after the earlier questions end.", roundGameLabel(round))
			if err != nil {
				content = "Question saved. Posting is pending and will be retried automatically."
				m.logError("Publish saved trivia question", err)
			}
			m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
				Content: content, Embeds: []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{},
			})
			return
		}
		m.registerHostTracker(round.ID, i.Interaction)
		initialRes, resultErr := m.db.GetTriviaRoundResults(round.ID)
		if resultErr != nil {
			m.logError("Load initial trivia vote tracker", resultErr)
			m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
				Content: "Question posted. Use Host Votes on the question to open its vote tracker.",
				Embeds:  []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{},
			})
			return
		}
		content := "🚀 Trivia question posted! Live votes update here (only visible to you)."
		if err != nil {
			content += " Some Discord updates are pending and will be retried."
			m.logError("Finish posting trivia question", err)
		}
		m.respondWizard(s, i, d, &discordgo.InteractionResponseData{
			Content:    content,
			Embeds:     []*discordgo.MessageEmbed{renderHostTrackerEmbed(initialRes)},
			Components: renderHostTrackerComponents(round),
		})
		return
	}
}

func (m *Module) openOptionsModal(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft, start, end int, customID, title string) {
	var rows []discordgo.MessageComponent
	for idx := start; idx < end; idx++ {
		letter := optionLetter(idx + 1)
		rows = append(rows, discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.TextInput{
					CustomID:    fmt.Sprintf("opt_%d", idx),
					Label:       fmt.Sprintf("Option %s", letter),
					Style:       discordgo.TextInputShort,
					Placeholder: fmt.Sprintf("Enter option %s...", letter),
					Value:       d.Options[idx].Label,
					Required:    boolPtr(true),
					MaxLength:   100,
				},
			},
		})
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID:   customID,
			Title:      title,
			Components: rows,
		},
	})
}

func (m *Module) handleWizardModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	cid := i.ModalSubmitData().CustomID
	userID := interactionUserID(i)

	// Media modal has format trivia:wiz:mediamodal:<idx>:<token>
	if strings.HasPrefix(cid, wizMediaModalID+":") {
		rest := strings.TrimPrefix(cid, wizMediaModalID+":")
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) != 2 {
			m.respondEphemeral(s, i, "❌ Invalid option media form.")
			return
		}
		idx, err := strconv.Atoi(parts[0])
		d := m.getDraft(i.GuildID, i.ChannelID, userID, parts[1])
		if err != nil || d == nil {
			m.respondEphemeral(s, i, "⌛ This trivia setup session expired. Run `/trivia` again.")
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.responseDeferred = false
		if idx >= 0 && idx < d.OptionCount {
			label := strings.TrimSpace(modalField(i, "label"))
			emoji := strings.TrimSpace(modalField(i, "emoji"))
			imgURL := strings.TrimSpace(modalField(i, "image_url"))
			if !validImageURL(imgURL) {
				d.Notice = "⚠️ Option image URL must start with http:// or https://."
			} else if emoji != "" && parseComponentEmoji(emoji) == nil {
				d.Notice = "⚠️ Emoji must be a single Unicode emoji (e.g. 🔥) or custom Discord emoji (`<:name:id>`)."
			} else {
				d.Options[idx].Label = label
				d.Options[idx].Emoji = emoji
				d.Options[idx].ImageURL = imgURL
				d.Notice = fmt.Sprintf("✅ Updated Option %s.", optionLetter(idx+1))
			}
		}
		m.updateWizardMessage(s, i, d)
		return
	}

	base, token := splitWizardID(cid)
	d := m.getDraft(i.GuildID, i.ChannelID, userID, token)
	if d == nil {
		m.respondEphemeral(s, i, "⌛ This trivia setup session expired. Run `/trivia` again.")
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done {
		m.respondEphemeral(s, i, "This trivia setup is already finished.")
		return
	}
	d.Notice = ""
	d.responseDeferred = false

	switch base {
	case wizModalQID:
		q := strings.TrimSpace(modalField(i, "question"))
		photo := strings.TrimSpace(modalField(i, "photo_url"))
		if !validImageURL(photo) {
			d.Notice = "⚠️ Photo URL must start with http:// or https://."
		} else {
			d.Question = q
			d.PhotoURL = photo
		}
		m.updateWizardMessage(s, i, d)

	case wizModalOpts1ID:
		for idx := 0; idx < min(5, d.OptionCount); idx++ {
			d.Options[idx].Label = strings.TrimSpace(modalField(i, fmt.Sprintf("opt_%d", idx)))
		}
		m.updateWizardMessage(s, i, d)

	case wizModalOpts2ID:
		for idx := 5; idx < d.OptionCount; idx++ {
			d.Options[idx].Label = strings.TrimSpace(modalField(i, fmt.Sprintf("opt_%d", idx)))
		}
		m.updateWizardMessage(s, i, d)

	case wizModalTeamAddID:
		name := strings.TrimSpace(modalField(i, "name"))
		emoji := strings.TrimSpace(modalField(i, "emoji"))
		if emoji != "" && parseComponentEmoji(emoji) == nil {
			d.Notice = "⚠️ Team emoji must be a single Unicode emoji (e.g. 🔴) or custom Discord emoji (`<:name:id>`)."
		} else if name != "" && len(d.PendingTeam) < maxTeams {
			d.PendingTeam = append(d.PendingTeam, teamDraft{Name: name, Emoji: emoji})
		}
		m.updateWizardMessage(s, i, d)

	case wizModalTeamNameID:
		d.GameName = strings.TrimSpace(modalField(i, "game_name"))
		if d.ActiveGame != nil && !d.CreatingNewGame {
			if !m.deferWizard(s, i, d) {
				return
			}
			mu := m.gameMutex(d.ActiveGame.ID)
			mu.Lock()
			err := m.db.RenameTriviaGame(d.ActiveGame.ID, d.GameName)
			if err == nil {
				d.ActiveGame.Name = d.GameName
				err = m.refreshGameLobby(s, d.ActiveGame)
			}
			mu.Unlock()
			if err != nil {
				d.Notice = fmt.Sprintf("❌ Could not finish updating the game name: %v", err)
				m.logError("Rename trivia game", err)
			}
		}
		m.updateWizardMessage(s, i, d)

	case wizModalTeamNameID + ":launch":
		d.GameName = strings.TrimSpace(modalField(i, "game_name"))
		m.launchTeamLobby(s, i, d)

	default:
		m.respondEphemeral(s, i, "❌ Unknown trivia form.")
	}
}

func (m *Module) openGameNameModal(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft, launchAfter bool) {
	title := "Name Your Trivia Game"
	if launchAfter {
		title = "Name & Open Game Lobby"
	}
	prefill := strings.TrimSpace(d.GameName)
	if d.ActiveGame != nil && !d.CreatingNewGame {
		prefill = d.ActiveGame.Name
	}
	if prefill == "" {
		prefill = strings.TrimSpace(d.Title)
	}
	comps := []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.TextInput{
					CustomID:    "game_name",
					Label:       "Trivia Game Name",
					Style:       discordgo.TextInputShort,
					Placeholder: "e.g. Friday Movie Trivia",
					Value:       prefill,
					Required:    boolPtr(true),
					MaxLength:   60,
				},
			},
		},
	}
	customID := d.id(wizModalTeamNameID)
	if launchAfter {
		customID = wizModalTeamNameID + ":launch:" + d.token
	}
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID:   customID,
			Title:      title,
			Components: comps,
		},
	})
}

func (m *Module) launchTeamLobby(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft) {
	var dbTeams []database.TriviaTeam
	if d.TeamMode {
		if len(d.PendingTeam) < 2 {
			d.Notice = "⚠️ Add at least 2 teams before opening the lobby."
			m.updateWizardMessage(s, i, d)
			return
		}
		for _, t := range d.PendingTeam {
			dbTeams = append(dbTeams, database.TriviaTeam{Name: t.Name, Emoji: t.Emoji})
		}
	}
	if !m.deferWizard(s, i, d) {
		return
	}
	gameName := strings.TrimSpace(d.GameName)
	game, createdTeams, err := m.db.CreateTriviaGame(d.GuildID, d.ChannelID, d.CreatorID, gameName, dbTeams)
	if err != nil {
		d.Notice = fmt.Sprintf("❌ Failed to start trivia game: %v", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	gmu := m.gameMutex(game.ID)
	gmu.Lock()
	defer gmu.Unlock()
	game, err = m.db.GetTriviaGame(game.ID)
	if err != nil || game.Status != database.TriviaGameStatusActive {
		d.Notice = "❌ The game is no longer available. Open a new game lobby."
		m.logError("Load new trivia game", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	msg, err := sendTriviaMessage(s, d.ChannelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{renderTeamLobbyEmbed(game, createdTeams)},
		Components:      renderTeamLobbyComponents(game, createdTeams),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}, fmt.Sprintf("tg-%x", game.ID))
	if err != nil {
		_, cleanupErr := m.db.EndTriviaGame(game.ID, m.now())
		m.logError("Cancel unposted trivia game", cleanupErr)
		m.logError("Clear cancelled trivia game announcement", m.db.MarkTriviaGameEndedAnnouncementSent(game.ID))
		d.Notice = fmt.Sprintf("❌ Failed to post game lobby: %v", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	if err := m.db.SetTriviaGameLobbyMessageID(game.ID, msg.ID); err != nil {
		m.logError("Remove unsaved trivia lobby", s.ChannelMessageDelete(d.ChannelID, msg.ID))
		_, cleanupErr := m.db.EndTriviaGame(game.ID, m.now())
		m.logError("Cancel unsaved trivia lobby", cleanupErr)
		m.logError("Clear cancelled trivia game announcement", m.db.MarkTriviaGameEndedAnnouncementSent(game.ID))
		d.Notice = fmt.Sprintf("❌ Could not save the game lobby: %v", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	game.LobbyMessageID = msg.ID
	m.syncGamePin(s, game)
	d.ActiveGame = game
	if games, gErr := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); gErr == nil {
		d.ActiveGames = games
	} else {
		m.logError("Refresh trivia game selector", gErr)
	}
	d.CreatingNewGame = false
	d.GameName = ""
	d.TeamMode = game.TeamMode
	d.Page = pageMain
	d.Notice = fmt.Sprintf("✅ **%s** lobby posted! Now configure and post your first round.", displayGameName(game))
	m.updateWizardMessage(s, i, d)
}

func boolPtr(v bool) *bool { return &v }

func modalField(i *discordgo.InteractionCreate, customID string) string {
	for _, row := range i.ModalSubmitData().Components {
		ar, ok := row.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, comp := range ar.Components {
			if ti, ok := comp.(*discordgo.TextInput); ok && ti.CustomID == customID {
				return ti.Value
			}
		}
	}
	return ""
}
