package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const adventColl = "Holiday 2026"

var adventNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func newAdventDB(t *testing.T) *DB {
	t.Helper()
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestScoreItems_MigratesLegacyTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.Exec(`CREATE TABLE score_items (
		id INTEGER PRIMARY KEY, guild_id TEXT NOT NULL, user_id TEXT NOT NULL,
		name TEXT NOT NULL, name_key TEXT NOT NULL, count INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE (guild_id, user_id, name_key))`)
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO score_items (id, guild_id, user_id, name, name_key, count) VALUES (7, 'g', 'u', 'Candy Cane', 'candy cane', 4)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	db, err := NewDB(path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	items, err := db.GetScoreItems("g", "u")
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "Candy Cane", items[0].Name)
	require.Equal(t, int64(4), items[0].Count)

	r, err := db.GiveScoreItemInCollection("g", "u", adventColl, "candy cane", 2)
	require.NoError(t, err)
	require.Equal(t, GiveApplied, r)

	general, err := db.GetScoreItems("g", "u")
	require.NoError(t, err)
	require.Equal(t, int64(4), general[0].Count)
	inColl, err := db.GetScoreItemsInCollection("g", "u", "holiday 2026")
	require.NoError(t, err)
	require.Len(t, inColl, 1)
	require.Equal(t, int64(2), inColl[0].Count)

	colls, err := db.ListScoreCollections("g")
	require.NoError(t, err)
	require.Equal(t, []string{adventColl}, colls)
}

const testDud = "Pocket Lint"

func init() { RegisterAdventDuds(testDud) }

func TestScoreItems_CollectionsAreSeparate(t *testing.T) {
	db := newAdventDB(t)
	giveApplied(t, db, "g", "u", testDud, 1)
	_, err := db.GiveScoreItemInCollection("g", "u", adventColl, testDud, 5)
	require.NoError(t, err)

	_, entries, err := db.GetScoreLeaderboard("g", testDud, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), entries[0].Count)
	_, entries, err = db.GetScoreLeaderboardInCollection("g", adventColl, testDud, 10)
	require.NoError(t, err)
	require.Equal(t, int64(5), entries[0].Count)

	people, err := db.WipeScoreItem("g", testDud)
	require.NoError(t, err)
	require.Equal(t, 1, people)
	h, err := db.AdventUserHoldings("g", "u", adventColl)
	require.NoError(t, err)
	require.Equal(t, int64(5), h["pocket lint"])

	require.NoError(t, db.PurgeScoreMember("g", "u"))
	h, err = db.AdventUserHoldings("g", "u", adventColl)
	require.NoError(t, err)
	require.Empty(t, h)
}

func TestAdvent_PiecesAndDudsAreStoredApart(t *testing.T) {
	db := newAdventDB(t)
	_, err := db.OpenAdventDoor(openReq([]int{1}, false, "Star", testDud))
	require.NoError(t, err)
	r, err := db.GiveAdventItem("g", "u", adventColl, "Bell", 2)
	require.NoError(t, err)
	require.Equal(t, GiveApplied, r)
	_, err = db.GiveScoreItemInCollection("g", "u", adventColl, "Star", 3)
	require.NoError(t, err)

	things, err := db.GetScoreItemsInCollection("g", "u", adventColl)
	require.NoError(t, err)
	require.Equal(t, []ScoreItem{{Name: testDud, Count: 1}, {Name: "Star", Count: 3}}, things)
	h, err := db.AdventUserHoldings("g", "u", adventColl)
	require.NoError(t, err)
	require.Equal(t, AdventHoldings{"star": 1, "bell": 2, "pocket lint": 1}, h, "non-dud things don't count")
	all, err := db.AdventCollectionHoldings("g", adventColl)
	require.NoError(t, err)
	require.Equal(t, map[string]AdventHoldings{"u": h}, all)

	res, held, err := db.TakeAdventItem("g", "u", adventColl, "bell", 3)
	require.NoError(t, err)
	require.Equal(t, TakeInsufficient, res)
	require.Equal(t, int64(2), held)
	res, _, err = db.TakeAdventItem("g", "u", adventColl, "bell", 2)
	require.NoError(t, err)
	require.Equal(t, TakeApplied, res)
	res, _, err = db.TakeAdventItem("g", "u", adventColl, testDud, 1)
	require.NoError(t, err)
	require.Equal(t, TakeApplied, res)
	h, _ = db.AdventUserHoldings("g", "u", adventColl)
	require.Equal(t, AdventHoldings{"star": 1}, h)

	require.NoError(t, db.ResetAdvent("g", adventColl))
	h, _ = db.AdventUserHoldings("g", "u", adventColl)
	require.Empty(t, h)
}

