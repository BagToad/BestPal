package vending

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/require"
)

var friday = time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

func testMachine(t *testing.T) *Module {
	t.Helper()
	db, err := database.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cfg := config.NewMockConfig(map[string]any{"gamerpals_server_id": "1"})
	m := New(&types.Dependencies{Config: cfg, DB: db}, nil)
	m.now = func() time.Time { return friday }
	require.NoError(t, db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Settings.Channel, st.Settings.Admin, st.Settings.Zone = "2", "3", "UTC"
		st.Settings.Bonuses = true
		st.Panel = database.VendingMessage{Channel: "2", ID: "4"}
		st.Next = friday.AddDate(0, 0, 7).Unix()
		st.LastPay = friday.Unix()
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		return approve(st, "9", friday, false)
	}))
	return m
}

func component(user, action string, admin bool, values ...string) *discordgo.InteractionCreate {
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{ID: "5", GuildID: "1", ChannelID: "2", Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Type: discordgo.InteractionMessageComponent, Message: &discordgo.Message{ID: "4"},
		Data: discordgo.MessageComponentInteractionData{CustomID: prefix + action, Values: values}}}
	if admin {
		i.Member.Permissions = discordgo.PermissionAdministrator
	}
	return i
}

func dispatch(m *Module, i *discordgo.InteractionCreate) (*data, error) {
	a, arg := interactionAction(i)
	return m.dispatch(i, a, arg)
}

func firstButton(out *data) string {
	return strings.TrimPrefix(out.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.Button).CustomID, prefix)
}

func TestClosedUntilApprovalAndMaintenanceAreBothCleared(t *testing.T) {
	m := testMachine(t)
	get := func() database.VendingMachine { st, err := m.db.Vending("1"); require.NoError(t, err); return st }
	click := func(action string) *data {
		out, err := dispatch(m, component("9", action, true))
		require.NoError(t, err)
		return out
	}
	initial := get()
	before, err := dispatch(m, component("7", "pick:"+initial.SaleKey, false, "A2"))
	require.NoError(t, err)
	require.Contains(t, before.Embeds[0].Description, "1 coin")
	start := firstButton(click("maintenance:" + initial.EditKey))
	denied, err := dispatch(m, component("9", start, false))
	require.NoError(t, err)
	require.Contains(t, denied.Content, "permission")
	require.False(t, get().Maintenance)
	click(firstButton(click("maintenance:" + initial.EditKey)))
	_, err = dispatch(m, component("7", firstButton(before), false))
	require.ErrorIs(t, err, database.ErrVendingClosed)
	require.NoError(t, m.db.BeginRestock("1", initial.Next, initial.Next+7*86400, initial.Next))
	m.now = func() time.Time { return time.Unix(initial.Next+1, 0) }
	click(firstButton(click("maintenance:" + get().EditKey)))
	st := get()
	require.False(t, st.Maintenance)
	require.True(t, st.Closed(m.now()))
	msg, err := panelMessage(st, m.now())
	require.NoError(t, err)
	require.Contains(t, msg.Embeds[0].Description, "pending approval")
	require.True(t, msg.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu).Disabled)
	balance, err := dispatch(m, component("7", "coins", false))
	require.NoError(t, err)
	require.Empty(t, balance.Content)
	require.Len(t, balance.Embeds, 1)
	require.Len(t, balance.Files, 1)
	require.Equal(t, &discordgo.MessageEmbedAuthor{
		Name: "1 coin", IconURL: "attachment://" + balance.Files[0].Name,
	}, balance.Embeds[0].Author)
	_, err = png.Decode(balance.Files[0].Reader)
	require.NoError(t, err)
	click(firstButton(click("maintenance:" + st.EditKey)))
	click("manual:" + get().ReviewKey)
	oldKey := get().ReviewKey
	_, err = m.submitShelf(component("9", "", true), get(), "save-draft", oldKey+":A1", answers{
		"name": {starters[0]}, "price": {"1"}, "stock": {"3"}, "colour": {"Coral"},
	})
	require.NoError(t, err)
	require.Contains(t, click("approve:"+oldKey).Content, "proposal changed")
	require.True(t, get().Waiting)
	key := get().ReviewKey
	denied, err = dispatch(m, component("7", "approve:"+key, false))
	require.NoError(t, err)
	require.Contains(t, denied.Content, "Administrator")
	click("approve:" + key)
	require.False(t, get().Waiting)
	require.True(t, get().Maintenance)
	require.Equal(t, 23, quantity(get().Items))
	click(firstButton(click("maintenance:" + get().EditKey)))
	require.False(t, get().Closed(m.now()))
	require.Contains(t, click("approve:"+key).Content, "proposal changed")
	require.Equal(t, 23, quantity(get().Items))
	old, err := dispatch(m, component("7", "pick:"+initial.SaleKey, false, "A2"))
	require.Nil(t, old)
	require.ErrorIs(t, err, database.ErrVendingStale)
}

