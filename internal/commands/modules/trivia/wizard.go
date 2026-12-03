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
	mu          sync.Mutex
	done        bool
	token       string
	GuildID     string
	ChannelID   string
	CreatorID   string
	Page            wizardPage
	Title           string
	Question        string
	PhotoURL    string
	OptionCount int
	Options     []optionDraft
	MultiSelect bool
	DurationKey string // "1m", "5m", "15m", "30m", "1h", "6h", "24h", "never"
	TeamMode        bool
	ActiveGame      *database.TriviaGame
	ActiveGames     []database.TriviaGame
	CreatingNewGame bool
	GameName        string
	PendingTeam     []teamDraft
	Notice      string
	touched     time.Time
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
		token:       strconv.FormatInt(now.UnixNano(), 36) + "-" + strconv.FormatUint(m.draftSeq, 36),
		GuildID:     guildID,
		ChannelID:   channelID,
		CreatorID:   userID,
		Page:        pageMain,
		OptionCount: 4,
		Options:     make([]optionDraft, maxOptions),
		DurationKey: "5m",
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
	if d.TeamMode && d.ActiveGame == nil {
		return "Team Mode is enabled, but no Team Game lobby is active yet — open the Team Lobby first or switch back to Individual."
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

	if games, err := m.db.ListActiveTriviaGamesByCreator(i.ChannelID, userID); err == nil && len(games) > 0 {
		d.ActiveGames = games
		g := games[0]
		d.ActiveGame = &g
		d.TeamMode = true
	}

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
			teams, _ := m.db.GetTriviaTeams(d.ActiveGame.ID)
			desc.WriteString(fmt.Sprintf("Selected **Team Trivia Game**: **%s**\n\n", displayGameName(d.ActiveGame)))
			for _, t := range teams {
				prefix := ""
				if t.Emoji != "" {
					prefix = t.Emoji + " "
				}
				desc.WriteString(fmt.Sprintf("• %s**%s** — %d pts (%d players)\n", prefix, t.Name, t.Score, len(t.MemberIDs)))
			}
			desc.WriteString("\nUse the menu below to switch between your active games or start a new category, click **Use This Game** to post a round to it, or **End This Game** (or `/trivia-end`) to finish and clear teams.")
		} else {
			gName := strings.TrimSpace(d.GameName)
			if gName == "" {
				gName = "_(will ask when you open the lobby)_"
			} else {
				gName = "**" + gName + "**"
			}
			desc.WriteString(fmt.Sprintf("Create a new multi-round **Team Trivia Game** in this channel (you can run multiple categories at once, each with its own scoreboard).\n\n**Game Name:** %s\n\n**Teams:**\n", gName))
			if len(d.PendingTeam) == 0 {
				desc.WriteString("_(no teams yet — add at least 2)_\n")
			}
			for idx, t := range d.PendingTeam {
				prefix := ""
				if t.Emoji != "" {
					prefix = t.Emoji + " "
				}
				desc.WriteString(fmt.Sprintf("%d. %s**%s**\n", idx+1, prefix, t.Name))
			}
		}
		return &discordgo.MessageEmbed{
			Title:       "👥 Team Trivia Games",
			Description: desc.String(),
			Color:       utils.Colors.Fancy(),
		}

	default: // pageMain
		var sb strings.Builder
		if d.Notice != "" {
			sb.WriteString(d.Notice + "\n\n")
		}
		titleText := strings.TrimSpace(d.Title)
		if titleText == "" && d.TeamMode && d.ActiveGame != nil {
			titleText = displayGameName(d.ActiveGame) + " _(from team game)_"
		} else if titleText == "" {
			titleText = "_(optional — click Title & Question)_"
		}
		sb.WriteString(fmt.Sprintf("**Title:** %s\n", titleText))
		qText := strings.TrimSpace(d.Question)
		if qText == "" {
			qText = "_(not set yet — click Title & Question)_"
		}
		sb.WriteString(fmt.Sprintf("**Question:** %s\n", qText))
		if d.PhotoURL != "" {
			sb.WriteString(fmt.Sprintf("**Question Photo:** [attached](%s)\n", d.PhotoURL))
		}

		modeText := "Individual"
		if d.TeamMode {
			if d.ActiveGame != nil {
				modeText = fmt.Sprintf("Team Game — **%s**", displayGameName(d.ActiveGame))
				if len(d.ActiveGames) > 1 {
					modeText += fmt.Sprintf(" _(%d active — click Teams to switch)_", len(d.ActiveGames))
				}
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
		sb.WriteString(fmt.Sprintf("**Ends:** %s\n\n", dur.Label))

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
		if d.PhotoURL != "" && validImageURL(d.PhotoURL) {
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
				Emoji:       parseComponentEmoji(opt.Emoji),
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
		var rows []discordgo.MessageComponent

		// Always show game selector when host has at least 1 active game so they can switch or start a new one.
		if len(d.ActiveGames) > 0 {
			gameOpts := make([]discordgo.SelectMenuOption, 0, min(len(d.ActiveGames), 24)+1)
			for _, g := range d.ActiveGames {
				if len(gameOpts) >= 24 {
					break
				}
				selected := !d.CreatingNewGame && d.ActiveGame != nil && d.ActiveGame.ID == g.ID
				gameOpts = append(gameOpts, discordgo.SelectMenuOption{
					Label:       truncate(displayGameName(&g), 100),
					Value:       strconv.FormatInt(g.ID, 10),
					Description: fmt.Sprintf("Active game #%d", g.ID),
					Default:     selected,
					Emoji:       &discordgo.ComponentEmoji{Name: "👥"},
				})
			}
			gameOpts = append(gameOpts, discordgo.SelectMenuOption{
				Label:       "Start a New Team Game",
				Value:       "new",
				Description: "Create another category with its own teams & scoreboard",
				Default:     d.CreatingNewGame || d.ActiveGame == nil,
				Emoji:       &discordgo.ComponentEmoji{Name: "➕"},
			})
			rows = append(rows, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizTeamSelectID),
						Placeholder: "Pick which active game to post to (or start new)...",
						Options:     gameOpts,
					},
				},
			})
		}

		if d.ActiveGame != nil && !d.CreatingNewGame {
			rows = append(rows, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    "Use This Game",
						Style:    discordgo.SuccessButton,
						CustomID: d.id(wizBackID),
						Emoji:    &discordgo.ComponentEmoji{Name: "✅"},
					},
					discordgo.Button{
						Label:    "Switch to Individual",
						Style:    discordgo.SecondaryButton,
						CustomID: d.id(wizTeamIndividualID),
					},
					discordgo.Button{
						Label:    "End This Game",
						Style:    discordgo.DangerButton,
						CustomID: d.id(wizTeamEndID),
						Emoji:    &discordgo.ComponentEmoji{Name: "🏁"},
					},
				},
			})
			return rows
		}

		if len(d.PendingTeam) > 0 {
			var remOpts []discordgo.SelectMenuOption
			for idx, t := range d.PendingTeam {
				remOpts = append(remOpts, discordgo.SelectMenuOption{
					Label: truncate(t.Name, 100),
					Value: strconv.Itoa(idx),
					Emoji: parseComponentEmoji(t.Emoji),
				})
			}
			rows = append(rows, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.SelectMenu{
						MenuType:    discordgo.StringSelectMenu,
						CustomID:    d.id(wizTeamRemoveID),
						Placeholder: "Remove a team...",
						Options:     remOpts,
					},
				},
			})
		}
		rows = append(rows, discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "Game Name",
					Style:    discordgo.SecondaryButton,
					CustomID: d.id(wizTeamNameID),
					Emoji:    &discordgo.ComponentEmoji{Name: "🏷️"},
				},
				discordgo.Button{
					Label:    "Add Team",
					Style:    discordgo.SecondaryButton,
					CustomID: d.id(wizTeamAddID),
					Emoji:    &discordgo.ComponentEmoji{Name: "➕"},
					Disabled: len(d.PendingTeam) >= maxTeams,
				},
				discordgo.Button{
					Label:    "Open Team Lobby",
					Style:    discordgo.SuccessButton,
					CustomID: d.id(wizTeamLaunchID),
					Emoji:    &discordgo.ComponentEmoji{Name: "📢"},
					Disabled: len(d.PendingTeam) < 2,
				},
				discordgo.Button{
					Label:    "Switch to Individual",
					Style:    discordgo.SecondaryButton,
					CustomID: d.id(wizTeamIndividualID),
				},
			},
		})
		return rows

	default: // pageMain
		// Row 1: Content editing buttons.
		lastFirstBatch := optionLetter(min(5, d.OptionCount))
		row1Btns := []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Title & Question",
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
				Emoji:   parseComponentEmoji(opt.Emoji),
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
		modeLabel := "Mode: Individual"
		modeStyle := discordgo.SecondaryButton
		if d.TeamMode {
			modeLabel = "Mode: Teams"
			modeStyle = discordgo.PrimaryButton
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
					},
					discordgo.Button{
						Label:    "Post Round",
						Style:    discordgo.SuccessButton,
						CustomID: d.id(wizPostID),
						Emoji:    &discordgo.ComponentEmoji{Name: "🚀"},
					},
					discordgo.Button{
						Label:    "Cancel",
						Style:    discordgo.DangerButton,
						CustomID: d.id(wizCancelID),
					},
				},
			},
		}
	}
}

