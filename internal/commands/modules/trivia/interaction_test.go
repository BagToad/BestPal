package trivia

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type triviaTestComponent struct {
	Type       int                          `json:"type"`
	Label      string                       `json:"label"`
	CustomID   string                       `json:"custom_id"`
	Disabled   bool                         `json:"disabled"`
	Options    []discordgo.SelectMenuOption `json:"options"`
	Components []triviaTestComponent        `json:"components"`
}

type triviaTestPayload struct {
	Title           string                            `json:"title"`
	Content         string                            `json:"content"`
	Embeds          []*discordgo.MessageEmbed         `json:"embeds"`
	Components      []triviaTestComponent             `json:"components"`
	AllowedMentions *discordgo.MessageAllowedMentions `json:"allowed_mentions"`
	Flags           discordgo.MessageFlags            `json:"flags"`
	Nonce           string                            `json:"nonce"`
	EnforceNonce    bool                              `json:"enforce_nonce"`
}

type triviaTestRequest struct {
	method, path, body string
}

type triviaTestHTTP struct {
	mu              sync.Mutex
	requests        []triviaTestRequest
	messages        []triviaTestPayload
	failQuestion    bool
	failReveal      bool
	failPin         bool
	failRead        bool
	onQuestion      func()
	invalidEmoji    string
	invalidImage    string
	rejectedAssets  int
	failEndPage     bool
	endPageAttempts int
	acknowledgments chan discordgo.InteractionResponseType
	missingMessages map[string]bool
}

func (h *triviaTestHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	var raw []byte
	if r.Body != nil {
		var err error
		raw, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, triviaTestRequest{r.Method, r.URL.Path, string(raw)})
	status, body := 200, `{"id":"reply"}`
	switch {
	case h.missingMessages[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]:
		status, body = 404, `{"code":10008,"message":"Unknown Message"}`
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/channels/2/messages/"):
		if h.failRead {
			h.failRead = false
			status, body = 403, `{"code":50013,"message":"Missing permissions"}`
		}
	case (h.invalidEmoji != "" && strings.Contains(string(raw), `"id":"`+h.invalidEmoji+`"`)) ||
		(h.invalidImage != "" && strings.Contains(string(raw), `"url":"`+h.invalidImage+`"`)):
		h.rejectedAssets++
		status, body = 400, `{"code":50035,"message":"Invalid emoji or image"}`
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/channels/2/messages"):
		var payload triviaTestPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		endPage := len(payload.Embeds) > 0 && strings.HasPrefix(payload.Embeds[0].Title, "🏆 Trivia Ended:")
		if endPage {
			h.endPageAttempts++
		}
		switch {
		case utf8.RuneCountInString(payload.Content) > 2000:
			status, body = 400, `{"code":50035,"message":"Message content exceeds 2000 characters"}`
		case h.failQuestion && strings.HasPrefix(payload.Nonce, "tq-"):
			h.failQuestion = false
			status, body = 403, `{"code":50013,"message":"Missing permissions"}`
		case h.failEndPage && endPage && h.endPageAttempts == 2:
			h.failEndPage = false
			status, body = 400, `{"code":50035,"message":"Injected leaderboard failure"}`
		case h.failReveal && strings.Contains(payload.Content, "Trivia Round Ended"):
			h.failReveal = false
			status, body = 400, `{"code":50035,"message":"Injected reveal failure"}`
		default:
			h.messages = append(h.messages, payload)
			if h.onQuestion != nil && strings.HasPrefix(payload.Nonce, "tq-") {
				h.onQuestion()
			}
			body = fmt.Sprintf(`{"id":"%d","channel_id":"2"}`, 100+len(h.messages))
		}
	case strings.Contains(r.URL.Path, "/pins/"):
		status, body = 204, ""
		if h.failPin && r.Method == http.MethodPut {
			h.failPin = false
			status, body = 403, `{"code":50013,"message":"Missing permissions"}`
		}
	case strings.Contains(r.URL.Path, "/interactions/") && r.Method == http.MethodPost:
		if h.acknowledgments != nil {
			var acknowledgment struct {
				Type discordgo.InteractionResponseType `json:"type"`
			}
			if err := json.Unmarshal(raw, &acknowledgment); err != nil {
				return nil, err
			}
			select {
			case h.acknowledgments <- acknowledgment.Type:
			default:
			}
		}
		body = "{}"
	case r.Method == http.MethodPatch:
	case r.Method == http.MethodDelete:
		status, body = 204, ""
	default:
		return nil, fmt.Errorf("unexpected trivia request: %s %s", r.Method, r.URL.Path)
	}
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r,
		Header: http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func newTriviaInteractionTest(t *testing.T) (*Module, *discordgo.Session, *triviaTestHTTP) {
	t.Helper()
	db, err := database.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	m := New(&types.Dependencies{DB: db})
	s, err := discordgo.New("Bot test")
	require.NoError(t, err)
	h := &triviaTestHTTP{}
	s.Client = &http.Client{Transport: h}
	return m, s, h
}

func triviaComponent(userID, customID string, values ...string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: "1000", AppID: "9", Token: "test-token", GuildID: "1", ChannelID: "2",
		Type:   discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{User: &discordgo.User{ID: userID}},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID, Values: values},
	}}
}

