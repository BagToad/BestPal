package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGamePassStateAndSeen(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// Fresh guild has zero state and empty seen map.
	st, err := db.GetGamePassState("g1")
	require.NoError(t, err)
	require.True(t, st.SeededAt.IsZero())
	require.True(t, st.LastRunAt.IsZero())

	seen, err := db.GamePassSeenIDs("g1", "added")
	require.NoError(t, err)
	require.Empty(t, seen)

	t1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, db.MarkGamePassSeen("g1", "added", []GamePassSeenItem{
		{StoreID: "ID1", Title: "ARC Raiders"},
		{StoreID: "ID2", Title: "Hela"},
	}, t1))
	require.NoError(t, db.MarkGamePassSeen("g1", "leaving", []GamePassSeenItem{
		{StoreID: "ID3", Title: "Monster Sanctuary"},
	}, t1))
	require.NoError(t, db.SetGamePassSeeded("g1", t1))

	st, err = db.GetGamePassState("g1")
	require.NoError(t, err)
	require.Equal(t, t1.Unix(), st.SeededAt.Unix())
	require.Equal(t, t1.Unix(), st.LastRunAt.Unix())

	// Re-marking an existing item updates last_seen_at but preserves first_seen_at.
	t2 := t1.Add(48 * time.Hour)
	require.NoError(t, db.MarkGamePassSeen("g1", "added", []GamePassSeenItem{
		{StoreID: "ID1", Title: "ARC Raiders"},
	}, t2))

	var firstSeen, lastSeen int64
	err = db.conn.QueryRow(
		`SELECT first_seen_at, last_seen_at FROM gamepass_seen WHERE guild_id = ? AND list_kind = ? AND store_id = ?`,
		"g1", "added", "ID1",
	).Scan(&firstSeen, &lastSeen)
	require.NoError(t, err)
	require.Equal(t, t1.Unix(), firstSeen)
	require.Equal(t, t2.Unix(), lastSeen)

	// SetGamePassLastRun advances last_run_at without losing seeded_at.
	require.NoError(t, db.SetGamePassLastRun("g1", t2))
	st, err = db.GetGamePassState("g1")
	require.NoError(t, err)
	require.Equal(t, t1.Unix(), st.SeededAt.Unix())
	require.Equal(t, t2.Unix(), st.LastRunAt.Unix())

	counts, err := db.CountGamePassSeen("g1")
	require.NoError(t, err)
	require.Equal(t, 2, counts["added"])
	require.Equal(t, 1, counts["leaving"])

	// Guild isolation and ClearGamePassState.
	require.NoError(t, db.MarkGamePassSeen("g2", "added", []GamePassSeenItem{{StoreID: "ID9", Title: "Other"}}, t1))
	require.NoError(t, db.ClearGamePassState("g1"))

	st, err = db.GetGamePassState("g1")
	require.NoError(t, err)
	require.True(t, st.SeededAt.IsZero())
	require.True(t, st.LastRunAt.IsZero())

	seen, err = db.GamePassSeenIDs("g1", "added")
	require.NoError(t, err)
	require.Empty(t, seen)

	seenOther, err := db.GamePassSeenIDs("g2", "added")
	require.NoError(t, err)
	require.True(t, seenOther["ID9"])
}
