package advent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCatalogShape(t *testing.T) {
	require.Len(t, sets, 11)
	counts := map[Tier][]int{}
	for _, s := range sets {
		counts[s.Tier] = append(counts[s.Tier], len(s.Items))
	}
	assert.Equal(t, []int{4, 4, 4, 4}, counts[TierSmall])
	assert.Equal(t, []int{5, 5, 5, 5}, counts[TierLarge])
	assert.Equal(t, []int{3, 3, 3}, counts[TierHighValue])
	assert.Len(t, normalItems, 36)
	assert.Len(t, highItems, 9)
	assert.Len(t, dudItems, 22)
	assert.Len(t, allItems, 67)
	assert.Len(t, itemsByKey, 67, "names are unique case-insensitively")
	assert.EqualValues(t, 1, TierSmall.Points())
	assert.EqualValues(t, 2, TierLarge.Points())
	assert.EqualValues(t, 4, TierHighValue.Points())

	it := lookupItem("  candy   CANE ")
	require.NotNil(t, it)
	assert.Equal(t, "Candy Cane", it.Name)
	assert.False(t, it.Dud())
	assert.True(t, lookupItem("wet mitten").Dud())
	assert.Nil(t, lookupItem("Golden Toenail"))
}

func setHoldings(s *Set, copies int64) Holdings {
	h := Holdings{}
	for _, n := range s.Items {
		h[itemKey(n)] = copies
	}
	return h
}

func TestScoreHoldings_LiveHeldMultiCopy(t *testing.T) {
	candies := sets[0]
	crt := sets[9]
	h := setHoldings(candies, 2)
	for k, v := range setHoldings(crt, 1) {
		h[k] = v
	}
	h[itemKey("Ribbon Candy")] = 5 // extras beyond the limiting piece don't count
	h[itemKey("Wet Mitten")] = 3
	h[itemKey("Glass Bauble")] = 4 // incomplete set

	sc := scoreHoldings(h)
	assert.EqualValues(t, 2*1+1*4, sc.Points)
	assert.EqualValues(t, 3, sc.Sets)
	assert.EqualValues(t, 2, sc.ByTier[TierSmall])
	assert.EqualValues(t, 0, sc.ByTier[TierLarge])
	assert.EqualValues(t, 1, sc.ByTier[TierHighValue])
	assert.EqualValues(t, 3, sc.Duds)
	assert.EqualValues(t, 2, sc.Completed[candies.ID])

	empty := scoreHoldings(nil)
	assert.Zero(t, empty.Points)
}

func TestTradeSides_SetBreakDetection(t *testing.T) {
	candies := sets[0]
	alice := setHoldings(candies, 1)
	bob := Holdings{itemKey("13-Inch CRT Television"): 1}

	// 2-for-1: Alice gives two candies, breaking her set.
	pAfter, tAfter := tradeSides(alice, bob, []string{"Candy Cane", "Ribbon Candy"}, []string{"13-Inch CRT Television"})
	broken := losses(setChanges(alice, pAfter))
	require.Len(t, broken, 1)
	assert.Equal(t, candies, broken[0].Set)
	assert.EqualValues(t, -1, broken[0].PointDelta())
	assert.Empty(t, losses(setChanges(bob, tAfter)))
	assert.EqualValues(t, 2, tAfter[itemKey("Candy Cane")]+tAfter[itemKey("Ribbon Candy")])

	// A spare copy doesn't break anything.
	alice[itemKey("Candy Cane")] = 2
	pAfter, _ = tradeSides(alice, bob, []string{"Candy Cane"}, []string{"13-Inch CRT Television"})
	assert.Empty(t, losses(setChanges(alice, pAfter)))

	// Receiving the last piece completes a set.
	partial := setHoldings(candies, 1)
	delete(partial, itemKey("Peppermint Bark"))
	after := applyItems(partial, []string{"Peppermint Bark"}, 1)
	g := gains(setChanges(partial, after))
	require.Len(t, g, 1)
	assert.Equal(t, candies, g[0].Set)
}

func TestRollPack(t *testing.T) {
	floats := func(vals ...float64) func() float64 {
		return func() float64 {
			v := vals[0]
			vals = vals[1:]
			return v
		}
	}
	first := func(int) int { return 0 }

	// Four normal slots, mystery dud.
	r := rollPack(5, floats(0.5, 0.5, 0.5, 0.5, 0.1), first)
	require.Len(t, r.Items, 5)
	assert.False(t, r.BonusDoor)
	for _, it := range r.Items[:4] {
		assert.Equal(t, normalItems[0], it)
	}
	assert.True(t, r.Items[4].Dud())

	// High-value set slot and high-value mystery.
	r = rollPack(3, floats(0.1, 0.9, 0.8), first)
	require.Len(t, r.Items, 3)
	assert.Equal(t, highItems[0], r.Items[0])
	assert.Equal(t, normalItems[0], r.Items[1])
	assert.Equal(t, highItems[0], r.Items[2])

	// Bonus door replaces the mystery item.
	r = rollPack(5, floats(0.5, 0.5, 0.5, 0.5, 0.95), first)
	assert.Len(t, r.Items, 4)
	assert.True(t, r.BonusDoor)
}

func TestSuggestions(t *testing.T) {
	h := Holdings{itemKey("Candy Cane"): 1, itemKey("Wet Mitten"): 2, itemKey("Glass Bauble"): 0}
	assert.Equal(t, []string{"Candy Cane"}, suggestTradable(h, ""), "duds and zero counts aren't tradable")
	assert.Empty(t, suggestTradable(h, "bauble"))
	got := suggestCatalog("mitten")
	assert.Contains(t, got, "Wet Mitten")
	assert.Contains(t, got, "Wool Mittens")
	assert.LessOrEqual(t, len(suggestCatalog("")), 25)
	for _, n := range suggestCatalog("CANDY") {
		assert.Contains(t, strings.ToLower(n), "candy")
	}
}
