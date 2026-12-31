package vending

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"maps"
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
	m.panelFile = "lillys-pad-winter.gif"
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

func vendingCommand(sub string, permissions int64) *discordgo.InteractionCreate {
	i := component("9", "", false)
	i.Type = discordgo.InteractionApplicationCommand
	i.Message = nil
	i.Member.Permissions = permissions
	i.Data = discordgo.ApplicationCommandInteractionData{Name: "vending", Options: []*discordgo.ApplicationCommandInteractionDataOption{
		{Name: sub, Type: discordgo.ApplicationCommandOptionSubCommand},
	}}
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
	msg, err := m.panelMessage(st, m.now())
	require.NoError(t, err)
	require.Contains(t, msg.Embeds[0].Description, "pending approval")
	require.Equal(t, "image/png", msg.Files[0].ContentType)
	_, err = png.Decode(msg.Files[0].Reader)
	require.NoError(t, err)
	require.True(t, msg.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu).Disabled)
	balance, err := dispatch(m, component("7", "coins", false))
	require.NoError(t, err)
	require.Empty(t, balance.Content)
	require.Len(t, balance.Embeds, 1)
	require.Len(t, balance.Files, 1)
	require.Equal(t, &discordgo.MessageEmbedAuthor{
		Name: "2 coins", IconURL: "attachment://" + balance.Files[0].Name,
	}, balance.Embeds[0].Author)
	_, err = png.Decode(balance.Files[0].Reader)
	require.NoError(t, err)
	click(firstButton(click("maintenance:" + st.EditKey)))
	click("manual:" + get().ReviewKey)
	oldKey := get().ReviewKey
	_, err = m.submitShelf(component("9", "", true), get(), "save-draft", oldKey+":A1", answers{
		"name": {initial.Items[0].Name}, "price": {"1"}, "stock": {"3"}, "colour": {"Coral"},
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

func TestSameShelfReopensAfterCancellationAndExpiry(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	s, err := discordgo.New("")
	require.NoError(t, err)
	pick := shelfPicker(st, false)
	var confirm, cancel string
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodPost:
			require.True(t, strings.HasSuffix(r.URL.Path, "/callback"))
			require.NoError(t, r.ParseMultipartForm(1<<20))
			defer func() { require.NoError(t, r.MultipartForm.RemoveAll()) }()
			var reply struct{ Data discordgo.Message }
			require.NoError(t, json.Unmarshal([]byte(r.FormValue("payload_json")), &reply))
			require.Equal(t, discordgo.MessageFlagsEphemeral, reply.Data.Flags)
			require.Equal(t, "A2 · hotdog", reply.Data.Embeds[0].Title)
			buttons := reply.Data.Components[0].(*discordgo.ActionsRow).Components
			confirm = strings.TrimPrefix(buttons[0].(*discordgo.Button).CustomID, prefix)
			cancel = strings.TrimPrefix(buttons[1].(*discordgo.Button).CustomID, prefix)
		case http.MethodPatch:
			require.True(t, strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"))
			var edit discordgo.Message
			require.NoError(t, json.NewDecoder(r.Body).Decode(&edit))
			require.Nil(t, edit.Embeds)
			require.Nil(t, edit.Attachments)
			require.Len(t, edit.Components, 2)
			pick = *edit.Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.SelectMenu)
		default:
			t.Fatalf("unexpected %s", r.Method)
		}
		return jsonResponse("{}"), nil
	})
	open := func(user, id string) string {
		t.Helper()
		previous, last := pick, confirm
		i := component(user, strings.TrimPrefix(pick.CustomID, prefix), false, pick.Options[1].Value)
		i.ID = id
		m.handle(s, i)
		require.NotEqual(t, last, confirm)
		require.NotEqual(t, previous.CustomID, pick.CustomID)
		require.NotEqual(t, previous.Options[1].Value, pick.Options[1].Value)
		require.Equal(t, previous.Options[1].Label, pick.Options[1].Label)
		require.Equal(t, previous.Options[1].Description, pick.Options[1].Description)
		return confirm
	}
	open("7", "101")
	notice, err := dispatch(m, component("7", cancel, false))
	require.NoError(t, err)
	require.Contains(t, notice.Content, "Cancelled")
	expired := open("7", "102")
	m.now = func() time.Time { return friday.Add(time.Minute) }
	_, err = dispatch(m, component("7", expired, false))
	require.ErrorIs(t, err, database.ErrVendingStale)
	current := open("7", "103")
	open("8", "104")
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, st, before, "refreshing a menu must not change the sale or stock")
	receipt, err := dispatch(m, component("7", current, false))
	require.NoError(t, err)
	require.Contains(t, receipt.Content, "Paid 1 coin")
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

	// Removing the last offer leaves a blank preview, not a sold-out sign.
	st.Items = database.VendingShelf{}
	empty := draw(false)
	st.Items[2] = database.VendingItem{Name: "tea", Color: "Mint", Stock: 2}
	require.False(t, bytes.Equal(empty, draw(false)))
	st.Items[2].Skipped = true
	require.True(t, bytes.Equal(empty, draw(false)))
}

