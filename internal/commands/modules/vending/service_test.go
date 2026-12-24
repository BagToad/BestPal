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

func TestFridayRestockNeedsAdminApproval(t *testing.T) {
	m := testMachine(t)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	now := friday.AddDate(0, 0, 7)
	m.now = func() time.Time { return now }
	var mu sync.Mutex
	var draftSent, postedClosed, postedOpen bool
	var modelCalls int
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
			if len(card.Embeds) == 1 && strings.Contains(card.Embeds[0].Description, "1 coin to 2 coins") {
				draftSent = true
			}
			return jsonResponse(`{"id":"44","channel_id":"3"}`), nil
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
		payload, err := json.Marshal(map[string]any{"shelves": rows, "low_tide": false})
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
	require.Equal(t, 1, modelCalls)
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
