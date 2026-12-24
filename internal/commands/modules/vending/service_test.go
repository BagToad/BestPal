package vending

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/require"
)

func TestRestorePanelsUpdatesOnlyThePublicTitleOnce(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	panel := `{"embeds":[{"title":"Lilly's Pad","description":"Restock soon","image":{"url":"attachment://machine.png"}}]}`
	edits := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/channels/3/messages/5"):
			return jsonResponse(`{"embeds":[{"title":"Manual restock"}]}`), nil
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			return jsonResponse(panel), nil
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			edits++
			panel = string(body)
			return jsonResponse(panel), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	require.NoError(t, m.restorePanels())
	require.NoError(t, m.restorePanels())
	require.Equal(t, 1, edits)
	var edit discordgo.MessageEdit
	require.NoError(t, json.Unmarshal([]byte(panel), &edit))
	require.Nil(t, edit.Attachments)
	require.Nil(t, edit.Components)
	require.NotNil(t, edit.Embeds)
	require.Len(t, *edit.Embeds, 1)
	embed := (*edit.Embeds)[0]
	require.Equal(t, "🐸", embed.Title)
	require.Equal(t, "Restock soon", embed.Description)
	require.Equal(t, &discordgo.MessageEmbedImage{URL: "attachment://machine.png"}, embed.Image)
}

func TestFridayRestockNeedsAdminApproval(t *testing.T) {
	m := testMachine(t)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	now := friday.AddDate(0, 0, 7)
	m.now = func() time.Time { return now }
	var mu sync.Mutex
	var draftSent, postedClosed, postedOpen bool
	var modelCalls, reviewPosts int
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"66560"}]`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3"):
			return jsonResponse(`{"id":"3","guild_id":"1","type":0,"permission_overwrites":[{"type":0,"id":"1","deny":"1024","allow":"0"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(body), "pending approval") {
				postedClosed = true
			}
			if strings.Contains(string(body), "Choose a thing") {
				postedOpen = true
			}
			return jsonResponse(`{"id":"4","channel_id":"2"}`), nil
		case strings.Contains(r.URL.Path, "/channels/3/messages"):
			var card discordgo.Message
			if err := json.NewDecoder(r.Body).Decode(&card); err != nil {
				return nil, err
			}
			if r.Method == "POST" {
				reviewPosts++
			}
			if len(card.Embeds) == 1 && strings.Contains(card.Embeds[0].Description, "1 coin to 2 coins") {
				draftSent = true
			}
			return jsonResponse(fmt.Sprintf(`{"id":"%d","channel_id":"3"}`, 43+reviewPosts)), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	m.ask = func(ctx context.Context, _ string, tools []copilot.Tool) (string, error) {
		mu.Lock()
		modelCalls++
		mu.Unlock()
		res, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
		if err != nil {
			return "", err
		}
		var r report
		if err := json.Unmarshal([]byte(res.TextResultForLLM), &r); err != nil {
			return "", err
		}
		var rows []map[string]any
		for _, item := range r.Shelves {
			price := item.Price
			if item.Code == "A2" {
				price = 2
			}
			rows = append(rows, map[string]any{"code": item.Code, "name": item.Name, "stock": item.Stock, "price": price, "reason": "Includes the bun."})
		}
		payload, err := json.Marshal(map[string]any{"shelves": rows, "modifier": ""})
		return string(payload), err
	}
	require.NoError(t, m.tick())
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return draftSent && postedClosed
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, m.tick())
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, st.Waiting)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, st.Proposal.Items[1].Price)
	require.Equal(t, "44", st.Review.ID)
	require.Equal(t, "4", st.Panel.ID)
	oldKey := st.ReviewKey
	retry, err := dispatch(m, component("9", "propose", true))
	require.NoError(t, err)
	_, err = dispatch(m, component("9", firstButton(retry), true))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, err := m.db.Vending("1")
		return err == nil && current.Review.ID == "45" && !current.Review.Dirty
	}, 5*time.Second, 10*time.Millisecond)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	stale, err := dispatch(m, component("9", "approve:"+oldKey, true))
	require.NoError(t, err)
	require.Contains(t, stale.Content, "proposal changed")
	out, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.Contains(t, out.Content, "Sales are open")
	require.Eventually(t, func() bool {
		st, err := m.db.Vending("1")
		return err == nil && !st.Panel.Dirty && !st.Review.Dirty && st.Items[1].Price == 2
	}, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.True(t, postedOpen)
	require.Equal(t, 2, modelCalls)
	require.Equal(t, 2, reviewPosts)
}

