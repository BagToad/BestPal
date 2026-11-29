package advent

import (
	"fmt"
	"sort"
	"strings"

	"gamerpal/internal/database"
)

// Tier is a set's rarity tier.
type Tier int

const (
	TierSmall Tier = iota
	TierLarge
	TierHighValue
)

// Points per completed set copy, by tier.
func (t Tier) Points() int64 {
	switch t {
	case TierSmall:
		return 1
	case TierLarge:
		return 2
	default:
		return 4
	}
}

// Name is the tier's display name.
func (t Tier) Name() string {
	switch t {
	case TierSmall:
		return "Small"
	case TierLarge:
		return "Large"
	default:
		return "High-Value"
	}
}

// Set is a collectible set. Holding one of every item completes one copy.
type Set struct {
	ID    string
	Name  string
	Tier  Tier
	Color string // heart emoji; each set has its own
	Items []string
}

// Label is the set's colour plus bolded name, e.g. "❤️ **Holiday Candies**".
func (s *Set) Label() string { return s.Color + " **" + s.Name + "**" }

// Points is how many points one completed copy is worth.
func (s *Set) Points() int64 { return s.Tier.Points() }

// Item is a catalog entry. Set is nil for soulbound duds.
type Item struct {
	Name string
	Set  *Set
}

// Dud reports whether the item is a soulbound dud (no points, not tradable).
func (it *Item) Dud() bool { return it.Set == nil }

// highValueMark follows the colour of high-value set pieces.
const highValueMark = "✨"

// dudIcon marks soulbound duds: trinkets outside the set colours.
const dudIcon = "🪩"

// Icon is the item's colour (plus ✨ when high-value), or the dud icon.
func (it *Item) Icon() string {
	switch {
	case it.Dud():
		return dudIcon
	case it.Set.Tier == TierHighValue:
		return it.Set.Color + highValueMark
	default:
		return it.Set.Color
	}
}

var sets = []*Set{
	{ID: "holiday_candies", Name: "Holiday Candies", Tier: TierSmall, Color: "❤️", Items: []string{"Candy Cane", "Chocolate Orange", "Peppermint Bark", "Ribbon Candy"}},
	{ID: "stocking_stuffers", Name: "Stocking Stuffers", Tier: TierSmall, Color: "🩷", Items: []string{"Pack of Socks", "Fleece Blanket", "Novelty Mug", "Lip Balm Trio"}},
	{ID: "cozy_hot_drinks", Name: "Cozy Hot Drinks", Tier: TierSmall, Color: "🤎", Items: []string{"Hot Cocoa with Marshmallows", "Spiced Apple Cider", "Eggnog", "Peppermint Mocha"}},
	{ID: "christmas_cookies", Name: "Christmas Cookies", Tier: TierSmall, Color: "🧡", Items: []string{"Gingerbread Man", "Frosted Sugar Tree", "Snickerdoodle", "Shortbread Star"}},
	{ID: "tree_ornaments", Name: "Tree Ornaments", Tier: TierLarge, Color: "💚", Items: []string{"Glass Bauble", "Tinsel Garland", "Popcorn String", "Wooden Nutcracker", "Star Tree Topper"}},
	{ID: "outdoor_decorations", Name: "Outdoor Decorations", Tier: TierLarge, Color: "🩵", Items: []string{"Inflatable Snowman", "Icicle Lights", "Front Door Wreath", "Light-Up Reindeer", "Giant Lawn Candy Cane"}},
	{ID: "winter_wardrobe", Name: "Winter Wardrobe", Tier: TierLarge, Color: "💙", Items: []string{"Ugly Christmas Sweater", "Wool Mittens", "Knit Scarf", "Snow Boots", "Fuzzy Earmuffs"}},
	{ID: "holiday_feast", Name: "Holiday Feast", Tier: TierLarge, Color: "💛", Items: []string{"Roast Turkey", "Glazed Ham", "Mashed Potatoes & Gravy", "Cranberry Sauce", "Yule Log Cake"}},
	{ID: "vintage_heirlooms", Name: "Grandma's Vintage Heirlooms", Tier: TierHighValue, Color: "💜", Items: []string{"Light-Up Ceramic Christmas Tree", "Spinning Brass Angel Chimes", "Hidden Glass Tree Pickle"}},
	{ID: "christmas_morning_98", Name: "Christmas Morning '98", Tier: TierHighValue, Color: "🖤", Items: []string{"13-Inch CRT Television", "Translucent Purple Controller", "Pokémon Yellow for Game Boy"}},
	{ID: "most_stolen_gifts", Name: "Most-Stolen Party Gifts", Tier: TierHighValue, Color: "🤍", Items: []string{"Countertop Espresso Machine", "Heated Weighted Blanket", "Countertop Popcorn Maker"}},
}

