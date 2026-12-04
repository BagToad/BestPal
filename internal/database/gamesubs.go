package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Game Subscriptions feed bookkeeping. gamesubs_seen tracks item IDs already
// observed per guild and namespaced list kind (e.g. "xbox:added", "ps:monthly")
// so scheduled checks announce only unseen entries. gamesubs_service_state
// tracks per-service seeding so turning on a second service later seeds it
// cleanly without flooding the channel. gamesubs_state tracks the guild's
// shared cron schedule last-run timestamp.

const gameSubsSchema = `
CREATE TABLE IF NOT EXISTS gamesubs_seen (
	guild_id      TEXT NOT NULL,
	list_kind     TEXT NOT NULL,
	item_id       TEXT NOT NULL,
	title         TEXT NOT NULL DEFAULT '',
	first_seen_at INTEGER NOT NULL,
	last_seen_at  INTEGER NOT NULL,
	PRIMARY KEY (guild_id, list_kind, item_id)
);

CREATE INDEX IF NOT EXISTS idx_gamesubs_seen_guild_kind ON gamesubs_seen(guild_id, list_kind);

CREATE TABLE IF NOT EXISTS gamesubs_service_state (
	guild_id  TEXT NOT NULL,
	service   TEXT NOT NULL,
	seeded_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (guild_id, service)
);

CREATE TABLE IF NOT EXISTS gamesubs_state (
	guild_id    TEXT PRIMARY KEY,
	last_run_at INTEGER NOT NULL DEFAULT 0
);
`

// GameSubsState holds per-guild scheduler and per-service seeding state.
type GameSubsState struct {
	LastRunAt       time.Time
	ServiceSeededAt map[string]time.Time
}

// GameSubsSeenItem is an item ID and title recorded in gamesubs_seen.
type GameSubsSeenItem struct {
	ItemID string
	Title  string
}