func openReq(days []int, bonus bool, items ...string) AdventOpenRequest {
	return AdventOpenRequest{
		GuildID: "g", UserID: "u", Collection: adventColl, Days: days, AllowBonus: bonus, LogDay: 3, Now: adventNow,
		Roll: func(AdventDoor, AdventHoldings) (AdventPack, error) {
			return AdventPack{Items: items, LogText: "u opened a door"}, nil
		},
	}
}

func TestAdvent_OpenDoorPriorityAndBonus(t *testing.T) {
	db := newAdventDB(t)

	res, err := db.OpenAdventDoor(openReq([]int{2, 3}, true, "Star", "Star"))
	require.NoError(t, err)
	require.Equal(t, AdventDoor{Kind: AdventDoorDaily, Day: 2}, res.Door)
	require.Empty(t, res.Before)

	res, err = db.OpenAdventDoor(openReq([]int{2, 3}, true, "Bell"))
	require.NoError(t, err)
	require.Equal(t, AdventDoor{Kind: AdventDoorDaily, Day: 3}, res.Door)
	require.Equal(t, int64(2), res.Before["star"])
	require.True(t, res.Claimed[2] && res.Claimed[3])

	res, err = db.OpenAdventDoor(openReq([]int{2, 3}, true, "Bell"))
	require.NoError(t, err)
	require.Equal(t, AdventDoorNone, res.Door.Kind)

	require.NoError(t, db.GrantAdventBonusDoors("g", []string{"u"}, 1, adventNow))
	res, err = db.OpenAdventDoor(openReq([]int{2, 3}, false, "Bell"))
	require.NoError(t, err)
	require.Equal(t, AdventDoorNone, res.Door.Kind, "bonus doors not allowed")
	require.Equal(t, int64(1), res.BonusDoorsAvailable)

	req := openReq([]int{3}, true, "Bell")
	req.Roll = func(d AdventDoor, _ AdventHoldings) (AdventPack, error) {
		require.Equal(t, AdventDoorBonus, d.Kind)
		return AdventPack{Items: []string{"Bell"}, BonusDoor: true}, nil
	}
	res, err = db.OpenAdventDoor(req)
	require.NoError(t, err)
	require.Equal(t, AdventDoorBonus, res.Door.Kind)
	require.Equal(t, int64(1), res.BonusDoorsAvailable, "used one, rolled one")

	u, err := db.GetAdventUser("g", "u")
	require.NoError(t, err)
	require.Equal(t, int64(3), u.DoorsOpened)
	require.Equal(t, int64(1), u.BonusDoorsOpened)
	require.Equal(t, int64(1), u.BonusDoorsAvailable)

	h, err := db.AdventUserHoldings("g", "u", adventColl)
	require.NoError(t, err)
	require.Equal(t, AdventHoldings{"star": 2, "bell": 2}, h)

	log, err := db.AdventLogEntries("g", 3)
	require.NoError(t, err)
	require.Len(t, log, 2, "only packs with log text are logged")
	require.NoError(t, db.AssignAdventLogPart([]int64{log[0].ID}, 1))
	log, err = db.AdventLogEntries("g", 3)
	require.NoError(t, err)
	require.Equal(t, 1, log[0].Part)
	require.Equal(t, 0, log[1].Part)
}

func TestAdvent_StateRoundTrip(t *testing.T) {
	db := newAdventDB(t)
	st, err := db.GetAdventState("g")
	require.NoError(t, err)
	require.Equal(t, 1, st.LogPart)
	st.ChannelID, st.PanelMessageID, st.LogDay, st.Frozen, st.DayOffset = "c", "p", 4, true, 2
	require.NoError(t, db.SaveAdventState(st))
	got, err := db.GetAdventState("g")
	require.NoError(t, err)
	require.Equal(t, st, got)
}