func TestShelfNameFitsWithoutClippingOrPaintingOverTheSign(t *testing.T) {
	st, err := testMachine(t).db.Vending("1")
	require.NoError(t, err)
	items := st.Items
	compare := func(prefix string, closed bool) image.Rectangle {
		t.Helper()
		draw := func(last string) image.Image {
			items[2].Name = prefix + last
			data, err := render(items, closed)
			require.NoError(t, err)
			img, err := png.Decode(bytes.NewReader(data))
			require.NoError(t, err)
			return img
		}
		a, b := draw("I"), draw("W")
		var changed image.Rectangle
		for y := range a.Bounds().Dy() {
			for x := range a.Bounds().Dx() {
				if a.At(x, y) != b.At(x, y) {
					changed = changed.Union(image.Rect(x, y, x+1, y+1))
				}
			}
		}
		return changed
	}
	items[2].Left = 0
	for _, prefix := range []string{strings.Repeat("W", 99), strings.Repeat("🐸", 99)} {
		changed := compare(prefix, false)
		require.False(t, changed.Empty(), "a sold-out shelf still shows the last character")
		require.True(t, changed.In(image.Rect(303, 267, 525, 288)), "only A3's label can change: %v", changed)
	}
	require.True(t, compare("🐸", true).Empty(), "the taped sign covers A3")
	items[2].Skipped = true
	require.True(t, compare("🐸", false).Empty(), "an omitted shelf must not show its regular")
}

func TestShelfLabelsRenderEmojiAsInlineGlyphs(t *testing.T) {
	symbol := func(name string, offset int) string {
		t.Helper()
		panel := image.NewRGBA(image.Rect(303, 141, 525, 162))
		items := database.VendingShelf{{Name: name}}
		require.NoError(t, drawShelfNames(panel, items, false, false))
		rail := panel.RGBAAt(303, 141)
		var pixels []byte
		for y := 141; y < 162; y++ {
			for x := 309 + offset; x < 525; x++ {
				if panel.RGBAAt(x, y) != rail {
					require.Less(t, x, 309+offset+16, "expected a single glyph, not a spelled-out name")
					pixels = append(pixels, byte(x-309-offset), byte(y-141))
				}
			}
		}
		require.NotEmpty(t, pixels)
		return string(pixels)
	}
	seen := map[string]bool{symbol("\uFFFD", 0): true}
	for _, emoji := range []string{"💩", "🐄", "🫃", "🐸", "🤔"} {
		glyph := symbol(emoji, 0)
		require.False(t, seen[glyph], "missing or duplicate bitmap for %s", emoji)
		seen[glyph] = true
	}
	require.Equal(t, symbol("💩", 0), symbol("sticky 💩", 7*8))
	require.Equal(t, symbol("❤", 0), symbol("❤️", 0))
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

func submitRules(t *testing.T, m *Module, form *data, timeout, shelves string) *data {
	t.Helper()
	i := component("9", "", true)
	i.Type = discordgo.InteractionModalSubmit
	i.Data = discordgo.ModalSubmitInteractionData{CustomID: form.CustomID, Components: []discordgo.MessageComponent{
		&discordgo.SelectMenu{CustomID: "automatic", Values: []string{"On"}},
		&discordgo.TextInput{CustomID: "cooldown", Value: "3"},
		&discordgo.TextInput{CustomID: "timeout", Value: timeout},
		&discordgo.SelectMenu{CustomID: "shelves", Values: []string{shelves}},
	}}
	out, err := dispatch(m, i)
	require.NoError(t, err)
	return out
}

func TestProposalTimeoutSetting(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	form, err := dispatch(m, component("9", "rules", true))
	require.NoError(t, err)
	input := form.Components[2].(discordgo.Label).Component.(discordgo.TextInput)
	require.Equal(t, "5", input.Value)
	for _, invalid := range []string{"", "-1", "0", "8", "1.5"} {
		out := submitRules(t, m, form, invalid, "Auto")
		require.Empty(t, out.Components)
		require.Contains(t, out.Content, "1 to 7")
	}
	save := submitRules(t, m, form, "7", "Auto")
	require.Contains(t, save.Content, "7 min per attempt")
	require.NotContains(t, save.Content, "discard")
	unchanged, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, before, unchanged)
	_, err = dispatch(m, component("9", firstButton(save), true))
	require.NoError(t, err)
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Contains(t, settings(after).Content, "7 min per attempt")
	require.Equal(t, before.Proposal, after.Proposal)
	require.Equal(t, before.ReviewKey, after.ReviewKey)
	require.Equal(t, before.SaleKey, after.SaleKey)

	start := time.Now()
	m.ask = func(ctx context.Context, _ string, tools []copilot.Tool) (string, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.False(t, deadline.Before(start.Add(7*time.Minute)))
		require.False(t, deadline.After(time.Now().Add(7*time.Minute)))
		return submitCurrentOrder(tools)
	}
	_, err = m.buildProposal(t.Context(), "1", after)
	require.NoError(t, err)
}