func triviaCommand(userID, name string) *discordgo.InteractionCreate {
	i := triviaComponent(userID, "")
	i.Type = discordgo.InteractionApplicationCommand
	i.Data = discordgo.ApplicationCommandInteractionData{Name: name}
	return i
}

func (h *triviaTestHTTP) reply(t *testing.T) triviaTestPayload {
	t.Helper()
	for idx := len(h.requests) - 1; idx >= 0; idx-- {
		request := h.requests[idx]
		if strings.Contains(request.path, "/interactions/") {
			var envelope struct {
				Data triviaTestPayload `json:"data"`
			}
			require.NoError(t, json.Unmarshal([]byte(request.body), &envelope))
			return envelope.Data
		}
		if strings.Contains(request.path, "/webhooks/") && request.method == http.MethodPatch {
			var payload triviaTestPayload
			require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
			return payload
		}
	}
	t.Fatal("no interaction response")
	return triviaTestPayload{}
}

func (h *triviaTestHTTP) acknowledgment(t *testing.T) (discordgo.InteractionResponseType, triviaTestPayload) {
	t.Helper()
	for idx := len(h.requests) - 1; idx >= 0; idx-- {
		if strings.Contains(h.requests[idx].path, "/interactions/") {
			var envelope struct {
				Type discordgo.InteractionResponseType `json:"type"`
				Data triviaTestPayload                 `json:"data"`
			}
			require.NoError(t, json.Unmarshal([]byte(h.requests[idx].body), &envelope))
			return envelope.Type, envelope.Data
		}
	}
	t.Fatal("no interaction acknowledgement")
	return 0, triviaTestPayload{}
}

func testTriviaDraft(m *Module, game *database.TriviaGame, question string) *triviaDraft {
	d := m.newDraft(game.GuildID, game.ChannelID, game.CreatorID)
	d.ActiveGame, d.TeamMode = game, game.TeamMode
	d.Question, d.OptionCount, d.DurationKey = question, 2, "12h"
	d.Options[0] = optionDraft{Label: "Right", IsCorrect: true}
	d.Options[1] = optionDraft{Label: "Wrong"}
	return d
}

