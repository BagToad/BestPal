package database

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func stockedMachine(t *testing.T, stock int) (*DB, VendingQuote, time.Time) {
	t.Helper()
	db := newTestDB(t)
	now := time.Unix(1700000000, 0)
	require.NoError(t, db.UpdateVending("g", func(m *VendingMachine) error {
		m.Settings.Channel, m.Settings.Admin, m.Settings.Bonuses = "shop", "admin", true
		m.Next = now.Add(time.Hour).Unix()
		m.SaleKey = "sale"
		m.Waiting = false
		m.Items[0] = VendingItem{Name: "Warm cinnamon roll", Price: 1, Stock: stock, Left: stock}
		return nil
	}))
	return db, VendingQuote{Guild: "g", ID: "order", Key: "sale", Name: "Warm cinnamon roll", User: "a", Price: 1, Expires: now.Unix() + 60}, now
}

func TestLastUnitHasOneWinner(t *testing.T) {
	db, q, now := stockedMachine(t, 1)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, user := range []string{"a", "b"} {
		wg.Go(func() {
			order := q
			order.User, order.ID = user, user
			_, err := db.Vend(order, now)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else {
			require.ErrorIs(t, err, ErrSoldOut)
		}
	}
	require.Equal(t, 1, winners)
	for _, user := range []string{"a", "b"} {
		items, err := db.GetScoreItems("g", user)
		require.NoError(t, err)
		w, err := db.VendingWallet("g", user)
		require.NoError(t, err)
		require.Equal(t, int64(1-len(items)), w.Total())
	}
	totals, err := db.GetScoreItemTotals("g")
	require.NoError(t, err)
	require.Equal(t, []ScoreItem{{Name: q.Name, Count: 1}}, totals)
}

func TestLegacyLowTideKeepsReviewedQuantitiesAndSettings(t *testing.T) {
	db := newTestDB(t)
	_, err := db.conn.Exec(`INSERT INTO vending_machines(guild_id,state) VALUES('g', '{
		"Settings":{"AllowLow":false}, "WeeksSinceLow":2,
		"Low":true, "Items":[{"Name":"ducks","Stock":5,"Left":1,"Sold":2}],
		"Proposal":{"Low":true,"Items":[{"Name":"ducks","Stock":5}]}
	}')`)
	require.NoError(t, err)
	st, err := db.Vending("g")
	require.NoError(t, err)
	require.False(t, st.Settings.AutoModifiers)
	require.Equal(t, 2, st.WeeksSinceModifier)
	require.NotEmpty(t, st.Modifiers)
	require.Equal(t, 1, st.Items[0].Left)
	require.Equal(t, 5, st.Modifier.Base[0].Stock)
	require.Equal(t, 5, st.Proposal.Modifier.Base[0].Stock)
	require.Equal(t, 3, st.Proposal.Items[0].Stock)
	require.NoError(t, db.UpdateVending("g", func(cur *VendingMachine) error {
		cur.Modifiers = []VendingModifier{}
		return nil
	}))
	st, err = db.Vending("g")
	require.NoError(t, err)
	require.Empty(t, st.Modifiers, "deleted prompts must not return")
	require.Equal(t, 3, st.Proposal.Items[0].Stock)
}

func TestVendingUpgradeKeepsPersonalizedAndQueuedPrompts(t *testing.T) {
	db := newTestDB(t)
	_, err := db.conn.Exec(`INSERT INTO vending_machines(guild_id,state) VALUES('g', '{
		"Settings":{"Allowance":1,"RegularCap":1,"ReplaceAt":25,"IncreaseAt":80},
		"Modifiers":[
			{"name":"Sticky","prompt":"Some things are sticky this week. Give a few of them suitably sticky names."},
			{"name":"Factory Seconds","prompt":"An extra button on each shirt."}
		],
		"NextModifier":{"name":"Sticky","prompt":"Some things are sticky this week. Give a few of them suitably sticky names."},
		"History":[[{"Name":"buttons","Stock":5,"Sold":4,"Price":2}]]
	}')`)
	require.NoError(t, err)
	require.NoError(t, db.UpdateVending("g", func(m *VendingMachine) error {
		require.Equal(t, int64(1), m.Settings.RegularCap)
		require.Equal(t, int64(5), m.Settings.ProposalTimeoutMinutes, "machines without a saved timeout use the new default")
		require.Len(t, m.Modifiers, 2)
		require.Equal(t, stickyPrompt, m.Modifiers[0].Prompt)
		require.Equal(t, "An extra button on each shirt.", m.Modifiers[1].Prompt)
		require.NotEqual(t, m.Modifiers[0], *m.NextModifier)
		m.Modifiers[0] = *m.NextModifier
		return nil
	}))
	m, err := db.Vending("g")
	require.NoError(t, err)
	require.Equal(t, *m.NextModifier, m.Modifiers[0], "upgrade should not reapply after an explicit edit")
	require.Len(t, m.Weeks, 1)
	require.True(t, m.Weeks[0].Regular)
	require.Equal(t, VendingSale{Name: "buttons", Stock: 5, Sold: 4, Price: 2}, m.Weeks[0].Sales[0])
}

func TestVendingWeeksKeepOffersSeparateFromRegularDemand(t *testing.T) {
	db, _, _ := stockedMachine(t, 4)
	m, err := db.Vending("g")
	require.NoError(t, err)
	next := m.Next
	for i := range vendingHistoryWeeks + 1 {
		require.NoError(t, db.UpdateVending("g", func(st *VendingMachine) error {
			st.Waiting = false
			st.Modifier = nil
			st.ExcludeSales = i == vendingHistoryWeeks
			if i == vendingHistoryWeeks-1 {
				st.Modifier = &VendingEffect{Name: "Special", Base: st.Items}
				st.Items[0].Name = "a slightly smaller roll"
				st.Items[0].Price = 2
			}
			return nil
		}))
		require.NoError(t, db.BeginRestock("g", next, next+7*86400, next))
		next += 7 * 86400
	}
	m, err = db.Vending("g")
	require.NoError(t, err)
	require.Len(t, m.Weeks, vendingHistoryWeeks)
	require.Empty(t, m.Weeks[0], "a partial week ages the earlier offers without adding sales")
	require.False(t, m.Weeks[1].Regular)
	require.Equal(t, VendingSale{Name: "a slightly smaller roll", Price: 2, Stock: 4, Sold: 0}, m.Weeks[1].Sales[0])
	require.True(t, m.Weeks[2].Regular)
	require.Equal(t, VendingSale{Name: "Warm cinnamon roll", Price: 1, Stock: 4, Sold: 0}, m.Weeks[2].Sales[0])
}

func TestVendingRepeatPurchasesAndWeeklyBoundary(t *testing.T) {
	db, q, now := stockedMachine(t, 5)
	st, err := db.Vending("g")
	require.NoError(t, err)
	e := WalletEntry{ID: "grant", Guild: "g", User: "a", Actor: "mod", Reason: "bonus", Created: now.Unix()}
	require.NoError(t, db.AdjustWallet(e, Wallet{Regular: 1}, Wallet{Regular: 1, Bonus: 2}, true, st.Next))
	w, err := db.Vend(q, now)
	require.NoError(t, err)
	require.Equal(t, Wallet{Regular: 1, Bonus: 1}, w)
	_, err = db.Vend(q, now)
	require.Error(t, err, "a repeated interaction cannot buy twice")
	for _, id := range []string{"two", "three"} {
		q.ID = id
		_, err = db.Vend(q, now)
		require.NoError(t, err)
	}
	q.ID = "four"
	_, err = db.Vend(q, now)
	require.ErrorIs(t, err, ErrNotEnoughCoins)
	items, err := db.GetScoreItems("g", "a")
	require.NoError(t, err)
	require.Equal(t, []ScoreItem{{Name: q.Name, Count: 3}}, items)
	next := st.Next + 7*86400
	require.NoError(t, db.BeginRestock("g", st.Next, next, st.Next))
	require.ErrorIs(t, db.BeginRestock("g", st.Next, next, st.Next), ErrVendingStale)
	w, err = db.VendingWallet("g", "a")
	require.NoError(t, err)
	require.Equal(t, Wallet{Regular: 1}, w)
	st, err = db.Vending("g")
	require.NoError(t, err)
	require.True(t, st.Waiting)
	require.Equal(t, 3, st.Weeks[0].Sales[0].Sold)
	require.Equal(t, q.Price, st.Weeks[0].Sales[0].Price)
	_, err = db.Vend(q, now)
	require.ErrorIs(t, err, ErrVendingClosed)
}

func TestVendOverflowAndInvalidQuotesRollBack(t *testing.T) {
	db, q, now := stockedMachine(t, 2)
	_, err := db.GiveScoreItem("g", "a", q.Name, math.MaxInt64)
	require.NoError(t, err)
	_, err = db.Vend(q, now)
	require.Error(t, err)
	for _, edit := range []func(*VendingQuote){
		func(o *VendingQuote) { o.Key = "old" }, func(o *VendingQuote) { o.Expires = now.Unix() }, func(o *VendingQuote) { o.Price = 2 },
	} {
		o := q
		edit(&o)
		_, err = db.Vend(o, now)
		require.ErrorIs(t, err, ErrVendingStale)
	}
	w, err := db.VendingWallet("g", "a")
	require.NoError(t, err)
	require.Equal(t, int64(1), w.Total())
	st, err := db.Vending("g")
	require.NoError(t, err)
	require.Equal(t, 2, st.Items[0].Left)
	history, err := db.WalletHistory("g", "a")
	require.NoError(t, err)
	require.Empty(t, history)
}

func TestRenameAndWipeRemoveStaleOffersAndShelves(t *testing.T) {
	db, q, now := stockedMachine(t, 2)
	_, err := db.Vend(q, now)
	require.NoError(t, err)
	require.NoError(t, db.UpdateVending("g", func(st *VendingMachine) error {
		st.Weeks = []VendingWeek{vendingWeek(st.Items, true)}
		return nil
	}))
	_, err = db.DraftGift(Gift{ID: "gift", GuildID: "g", ChannelID: "shop", Sender: "a", Recipient: "b", Name: q.Name, Count: 1}, now)
	require.NoError(t, err)
	_, _, err = db.RenameScoreItem("g", q.Name, "snack")
	require.NoError(t, err)
	_, err = db.ActOnGift("g", "gift", "a", "shop", "", "post", now)
	require.ErrorIs(t, err, ErrGiftClosed)
	q.ID = "new"
	_, err = db.Vend(q, now)
	require.ErrorIs(t, err, ErrVendingStale)
	st, err := db.Vending("g")
	require.NoError(t, err)
	require.Equal(t, "snack", st.Items[0].Name)
	require.Equal(t, "snack", st.Weeks[0].Sales[0].Name)
	_, err = db.WipeScoreItem("g", "Snack")
	require.NoError(t, err)
	st, err = db.Vending("g")
	require.NoError(t, err)
	require.Empty(t, st.Items[0].Name)
	require.Zero(t, st.Items[0].Left)
	require.Empty(t, st.Weeks[0].Sales[0].Name)
}

func TestModerationAlsoUpdatesTheNormalShelfDuringAModifier(t *testing.T) {
	db, q, _ := stockedMachine(t, 4)
	_, err := db.GiveScoreItem("g", "a", q.Name, 1)
	require.NoError(t, err)
	require.NoError(t, db.UpdateVending("g", func(st *VendingMachine) error {
		st.Modifier = &VendingEffect{Name: "Sticky", Base: st.Items}
		st.Items[0].Name = "sticky roll"
		return nil
	}))
	_, _, err = db.RenameScoreItem("g", q.Name, "bun")
	require.NoError(t, err)
	st, err := db.Vending("g")
	require.NoError(t, err)
	require.Equal(t, "sticky roll", st.Items[0].Name)
	require.Equal(t, "bun", st.Modifier.Base[0].Name)
	_, err = db.WipeScoreItem("g", "bun")
	require.NoError(t, err)
	st, err = db.Vending("g")
	require.NoError(t, err)
	require.Empty(t, st.Modifier.Base[0].Name, "a wiped thing must not come back after the modifier")
}

func TestGiftRequiresOwnedGeneralItemsAndConsent(t *testing.T) {
	db := newTestDB(t)
	now := time.Unix(1700000000, 0)
	g := Gift{GuildID: "g", ID: "offer", Sender: "a", Recipient: "b", ChannelID: "ch", Name: "hotdog", Count: 1}
	_, err := db.GiveScoreItemInCollection("g", "a", "event", "hotdog", 8)
	require.NoError(t, err)
	_, err = db.DraftGift(g, now)
	require.ErrorIs(t, err, ErrGiftHoldings)
	_, err = db.GiveScoreItem("g", "a", "Hotdog", 2)
	require.NoError(t, err)
	draft, err := db.DraftGift(g, now)
	require.NoError(t, err)
	require.Equal(t, "Hotdog", draft.Name)
	_, err = db.ActOnGift("g", "offer", "a", "ch", "", "post", now)
	require.NoError(t, err)
	require.NoError(t, db.BindGift("offer", "msg"))
	g.ID = "second"
	_, err = db.DraftGift(g, now)
	require.NoError(t, err)
	_, err = db.ActOnGift("g", "second", "a", "ch", "", "post", now)
	require.ErrorIs(t, err, ErrGiftPending)
	for _, test := range []struct {
		actor, msg, action string
		want               error
	}{
		{"a", "msg", "accept", ErrGiftActor}, {"b", "msg", "withdraw", ErrGiftActor}, {"b", "other", "accept", ErrGiftClosed},
		{"b", "msg", "accept", nil}, {"b", "msg", "accept", ErrGiftClosed},
	} {
		_, err = db.ActOnGift("g", "offer", test.actor, "ch", test.msg, test.action, now)
		require.True(t, errors.Is(err, test.want), "%s: %v", test.action, err)
	}
	for _, u := range []string{"a", "b"} {
		items, err := db.GetScoreItems("g", u)
		require.NoError(t, err)
		require.Equal(t, []ScoreItem{{Name: "Hotdog", Count: 1}}, items)
	}
	_, err = db.ActOnGift("g", "second", "a", "ch", "", "post", now)
	require.NoError(t, err)
	require.NoError(t, db.BindGift("second", "m2"))
	_, err = db.ActOnGift("g", "second", "b", "ch", "m2", "accept", now.Add(10*time.Minute))
	require.ErrorIs(t, err, ErrGiftClosed)
}