func TestAutoStockLimitCountsPins(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Items[1].Pinned, st.Items[2].Pinned = true, true
		return nil
	}))
	form, err := dispatch(m, component("9", "rules", true))
	require.NoError(t, err)
	menu := form.Components[3].(discordgo.Label).Component.(discordgo.SelectMenu)
	require.Len(t, menu.Options, 7)
	require.True(t, menu.Options[0].Default)
	require.Equal(t, "Auto", menu.Options[0].Value)
	for _, invalid := range []string{"0", "7", "bad"} {
		require.Empty(t, submitRules(t, m, form, "5", invalid).Components)
	}
	require.Contains(t, submitRules(t, m, form, "5", "1").Content, "pinned")
	save := submitRules(t, m, form, "1", "2")
	require.Contains(t, save.Content, "shelf limit: 2")
	_, err = dispatch(m, component("9", firstButton(save), true))
	require.NoError(t, err)
	cur, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, 2, stockReport(cur, nil).MaxStockedShelves)
	pin := "pin:" + cur.EditKey + ":A1"
	blocked, err := dispatch(m, component("9", pin, true))
	require.NoError(t, err)
	require.Contains(t, blocked.Content, "shelf limit")
	form, err = dispatch(m, component("9", "rules", true))
	require.NoError(t, err)
	require.True(t, form.Components[3].(discordgo.Label).Component.(discordgo.SelectMenu).Options[2].Default)
	save = submitRules(t, m, form, "1", "Auto")
	_, err = dispatch(m, component("9", firstButton(save), true))
	require.NoError(t, err)
	cur, err = m.db.Vending("1")
	require.NoError(t, err)
	require.False(t, cur.Items[0].Pinned)
	require.Zero(t, cur.Settings.AutoStockLimit)
	_, err = dispatch(m, component("9", "pin:"+cur.EditKey+":A1", true))
	require.NoError(t, err)
	cur, err = m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, cur.Items[0].Pinned)
}

func orderRows(r report) []map[string]any {
	rows := make([]map[string]any, len(codes))
	for j, s := range r.Shelves {
		rows[j] = map[string]any{"code": s.Code, "name": s.Name, "stock": s.Stock, "price": s.Price, "reason": "This week's order."}
	}
	return rows
}

func TestLillyReportAndProposalBoundaries(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0].Pinned = true
	week := database.VendingWeek{Regular: true}
	week.Sales[1] = database.VendingSale{Name: st.Items[1].Name, Stock: 4, Sold: 4}
	st.Weeks = []database.VendingWeek{week, week}
	report := stockReport(st, nil)
	require.NotEmpty(t, report.Modifiers)
	require.False(t, report.Shelves[0].Replace)
	require.True(t, report.Shelves[1].Replace)
	require.Equal(t, []string{"4/4", "4/4"}, report.Shelves[1].Sales)
	rows := orderRows(report)
	rows[1]["price"] = 2
	rows[1]["stock"] = 6
	rows[1]["weekly"] = map[string]any{"name": st.Items[1].Name, "price": 2, "stock": 3}
	rows[2]["name"] = "a headset that only works in the lobby"
	rows[2]["stock"] = 2
	rows[2]["evidence"] = []int{1, 2}
	raw := func() string {
		b, err := json.Marshal(map[string]any{"modifier": report.Modifiers[0].Name, "shelves": rows})
		require.NoError(t, err)
		return string(b)
	}
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	report.RecentChat = []string{"the lobby ate my microphone", "the lobby ate my microphone"}
	_, err = parseProposal(raw(), st, report)
	require.ErrorContains(t, err, "missing evidence")
	report.RecentChat = []string{"sound went out in the lobby", "the lobby ate my microphone"}
	p, err := parseProposal(raw(), st, report)
	require.NoError(t, err)
	require.Equal(t, 3, fill(*p)[1].Left)
	require.Equal(t, 6, p.Modifier.Base[1].Stock)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, p.Items[1].Price)
	require.Equal(t, 2, p.Items[2].Stock)
	rows[1]["name"] = "ducks on parade"
	rows[1]["evidence"] = []int{1, 2}
	_, err = parseProposal(raw(), st, report)
	require.ErrorContains(t, err, "too many new things")
	rows[1]["name"] = st.Items[1].Name
	rows[0]["name"] = "aura"
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	rows[0]["name"] = st.Items[0].Name
	rows[0]["weekly"] = map[string]any{"name": "sticky roll", "price": 1, "stock": 4}
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err, "a modifier cannot rename a pinned thing")
	delete(rows[0], "weekly")
	rows[2]["name"] = st.Items[2].Name
	rows[2]["price"] = 0
	_, err = parseProposal(raw(), st, report)
	require.Error(t, err)
	rows[2]["price"] = 1
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		require.Len(t, tools, 4)
		require.Equal(t, "stock_report", tools[0].Name)
		result, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
		require.NoError(t, err)
		require.Contains(t, result.TextResultForLLM, `"recent_chat":[]`)
		return raw(), nil
	}
	_, err = m.buildProposal(context.Background(), "1", st)
	require.NoError(t, err)
}