func TestTriviaWizardLaunchSelectionAndEndDropdown(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	m.handleTriviaCommand(s, triviaCommand("3", "trivia"))
	d := m.getDraft("1", "2", "3", "")
	require.NotNil(t, d)
	m.HandleComponent(s, triviaComponent("3", d.id(wizTeamLaunchID)))
	require.Equal(t, "Name & Open Game Lobby", h.reply(t).Title)
	i := triviaComponent("3", "")
	i.Type = discordgo.InteractionModalSubmit
	i.Data = discordgo.ModalSubmitInteractionData{
		CustomID: wizModalTeamNameID + ":launch:" + d.token,
		Components: []discordgo.MessageComponent{&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			&discordgo.TextInput{CustomID: "game_name", Value: "Solo Quiz"},
		}}},
	}
	m.HandleModalSubmit(s, i)
	require.NotNil(t, d.ActiveGame)
	solo := *d.ActiveGame
	require.False(t, solo.TeamMode)
	require.NotEmpty(t, solo.LobbyMessageID)
	m.HandleComponent(s, triviaComponent("4", fmt.Sprintf("trivia:game:join:%d", solo.ID)))
	players, err := m.db.GetTriviaPlayers(solo.ID)
	require.NoError(t, err)
	require.Equal(t, []database.TriviaPlayer{{UserID: "4"}}, players)

	team, _, err := m.db.CreateTriviaGame("1", "2", "3", "Team Quiz", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	m.handleTriviaCommand(s, triviaCommand("3", "trivia"))
	d = m.getDraft("1", "2", "3", "")
	require.Nil(t, d.ActiveGame, "the host must explicitly select which active game")
	reply := h.reply(t)
	require.Equal(t, discordgo.MessageFlagsEphemeral, reply.Flags)
	require.Len(t, reply.Components[0].Components[0].Options, 3)
	m.HandleComponent(s, triviaComponent("3", d.id(wizTeamSelectID), strconv.FormatInt(team.ID, 10)))
	require.Equal(t, team.ID, d.ActiveGame.ID)
	require.Equal(t, pageMain, d.Page)
	require.Len(t, h.reply(t).Components, 5)
	var durations []string
	for _, row := range h.reply(t).Components {
		require.LessOrEqual(t, len(row.Components), 5)
		for _, component := range row.Components {
			if strings.HasPrefix(component.CustomID, wizDurationID) {
				for _, option := range component.Options {
					durations = append(durations, option.Value)
				}
			}
		}
	}
	require.Contains(t, durations, "12h")
	m.handleTriviaEndCommand(s, triviaCommand("3", "trivia-end"))
	require.Contains(t, h.reply(t).Components[0].Components[0].CustomID, "trivia:game:endpick")
	active, err := m.db.ListActiveTriviaGamesByCreator("2", "3")
	require.NoError(t, err)
	require.Len(t, active, 2, "opening the end command must not end a game")
	m.HandleComponent(s, triviaComponent("4", "trivia:game:endpick:", strconv.FormatInt(team.ID, 10)))
	require.Contains(t, h.reply(t).Content, "Only")
	m.HandleComponent(s, triviaComponent("3", "trivia:game:endpick:", strconv.FormatInt(team.ID, 10)))
	active, err = m.db.ListActiveTriviaGamesByCreator("2", "3")
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Equal(t, solo.ID, active[0].ID)
}