func TestEachDraftReadsIdeasOnceAndReportsOnlyFilteredCounts(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Settings.Ideas = []string{"5", "6", "7"}
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	pages := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"66560"}]`), nil
		case strings.HasSuffix(path, "/channels/7"):
			return jsonResponse(`{"id":"7","guild_id":"1","type":0,"permission_overwrites":[{"type":0,"id":"1","deny":"1024","allow":"0"}]}`), nil
		case strings.HasSuffix(path, "/channels/5"), strings.HasSuffix(path, "/channels/6"):
			return jsonResponse(`{"guild_id":"1","type":0}`), nil
		case strings.HasSuffix(path, "/channels/5/messages"):
			page := pages % 5
			pages++
			require.Equal(t, "100", r.URL.Query().Get("limit"))
			before := ""
			if page != 0 {
				before = fmt.Sprint(1001 - page*100)
			}
			require.Equal(t, before, r.URL.Query().Get("before"))
			var messages []discordgo.Message
			for n := range 100 {
				messages = append(messages, discordgo.Message{ID: fmt.Sprint(1000 - page*100 - n), ChannelID: "5",
					Author: &discordgo.User{Username: "Moss"}, Timestamp: friday, Content: "🦗"})
			}
			b, err := json.Marshal(messages)
			return jsonResponse(string(b)), err
		case strings.HasSuffix(path, "/channels/6/messages"):
			require.Empty(t, r.URL.Query().Get("before"))
			return jsonResponse(`[
				{"channel_id":"6","author":{"username":"Fern"},"timestamp":"2026-12-25T17:00:00Z","content":"Hello Moss"},
				{"channel_id":"6","author":{},"timestamp":"2026-12-25T16:00:00Z","content":"https://example.org"},
				{"channel_id":"6","author":{"bot":true},"timestamp":"2026-12-25T15:00:00Z","content":"bot"},
				{"channel_id":"6","author":{},"timestamp":"2026-12-01T15:00:00Z","content":"too old"}
			]`), nil
		default:
			return nil, fmt.Errorf("unexpected request to %s", path)
		}
	})
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		for range 2 {
			result, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
			require.NoError(t, err)
			var r report
			require.NoError(t, json.Unmarshal([]byte(result.TextResultForLLM), &r))
			require.Len(t, r.RecentChat, 501)
			require.Equal(t, "🦗", r.RecentChat[499])
			require.Equal(t, "Hello [member]", r.RecentChat[500])
		}
		var rows []map[string]any
		for j, item := range st.Items {
			rows = append(rows, map[string]any{"code": codes[j], "name": item.Name, "price": item.Price, "stock": item.Stock})
		}
		b, err := json.Marshal(map[string]any{"shelves": rows})
		return string(b), err
	}
	for n := 1; n <= 2; n++ {
		st.Proposal, err = m.buildProposal(t.Context(), "1", st)
		require.NoError(t, err)
		require.Equal(t, 5*n, pages)
		st.ChangeReview("ready")
		summary := reviewMessage(st).Embeds[0].Fields[0]
		require.Contains(t, summary.Name, "501 messages read · 2 distinct")
		require.Contains(t, summary.Value, "<#5> · 500")
		require.Contains(t, summary.Value, "<#6> · 1")
		require.Contains(t, summary.Value, "<#7> · unavailable")
		state, err := json.Marshal(st)
		require.NoError(t, err)
		require.NotContains(t, string(state), "🦗")
		require.NotContains(t, string(state), "Hello [member]")
	}
}

func TestManualProposalCannotChangeLivePrices(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	_, err = dispatch(m, component("9", "manual:"+st.ReviewKey, true))
	require.NoError(t, err)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.NotNil(t, st.Proposal)
	require.False(t, st.Closed(m.now()))
	require.NotContains(t, fmt.Sprint(shelfForm(st, 0, false).Components), "price")
	reply, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.Contains(t, reply.Content, "preview")
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.Waiting = true
		return nil
	}))
	admin := component("9", "", true)
	response, err := m.submitShelf(admin, st, "save-draft", st.ReviewKey+":A2", answers{
		"stock": {"3"}, "name": {"hotdog"}, "price": {"2"}, "colour": {"Pink"},
	})
	require.NoError(t, err)
	require.Contains(t, response.Embeds[0].Description, "2 coins")
	stale, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.Contains(t, stale.Content, "proposal changed")
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, st.Proposal.Items[1].Price)
}