func TestStructuredOrderCanBeCorrectedBeforeReview(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0].Pinned = true
	calls := 0
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		calls++
		require.Len(t, tools, 4)
		stock, submit := tools[0], tools[1]
		require.Equal(t, "submit_restock", submit.Name)
		require.True(t, submit.SkipPermission)
		schema, err := json.Marshal(submit.Parameters)
		require.NoError(t, err)
		require.Contains(t, string(schema), `"minItems":6`)
		require.Contains(t, string(schema), `"maxItems":6`)
		rows := orderRows(stockReport(st, nil))
		send := func() copilot.ToolResult {
			t.Helper()
			result, err := submit.Handler(copilot.ToolInvocation{ToolName: submit.Name, Arguments: map[string]any{"modifier": "", "shelves": rows}})
			require.NoError(t, err)
			return result
		}
		require.Equal(t, "failure", send().ResultType, "an order cannot precede the stock report")
		_, err = stock.Handler(copilot.ToolInvocation{ToolName: stock.Name, Arguments: map[string]any{}})
		require.NoError(t, err)
		rows[0]["name"] = "another item"
		rejected := send()
		require.Equal(t, "failure", rejected.ResultType)
		require.Contains(t, rejected.TextResultForLLM, "A1 is pinned")
		rows[0]["name"] = st.Items[0].Name
		rows[1]["stock"] = 5
		rows[2]["empty"] = true
		require.Equal(t, "success", send().ResultType)
		rows[1]["stock"] = 2
		require.Contains(t, send().TextResultForLLM, "Already received")
		return "Draft ready.", nil
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, 5, p.Items[1].Stock)
	require.True(t, p.Items[2].Skipped)
	unchanged, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Nil(t, unchanged.Proposal)
	require.Equal(t, 4, unchanged.Items[1].Stock)
}

func TestSubmittedOrderSurvivesFinalResponseTimeout(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	calls := 0
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		calls++
		_, err := submitCurrentOrder(tools)
		require.NoError(t, err)
		return "", context.DeadlineExceeded
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.Equal(t, st.Items, fill(*p))
	require.Equal(t, 1, calls)

	m.ask = func(context.Context, string, []copilot.Tool) (string, error) {
		return "", context.DeadlineExceeded
	}
	p, err = m.buildProposal(t.Context(), "1", st)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, p)
}

func TestInvalidOrdersStopAfterOneRetry(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	rows := orderRows(stockReport(st, nil))
	calls := 0
	m.ask = func(_ context.Context, prompt string, tools []copilot.Tool) (string, error) {
		calls++
		require.NotContains(t, prompt, "private text")
		_, err := tools[0].Handler(copilot.ToolInvocation{Arguments: map[string]any{}})
		require.NoError(t, err)
		for _, bad := range [][]map[string]any{rows[:5], append(rows, rows[0])} {
			_, err = tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"shelves": bad}})
			require.ErrorContains(t, err, "expected six shelves")
		}
		if calls == 1 {
			return `{"shelves":[],"private text":1}`, nil
		}
		require.Contains(t, prompt, "unexpected order fields")
		return "private text", nil
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.Nil(t, p)
	require.ErrorIs(t, err, errInvalidDraft)
	require.NotContains(t, err.Error(), "private text")
	require.Equal(t, 2, calls)

	previous := starter(st)
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.BuildingSince = friday.Unix()
		cur.Proposal = &previous
		return nil
	}))
	require.NoError(t, m.finishProposal("1", st.ReviewKey, p, err))
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, &previous, after.Proposal)
	require.Equal(t, st.Items, after.Items)
	require.Contains(t, reviewMessage(after).Embeds[0].Description, "previous draft is still here")
	after.Proposal = nil
	require.Contains(t, reviewMessage(after).Embeds[0].Description, "valid order")
}

func TestDirectOrderRequiresExactlyOneObject(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	r := stockReport(st, nil)
	body, err := json.Marshal(map[string]any{"shelves": orderRows(r)})
	require.NoError(t, err)
	for _, fence := range []string{"```json", "```JSON", "```"} {
		_, err = parseProposal(fence+"\n"+string(body)+"\n```", st, r)
		require.NoError(t, err)
	}
	for _, bad := range []string{string(body) + string(body), "Order: " + string(body), string(body) + " after", strings.Replace(string(body), `"stock":4`, `"stock":"4"`, 1)} {
		_, err = parseProposal(bad, st, r)
		require.Error(t, err)
	}
}