func TestPurchaseConfirmationIsPrivateAndSingleUse(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	out, err := dispatch(m, component("7", "pick:"+st.SaleKey, false, "A1"))
	require.NoError(t, err)
	btn := firstButton(out)
	_, err = dispatch(m, component("8", btn, false))
	require.ErrorIs(t, err, database.ErrVendingStale)
	receipt, err := dispatch(m, component("7", btn, false))
	require.NoError(t, err)
	require.Contains(t, receipt.Content, "0 coins left")
	_, err = dispatch(m, component("7", btn, false))
	require.ErrorIs(t, err, database.ErrVendingStale)
	items, err := m.db.GetScoreItems("1", "7")
	require.NoError(t, err)
	require.Equal(t, []database.ScoreItem{{Name: st.Items[0].Name, Count: 1}}, items)
}

func TestRenderStockAndClosure(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	draw := func(closed bool) []byte {
		b, err := render(st.Items, closed)
		require.NoError(t, err)
		return b
	}
	decode := func(b []byte) image.Image {
		im, err := png.Decode(bytes.NewReader(b))
		require.NoError(t, err)
		return im
	}
	before := draw(false)
	require.True(t, bytes.Equal(before, draw(false)))
	first := decode(before)
	require.Equal(t, image.Rect(0, 0, 864, 708), first.Bounds())
	st.Items[1].Left = 3
	next := decode(draw(false))
	// The fourth box on A2 disappears, not a neighbouring box or the cabinet.
	for j := range codes {
		for k := range 6 {
			x, y := (93+15*k)*3, (40+j*21)*3
			require.Equal(t, j == 1 && k == 3, first.At(x, y) != next.At(x, y), "%s, unit %d", codes[j], k+1)
		}
	}
	closed := decode(draw(true))
	require.NotEqual(t, next.At(131*3, 96*3), closed.At(131*3, 96*3))
	require.Equal(t, next.At(16, 16), closed.At(16, 16))
}

func TestScheduleMaintainsLocalTimeAcrossDST(t *testing.T) {
	c := database.VendingSettings{Day: time.Friday, Hour: 18, Zone: "America/Chicago"}
	now := time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)
	next, err := nextRestock(c, now)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 3, 13, 23, 0, 0, 0, time.UTC).Unix(), next)
	// Moving the time forward by an hour on payout day must not pay twice.
	c.Hour = 19
	next, err = reschedule(c, now, now.Unix())
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC).Unix(), next)
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func jsonResponse(text string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(text))}
}