func newTrade(t *testing.T, db *DB, give, want []AdventTradeItem, expires time.Time) int64 {
	t.Helper()
	id, err := db.CreateAdventTrade(AdventTrade{
		GuildID: "g", ChannelID: "c", ProposerID: "a", TargetID: "b",
		Give: give, Want: want, CreatedAt: adventNow, ExpiresAt: expires,
	})
	require.NoError(t, err)
	return id
}

func TestAdvent_TradeAccept(t *testing.T) {
	db := newAdventDB(t)
	_, err := db.GiveAdventItem("g", "a", adventColl, "Star", 2)
	require.NoError(t, err)
	_, err = db.GiveAdventItem("g", "b", adventColl, "Bell", 1)
	require.NoError(t, err)

	id := newTrade(t, db, []AdventTradeItem{{"Star", 2}}, []AdventTradeItem{{"bell", 1}}, adventNow.Add(time.Hour))
	tr, ok, err := db.GetAdventTrade(id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, AdventTradePending, tr.Status)
	require.Equal(t, []AdventTradeItem{{"Star", 2}}, tr.Give)

	res, err := db.AcceptAdventTrade(id, adventColl, adventNow, nil)
	require.NoError(t, err)
	require.Equal(t, AdventAcceptDone, res.Status)
	require.Equal(t, int64(2), res.ProposerBefore["star"])

	a, _ := db.AdventUserHoldings("g", "a", adventColl)
	b, _ := db.AdventUserHoldings("g", "b", adventColl)
	require.Equal(t, AdventHoldings{"bell": 1}, a)
	require.Equal(t, AdventHoldings{"star": 2}, b)
	n, err := db.CountAcceptedAdventTrades("g")
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	ua, _ := db.GetAdventUser("g", "a")
	require.Equal(t, int64(1), ua.TradesCompleted)

	res, err = db.AcceptAdventTrade(id, adventColl, adventNow, nil)
	require.NoError(t, err)
	require.Equal(t, AdventAcceptNotPending, res.Status)
}

func TestAdvent_TradeGuardRefusesWithoutChanges(t *testing.T) {
	db := newAdventDB(t)
	_, err := db.GiveAdventItem("g", "a", adventColl, "Star", 1)
	require.NoError(t, err)
	_, err = db.GiveAdventItem("g", "b", adventColl, "Bell", 1)
	require.NoError(t, err)
	id := newTrade(t, db, []AdventTradeItem{{"Star", 1}}, []AdventTradeItem{{"Bell", 1}}, adventNow.Add(time.Hour))

	var seen AdventHoldings
	res, err := db.AcceptAdventTrade(id, adventColl, adventNow, func(_, target AdventHoldings) bool {
		seen = target
		return false
	})
	require.NoError(t, err)
	require.Equal(t, AdventAcceptNeedsConfirm, res.Status)
	require.Equal(t, int64(1), seen["bell"])
	tr, _, _ := db.GetAdventTrade(id)
	require.Equal(t, AdventTradePending, tr.Status)
	b, _ := db.AdventUserHoldings("g", "b", adventColl)
	require.Equal(t, AdventHoldings{"bell": 1}, b, "nothing moved")
}

func TestAdvent_TradeFailsAndExpires(t *testing.T) {
	db := newAdventDB(t)
	_, err := db.GiveAdventItem("g", "a", adventColl, "Star", 1)
	require.NoError(t, err)

	short := newTrade(t, db, []AdventTradeItem{{"Star", 2}}, nil, adventNow.Add(time.Hour))
	res, err := db.AcceptAdventTrade(short, adventColl, adventNow, nil)
	require.NoError(t, err)
	require.Equal(t, AdventAcceptInsufficient, res.Status)
	tr, _, _ := db.GetAdventTrade(short)
	require.Equal(t, AdventTradeFailed, tr.Status)

	late := newTrade(t, db, []AdventTradeItem{{"Star", 1}}, nil, adventNow)
	res, err = db.AcceptAdventTrade(late, adventColl, adventNow, nil)
	require.NoError(t, err)
	require.Equal(t, AdventAcceptExpired, res.Status)
	a, _ := db.AdventUserHoldings("g", "a", adventColl)
	require.Equal(t, int64(1), a["star"], "nothing moved")

	sweep := newTrade(t, db, []AdventTradeItem{{"Star", 1}}, nil, adventNow.Add(time.Minute))
	keep := newTrade(t, db, []AdventTradeItem{{"Star", 1}}, nil, adventNow.Add(time.Hour))
	expired, err := db.ExpireAdventTrades(adventNow.Add(2 * time.Minute))
	require.NoError(t, err)
	require.Len(t, expired, 1)
	require.Equal(t, sweep, expired[0].ID)

	ok, err := db.ResolveAdventTrade(keep, AdventTradeDeclined, adventNow)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = db.ResolveAdventTrade(keep, AdventTradeCancelled, adventNow)
	require.NoError(t, err)
	require.False(t, ok)

	other := newTrade(t, db, nil, []AdventTradeItem{{"Star", 1}}, adventNow.Add(time.Hour))
	cancelled, err := db.CancelAdventTradesForUser("g", "b", adventNow)
	require.NoError(t, err)
	require.Len(t, cancelled, 1)
	require.Equal(t, other, cancelled[0].ID)

	newTrade(t, db, nil, nil, adventNow.Add(time.Hour))
	all, err := db.ExpireAllAdventTrades("g", adventNow)
	require.NoError(t, err)
	require.Len(t, all, 1)
}