func TestProposalUsesAllGeneralThingsAndRotatesASellout(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	for i := range 201 {
		_, err = m.db.GiveScoreItem("1", "buyer", fmt.Sprintf("button %d", i), 1)
		require.NoError(t, err)
	}
	for _, name := range []string{"Zipper", "zipper"} {
		_, err = m.db.GiveScoreItem("1", "buyer", name, 1)
		require.NoError(t, err)
	}
	_, err = m.db.GiveScoreItem("1", "another", "zipper", 1)
	require.NoError(t, err)
	_, err = m.db.GiveScoreItem("1", "buyer", "@not for sale", 1)
	require.NoError(t, err)
	_, err = m.db.GiveScoreItemInCollection("1", "buyer", "event", "seasonal", 1)
	require.NoError(t, err)
	week := database.VendingWeek{Regular: true}
	week.Sales[1] = database.VendingSale{Name: st.Items[1].Name, Stock: 4, Sold: 4}
	week.Sales[3] = database.VendingSale{Name: "zipper", Stock: 3, Sold: 1}
	special := database.VendingWeek{}
	special.Sales[0] = database.VendingSale{Name: "ZIPPER", Stock: 2, Sold: 2}
	st.Weeks = []database.VendingWeek{{}, special, week, week}
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		got, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
		require.NoError(t, err)
		var r report
		require.NoError(t, json.Unmarshal([]byte(got.TextResultForLLM), &r))
		require.Len(t, r.Names, 202)
		require.Len(t, r.Circulation, 202)
		require.Contains(t, r.Names, "Zipper")
		require.NotContains(t, got.TextResultForLLM, "@not for sale")
		require.NotContains(t, got.TextResultForLLM, "seasonal")
		require.NotContains(t, got.TextResultForLLM, "buyer")
		require.Equal(t, &circulation{Copies: 3, Holders: 2, WithMultiple: 1, Fridays: 3, WeeksAgo: 2, LastSale: "2/2"}, r.Circulation["Zipper"])
		require.Equal(t, []string{"5/7", "5/7"}, r.Totals)
		require.Equal(t, []string{"4/4", "4/4"}, r.Shelves[1].Sales)
		rows := orderRows(r)
		rows[1]["name"], rows[1]["stock"] = "zipper", 3
		rows[2]["stock"], rows[3]["stock"] = 2, 5
		b, err := json.Marshal(map[string]any{"shelves": rows})
		return string(b), err
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.Equal(t, "Zipper", p.Items[1].Name)
	require.Equal(t, 3, p.Items[1].Stock)
	require.Equal(t, 2, p.Items[2].Stock)
	require.Equal(t, 5, p.Items[3].Stock)
}

// The runtime hides a tool result over 20 KB from Lilly. A busy server used to
// push the queued modifier past that, so she could only guess its name.
func TestBusyServerReportReachesLillyInFull(t *testing.T) {
	const runtimeLimit = 20 << 10
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.NextModifier = &database.VendingModifier{Name: "Flypaper", Prompt: strings.Repeat("🪰", maxModifierPrompt)}
	r := stockReport(st, nil)
	for i := range 300 {
		name := fmt.Sprintf("%s %d", strings.Repeat("🦗", 90), i)
		r.Names = append(r.Names, name)
		r.Circulation[name] = &circulation{Copies: int64(i)}
		r.RecentChat = append(r.RecentChat, fmt.Sprintf("%s %d", strings.Repeat("<3", 85), i))
	}
	for i := range maxSuggestions {
		r.RequestedItems = append(r.RequestedItems, fmt.Sprintf("%s %d", strings.Repeat("🧦", 90), i))
	}
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		seen := report{Circulation: make(map[string]*circulation)}
		read := func(page int) report {
			t.Helper()
			res, err := tools[0].Handler(copilot.ToolInvocation{Arguments: map[string]any{"page": page}})
			require.NoError(t, err)
			require.LessOrEqual(t, len(res.TextResultForLLM), runtimeLimit)
			var part report
			require.NoError(t, json.Unmarshal([]byte(res.TextResultForLLM), &part))
			seen.Names = append(seen.Names, part.Names...)
			seen.RecentChat = append(seen.RecentChat, part.RecentChat...)
			seen.RequestedItems = append(seen.RequestedItems, part.RequestedItems...)
			maps.Copy(seen.Circulation, part.Circulation)
			return part
		}
		first := read(1)
		require.Equal(t, "Flypaper", first.RequiredModifier)
		require.Equal(t, []database.VendingModifier{*st.NextModifier}, first.Modifiers)
		rows := orderRows(first)
		rows[0]["weekly"] = map[string]any{"name": "sticky roll", "price": 1, "stock": 4}
		send := func() copilot.ToolResult {
			t.Helper()
			res, err := tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"modifier": first.RequiredModifier, "shelves": rows}})
			require.NoError(t, err)
			return res
		}
		require.Contains(t, send().TextResultForLLM, "Read stock_report pages [2 3")
		for page := 2; page <= first.Pages; page++ {
			later := read(page)
			require.Zero(t, later.Shelves, "only page 1 has the shelves")
			require.Zero(t, later.Allowance)
		}
		require.Equal(t, r.Names, seen.Names)
		require.Equal(t, r.Circulation, seen.Circulation)
		require.Equal(t, r.RequestedItems, seen.RequestedItems)
		require.Len(t, seen.RecentChat, len(r.RecentChat))
		require.Equal(t, "300: "+r.RecentChat[299], seen.RecentChat[299])
		require.Equal(t, "success", send().ResultType)
		return "Draft ready.", nil
	}
	p, err := m.requestOrder(t.Context(), st, r, r.pages(1<<20), instructions)
	require.NoError(t, err)
	require.Equal(t, "Flypaper", p.Modifier.Name)
}

// Returns page 1 with the lists from every later page added, and the total size.
func readReport(t *testing.T, stock copilot.Tool) (report, int) {
	t.Helper()
	var all report
	size := 0
	for page, last := 1, 1; page <= last; page++ {
		res, err := stock.Handler(copilot.ToolInvocation{Arguments: map[string]any{"page": page}})
		require.NoError(t, err)
		size += len(res.TextResultForLLM)
		var part report
		require.NoError(t, json.Unmarshal([]byte(res.TextResultForLLM), &part))
		if page == 1 {
			all, last = part, part.Pages
			continue
		}
		all.Names = append(all.Names, part.Names...)
		all.RequestedItems = append(all.RequestedItems, part.RequestedItems...)
	}
	return all, size
}