func TestSetupUsesDiscordModalAndPrivateReview(t *testing.T) {
	m := testMachine(t)
	s, err := discordgo.New("")
	require.NoError(t, err)
	var mu sync.Mutex
	var calls []string
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"66560"}]`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/2"):
			return jsonResponse(`{"id":"2","guild_id":"1","type":0}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3"):
			return jsonResponse(`{"id":"3","guild_id":"1","type":0,"permission_overwrites":[{"type":0,"id":"1","deny":"1024","allow":"0"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/5"):
			return jsonResponse(`{"id":"5","guild_id":"1","type":0}`), nil
		case r.Method == "PATCH" || r.Method == "POST":
			return jsonResponse(`{"channel_id":"2","id":"4"}`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	m.session = s
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	var i discordgo.InteractionCreate
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"id":"77","guild_id":"1","channel_id":"3","type":5,
	"member":{"user":{"id":"9"},"permissions":"8"},"data":{"custom_id":"vend:save-channels:%s","components":[
	{"type":18,"component":{"type":8,"custom_id":"panel","values":["2"]}},
	{"type":18,"component":{"type":8,"custom_id":"admin","values":["3"]}},
	{"type":18,"component":{"type":8,"custom_id":"ideas","values":["5"]}}]}}`, st.EditKey)), &i))
	confirm, err := dispatch(m, &i)
	require.NoError(t, err)
	require.Contains(t, confirm.Content, "<#5>")
	require.Error(t, m.checkChannel("1", "2", "review"))
	require.Error(t, m.checkChannel("1", "3", "ideas"))
	actor := component("9", firstButton(confirm), true)
	actor.ChannelID = "3"
	saved, err := dispatch(m, actor)
	require.NoError(t, err)
	require.Contains(t, saved.Content, "Settings saved.")
	require.Eventually(t, func() bool {
		st, err := m.db.Vending("1")
		return err == nil && !st.Panel.Dirty && slices.Equal(st.Settings.Ideas, []string{"5"})
	}, 3*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, strings.Join(calls, ","), "/channels/2/messages/4")
}

func TestLillyReportAndProposalBoundaries(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0].Pinned = true
	st.Items[1].Sold = 4
	st.History = []database.VendingShelf{st.Items, st.Items}
	report := stockReport(st, starters)
	require.NotEmpty(t, report.Modifiers)
	require.False(t, report.Shelves[0].Replace)
	require.Equal(t, 6, report.Shelves[1].IncreaseTo)
	rows := make([]map[string]any, len(codes))
	for j, s := range st.Items {
		rows[j] = map[string]any{"code": codes[j], "name": s.Name, "stock": 4, "price": 1, "reason": "Keep it."}
	}
	rows[1]["price"] = 2
	rows[1]["stock"] = 6
	rows[1]["weekly"] = map[string]any{"name": st.Items[1].Name, "price": 2, "stock": 3}
	rows[2]["name"] = "a headset that only works in the lobby"
	rows[2]["evidence"] = []int{1, 2}
	raw := func() string {
		b, err := json.Marshal(map[string]any{"modifier": report.Modifiers[0].Name, "shelves": rows})
		require.NoError(t, err)
		return string(b)
	}
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	report.RecentChat = []string{"sound went out in the lobby", "the lobby ate my microphone"}
	p, err := parseProposal(raw(), st, report)
	require.NoError(t, err)
	require.Equal(t, 3, fill(*p)[1].Left)
	require.Equal(t, 6, p.Modifier.Base[1].Stock)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, p.Items[1].Price)
	rows[0]["name"] = "aura"
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	rows[0]["name"] = starters[0]
	rows[0]["weekly"] = map[string]any{"name": "sticky roll", "price": 1, "stock": 4}
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err, "a modifier cannot rename a pinned thing")
	delete(rows[0], "weekly")
	rows[2]["name"] = starters[2]
	rows[2]["price"] = 0
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	rows[2]["price"] = 1
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		require.Len(t, tools, 1)
		require.Equal(t, "stock_report", tools[0].Name)
		result, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
		require.NoError(t, err)
		require.Contains(t, result.TextResultForLLM, `"recent_chat":[]`)
		return raw(), nil
	}
	_, err = m.buildProposal(context.Background(), "1", st)
	require.NoError(t, err)
}

func TestChatRedactionDropsLinksAndMentions(t *testing.T) {
	user := &discordgo.User{Username: "Moss", GlobalName: "Mossy"}
	got, _ := redact([]*discordgo.Message{
		{Author: user, Content: "hello MOSS"},
		{Author: user, Content: "<:crickets:123456789012345678> <a:cricket:123456789012345679>"},
		{Author: user, Content: "<:crickets:123456789012345678> <@123>"},
		{Author: user, Content: "<@123> come play"},
		{Author: user, Content: "https://example.org"},
		{Author: user, Content: "call 555 111 1111"},
	})
	require.Equal(t, []string{"hello [member]", ":crickets: :cricket:"}, got)
}