func (m *Module) updateWizardMessage(s *discordgo.Session, i *discordgo.InteractionCreate, d *triviaDraft) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{m.renderWizardEmbed(d)},
			Components: m.renderWizardComponents(d),
		},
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

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done {
		m.respondEphemeral(s, i, "This trivia setup is already finished.")
		return
	}
	d.Notice = ""

	switch base {
	case wizCancelID:
		m.dropDraft(d)
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseUpdateMessage,
			Data: &discordgo.InteractionResponseData{
				Content:    "❌ Trivia setup cancelled.",
				Embeds:     []*discordgo.MessageEmbed{},
				Components: []discordgo.MessageComponent{},
			},
		})
		return

	case wizBackID:
		d.Page = pageMain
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
		if games, err := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); err == nil {
			d.ActiveGames = games
		}
		if !d.TeamMode {
			d.TeamMode = true
			if len(d.ActiveGames) == 1 {
				g := d.ActiveGames[0]
				d.ActiveGame = &g
				d.CreatingNewGame = false
				m.updateWizardMessage(s, i, d)
				return
			}
			if len(d.ActiveGames) > 1 {
				if d.ActiveGame == nil {
					g := d.ActiveGames[0]
					d.ActiveGame = &g
				}
				d.CreatingNewGame = false
			} else {
				d.ActiveGame = nil
				d.CreatingNewGame = true
			}
			d.Page = pageTeams
			m.updateWizardMessage(s, i, d)
			return
		}
		// Already in Team Mode: open Team Games page to switch games, start a new one, end one, or switch to Individual.
		d.CreatingNewGame = len(d.ActiveGames) == 0
		if d.ActiveGame == nil && len(d.ActiveGames) > 0 {
			g := d.ActiveGames[0]
			d.ActiveGame = &g
		}
		d.Page = pageTeams
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamSelectID:
		vals := i.MessageComponentData().Values
		if len(vals) > 0 {
			if vals[0] == "new" {
				d.CreatingNewGame = true
				d.GameName = ""
			} else if gid, err := strconv.ParseInt(vals[0], 10, 64); err == nil {
				for idx := range d.ActiveGames {
					if d.ActiveGames[idx].ID == gid {
						g := d.ActiveGames[idx]
						d.ActiveGame = &g
						d.TeamMode = true
						d.CreatingNewGame = false
						break
					}
				}
			}
		}
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamIndividualID:
		d.TeamMode = false
		d.CreatingNewGame = false
		d.Page = pageMain
		m.updateWizardMessage(s, i, d)
		return

	case wizTeamEndID:
		if d.ActiveGame == nil {
			d.Notice = "⚠️ You don't have an active team game selected."
			m.updateWizardMessage(s, i, d)
			return
		}
		endedName := displayGameName(d.ActiveGame)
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
			d.TeamMode = true
			d.CreatingNewGame = false
		} else {
			d.ActiveGame = nil
			d.TeamMode = false
			d.CreatingNewGame = false
			d.Page = pageMain
		}
		d.Notice = fmt.Sprintf("🏁 Ended **%s** and cleared teams!", endedName)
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
				Title:    "Title, Question & Photo",
				Components: []discordgo.MessageComponent{
					discordgo.ActionsRow{
						Components: []discordgo.MessageComponent{
							discordgo.TextInput{
								CustomID:    "title",
								Label:       "Game / Trivia Title (optional)",
								Style:       discordgo.TextInputShort,
								Placeholder: "e.g. Pokemon Trivia, Movie Night",
								Value:       d.Title,
								Required:    boolPtr(false),
								MaxLength:   60,
							},
						},
					},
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
		if len(d.PendingTeam) < 2 {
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
		round, err := m.postTriviaRound(s, d)
		if err != nil {
			if errors.Is(err, database.ErrTriviaGameEnded) || errors.Is(err, database.ErrTriviaGameNotFound) {
				d.ActiveGame = nil
				d.TeamMode = false
				if games, gErr := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); gErr == nil {
					d.ActiveGames = games
				}
				d.Notice = "⚠️ The selected team game has already ended. Pick another active game under **Team Trivia**, start a new one, or reopen `/trivia`."
			} else {
				d.Notice = fmt.Sprintf("❌ Failed to post trivia round: %v", err)
			}
			m.updateWizardMessage(s, i, d)
			return
		}
		m.dropDraft(d)
		m.registerHostTracker(round.ID, i.Interaction)
		initialRes := &database.TriviaRoundResults{
			Round:            round,
			TotalVoters:      0,
			OptionVoteCounts: make(map[int64]int),
			OptionVoters:     make(map[int64][]string),
		}
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseUpdateMessage,
			Data: &discordgo.InteractionResponseData{
				Content:    "🚀 Trivia round posted! Live votes will update right here (only visible to you).",
				Embeds:     []*discordgo.MessageEmbed{renderHostTrackerEmbed(initialRes)},
				Components: renderHostTrackerComponents(round),
			},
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

	switch base {
	case wizModalQID:
		title := strings.TrimSpace(modalField(i, "title"))
		q := strings.TrimSpace(modalField(i, "question"))
		photo := strings.TrimSpace(modalField(i, "photo_url"))
		if !validImageURL(photo) {
			d.Notice = "⚠️ Photo URL must start with http:// or https://."
		} else {
			d.Title = title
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
		title = "Name & Open Team Lobby"
	}
	prefill := strings.TrimSpace(d.GameName)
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
	for _, t := range d.PendingTeam {
		dbTeams = append(dbTeams, database.TriviaTeam{Name: t.Name, Emoji: t.Emoji})
	}
	gameName := strings.TrimSpace(d.GameName)
	game, createdTeams, err := m.db.CreateTriviaGame(d.GuildID, d.ChannelID, d.CreatorID, gameName, dbTeams)
	if err != nil {
		d.Notice = fmt.Sprintf("❌ Failed to start team game: %v", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	msg, err := s.ChannelMessageSendComplex(d.ChannelID, &discordgo.MessageSend{
		Embeds:     []*discordgo.MessageEmbed{renderTeamLobbyEmbed(game, createdTeams)},
		Components: renderTeamLobbyComponents(game, createdTeams),
	})
	if err != nil {
		_, _ = m.db.EndTriviaGame(game.ID, m.now())
		_ = m.db.MarkTriviaGameEndedAnnouncementSent(game.ID)
		d.Notice = fmt.Sprintf("❌ Failed to post team lobby: %v", err)
		m.updateWizardMessage(s, i, d)
		return
	}
	if msg != nil {
		_ = m.db.SetTriviaGameLobbyMessageID(game.ID, msg.ID)
		game.LobbyMessageID = msg.ID
	}
	d.ActiveGame = game
	if games, gErr := m.db.ListActiveTriviaGamesByCreator(d.ChannelID, d.CreatorID); gErr == nil {
		d.ActiveGames = games
	}
	d.CreatingNewGame = false
	d.GameName = ""
	d.TeamMode = true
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