func TestTriviaTeamManagementAndOutsiderVoting(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, teams, err := m.db.CreateTriviaGame("1", "2", "3", "Teams", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	game.LobbyMessageID = "10"
	round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Question"))
	require.NoError(t, err)
	vote := fmt.Sprintf("trivia:vote:%d:%d", round.ID, round.Options[0].ID)
	m.HandleComponent(s, triviaComponent("7", fmt.Sprintf("trivia:team:join:%d:%d", game.ID, teams[1].ID)))
	require.Contains(t, h.reply(t).Content, "You joined **Blue**")
	m.HandleComponent(s, triviaComponent("8", vote))
	require.Contains(t, h.reply(t).Content, "https://discord.com/channels/1/2/10")
	m.HandleComponent(s, triviaComponent("8", fmt.Sprintf("trivia:game:enrollment:%d", game.ID)))
	require.Contains(t, h.reply(t).Content, "Only")
	stored, err := m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.False(t, stored.EnrollmentClosed)
	m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:enrollment:%d", game.ID)))
	stored, err = m.db.GetTriviaGame(game.ID)
	require.NoError(t, err)
	require.True(t, stored.EnrollmentClosed)
	for _, component := range renderTeamLobbyComponents(stored, teams)[0].(discordgo.ActionsRow).Components {
		require.True(t, component.(discordgo.Button).Disabled)
	}
	m.HandleComponent(s, triviaComponent("8", vote))
	require.Contains(t, h.reply(t).Content, "enrollment is closed")
	count, err := m.db.CountTriviaVoters(round.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:manage:%d", game.ID)))
	require.Equal(t, int(discordgo.UserSelectMenu), h.reply(t).Components[0].Components[0].Type)
	m.HandleComponent(s, triviaComponent("3", fmt.Sprintf("trivia:game:member:%d", game.ID), "8"))
	moveID := h.reply(t).Components[1].Components[0].CustomID
	m.HandleComponent(s, triviaComponent("3", moveID, strconv.FormatInt(teams[0].ID, 10)))
	m.HandleComponent(s, triviaComponent("8", vote))
	result, err := m.db.GetTriviaRoundResults(round.ID)
	require.NoError(t, err)
	require.Contains(t, renderHostTrackerEmbed(result).Description, "**Red:** 1/1 team members have voted")
	m.HandleComponent(s, triviaComponent("3", moveID, strconv.FormatInt(teams[1].ID, 10)))
	result, err = m.db.CloseTriviaRound(round.ID, time.Now())
	require.NoError(t, err)
	require.Zero(t, result.TeamPointsAdded[teams[0].ID])
	require.Equal(t, 1, result.TeamPointsAdded[teams[1].ID])
}

func TestTriviaQueueNotificationsPinsAndGameEnd(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Solo", nil)
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	game.LobbyMessageID = "10"
	m.syncGamePin(s, game)
	first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
	require.NoError(t, err)
	m.HandleComponent(s, triviaComponent("4", fmt.Sprintf("trivia:vote:%d:%d", first.ID, first.Options[0].ID)))
	second, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Second"))
	require.NoError(t, err)
	third, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Third"))
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusQueued, second.Status)
	require.Nil(t, second.EndsAt)
	require.NoError(t, m.finalizeRound(s, first.ID))
	second, err = m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, second.Status)
	require.NotEmpty(t, second.MessageID)
	require.WithinDuration(t, m.now().Add(12*time.Hour), *second.EndsAt, 2*time.Second)
	questionCount, hostPings, notifications := 0, 0, 0
	for _, message := range h.messages {
		if strings.HasPrefix(message.Nonce, "tq-") {
			questionCount++
			require.True(t, message.EnforceNonce)
		}
		if strings.Contains(message.Content, "Trivia Round Ended") {
			require.Contains(t, message.AllowedMentions.Users, "3")
			hostPings++
		}
		require.False(t, strings.HasPrefix(message.Nonce, "tn-"), "question notifications must not use a separate message")
		if message.Nonce == fmt.Sprintf("tq-%x", second.ID) {
			notifications++
			require.Equal(t, []string{"4"}, message.AllowedMentions.Users)
			require.Equal(t, "<@4>", message.Content)
			require.Contains(t, message.Embeds[0].Description, "Second")
		}
	}
	require.Equal(t, 2, questionCount)
	require.Equal(t, 1, hostPings)
	require.Equal(t, 1, notifications)
	_, err = m.endTeamGameAndAnnounce(s, game)
	require.NoError(t, err)
	cancelled, err := m.db.GetTriviaRound(third.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusCancelled, cancelled.Status)
	m.service.Session = s
	require.NoError(t, m.service.sweepExpiredRounds())
	var pinActions []string
	for _, request := range h.requests {
		if strings.Contains(request.path, "/pins/") {
			pinActions = append(pinActions, request.method+" "+request.path[strings.Index(request.path, "/pins/"):])
		}
	}
	require.Contains(t, pinActions, "PUT /pins/10")
	require.Contains(t, pinActions, "PUT /pins/"+first.MessageID)
	require.Contains(t, pinActions, "DELETE /pins/"+first.MessageID)
	require.Contains(t, pinActions, "PUT /pins/"+second.MessageID)
	require.Contains(t, pinActions, "DELETE /pins/"+second.MessageID)
	require.Contains(t, pinActions, "DELETE /pins/10")
	pending, err := m.db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestTriviaDeliveryRetriesPreserveTeamTieAndQueue(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, teams, err := m.db.CreateTriviaGame("1", "2", "3", "Teams", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, m.db.JoinTriviaTeam(game.ID, teams[0].ID, "4"))
	require.NoError(t, m.db.JoinTriviaTeam(game.ID, teams[0].ID, "5"))
	first, err := m.postTriviaRound(s, testTriviaDraft(m, game, "First"))
	require.NoError(t, err)
	_, err = m.db.RecordTriviaVote(first.ID, "4", []int64{first.Options[0].ID}, true)
	require.NoError(t, err)
	_, err = m.db.RecordTriviaVote(first.ID, "5", []int64{first.Options[1].ID}, false)
	require.NoError(t, err)
	second, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Second"))
	require.NoError(t, err)
	h.failReveal = true
	require.Error(t, m.finalizeRound(s, first.ID))
	closed, err := m.db.GetTriviaRoundResults(first.ID)
	require.NoError(t, err)
	require.True(t, closed.TeamResults[0].Tied)
	queued, err := m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusQueued, queued.Status)
	restarted := New(&types.Dependencies{DB: m.db})
	restarted.service.Session = s
	require.NoError(t, restarted.service.sweepExpiredRounds())
	reloaded, err := m.db.GetTriviaRoundResults(first.ID)
	require.NoError(t, err)
	require.Equal(t, closed.TeamResults, reloaded.TeamResults)
	require.True(t, reloaded.Round.AnnouncementSent)
	queued, err = m.db.GetTriviaRound(second.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusOpen, queued.Status)
	var revealed string
	for _, message := range h.messages {
		revealed += message.Content
	}
	require.Contains(t, revealed, "tied vote; randomly selected")
	require.NoError(t, restarted.service.sweepExpiredRounds())
	count := 0
	for _, message := range h.messages {
		if message.Nonce == fmt.Sprintf("tq-%x", second.ID) {
			count++
		}
	}
	require.Equal(t, 1, count)
}

