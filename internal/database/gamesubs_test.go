package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGameSubsStatePerServiceSeedingAndClear(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	st, err := db.GetGameSubsState("g1")
	require.NoError(t, err)
	require.True(t, st.LastRunAt.IsZero())
	require.Empty(t, st.ServiceSeededAt)

	t1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, db.MarkGameSubsSeen("g1", "xbox:added", []GameSubsSeenItem{
		{ItemID: "X1", Title: "ARC Raiders"},
	}, t1))
	require.NoError(t, db.MarkGameSubsSeen("g1", "ps:monthly", []GameSubsSeenItem{
		{ItemID: "10009018", Title: "Tony Hawk"},
	}, t1))
	require.NoError(t, db.SetGameSubsServiceSeeded("g1", "xbox", t1))
	require.NoError(t, db.SetGameSubsServiceSeeded("g1", "playstation", t1))

	st, err = db.GetGameSubsState("g1")
	require.NoError(t, err)
	require.Equal(t, t1.Unix(), st.LastRunAt.Unix())
	require.Equal(t, t1.Unix(), st.ServiceSeededAt["xbox"].Unix())
	require.Equal(t, t1.Unix(), st.ServiceSeededAt["playstation"].Unix())

	// Re-marking an item refreshes last_seen_at without altering first_seen_at.
	t2 := t1.Add(24 * time.Hour)
	require.NoError(t, db.MarkGameSubsSeen("g1", "xbox:added", []GameSubsSeenItem{
		{ItemID: "X1", Title: "ARC Raiders"},
	}, t2))

	var firstSeen, lastSeen int64
	err = db.conn.QueryRow(
		`SELECT first_seen_at, last_seen_at FROM gamesubs_seen WHERE guild_id = ? AND list_kind = ? AND item_id = ?`,
		"g1", "xbox:added", "X1",
	).Scan(&firstSeen, &lastSeen)
	require.NoError(t, err)
	require.Equal(t, t1.Unix(), firstSeen)
	require.Equal(t, t2.Unix(), lastSeen)

	// Clearing only PlayStation leaves Xbox history & seeding intact.
	require.NoError(t, db.ClearGameSubsState("g1", "playstation"))
	st, err = db.GetGameSubsState("g1")
	require.NoError(t, err)
	require.False(t, st.ServiceSeededAt["xbox"].IsZero())
	require.True(t, st.ServiceSeededAt["playstation"].IsZero())

	xboxSeen, err := db.GameSubsSeenIDs("g1", "xbox:added")
	require.NoError(t, err)
	require.True(t, xboxSeen["X1"])
	psSeen, err := db.GameSubsSeenIDs("g1", "ps:monthly")
	require.NoError(t, err)
	require.Empty(t, psSeen)

	// Guild isolation when clearing all.
	require.NoError(t, db.MarkGameSubsSeen("g2", "xbox:added", []GameSubsSeenItem{{ItemID: "OTHER", Title: "Other"}}, t1))
	require.NoError(t, db.ClearGameSubsState("g1", "both"))
	st, err = db.GetGameSubsState("g1")
	require.NoError(t, err)
	require.True(t, st.LastRunAt.IsZero())
	require.Empty(t, st.ServiceSeededAt)

	otherSeen, err := db.GameSubsSeenIDs("g2", "xbox:added")
	require.NoError(t, err)
	require.True(t, otherSeen["OTHER"])
}