// Once the report outgrows the model, the runtime forgets page 1 first. That
// loses the queued modifier again, or has Lilly rereading pages until time's up.
func TestReportNeverOutgrowsTheModel(t *testing.T) {
	const limit = 64_000
	m := testMachine(t)
	m.promptLimit = func(context.Context) int { return limit }
	for i := range 2000 {
		_, err := m.db.GiveScoreItem("1", "buyer", fmt.Sprintf("button %d", i), 1)
		require.NoError(t, err)
	}
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.NextModifier = &database.VendingModifier{Name: "Flypaper", Prompt: "Some items are sticky this week."}
	var selections [][]string
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		r, size := readReport(t, tools[0])
		require.Less(t, size, limit)
		require.Greater(t, len(r.Names), 500, "use the room there is")
		selections = append(selections, r.Names)
		require.Equal(t, "Flypaper", r.RequiredModifier)

		// A thing left out of this selection still exists, so it needs no evidence.
		hidden := 0
		for slices.Contains(r.Names, fmt.Sprintf("button %d", hidden)) {
			hidden++
		}
		rows := orderRows(r)
		rows[1]["name"] = fmt.Sprintf("button %d", hidden)
		rows[0]["weekly"] = map[string]any{"name": "sticky roll", "price": 1, "stock": 4}
		res, err := tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"modifier": "Flypaper", "shelves": rows}})
		require.NoError(t, err)
		require.Equal(t, "success", res.ResultType, res.TextResultForLLM)
		return "Draft ready.", nil
	}
	for range 2 {
		_, err = m.buildProposal(t.Context(), "1", st)
		require.NoError(t, err)
	}
	require.NotEqual(t, selections[0], selections[1], "every thing should get a turn")
}

// Approval clears the requests Lilly considered. Any she had no room to read
// need to be there next time.
func TestRequestsThatDoNotFitWaitForAnotherRestock(t *testing.T) {
	const limit = 32_000
	m := testMachine(t)
	m.promptLimit = func(context.Context) int { return limit }
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.WeeksSinceModifier, st.Modifiers = 100, nil
	for i := range 10 {
		st.Modifiers = append(st.Modifiers, database.VendingModifier{Name: fmt.Sprintf("modifier %d", i), Prompt: strings.Repeat("🪰", maxModifierPrompt)})
	}
	for i := range maxSuggestions {
		st.Suggestions = append(st.Suggestions, fmt.Sprintf("%s %d", strings.Repeat("🧦", 90), i))
	}
	requests := slices.Clone(st.Suggestions)
	var read []string
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		r, size := readReport(t, tools[0])
		require.Less(t, size, limit)
		require.Equal(t, st.Modifiers, r.Modifiers)
		read = r.RequestedItems
		return submitCurrentOrder(tools)
	}
	st.Proposal, err = m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.NotEmpty(t, read)
	require.Less(t, len(read), len(requests))
	require.NoError(t, approve(&st, "9", m.now(), true))
	require.Equal(t, requests[len(read):], st.Suggestions)
}

