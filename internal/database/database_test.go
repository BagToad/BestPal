package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestBuildDSN(t *testing.T) {
	// File paths get dot-file locking + busy timeout appended.
	require.Equal(t, "/data/gamerpal.db?vfs=unix-dotfile&_busy_timeout=5000", buildDSN("/data/gamerpal.db"))
	require.Equal(t, "./gamerpal.db?vfs=unix-dotfile&_busy_timeout=5000", buildDSN("./gamerpal.db"))

	// An existing query string is extended, not clobbered.
	require.Equal(t, "/data/gamerpal.db?cache=shared&vfs=unix-dotfile&_busy_timeout=5000", buildDSN("/data/gamerpal.db?cache=shared"))

	// In-memory databases are left untouched.
	require.Equal(t, ":memory:", buildDSN(":memory:"))
	require.Equal(t, "file::memory:?cache=shared", buildDSN("file::memory:?cache=shared"))
	require.Equal(t, "", buildDSN(""))
}

func TestSQLiteFilePath(t *testing.T) {
	tests := map[string]string{
		"/data/gamerpal.db?cache=shared":                 "/data/gamerpal.db",
		"file:/data/gamerpal%20one.db?cache=shared":      "/data/gamerpal one.db",
		"file:///data/gamerpal%20one.db?cache=shared":    "/data/gamerpal one.db",
		"file://localhost/data/gamerpal.db?cache=shared": "/data/gamerpal.db",
		"file:gamerpal%20one.db?cache=shared":            "gamerpal one.db",
	}
	for input, want := range tests {
		t.Run(input, func(t *testing.T) {
			got, err := sqliteFilePath(input)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
	_, err := sqliteFilePath("file://remote/data/gamerpal.db")
	require.ErrorContains(t, err, "unsupported SQLite file URI authority")
}

func TestScamImageHashes_AddListDedupeRemove(t *testing.T) {
	db := newTestDB(t)

	inserted, err := db.AddScamImageHash("p:ff00ff00ff00ff00", "seed", "seed")
	require.NoError(t, err)
	require.True(t, inserted)

	// Duplicate hash is ignored.
	inserted, err = db.AddScamImageHash("p:ff00ff00ff00ff00", "mod1", "command")
	require.NoError(t, err)
	require.False(t, inserted)

	inserted, err = db.AddScamImageHash("p:0123456789abcdef", "mod1", "command")
	require.NoError(t, err)
	require.True(t, inserted)

	hashes, err := db.GetScamImageHashes()
	require.NoError(t, err)
	require.Len(t, hashes, 2)
	require.Equal(t, "p:ff00ff00ff00ff00", hashes[0].Hash)
	require.Equal(t, "seed", hashes[0].Source)

	removed, err := db.RemoveScamImageHash("p:ff00ff00ff00ff00")
	require.NoError(t, err)
	require.True(t, removed)
	hashes, err = db.GetScamImageHashes()
	require.NoError(t, err)
	require.Len(t, hashes, 1)
	require.Equal(t, "p:0123456789abcdef", hashes[0].Hash)

	// Removing an absent hash reports false, not an error.
	removed, err = db.RemoveScamImageHash("p:ff00ff00ff00ff00")
	require.NoError(t, err)
	require.False(t, removed)
}

func TestEventFeedReminders(t *testing.T) {
	db := newTestDB(t)
	start := time.Unix(1_800_000_000, 0)
	now := start.Add(-time.Hour)

	sent, err := db.EventReminderSent("g", "e", "notification_1", start)
	require.NoError(t, err)
	require.False(t, sent)

	require.NoError(t, db.MarkEventReminderSent("g", "e", "notification_1", start, now))
	require.NoError(t, db.MarkEventReminderSent("g", "e", "notification_1", start, now)) // idempotent

	sent, err = db.EventReminderSent("g", "e", "notification_1", start)
	require.NoError(t, err)
	require.True(t, sent)

	// Other slots and other occurrences are tracked separately.
	sent, err = db.EventReminderSent("g", "e", "notification_2", start)
	require.NoError(t, err)
	require.False(t, sent)
	sent, err = db.EventReminderSent("g", "e", "notification_1", start.Add(24*time.Hour))
	require.NoError(t, err)
	require.False(t, sent)

	// A long lead (sent 40 days before start) is kept until the start passes.
	farStart := start.Add(60 * 24 * time.Hour)
	require.NoError(t, db.MarkEventReminderSent("g", "far", "notification_2", farStart, farStart.Add(-40*24*time.Hour)))

	n, err := db.PruneEventReminders(start)
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = db.PruneEventReminders(start.Add(time.Second))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	sent, err = db.EventReminderSent("g", "far", "notification_2", farStart)
	require.NoError(t, err)
	require.True(t, sent)
}

func TestInitTablesDropsLegacyIntroductionThreads(t *testing.T) {
	const sentinel = "legacy-intro-payload-sentinel-9f8e7d6c"
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Initialize the full schema first so reopening does not create new tables
	// that might coincidentally overwrite freed pages.
	initial, err := NewDB(dbPath)
	require.NoError(t, err)
	require.NoError(t, initial.Close())

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.Exec(`
		CREATE TABLE introduction_threads (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			thread_id TEXT NOT NULL UNIQUE,
			first_message_content TEXT
		);
		INSERT INTO introduction_threads (thread_id, first_message_content) VALUES ('t1', ?);
	`, sentinel)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	before, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.Contains(t, string(before), sentinel)

	db, err := NewDB(dbPath)
	require.NoError(t, err)

	var name string
	err = db.conn.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'introduction_threads'`).Scan(&name)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, db.Close())

	after, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.NotContains(t, string(after), sentinel)
}

func TestRetiredBoardsArePurgedAndQueuedOnce(t *testing.T) {
	db := newTestDB(t)
	_, err := db.conn.Exec(`
		CREATE TABLE slide_puzzles(guild_id TEXT,channel_id TEXT,message_id TEXT);
		INSERT INTO slide_puzzles VALUES ('g','c','m');
		CREATE TABLE slide_puzzle_images(data BLOB);
		CREATE TABLE slide_puzzle_votes(user_id TEXT);
		INSERT INTO guild_config (guild_id,key,value) VALUES ('g','slide_puzzle_grid_size','7'),('g','slide_puzzle_round_duration','2h'),('g','keep','yes');`)
	require.NoError(t, err)
	require.NoError(t, db.initTables())
	require.NoError(t, db.initTables())
	var n int
	require.NoError(t, db.conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'slide_puzzle%'`).Scan(&n))
	require.Zero(t, n)
	cfg, err := db.AllGuildConfig("g")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"keep": "yes"}, cfg)
	ch, id, ok, err := db.RetiredPanel("g")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "c", ch)
	require.Equal(t, "m", id)
	require.NoError(t, db.FinishPanelCleanup("g"))
	require.NoError(t, db.initTables())
	_, _, ok, err = db.RetiredPanel("g")
	require.NoError(t, err)
	require.False(t, ok)
}