func TestTriviaPendingQuestionAndPinRetry(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Solo", nil)
	require.NoError(t, err)
	h.failQuestion = true
	round, err := m.postTriviaRound(s, testTriviaDraft(m, game, "Saved question"))
	require.Error(t, err)
	require.NotNil(t, round, "a saved question must not be submitted a second time")
	stored, err := m.db.GetTriviaRound(round.ID)
	require.NoError(t, err)
	require.Equal(t, database.TriviaRoundStatusPosting, stored.Status)
	require.Nil(t, stored.EndsAt)
	h.failPin = true
	restarted := New(&types.Dependencies{DB: m.db})
	require.NoError(t, restarted.sweepQueuedRounds(s))
	pending, err := m.db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, restarted.sweepTriviaPins(s))
	pending, err = m.db.ListPendingTriviaPins()
	require.NoError(t, err)
	require.Empty(t, pending)
	var nonces []string
	for _, request := range h.requests {
		if request.method == "POST" && strings.HasSuffix(request.path, "/channels/2/messages") {
			var payload triviaTestPayload
			require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
			if strings.HasPrefix(payload.Nonce, "tq-") {
				nonces = append(nonces, payload.Nonce)
			}
		}
	}
	require.Equal(t, []string{fmt.Sprintf("tq-%x", round.ID), fmt.Sprintf("tq-%x", round.ID)}, nonces)
}

