package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Game Pass feed bookkeeping. gamepass_seen tracks Store IDs already observed
// per guild and list kind ("added", "coming", "leaving") so scheduled checks
// only announce genuinely new entries instead of re-posting rolling catalog
// items. gamepass_state stores per-guild seeding and last scheduled run times.

const gamePassSchema = `
CREATE TABLE IF NOT EXISTS gamepass_seen (
	guild_id      TEXT NOT NULL,
	list_kind     TEXT NOT NULL,
	store_id      TEXT NOT NULL,
	title         TEXT NOT NULL DEFAULT '',
	first_seen_at INTEGER NOT NULL,
	last_seen_at  INTEGER NOT NULL,
	PRIMARY KEY (guild_id, list_kind, store_id)
);

CREATE INDEX IF NOT EXISTS idx_gamepass_seen_guild_kind ON gamepass_seen(guild_id, list_kind);

CREATE TABLE IF NOT EXISTS gamepass_state (
	guild_id    TEXT PRIMARY KEY,
	seeded_at   INTEGER NOT NULL DEFAULT 0,
	last_run_at INTEGER NOT NULL DEFAULT 0
);
`

// GamePassState holds per-guild scheduler bookkeeping for the Game Pass feed.
type GamePassState struct {
	SeededAt  time.Time
	LastRunAt time.Time
}

// GamePassSeenItem is a Store ID and display title recorded in gamepass_seen.
type GamePassSeenItem struct {
	StoreID string
	Title   string
}

// GetGamePassState returns the guild's seeding and last scheduled run times.
// Zero times mean the guild has not been seeded or run yet.
func (db *DB) GetGamePassState(guildID string) (GamePassState, error) {
	var seededUnix, lastRunUnix int64
	err := db.conn.QueryRow(
		`SELECT seeded_at, last_run_at FROM gamepass_state WHERE guild_id = ?`,
		guildID,
	).Scan(&seededUnix, &lastRunUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return GamePassState{}, nil
	}
	if err != nil {
		return GamePassState{}, fmt.Errorf("failed to load gamepass state: %w", err)
	}
	var st GamePassState
	if seededUnix > 0 {
		st.SeededAt = time.Unix(seededUnix, 0).UTC()
	}
	if lastRunUnix > 0 {
		st.LastRunAt = time.Unix(lastRunUnix, 0).UTC()
	}
	return st, nil
}

// SetGamePassSeeded records when a guild's baseline catalog was seeded and
// initializes last_run_at if it has not been set yet.
func (db *DB) SetGamePassSeeded(guildID string, at time.Time) error {
	ts := at.Unix()
	_, err := db.conn.Exec(`
		INSERT INTO gamepass_state (guild_id, seeded_at, last_run_at)
		VALUES (?, ?, ?)
		ON CONFLICT(guild_id) DO UPDATE SET
			seeded_at = excluded.seeded_at,
			last_run_at = CASE WHEN gamepass_state.last_run_at = 0 THEN excluded.last_run_at ELSE gamepass_state.last_run_at END
	`, guildID, ts, ts)
	if err != nil {
		return fmt.Errorf("failed to record gamepass seeded state: %w", err)
	}
	return nil
}

// SetGamePassLastRun records when the guild's scheduled check last completed.
func (db *DB) SetGamePassLastRun(guildID string, at time.Time) error {
	ts := at.Unix()
	_, err := db.conn.Exec(`
		INSERT INTO gamepass_state (guild_id, seeded_at, last_run_at)
		VALUES (?, 0, ?)
		ON CONFLICT(guild_id) DO UPDATE SET last_run_at = excluded.last_run_at
	`, guildID, ts)
	if err != nil {
		return fmt.Errorf("failed to record gamepass last run: %w", err)
	}
	return nil
}

// GamePassSeenIDs returns the set of Store IDs already seen for a guild and
// list kind.
func (db *DB) GamePassSeenIDs(guildID, listKind string) (map[string]bool, error) {
	rows, err := db.conn.Query(
		`SELECT store_id FROM gamepass_seen WHERE guild_id = ? AND list_kind = ?`,
		guildID, listKind,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list seen gamepass ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	seen := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan seen gamepass id: %w", err)
		}
		seen[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating seen gamepass ids: %w", err)
	}
	return seen, nil
}

// MarkGamePassSeen records Store IDs as seen for a guild and list kind.
// Existing rows keep their original first_seen_at and refresh last_seen_at.
func (db *DB) MarkGamePassSeen(guildID, listKind string, items []GamePassSeenItem, now time.Time) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to start gamepass seen transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO gamepass_seen (guild_id, list_kind, store_id, title, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(guild_id, list_kind, store_id) DO UPDATE SET
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE gamepass_seen.title END,
			last_seen_at = excluded.last_seen_at
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare gamepass seen upsert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	ts := now.Unix()
	for _, it := range items {
		if it.StoreID == "" {
			continue
		}
		if _, err := stmt.Exec(guildID, listKind, it.StoreID, it.Title, ts, ts); err != nil {
			return fmt.Errorf("failed to upsert gamepass seen %q: %w", it.StoreID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit gamepass seen: %w", err)
	}
	return nil
}

// CountGamePassSeen returns the count of recorded Store IDs per list kind for
// a guild.
func (db *DB) CountGamePassSeen(guildID string) (map[string]int, error) {
	rows, err := db.conn.Query(
		`SELECT list_kind, COUNT(*) FROM gamepass_seen WHERE guild_id = ? GROUP BY list_kind`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to count gamepass seen: %w", err)
	}
	defer func() { _ = rows.Close() }()

	counts := make(map[string]int)
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, fmt.Errorf("failed to scan gamepass count: %w", err)
		}
		counts[kind] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating gamepass counts: %w", err)
	}
	return counts, nil
}

// ClearGamePassState removes all seen items and resets seeded/last-run state
// for a guild.
func (db *DB) ClearGamePassState(guildID string) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to start gamepass clear transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM gamepass_seen WHERE guild_id = ?`, guildID); err != nil {
		return fmt.Errorf("failed to clear gamepass seen: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM gamepass_state WHERE guild_id = ?`, guildID); err != nil {
		return fmt.Errorf("failed to clear gamepass state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit gamepass clear: %w", err)
	}
	return nil
}
