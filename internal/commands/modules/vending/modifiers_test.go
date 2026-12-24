package vending

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestManageShowsOnlyModifiersToModerators(t *testing.T) {
	m := testMachine(t)
	cmds := make(map[string]*types.Command)
	m.Register(cmds, nil)
	require.NotContains(t, cmds, "vending-modifiers")
	require.Equal(t, int64(discordgo.PermissionBanMembers), *cmds["vending"].ApplicationCommand.DefaultMemberPermissions)

	run := func(sub string, permissions int64) *data {
		i := component("8", "", false)
		i.Member.Permissions = permissions
		i.Type = discordgo.InteractionApplicationCommand
		i.Data = discordgo.ApplicationCommandInteractionData{Name: "vending", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: sub, Type: discordgo.ApplicationCommandOptionSubCommand},
		}}
		out, err := dispatch(m, i)
		require.NoError(t, err)
		return out
	}
	require.Empty(t, run("manage", 0).Components)
	require.Contains(t, run("propose", discordgo.PermissionBanMembers).Content, "Administrator")
	menu := run("manage", discordgo.PermissionBanMembers)
	require.Len(t, menu.Components, 1)
	require.Len(t, menu.Components[0].(discordgo.ActionsRow).Components, 1)
	require.Equal(t, "modifiers", firstButton(menu))
	require.NotContains(t, menu.Content, "<#")

	admin := run("manage", discordgo.PermissionAdministrator)
	buttons := admin.Components[1].(discordgo.ActionsRow).Components
	var ids []string
	for _, c := range buttons {
		ids = append(ids, c.(discordgo.Button).CustomID)
	}
	require.Contains(t, ids, prefix+"modifiers")
	require.Contains(t, ids, prefix+"next")
}

func TestModeratorLibraryAndAdminOnlyQueue(t *testing.T) {
	m := testMachine(t)
	state := func() database.VendingMachine {
		st, err := m.db.Vending("1")
		require.NoError(t, err)
		return st
	}
	mod := func(action string, values ...string) *data {
		i := component("8", action, false, values...)
		i.Member.Permissions = discordgo.PermissionBanMembers
		out, err := dispatch(m, i)
		require.NoError(t, err)
		return out
	}
	submit := func(form *data, prompt string) *discordgo.InteractionCreate {
		i := component("8", "", false)
		i.Member.Permissions = discordgo.PermissionBanMembers
		i.Type = discordgo.InteractionModalSubmit
		i.Data = discordgo.ModalSubmitInteractionData{CustomID: form.CustomID, Components: []discordgo.MessageComponent{
			&discordgo.Label{Component: &discordgo.TextInput{CustomID: "name", Value: "Flypaper"}},
			&discordgo.Label{Component: &discordgo.TextInput{CustomID: "prompt", Value: prompt}},
		}}
		return i
	}
	before := state()
	library := mod(firstButton(mod("manage")))
	actions := library.Components[len(library.Components)-1].(discordgo.ActionsRow).Components
	require.Equal(t, prefix+"manage", actions[len(actions)-1].(discordgo.Button).CustomID)
	form := mod("mod-add:" + before.ModifierKey)
	add := submit(form, "Some items are sticky this week.")
	add.Member.Permissions = 0
	denied, err := dispatch(m, add)
	require.NoError(t, err)
	require.Contains(t, denied.Content, "Ban Members")
	add.Member.Permissions = discordgo.PermissionBanMembers
	_, err = dispatch(m, add)
	require.NoError(t, err)
	_, err = dispatch(m, add)
	require.ErrorIs(t, err, database.ErrVendingStale)
	st := state()
	j := len(before.Modifiers)
	require.Len(t, st.Modifiers, j+1)
	prompt := st.Modifiers[j]
	require.Contains(t, mod("queue:"+st.ReviewKey, "use:Flypaper").Content, "Administrator")
	require.Nil(t, state().NextModifier)
	confirm, err := dispatch(m, component("9", "queue:"+st.ReviewKey, true, "use:Flypaper"))
	require.NoError(t, err)
	require.Contains(t, confirm.Content, prompt.Prompt)
	_, err = dispatch(m, component("9", firstButton(confirm), true))
	require.NoError(t, err)

	view := mod("mod-view:"+st.ModifierKey, strconv.Itoa(j))
	edit := mod(firstButton(view))
	_, err = dispatch(m, submit(edit, "These things are covered in glue."))
	require.NoError(t, err)
	require.NotEqual(t, prompt.Prompt, state().Modifiers[j].Prompt)
	remove := mod("mod-delete:" + state().ModifierKey + ":" + strconv.Itoa(j))
	mod(firstButton(remove))
	st = state()
	require.Equal(t, before.Modifiers, st.Modifiers)
	require.Equal(t, &prompt, st.NextModifier, "editing the library cannot change an admin's queued instructions")
	require.Equal(t, before.Items, st.Items)
	require.Equal(t, before.SaleKey, st.SaleKey)
}