func TestRestockHistoryTools(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Weeks = make([]database.VendingWeek, 6)
	for _, i := range []int{0, 2, 3, 5} {
		st.Weeks[i].Regular = true
	}
	st.Weeks[0].Sales[0] = database.VendingSale{Name: "Tea bag", Price: 2, Sold: 1, Stock: 4}
	st.Weeks[0].Sales[1] = database.VendingSale{Name: "@private", Price: 2, Stock: 2}
	st.Weeks[0].Sales[2] = database.VendingSale{Price: 1, Stock: 5, Sold: 2}
	st.Weeks[0].Sales[3] = database.VendingSale{Name: "missing", Price: 1}
	// A partial delivery in week 2 contributes no demand but still ages older prices.
	st.Weeks[2].Sales[3] = database.VendingSale{Name: "tea bag", Price: 1, Sold: 3, Stock: 3}
	st.Weeks[3].Sales[4] = database.VendingSale{Name: "TEA BAG", Price: 2, Sold: 0, Stock: 2}
	st.Weeks[4].Sales[0] = database.VendingSale{Name: "Tea bag", Price: 2, Sold: 4, Stock: 4}
	st.Weeks[4].Sales[1] = database.VendingSale{Name: "sticky tea bag", Price: 1, Sold: 1, Stock: 2}
	st.Weeks[5].Undated = true
	st.Weeks[5].Sales[4] = database.VendingSale{Name: "Tea bag", Sold: 2, Stock: 5}

	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		call := func(name string, args map[string]any) string {
			t.Helper()
			i := slices.IndexFunc(tools, func(tool copilot.Tool) bool { return tool.Name == name })
			require.NotEqual(t, -1, i)
			require.True(t, tools[i].SkipPermission)
			result, err := tools[i].Handler(copilot.ToolInvocation{ToolName: name, Arguments: args})
			require.NoError(t, err)
			require.Equal(t, "success", result.ResultType)
			return result.TextResultForLLM
		}
		var r report
		require.NoError(t, json.Unmarshal([]byte(call("stock_report", nil)), &r))
		query := map[string]any{"name": "  TEA   bag "}
		require.JSONEq(t, `[
			{"name":"Tea bag","code":"A1","weeks_ago":1,"price":2,"sold":1,"stock":4,"modifier_week":false},
			{"name":"tea bag","code":"B1","weeks_ago":3,"price":1,"sold":3,"stock":3,"modifier_week":false},
			{"name":"TEA BAG","code":"B2","weeks_ago":4,"price":2,"sold":0,"stock":2,"modifier_week":false},
			{"name":"Tea bag","code":"A1","weeks_ago":5,"price":2,"sold":4,"stock":4,"modifier_week":true},
			{"name":"Tea bag","code":"B2","weeks_ago":null,"price":null,"sold":2,"stock":5,"modifier_week":false}
		]`, call("price_history", query))
		require.JSONEq(t, `[
			{"name":"Tea bag","price":2,"offers":2,"sold":1,"stock":6,"sellouts":0,"coins_spent":2,"modifier_week":false},
			{"name":"tea bag","price":1,"offers":1,"sold":3,"stock":3,"sellouts":1,"coins_spent":3,"modifier_week":false},
			{"name":"Tea bag","price":2,"offers":1,"sold":4,"stock":4,"sellouts":1,"coins_spent":8,"modifier_week":true},
			{"name":"Tea bag","price":null,"offers":1,"sold":2,"stock":5,"sellouts":0,"coins_spent":null,"modifier_week":false}
		]`, call("sales_by_price", query))
		var all []priceTotals
		require.NoError(t, json.Unmarshal([]byte(call("sales_by_price", map[string]any{})), &all))
		require.Len(t, all, 5, "only the distinct variant should be added")
		require.Equal(t, "sticky tea bag", all[3].Name)
		for _, tool := range []string{"price_history", "sales_by_price"} {
			require.JSONEq(t, "[]", call(tool, map[string]any{"name": "tea"}))
		}
		b, err := json.Marshal(map[string]any{"shelves": orderRows(r)})
		return string(b), err
	}
	_, err = m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
}

func TestSkippedShelfKeepsItsRegularWithoutRecordingDemand(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	r := stockReport(st, nil)
	rows := orderRows(r)
	rows[1]["empty"] = true
	b, err := json.Marshal(map[string]any{"shelves": rows})
	require.NoError(t, err)
	p, err := parseProposal(string(b), st, r)
	require.NoError(t, err)
	require.Nil(t, p.Modifier)
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.Proposal = p
		cur.Waiting = true
		return nil
	}))
	admin := component("9", "", true)
	edit := func(n string) *data {
		current, err := m.db.Vending("1")
		require.NoError(t, err)
		out, err := m.submitShelf(admin, current, "save-draft", current.ReviewKey+":A2", answers{
			"name": {st.Items[1].Name}, "stock": {n}, "price": {"1"}, "colour": {st.Items[1].Color},
		})
		require.NoError(t, err)
		return out
	}
	require.Contains(t, edit("3").Embeds[0].Description, "Total stock: 23")
	card := edit("0").Embeds[0]
	require.Contains(t, card.Description, "**Rotating out**\n- **hotdog** | A2\n  reason: Skipped this week")
	require.Contains(t, card.Description, "Total stock: 20")
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		return approve(cur, "9", friday, false)
	}))
	live, err := m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, live.Items[1].Skipped)
	require.Zero(t, live.Items[1].Left)
	require.Equal(t, st.Items[1].Stock, live.Items[1].Stock)
	panel, err := m.panelMessage(live, friday)
	require.NoError(t, err)
	menu := panel.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
	require.Len(t, menu.Options, 5)
	for _, option := range menu.Options {
		code, _, _ := strings.Cut(option.Value, ":")
		require.NotEqual(t, "A2", code)
	}
	_, err = m.db.Vend(database.VendingQuote{Guild: "1", ID: "order", User: "7", Key: live.SaleKey, Panel: live.Panel.ID,
		Name: live.Items[1].Name, Price: 1, Slot: 1, Expires: friday.Unix() + 60}, friday)
	require.ErrorIs(t, err, database.ErrSoldOut)
	require.NoError(t, m.db.BeginRestock("1", live.Next, live.Next+7*86400, live.Next))
	next, err := m.db.Vending("1")
	require.NoError(t, err)
	report := stockReport(next, nil)
	require.Equal(t, []string{"0/20"}, report.Totals)
	require.Empty(t, report.Shelves[1].Sales)
	require.Equal(t, st.Items[1], fill(starter(next))[1])
}

func TestSkippedShelfBoundaries(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0].Pinned = true
	r := stockReport(st, nil)
	rows := orderRows(r)
	submit := func() (*database.VendingProposal, error) {
		b, err := json.Marshal(map[string]any{"modifier": "Supply chain issues", "shelves": rows})
		require.NoError(t, err)
		return parseProposal(string(b), st, r)
	}
	rows[1]["empty"] = true
	p, err := submit()
	require.NoError(t, err, "a missed delivery can be the entire modifier")
	require.True(t, p.Items[1].Skipped)
	require.False(t, p.Modifier.Base[1].Skipped)
	for key, value := range map[string]any{
		"name": "another thing", "stock": 3, "price": 2, "reason": "", "weekly": map[string]any{"name": "box", "price": 1, "stock": 2},
	} {
		rows = orderRows(r)
		rows[1]["empty"] = true
		rows[1][key] = value
		_, err = submit()
		require.Error(t, err, key)
	}
	rows = orderRows(r)
	rows[0]["empty"] = true
	_, err = submit()
	require.ErrorContains(t, err, "unpinned")
	rows = orderRows(r)
	rows[1]["empty"] = true
	for _, row := range rows[2:] {
		row["price"] = 2
	}
	_, err = submit()
	require.ErrorContains(t, err, "at least two")
}