var dudNames = []string{
	"Empty Gift Card", "Slippers That Don't Fit", "Dollar Tree Lotion", "Thanksgiving Decoration",
	"Scam Concert Tickets", "Empty iPhone Box", "Failed NFT", "Steam Code Already Used",
	"GTA VI from Temu", "Melted Snowball", "Itchy Beanie", "Pocket Lint",
	"Jacket 2 Sizes Too Small", "Can of Boiled Chicken", "Can of Coke Zero Orange Cream", "Wet Mitten",
	"Page from Moodle's Diary", "Single Avocado", "Lilly Bugs", "Re-Gifted Fruitcake",
	"Tangled String of Dead Lights", "Loose AA Battery (No Packaging)",
}

var (
	itemsByKey  = map[string]*Item{}
	allItems    []*Item // catalog order: set items, then duds
	normalItems []*Item // small + large set pieces
	highItems   []*Item
	dudItems    []*Item
)

func init() {
	for _, s := range sets {
		for _, name := range s.Items {
			it := &Item{Name: name, Set: s}
			addItem(it)
			if s.Tier == TierHighValue {
				highItems = append(highItems, it)
			} else {
				normalItems = append(normalItems, it)
			}
		}
	}
	for _, name := range dudNames {
		it := &Item{Name: name}
		addItem(it)
		dudItems = append(dudItems, it)
	}
	database.RegisterAdventDuds(dudNames...)
}

func addItem(it *Item) {
	key := itemKey(it.Name)
	if _, dup := itemsByKey[key]; dup {
		panic("advent: duplicate catalog item " + it.Name)
	}
	itemsByKey[key] = it
	allItems = append(allItems, it)
}

// itemKey matches score_items' name_key.
func itemKey(name string) string {
	return strings.ToLower(database.NormalizeScoreItemName(name))
}

// lookupItem finds a catalog item by name, case-insensitively.
func lookupItem(name string) *Item {
	return itemsByKey[itemKey(name)]
}

// Mystery slot and set-piece odds.
const (
	slotHighValueChance  = 0.15
	mysteryDudChance     = 0.70
	mysteryHighValueOdds = 0.20 // after the dud chance; the rest is a bonus door
)

// Roll is one door's contents.
type Roll struct {
	Items     []*Item
	BonusDoor bool
}

// rollPack rolls a door of n items: n-1 set pieces plus one mystery slot.
// randFloat returns [0,1) and randN returns [0,n).
func rollPack(n int, randFloat func() float64, randN func(int) int) Roll {
	var r Roll
	for range n - 1 {
		if randFloat() < slotHighValueChance {
			r.Items = append(r.Items, highItems[randN(len(highItems))])
		} else {
			r.Items = append(r.Items, normalItems[randN(len(normalItems))])
		}
	}
	switch x := randFloat(); {
	case x < mysteryDudChance:
		r.Items = append(r.Items, dudItems[randN(len(dudItems))])
	case x < mysteryDudChance+mysteryHighValueOdds:
		r.Items = append(r.Items, highItems[randN(len(highItems))])
	default:
		r.BonusDoor = true
	}
	return r
}

// Holdings is how many of each item a player has, keyed by itemKey.
type Holdings = database.AdventHoldings

func held(h Holdings, name string) int64 { return h[itemKey(name)] }

