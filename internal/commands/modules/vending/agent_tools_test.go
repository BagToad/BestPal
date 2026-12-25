package vending

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"gamerpal/internal/agentctx"
	"gamerpal/internal/database"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/require"
)

func requestItem(t *testing.T, m *Module, caller agentctx.Caller, item string) string {
	t.Helper()
	const session = "vending-mention"
	if caller.UserID != "" {
		agentctx.Register(session, caller)
		defer agentctx.Unregister(session)
	}
	tool := m.AgentTools()[0]
	res, err := tool.Handler(copilot.ToolInvocation{SessionID: session, ToolName: "suggestionForVending", Arguments: map[string]any{"item": item}})
	require.NoError(t, err)
	var result requestResult
	require.NoError(t, json.Unmarshal([]byte(res.TextResultForLLM), &result))
	return result.Status
}

func TestVendingRequestsAreScopedToTheMention(t *testing.T) {
	m := testMachine(t)
	tools := m.AgentTools()
	require.Len(t, tools, 1)
	require.Equal(t, "suggestionForVending", tools[0].Name)
	require.True(t, tools[0].SkipPermission)
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	caller := agentctx.Caller{UserID: "member-id", GuildID: "1", Message: "Could you stock a tiny umbrella?"}
	require.Equal(t, "unavailable", requestItem(t, m, agentctx.Caller{}, "tiny umbrella"))
	other := caller
	other.GuildID = "2"
	require.Equal(t, "unavailable", requestItem(t, m, other, "tiny umbrella"))
	require.Equal(t, "invalid", requestItem(t, m, caller, "unrequested item"))
	require.Equal(t, "invalid", requestItem(t, m, caller, "brell"))
	for _, name := range []string{"  ", "https://example.org", "<@123>", strings.Repeat("x", 101)} {
		invalid := caller
		invalid.Message = "Stock " + name
		require.Equal(t, "invalid", requestItem(t, m, invalid, name))
	}
	require.Equal(t, "noted", requestItem(t, m, caller, "tiny   umbrella"))
	require.Equal(t, "noted", requestItem(t, m, caller, "TINY UMBRELLA"))
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	before.Suggestions = []string{"tiny umbrella"}
	require.Equal(t, before, after, "only the item name should be saved")
}

func TestDirectRequestIsOptionalAndNeedsNoChatEvidence(t *testing.T) {
	m := testMachine(t)
	caller := agentctx.Caller{UserID: "requester", GuildID: "1", Message: "Please stock a tiny umbrella"}
	require.Equal(t, "noted", requestItem(t, m, caller, "tiny umbrella"))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		result, err := tools[0].Handler(copilot.ToolInvocation{Arguments: map[string]any{}})
		require.NoError(t, err)
		var r report
		require.NoError(t, json.Unmarshal([]byte(result.TextResultForLLM), &r))
		require.Equal(t, []string{"tiny umbrella"}, r.RequestedItems)
		require.Empty(t, r.RecentChat)
		require.NotContains(t, result.TextResultForLLM, "requester")
		require.NotContains(t, result.TextResultForLLM, caller.Message)
		rows := orderRows(r)
		send := func() copilot.ToolResult {
			res, err := tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"shelves": rows}})
			require.NoError(t, err)
			return res
		}
		rows[1]["name"] = "giant umbrella"
		require.Contains(t, send().TextResultForLLM, "two distinct chat lines")
		rows[1]["name"], rows[1]["stock"] = "Tiny Umbrella", 5
		require.Equal(t, "success", send().ResultType)
		return "", nil
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.Equal(t, "tiny umbrella", p.Items[1].Name)
	require.Equal(t, 5, p.Items[1].Stock)
	st.Proposal = p
	require.Contains(t, proposalSummary(st), "**Requested**\n- **tiny umbrella** | A2")

	// A replacement order can pass on the suggestion. Only the approved
	// order's snapshot is consumed, not requests made after it was drafted.
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		return submitCurrentOrder(tools)
	}
	pass, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.Equal(t, st.Items[1].Name, pass.Items[1].Name)
	caller.Message = "Please stock a soup ladle"
	require.Equal(t, "noted", requestItem(t, m, caller, "soup ladle"))
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.Proposal = pass
		return approve(cur, "9", m.now(), true)
	}))
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, []string{"soup ladle"}, after.Suggestions)
}

func TestRequestsCannotBypassPinsOrTheNewItemLimit(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Suggestions = []string{"teapot", "tiny umbrella"}
	st.Items[0].Pinned = true
	st.Items[1] = database.VendingItem{}
	r := stockReport(st, nil)
	rows := orderRows(r)
	propose := func() error {
		raw, err := json.Marshal(map[string]any{"shelves": rows})
		require.NoError(t, err)
		_, err = parseProposal(string(raw), st, r)
		return err
	}
	rows[1]["name"], rows[1]["stock"], rows[1]["price"] = "teapot", 2, 1
	rows[0]["name"] = "tiny umbrella"
	require.ErrorContains(t, propose(), "pinned")
	rows[0]["name"], rows[2]["name"] = st.Items[0].Name, "tiny umbrella"
	require.ErrorContains(t, propose(), "too many new things")
}

func TestFullSuggestionQueueDoesNotDropEarlierRequests(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		for j := range maxSuggestions {
			st.Suggestions = append(st.Suggestions, fmt.Sprintf("thing %d", j))
		}
		return nil
	}))
	caller := agentctx.Caller{UserID: "member", GuildID: "1", Message: "Stock thing 1 and hats"}
	require.Equal(t, "noted", requestItem(t, m, caller, "thing 1"))
	require.Equal(t, "full", requestItem(t, m, caller, "hats"))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Len(t, st.Suggestions, maxSuggestions)
	require.NotContains(t, st.Suggestions, "hats")
}

func TestWipeRemovesUnsoldStockAndStarterRefills(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Suggestions = []string{"DUCKS", "umbrella"}
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	quote, err := dispatch(m, component("7", "pick:"+before.SaleKey, false, "B3"))
	require.NoError(t, err)
	people, err := m.db.WipeScoreItem("1", "Ducks")
	require.NoError(t, err)
	require.Zero(t, people)
	_, err = dispatch(m, component("7", firstButton(quote), false))
	require.ErrorIs(t, err, database.ErrVendingStale)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Empty(t, st.Items[5].Name)
	require.Nil(t, st.Proposal)
	require.Equal(t, []string{"umbrella"}, st.Suggestions)
	require.NotContains(t, stockReport(st, nil).Names, "ducks")
	require.Empty(t, starter(st).Items[5].Name)
	require.Equal(t, "noted", requestItem(t, m, agentctx.Caller{UserID: "7", GuildID: "1", Message: "Stock ducks"}, "ducks"))
}