func TestLillyCanLeaveVacanciesAndStockBelowTheLimit(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Settings.AutoStockLimit = 3
	st.Items[0].Pinned = true
	st.Items[5] = database.VendingItem{}
	r := stockReport(st, nil)
	rows := orderRows(r)
	rows[5]["empty"] = true
	submit := func() (*database.VendingProposal, error) {
		b, err := json.Marshal(map[string]any{"shelves": rows})
		require.NoError(t, err)
		return parseProposal(string(b), st, r)
	}
	_, err = submit()
	require.ErrorContains(t, err, "maximum including pins is 3")
	for _, j := range []int{2, 3, 4} {
		rows[j]["empty"] = true
	}
	p, err := submit()
	require.NoError(t, err)
	require.True(t, p.Items[0].Pinned)
	require.True(t, p.Items[2].Skipped)
	require.Equal(t, database.VendingItem{}, p.Items[5])
	require.Len(t, shelfPicker(database.VendingMachine{Items: fill(*p)}, false).Options, 2)
	rows[0]["empty"] = true
	_, err = submit()
	require.ErrorContains(t, err, "unpinned")
}

func TestOneShelfLimitAndAdminOverride(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Settings.AutoStockLimit = 1
		st.Items = database.VendingShelf{}
		st.Waiting = true
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		result, err := tools[0].Handler(copilot.ToolInvocation{Arguments: map[string]any{}})
		require.NoError(t, err)
		var r report
		require.NoError(t, json.Unmarshal([]byte(result.TextResultForLLM), &r))
		require.Equal(t, 1, r.MaxStockedShelves)
		rows := orderRows(r)
		for _, row := range rows {
			row["empty"] = true
		}
		send := func() copilot.ToolResult {
			result, err := tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"shelves": rows}})
			require.NoError(t, err)
			return result
		}
		require.Contains(t, send().TextResultForLLM, "at least one shelf")
		rows[3]["empty"], rows[3]["name"], rows[3]["stock"], rows[3]["price"] = false, "ducks", 2, 2
		require.Contains(t, send().TextResultForLLM, "weekly allowance")
		rows[3]["price"] = 1
		require.Equal(t, "success", send().ResultType)
		return "", nil
	}
	p, err := m.buildProposal(t.Context(), "1", st)
	require.NoError(t, err)
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.Proposal = p
		cur.ChangeReview("ready")
		return nil
	}))
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	_, err = m.submitShelf(component("9", "", true), st, "save-draft", st.ReviewKey+":A2", answers{
		"name": {"hotdog"}, "price": {"1"}, "stock": {"3"}, "colour": {"Gold"},
	})
	require.NoError(t, err)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.NoError(t, approve(&st, "9", friday, false))
	require.Len(t, shelfPicker(st, false).Options, 2)
	require.Equal(t, 5, quantity(st.Items))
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
	}, 1<<20)
	require.Equal(t, []string{"hello [member]", ":crickets: :cricket:"}, got)
}

func TestChatThatDoesNotFitKeepsTheNewestFromEachChannel(t *testing.T) {
	var messages []*discordgo.Message
	for _, chat := range []struct {
		channel string
		lines   int
	}{{"busy", 100}, {"quiet", 3}} {
		for i := range chat.lines {
			messages = append(messages, &discordgo.Message{ChannelID: chat.channel, Author: &discordgo.User{}, Content: fmt.Sprintf("%s %03d", chat.channel, i)})
		}
	}
	all, used := redact(messages, 1<<20)
	require.Len(t, all, 103)
	require.Equal(t, map[string]int{"busy": 100, "quiet": 3}, used)
	got, used := redact(messages, 200)
	require.Equal(t, 3, used["quiet"], "a busy channel shouldn't crowd out a quiet one")
	require.Less(t, used["busy"], 10)
	require.Len(t, got, used["busy"]+3, "the review card reports what Lilly actually read")
	require.Equal(t, all[:used["busy"]], got[:used["busy"]], "newest first")
}

func TestChatRedactionMatchesWholeNames(t *testing.T) {
	user := &discordgo.User{Username: "al", GlobalName: "Al Green"}
	got, _ := redact([]*discordgo.Message{
		{Author: user, Content: "Al, several small animals. AL Al Green!"},
		{Author: user, Member: &discordgo.Member{Nick: "Été"}, Content: "été? Été, été2026, al_foo, élèveal."},
	}, 1<<20)
	require.Equal(t, []string{
		"[member], several small animals. [member] [member]!",
		"[member]? [member], été2026, al_foo, élèveal.",
	}, got)
}