func TestAdvent_BonusDrops(t *testing.T) {
	db := newAdventDB(t)
	id, err := db.CreateAdventBonusDrop(AdventBonusDrop{GuildID: "g", ChannelID: "c", CreatedBy: "m", ExpiresAt: adventNow.Add(time.Hour)}, adventNow)
	require.NoError(t, err)
	require.NoError(t, db.SetAdventBonusDropMessage(id, "msg"))

	st, err := db.ClaimAdventBonusDrop(id, "g", "u", adventNow)
	require.NoError(t, err)
	require.Equal(t, AdventClaimDone, st)
	st, err = db.ClaimAdventBonusDrop(id, "g", "u", adventNow)
	require.NoError(t, err)
	require.Equal(t, AdventClaimAlready, st)
	st, err = db.ClaimAdventBonusDrop(id, "g", "v", adventNow.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, AdventClaimClosed, st)

	u, _ := db.GetAdventUser("g", "u")
	require.Equal(t, int64(1), u.BonusDoorsAvailable)

	other, err := db.CreateAdventBonusDrop(AdventBonusDrop{GuildID: "g", ChannelID: "c", CreatedBy: "m", ExpiresAt: adventNow.Add(3 * time.Hour)}, adventNow)
	require.NoError(t, err)
	drops, err := db.ExpireAdventBonusDrops("g", adventNow.Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, drops, 1, "guild sweep keeps unexpired drops")
	require.Equal(t, id, drops[0].ID)
	require.Equal(t, "msg", drops[0].MessageID)
	o, _, _ := db.GetAdventBonusDrop(other)
	require.True(t, o.Active)
	drops, err = db.ExpireAdventBonusDrops("", adventNow.Add(2*time.Hour))
	require.NoError(t, err)
	require.Empty(t, drops)
	d, _, _ := db.GetAdventBonusDrop(id)
	require.False(t, d.Active)
}

func TestAdvent_Reset(t *testing.T) {
	db := newAdventDB(t)
	_, err := db.OpenAdventDoor(openReq([]int{1}, false, "Star"))
	require.NoError(t, err)
	giveApplied(t, db, "g", "u", "Star", 1)
	require.NoError(t, db.ResetAdvent("g", adventColl))

	h, _ := db.AdventUserHoldings("g", "u", adventColl)
	require.Empty(t, h)
	general, _ := db.GetScoreItems("g", "u")
	require.Len(t, general, 1)
	users, err := db.ListAdventUsers("g")
	require.NoError(t, err)
	require.Empty(t, users)
}

func TestAdvent_MigrateAddsLaterColumns(t *testing.T) {
	db := newAdventDB(t)
	for _, c := range []string{"advent_trades DROP COLUMN collection", "advent_state DROP COLUMN prev_log_day"} {
		_, err := db.conn.Exec(`ALTER TABLE ` + c)
		require.NoError(t, err)
	}
	require.NoError(t, db.migrateAdvent())
	for _, c := range [][2]string{{"advent_trades", "collection"}, {"advent_state", "prev_log_day"}} {
		ok, err := tableHasColumn(db.conn, c[0], c[1])
		require.NoError(t, err)
		require.True(t, ok, c[1])
	}
	require.NoError(t, db.migrateAdvent(), "idempotent")
}