// completedCopies is how many full copies of a set the holdings complete.
func completedCopies(h Holdings, s *Set) int64 {
	var n int64 = -1
	for _, name := range s.Items {
		c := held(h, name)
		if n < 0 || c < n {
			n = c
		}
	}
	if n < 0 {
		return 0
	}
	return n
}

// Score is a player's live-held standing.
type Score struct {
	Points    int64
	Sets      int64
	ByTier    [3]int64 // completed sets per tier
	Duds      int64
	Completed map[string]int64 // set ID -> completed copies
}

func scoreHoldings(h Holdings) Score {
	sc := Score{Completed: map[string]int64{}}
	for _, s := range sets {
		n := completedCopies(h, s)
		sc.Completed[s.ID] = n
		sc.Sets += n
		sc.ByTier[s.Tier] += n
		sc.Points += n * s.Points()
	}
	for _, d := range dudItems {
		sc.Duds += held(h, d.Name)
	}
	return sc
}

// SetChange is a change in completed copies of one set.
type SetChange struct {
	Set   *Set
	Delta int64
}

// PointDelta is the change's effect on points.
func (c SetChange) PointDelta() int64 { return c.Delta * c.Set.Points() }

// setChanges lists sets whose completed copies differ between two holdings,
// in catalog order.
func setChanges(before, after Holdings) []SetChange {
	var out []SetChange
	for _, s := range sets {
		if d := completedCopies(after, s) - completedCopies(before, s); d != 0 {
			out = append(out, SetChange{Set: s, Delta: d})
		}
	}
	return out
}

func gains(changes []SetChange) []SetChange {
	var out []SetChange
	for _, c := range changes {
		if c.Delta > 0 {
			out = append(out, c)
		}
	}
	return out
}

func losses(changes []SetChange) []SetChange {
	var out []SetChange
	for _, c := range changes {
		if c.Delta < 0 {
			out = append(out, c)
		}
	}
	return out
}

func cloneHoldings(h Holdings) Holdings {
	out := Holdings{}
	for k, v := range h {
		out[k] = v
	}
	return out
}

// applyItems returns holdings with each named item added (sign 1) or removed
// (sign -1).
func applyItems(h Holdings, names []string, sign int64) Holdings {
	out := cloneHoldings(h)
	for _, n := range names {
		out[itemKey(n)] += sign
	}
	return out
}

// tradeSides returns both players' holdings after a trade where the
// proposer gives give and receives want.
func tradeSides(proposer, target Holdings, give, want []string) (Holdings, Holdings) {
	p := applyItems(applyItems(proposer, give, -1), want, 1)
	t := applyItems(applyItems(target, want, -1), give, 1)
	return p, t
}

// describeItem renders an item for a reveal or trade card, e.g.
// "🖤✨ **13-Inch CRT Television** · Christmas Morning '98".
func describeItem(it *Item) string {
	if it.Dud() {
		return dudIcon + " *" + it.Name + "* · soulbound trinket"
	}
	return fmt.Sprintf("%s **%s** · %s", it.Icon(), it.Name, it.Set.Name)
}

func pluralPts(n int64) string {
	if n == 1 || n == -1 {
		return fmt.Sprintf("%d pt", n)
	}
	return fmt.Sprintf("%d pts", n)
}

// suggestTradable lists catalog set pieces the holdings include whose names
// contain query, sorted by name, at most 25.
func suggestTradable(h Holdings, query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	for _, it := range allItems {
		if it.Dud() || held(h, it.Name) <= 0 {
			continue
		}
		if strings.Contains(strings.ToLower(it.Name), q) {
			out = append(out, it.Name)
		}
	}
	sort.Strings(out)
	if len(out) > 25 {
		out = out[:25]
	}
	return out
}

// suggestCatalog lists any catalog items whose names contain query.
func suggestCatalog(query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	for _, it := range allItems {
		if strings.Contains(strings.ToLower(it.Name), q) {
			out = append(out, it.Name)
			if len(out) == 25 {
				break
			}
		}
	}
	return out
}