func TestTriviaHostLeaderboardPreviewAndPost(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Solo", nil)
	require.NoError(t, err)
	round, err := m.db.CreateTriviaRound(&database.TriviaRound{
		GuildID: "1", ChannelID: "2", CreatorID: "3", GameID: &game.ID, Question: "Question",
	}, []database.TriviaOption{{Label: "Right", IsCorrect: true}, {Label: "Wrong"}})
	require.NoError(t, err)
	_, err = m.db.RecordTriviaVote(round.ID, "4", []int64{round.Options[0].ID}, true)
	require.NoError(t, err)
	_, err = m.db.CloseTriviaRound(round.ID, time.Now())
	require.NoError(t, err)
	m.handleTriviaLeaderboardCommand(s, triviaCommand("3", "trivia-leaderboard"))
	require.Contains(t, h.reply(t).Components[0].Components[0].CustomID, "leaderboardpick")
	m.HandleComponent(s, triviaComponent("3", "trivia:game:leaderboardpick:", strconv.FormatInt(game.ID, 10)))
	reply := h.reply(t)
	ackType, ack := h.acknowledgment(t)
	require.Equal(t, discordgo.InteractionResponseDeferredChannelMessageWithSource, ackType)
	require.Equal(t, discordgo.MessageFlagsEphemeral, ack.Flags)
	require.Contains(t, reply.Embeds[0].Description, "<@4>: **1** pts")
	postID := reply.Components[0].Components[0].CustomID
	m.HandleComponent(s, triviaComponent("8", postID))
	require.Empty(t, h.messages)
	m.HandleComponent(s, triviaComponent("3", postID))
	require.Len(t, h.messages, 1)
	require.Contains(t, h.messages[0].Embeds[0].Description, "<@4>: **1** pts")
	require.Empty(t, h.messages[0].AllowedMentions.Parse)
	require.Empty(t, h.messages[0].AllowedMentions.Users)
	_, err = m.db.EndTriviaGame(game.ID, time.Now())
	require.NoError(t, err)
	m.HandleComponent(s, triviaComponent("3", postID))
	require.Contains(t, h.reply(t).Content, "game has ended")
	require.Len(t, h.messages, 1)
}

func TestTriviaLegacyLeaderboardsAndGamePickers(t *testing.T) {
	players := make([]database.TriviaPlayer, 235)
	for idx := range players {
		players[idx] = database.TriviaPlayer{UserID: fmt.Sprintf("100000000000000%03d", idx), Score: 235 - idx}
	}
	var leaderboard string
	embeds := buildLeaderboardEmbeds(&database.TriviaGame{Name: "Quiz"}, nil, players)
	require.Greater(t, len(embeds), 1)
	for _, embed := range embeds {
		require.LessOrEqual(t, utf8.RuneCountInString(embed.Description), 4096)
		leaderboard += embed.Description
	}
	require.Contains(t, leaderboard, players[234].UserID)

	games := make([]database.TriviaGame, 60)
	for idx := range games {
		games[idx] = database.TriviaGame{ID: int64(idx + 1), Name: fmt.Sprintf("Quiz %d", idx)}
	}
	for _, includeNew := range []bool{false, true} {
		var found []string
		for page := 0; ; page++ {
			options := gamePickerOptions(games, page, includeNew)
			require.LessOrEqual(t, len(options), 25)
			more := false
			for _, option := range options {
				if strings.HasPrefix(option.Value, "page:") {
					more = more || option.Value == fmt.Sprintf("page:%d", page+1)
				} else if option.Value != "new" {
					found = append(found, option.Value)
				}
			}
			if !more {
				break
			}
		}
		require.Len(t, found, len(games))
		require.Len(t, slices.Compact(slices.Sorted(slices.Values(found))), len(games))
	}
}

func TestTriviaDeadlineStartsWhenDiscordPosts(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	m.nowFn = func() time.Time { return now }
	h.onQuestion = func() { now = now.Add(2 * time.Minute) }
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Delayed", nil)
	require.NoError(t, err)
	draft := testTriviaDraft(m, game, "Delayed question")
	draft.DurationKey = "1m"
	round, err := m.postTriviaRound(s, draft)
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Minute), *round.EndsAt)
	var deadlineUpdate string
	for _, request := range h.requests {
		if request.method == http.MethodPatch && strings.Contains(request.path, "/channels/2/messages/") {
			deadlineUpdate = request.body
		}
	}
	require.Contains(t, deadlineUpdate, strconv.FormatInt(round.EndsAt.Unix(), 10))
	expired, err := m.db.ListExpiredTriviaRoundIDs(now)
	require.NoError(t, err)
	require.Empty(t, expired, "time waiting on Discord must not use up the question's duration")
}