// GetGameSubsState returns the guild's last scheduled run time and per-service
// seeding timestamps.
func (db *DB) GetGameSubsState(guildID string) (GameSubsState, error) {
	st := GameSubsState{
		ServiceSeededAt: map[string]time.Time{},
	}

	var lastRunUnix int64
	err := db.conn.QueryRow(
		`SELECT last_run_at FROM gamesubs_state WHERE guild_id = ?`,
		guildID,
	).Scan(&lastRunUnix)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, fmt.Errorf("failed to load gamesubs state: %w", err)
	}
	if lastRunUnix > 0 {
		st.LastRunAt = time.Unix(lastRunUnix, 0).UTC()
	}

	rows, err := db.conn.Query(
		`SELECT service, seeded_at FROM gamesubs_service_state WHERE guild_id = ?`,
		guildID,
	)
	if err != nil {
		return st, fmt.Errorf("failed to load gamesubs service state: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var svc string
		var seededUnix int64
		if err := rows.Scan(&svc, &seededUnix); err != nil {
			return st, fmt.Errorf("failed to scan gamesubs service state: %w", err)
		}
		if seededUnix > 0 {
			st.ServiceSeededAt[svc] = time.Unix(seededUnix, 0).UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("failed iterating gamesubs service state: %w", err)
	}
	return st, nil
}

// SetGameSubsServiceSeeded records when a service's baseline catalog was seeded
// for a guild, and initializes last_run_at if it has not been set yet.
func (db *DB) SetGameSubsServiceSeeded(guildID, service string, at time.Time) error {
	ts := at.Unix()
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin gamesubs seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		INSERT INTO gamesubs_service_state (guild_id, service, seeded_at)
		VALUES (?, ?, ?)
		ON CONFLICT(guild_id, service) DO UPDATE SET seeded_at = excluded.seeded_at
	`, guildID, service, ts); err != nil {
		return fmt.Errorf("failed to record gamesubs service seeded: %w", err)
	}
	if _, err := tx.Exec(`
		INSERT INTO gamesubs_state (guild_id, last_run_at)
		VALUES (?, ?)
		ON CONFLICT(guild_id) DO UPDATE SET
			last_run_at = CASE WHEN gamesubs_state.last_run_at = 0 THEN excluded.last_run_at ELSE gamesubs_state.last_run_at END
	`, guildID, ts); err != nil {
		return fmt.Errorf("failed to initialize gamesubs last run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit gamesubs seed: %w", err)
	}
	return nil
}

// SetGameSubsLastRun records when the guild's scheduled check last completed.
func (db *DB) SetGameSubsLastRun(guildID string, at time.Time) error {
	ts := at.Unix()
	_, err := db.conn.Exec(`
		INSERT INTO gamesubs_state (guild_id, last_run_at)
		VALUES (?, ?)
		ON CONFLICT(guild_id) DO UPDATE SET last_run_at = excluded.last_run_at
	`, guildID, ts)
	if err != nil {
		return fmt.Errorf("failed to record gamesubs last run: %w", err)
	}
	return nil
}

// GameSubsSeenIDs returns the set of item IDs already seen for a guild and
// list kind.
func (db *DB) GameSubsSeenIDs(guildID, listKind string) (map[string]bool, error) {
	rows, err := db.conn.Query(
		`SELECT item_id FROM gamesubs_seen WHERE guild_id = ? AND list_kind = ?`,
		guildID, listKind,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list seen gamesubs ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	seen := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan seen gamesubs id: %w", err)
		}
		seen[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating seen gamesubs ids: %w", err)
	}
	return seen, nil
}

// MarkGameSubsSeen records item IDs as seen for a guild and list kind.
// Existing rows keep their original first_seen_at and refresh last_seen_at.
func (db *DB) MarkGameSubsSeen(guildID, listKind string, items []GameSubsSeenItem, now time.Time) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to start gamesubs seen transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO gamesubs_seen (guild_id, list_kind, item_id, title, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(guild_id, list_kind, item_id) DO UPDATE SET
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE gamesubs_seen.title END,
			last_seen_at = excluded.last_seen_at
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare gamesubs seen upsert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	ts := now.Unix()
	for _, it := range items {
		if it.ItemID == "" {
			continue
		}
		if _, err := stmt.Exec(guildID, listKind, it.ItemID, it.Title, ts, ts); err != nil {
			return fmt.Errorf("failed to upsert gamesubs seen %q: %w", it.ItemID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit gamesubs seen: %w", err)
	}
	return nil
}

// CountGameSubsSeen returns the count of recorded item IDs per list kind for a guild.
func (db *DB) CountGameSubsSeen(guildID string) (map[string]int, error) {
	rows, err := db.conn.Query(
		`SELECT list_kind, COUNT(*) FROM gamesubs_seen WHERE guild_id = ? GROUP BY list_kind`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to count gamesubs seen: %w", err)
	}
	defer func() { _ = rows.Close() }()

	counts := make(map[string]int)
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, fmt.Errorf("failed to scan gamesubs count: %w", err)
		}
		counts[kind] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating gamesubs counts: %w", err)
	}
	return counts, nil
}

// ClearGameSubsState removes seen history and seeding state for a guild.
// If service is empty or "both", clears everything including last_run_at.
// Otherwise clears only the specified service ("xbox" or "playstation") and its
// matching list_kind prefix ("xbox:" or "ps:").
func (db *DB) ClearGameSubsState(guildID, service string) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to start gamesubs clear transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	switch service {
	case "", "both":
		if _, err := tx.Exec(`DELETE FROM gamesubs_seen WHERE guild_id = ?`, guildID); err != nil {
			return fmt.Errorf("failed to clear gamesubs seen: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM gamesubs_service_state WHERE guild_id = ?`, guildID); err != nil {
			return fmt.Errorf("failed to clear gamesubs service state: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM gamesubs_state WHERE guild_id = ?`, guildID); err != nil {
			return fmt.Errorf("failed to clear gamesubs state: %w", err)
		}
	case "xbox":
		if _, err := tx.Exec(`DELETE FROM gamesubs_seen WHERE guild_id = ? AND list_kind LIKE 'xbox:%'`, guildID); err != nil {
			return fmt.Errorf("failed to clear xbox gamesubs seen: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM gamesubs_service_state WHERE guild_id = ? AND service = ?`, guildID, "xbox"); err != nil {
			return fmt.Errorf("failed to clear xbox gamesubs service state: %w", err)
		}
	case "playstation":
		if _, err := tx.Exec(`DELETE FROM gamesubs_seen WHERE guild_id = ? AND list_kind LIKE 'ps:%'`, guildID); err != nil {
			return fmt.Errorf("failed to clear ps gamesubs seen: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM gamesubs_service_state WHERE guild_id = ? AND service = ?`, guildID, "playstation"); err != nil {
			return fmt.Errorf("failed to clear ps gamesubs service state: %w", err)
		}
	default:
		return fmt.Errorf("unknown service %q", service)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit gamesubs clear: %w", err)
	}
	return nil
}