func TestModifierLastsOneDeliveryButThePurchaseIsReal(t *testing.T) {
	m := testMachine(t)
	mod := database.VendingModifier{Name: "Flypaper", Prompt: "Some items are sticky this week."}
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Items[0].Name = "horse"
		st.Settings.AutoModifiers = false
		st.WeeksSinceModifier = 0
		st.NextModifier = &mod
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	r := stockReport(st, nil)
	require.Equal(t, []database.VendingModifier{mod}, r.Modifiers)
	require.Equal(t, mod.Name, r.RequiredModifier)
	var rows []map[string]any
	for _, slot := range r.Shelves {
		rows = append(rows, map[string]any{"code": slot.Code, "name": slot.Name, "stock": slot.Stock, "price": slot.Price, "reason": "Syrup spill."})
	}
	rows[0]["weekly"] = map[string]any{"name": "sticky horse", "price": 1, "stock": 3}
	rows[1]["weekly"] = map[string]any{"name": "hotdog stuck to the glass", "price": 2, "stock": 2}
	raw := func(name string) string {
		b, err := json.Marshal(map[string]any{"modifier": name, "shelves": rows})
		require.NoError(t, err)
		return string(b)
	}
	_, err = parseProposal(raw(""), st, r)
	require.Error(t, err)
	_, err = parseProposal(raw("Another prompt"), st, r)
	require.Error(t, err)
	rows[1]["weekly"].(map[string]any)["price"] = 4
	_, err = parseProposal(raw(mod.Name), st, r)
	require.Error(t, err, "weekly offers still have to follow the price rules")
	rows[1]["weekly"].(map[string]any)["price"] = 2
	p, err := parseProposal(raw(mod.Name), st, r)
	require.NoError(t, err, "weekly variants do not require chat history or replaceable shelves")
	st.Proposal = p
	require.ErrorIs(t, approve(&st, "9", friday, false), database.ErrVendingStale)
	require.Equal(t, "horse", st.Items[0].Name)
	require.NoError(t, m.db.BeginRestock("1", st.Next, st.Next+7*86400, st.Next))
	m.now = func() time.Time { return time.Unix(st.Next+1, 0) }
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		require.Equal(t, &mod, cur.NextModifier)
		cur.Proposal = p
		return approve(cur, "9", m.now(), false)
	}))
	active, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Nil(t, active.NextModifier)
	require.Equal(t, 3, active.Items[0].Left)
	require.Equal(t, 2, active.Items[1].Price)
	quote, err := dispatch(m, component("7", "pick:"+active.SaleKey, false, "A1"))
	require.NoError(t, err)
	require.Contains(t, quote.Embeds[0].Title, "sticky horse")
	_, err = dispatch(m, component("7", firstButton(quote), false))
	require.NoError(t, err)
	require.NoError(t, m.db.BeginRestock("1", active.Next, active.Next+7*86400, active.Next))
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		next := starter(*cur)
		cur.Proposal = &next
		return approve(cur, "9", time.Unix(active.Next+1, 0), false)
	}))
	normal, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Nil(t, normal.Modifier)
	require.Equal(t, st.Items, normal.Items)
	items, err := m.db.GetScoreItems("1", "7")
	require.NoError(t, err)
	require.Equal(t, []database.ScoreItem{{Name: "sticky horse", Count: 1}}, items)
	_, err = m.db.DraftGift(database.Gift{ID: "gift", GuildID: "1", ChannelID: "2", Sender: "7", Recipient: "8", Name: "sticky horse", Count: 1}, m.now())
	require.NoError(t, err)
}

func TestAutomaticModifiersRespectCooldownAndOneOffSkip(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.WeeksSinceModifier = 0
	require.Empty(t, stockReport(st, nil).Modifiers)
	st.WeeksSinceModifier = st.Settings.Cooldown
	require.Equal(t, st.Modifiers, stockReport(st, nil).Modifiers)
	st.Settings.AutoModifiers = false
	require.Empty(t, stockReport(st, nil).Modifiers)

	skip, err := dispatch(m, component("9", "queue:"+st.ReviewKey, true, "none"))
	require.NoError(t, err)
	_, err = dispatch(m, component("9", firstButton(skip), true))
	require.NoError(t, err)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, st.Settings.AutoModifiers)
	require.Empty(t, stockReport(st, nil).Modifiers)
	st.Waiting = true
	draft := starter(st)
	st.Proposal = &draft
	require.NoError(t, approve(&st, "9", friday, false))
	require.Nil(t, st.Modifier)
	require.NotEmpty(t, stockReport(st, nil).Modifiers)
}