func TestTriviaTeamTieResultsFitAllTeams(t *testing.T) {
	round := &database.TriviaRound{GameName: "Teams", Question: strings.Repeat("Q", 500), MultiSelect: true}
	for idx := range 10 {
		round.Options = append(round.Options, database.TriviaOption{
			ID: int64(idx + 1), Position: idx + 1, Label: strings.Repeat("A", 100), IsCorrect: true,
		})
	}
	result := &database.TriviaRoundResults{Round: round, TotalVoters: 20}
	for idx := range 10 {
		result.TeamResults = append(result.TeamResults, database.TriviaTeamResult{
			TeamID: int64(idx + 1), Name: fmt.Sprintf("Team %d %s", idx, strings.Repeat("x", 33)),
			OptionIDs: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, Tied: true, IsCorrect: true, VoterCount: 2, MemberCount: 4,
		})
	}
	embed := renderClosedRoundEmbeds(result)[0]
	require.Len(t, embed.Fields, 10)
	total := utf8.RuneCountInString(embed.Title + embed.Author.Name + embed.Description + embed.Footer.Text)
	for _, field := range embed.Fields {
		require.Contains(t, field.Value, "tied vote; randomly selected")
		require.LessOrEqual(t, utf8.RuneCountInString(field.Value), 1024)
		total += utf8.RuneCountInString(field.Name + field.Value)
	}
	require.LessOrEqual(t, total, 6000)
	host := renderHostTrackerEmbed(result)
	for _, team := range result.TeamResults {
		require.Contains(t, host.Description, team.Name+":** 2/4 team members have voted")
	}
	var messages string
	for _, message := range teamAnswerMessages(result) {
		require.LessOrEqual(t, len(message.Content), maxDiscordMessageLen)
		messages += message.Content
	}
	for _, team := range result.TeamResults {
		require.Contains(t, messages, team.Name)
	}
}

func TestTriviaExistingPanelsGainCurrentControls(t *testing.T) {
	m, s, h := newTriviaInteractionTest(t)
	game, _, err := m.db.CreateTriviaGame("1", "2", "3", "Existing", []database.TriviaTeam{{Name: "Red"}, {Name: "Blue"}})
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaGameLobbyMessageID(game.ID, "10"))
	round, err := m.db.CreateTriviaRound(&database.TriviaRound{
		GuildID: "1", ChannelID: "2", CreatorID: "3", GameID: &game.ID, Question: "Existing question",
	}, []database.TriviaOption{{Label: "Right", IsCorrect: true}, {Label: "Wrong"}})
	require.NoError(t, err)
	require.NoError(t, m.db.SetTriviaRoundMessageID(round.ID, "11"))
	_, err = m.db.SQLDB().Exec(`UPDATE trivia_rounds SET pin_pending = 1 WHERE id = ?`, round.ID)
	require.NoError(t, err)
	require.NoError(t, m.sweepTriviaPins(s))
	var controls []string
	refreshedQuestion := false
	for _, request := range h.requests {
		if request.method != http.MethodPatch {
			continue
		}
		var payload triviaTestPayload
		require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
		if strings.HasSuffix(request.path, "/messages/10") {
			for _, row := range payload.Components {
				for _, component := range row.Components {
					controls = append(controls, component.CustomID)
				}
			}
		}
		if strings.HasSuffix(request.path, "/messages/11") {
			refreshedQuestion = true
			require.Equal(t, "🧠 Existing", payload.Embeds[0].Author.Name)
			require.Empty(t, payload.Embeds[0].Title)
			require.Contains(t, payload.Embeds[0].Footer.Text, "Ties are randomly resolved")
			require.NotEmpty(t, payload.Components)
		}
	}
	require.Contains(t, controls, fmt.Sprintf("trivia:game:enrollment:%d", game.ID))
	require.Contains(t, controls, fmt.Sprintf("trivia:game:manage:%d", game.ID))
	require.Contains(t, controls, fmt.Sprintf("trivia:game:leaderboard:%d", game.ID))
	require.True(t, refreshedQuestion)
	requests := len(h.requests)
	require.NoError(t, m.sweepTriviaPins(s))
	require.Len(t, h.requests, requests, "successfully refreshed panels should not be edited every sweep")
}
