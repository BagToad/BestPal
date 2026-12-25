package database

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

// ScoreItem is one thing a user holds in a guild.
type ScoreItem struct {
	Name  string
	Count int64
}

// GiveResult reports what GiveScoreItem did.
type GiveResult int

const (
	// GiveApplied means the thing was added or its count increased.
	GiveApplied GiveResult = iota
	// GiveOverflow means the new total would not fit in an int64; nothing changed.
	GiveOverflow
)

// TakeResult reports what TakeScoreItem did.
type TakeResult int

const (
	// TakeApplied means the count was reduced (and the thing removed at zero).
	TakeApplied TakeResult = iota
	// TakeNotHeld means the user doesn't have the thing; nothing changed.
	TakeNotHeld
	// TakeInsufficient means the user has fewer than requested; nothing changed.
	TakeInsufficient
)

// NormalizeScoreItemName collapses whitespace so display names are tidy and
// stacking is not defeated by stray spaces.
func NormalizeScoreItemName(name string) string {
	return strings.Join(strings.Fields(name), " ")
}

// scoreItemKey is the stacking key: gives stack when names match
// case-insensitively. Computed in Go because SQLite's lower() is ASCII-only.
func scoreItemKey(name string) string {
	return strings.ToLower(NormalizeScoreItemName(name))
}

// ScoreCollectionKey is the lookup key for a collection name; "" is the
// general things bucket.
func ScoreCollectionKey(collection string) string {
	return strings.ToLower(NormalizeScoreItemName(collection))
}

func validateScoreItem(name string, count int64) (string, error) {
	name = NormalizeScoreItemName(name)
	if name == "" {
		return "", fmt.Errorf("score item name is empty")
	}
	if count < 1 {
		return "", fmt.Errorf("score item count must be positive, got %d", count)
	}
	return name, nil
}

// GiveScoreItem adds count of a general thing to a user, stacking onto an
// existing thing of the same name. The first-given spelling of the name is kept.
func (db *DB) GiveScoreItem(guildID, userID, name string, count int64) (GiveResult, error) {
	return db.GiveScoreItemInCollection(guildID, userID, "", name, count)
}

// GiveScoreItemInCollection is GiveScoreItem for a named collection; "" is
// the general things bucket.
func (db *DB) GiveScoreItemInCollection(guildID, userID, collection, name string, count int64) (GiveResult, error) {
	name, err := validateScoreItem(name, count)
	if err != nil {
		return 0, err
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("failed to begin give transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := addScoreItem(tx, guildID, userID, collection, name, count)
	if err != nil || result != GiveApplied {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit give: %w", err)
	}
	return GiveApplied, nil
}

// addScoreItem adds count of an already validated thing inside a transaction.
func addScoreItem(q queryer, guildID, userID, collection, name string, count int64) (GiveResult, error) {
	key := scoreItemKey(name)
	collection = NormalizeScoreItemName(collection)
	ckey := ScoreCollectionKey(collection)

	var held int64
	err := q.QueryRow(
		`SELECT count FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
		guildID, userID, ckey, key,
	).Scan(&held)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := q.Exec(
			`INSERT INTO score_items (guild_id, user_id, collection, collection_key, name, name_key, count) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			guildID, userID, collection, ckey, name, key, count,
		); err != nil {
			return 0, fmt.Errorf("failed to insert score item: %w", err)
		}
	case err != nil:
		return 0, fmt.Errorf("failed to look up score item: %w", err)
	case held > math.MaxInt64-count:
		return GiveOverflow, nil
	default:
		if _, err := q.Exec(
			`UPDATE score_items SET count = count + ?, updated_at = CURRENT_TIMESTAMP
			 WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
			count, guildID, userID, ckey, key,
		); err != nil {
			return 0, fmt.Errorf("failed to update score item: %w", err)
		}
	}
	return GiveApplied, nil
}

// TakeScoreItem removes count of a general thing from a user, deleting it
// when none are left. Taking more than the user has changes nothing; held is
// the amount the user had (0 when not held).
func (db *DB) TakeScoreItem(guildID, userID, name string, count int64) (result TakeResult, held int64, err error) {
	return db.TakeScoreItemInCollection(guildID, userID, "", name, count)
}

// TakeScoreItemInCollection is TakeScoreItem for a named collection.
func (db *DB) TakeScoreItemInCollection(guildID, userID, collection, name string, count int64) (result TakeResult, held int64, err error) {
	name, err = validateScoreItem(name, count)
	if err != nil {
		return 0, 0, err
	}
	return db.takeScoreItem(guildID, userID, collection, name, count)
}

// TakeAllScoreItem removes a general thing from a user entirely; held is the
// amount the user had (0 when not held).
func (db *DB) TakeAllScoreItem(guildID, userID, name string) (result TakeResult, held int64, err error) {
	name, err = validateScoreItem(name, 1)
	if err != nil {
		return 0, 0, err
	}
	return db.takeScoreItem(guildID, userID, "", name, 0)
}

// takeScoreItem removes count of a thing, or all of it when count is 0.
func (db *DB) takeScoreItem(guildID, userID, collection, name string, count int64) (result TakeResult, held int64, err error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin take transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, held, err = removeScoreItem(tx, guildID, userID, collection, name, count)
	if err != nil || result != TakeApplied {
		return result, held, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("failed to commit take: %w", err)
	}
	return TakeApplied, held, nil
}

// removeScoreItem removes count of a thing (all of it when count is 0) inside
// a transaction.
func removeScoreItem(q queryer, guildID, userID, collection, name string, count int64) (result TakeResult, held int64, err error) {
	key := scoreItemKey(name)
	ckey := ScoreCollectionKey(collection)
	err = q.QueryRow(
		`SELECT count FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
		guildID, userID, ckey, key,
	).Scan(&held)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return TakeNotHeld, 0, nil
	case err != nil:
		return 0, 0, fmt.Errorf("failed to look up score item: %w", err)
	case held < count:
		return TakeInsufficient, held, nil
	case count == 0 || held == count:
		_, err = q.Exec(
			`DELETE FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
			guildID, userID, ckey, key,
		)
	default:
		_, err = q.Exec(
			`UPDATE score_items SET count = count - ?, updated_at = CURRENT_TIMESTAMP
			 WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
			count, guildID, userID, ckey, key,
		)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("failed to update score item: %w", err)
	}
	return TakeApplied, held, nil
}

// GetScoreItems returns every general thing a user holds in a guild, in the
// order the things were first given.
func (db *DB) GetScoreItems(guildID, userID string) ([]ScoreItem, error) {
	return db.GetScoreItemsInCollection(guildID, userID, "")
}

// GetScoreItemsInCollection is GetScoreItems for a named collection.
func (db *DB) GetScoreItemsInCollection(guildID, userID, collection string) ([]ScoreItem, error) {
	return getScoreItems(db.conn, guildID, userID, collection)
}

func getScoreItems(q queryer, guildID, userID, collection string) ([]ScoreItem, error) {
	rows, err := q.Query(`
		SELECT name, count FROM score_items
		WHERE guild_id = ? AND user_id = ? AND collection_key = ?
		ORDER BY id ASC
	`, guildID, userID, ScoreCollectionKey(collection))
	if err != nil {
		return nil, fmt.Errorf("failed to get score items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []ScoreItem
	for rows.Next() {
		var item ScoreItem
		if err := rows.Scan(&item.Name, &item.Count); err != nil {
			return nil, fmt.Errorf("failed to scan score item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate score items: %w", err)
	}
	return items, nil
}

// GetScoreItemTotals returns every thing held in a guild with how many exist
// across all members, each spelled as it was first given, in first-given
// order. Totals saturate at math.MaxInt64 rather than overflowing.
func (db *DB) GetScoreItemTotals(guildID string) ([]ScoreItem, error) {
	return db.GetScoreItemTotalsInCollection(guildID, "")
}

// GetScoreItemTotalsInCollection is GetScoreItemTotals for a named collection.
func (db *DB) GetScoreItemTotalsInCollection(guildID, collection string) ([]ScoreItem, error) {
	stats, err := db.scoreItemStats(guildID, collection)
	if err != nil {
		return nil, err
	}
	var totals []ScoreItem
	for _, item := range stats {
		totals = append(totals, item.ScoreItem)
	}
	return totals, nil
}

type ScoreItemStats struct {
	ScoreItem
	Holders, WithMultiple int
}

// GetScoreItemCirculation aggregates general things without reading member identities.
func (db *DB) GetScoreItemCirculation(guildID string) ([]ScoreItemStats, error) {
	return db.scoreItemStats(guildID, "")
}

func (db *DB) scoreItemStats(guildID, collection string) ([]ScoreItemStats, error) {
	rows, err := db.conn.Query(`
		SELECT name, name_key, count FROM score_items
		WHERE guild_id = ? AND collection_key = ?
		ORDER BY id ASC
	`, guildID, ScoreCollectionKey(collection))
	if err != nil {
		return nil, fmt.Errorf("failed to get score item totals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var totals []ScoreItemStats
	index := map[string]int{}
	for rows.Next() {
		var name, key string
		var count int64
		if err := rows.Scan(&name, &key, &count); err != nil {
			return nil, fmt.Errorf("failed to scan score item total: %w", err)
		}
		i, ok := index[key]
		if !ok {
			i = len(totals)
			index[key] = i
			totals = append(totals, ScoreItemStats{ScoreItem: ScoreItem{Name: name}})
		}
		totals[i].Holders++
		if count > 1 {
			totals[i].WithMultiple++
		}
		if totals[i].Count > math.MaxInt64-count {
			totals[i].Count = math.MaxInt64
		} else {
			totals[i].Count += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate score item totals: %w", err)
	}
	return totals, nil
}

// maxScoreItemSuggestions is Discord's cap on autocomplete choices.
const maxScoreItemSuggestions = 25

// SuggestScoreItemNames returns names of things currently held in a guild
// whose name contains query (case-insensitively), for autocomplete. When
// userID is set only that user's things are considered. Each thing appears
// once, spelled as it was first given. Things nobody holds any more are gone
// from the table, so they are never suggested.
func (db *DB) SuggestScoreItemNames(guildID, userID, query string) ([]string, error) {
	return db.scoreItemNames(guildID, userID, "", query, maxScoreItemSuggestions)
}

// SuggestScoreItemNamesInCollection is SuggestScoreItemNames for a named
// collection.
func (db *DB) SuggestScoreItemNamesInCollection(guildID, userID, collection, query string) ([]string, error) {
	return db.scoreItemNames(guildID, userID, collection, query, maxScoreItemSuggestions)
}

// ListScoreItemNames returns the distinct names of things currently held in a
// guild, alphabetically, each spelled as it was first given, capped at limit.
func (db *DB) ListScoreItemNames(guildID string, limit int) ([]string, error) {
	return db.scoreItemNames(guildID, "", "", "", limit)
}

func (db *DB) scoreItemNames(guildID, userID, collection, query string, limit int) ([]string, error) {
	sqlQuery := `
		SELECT name, MIN(id) AS first_id FROM score_items
		WHERE guild_id = ? AND collection_key = ? AND instr(name_key, ?) > 0`
	args := []any{guildID, ScoreCollectionKey(collection), scoreItemKey(query)}
	if userID != "" {
		sqlQuery += ` AND user_id = ?`
		args = append(args, userID)
	}
	// SQLite returns the bare name column from the MIN(id) row.
	sqlQuery += ` GROUP BY name_key ORDER BY name_key LIMIT ?`
	args = append(args, limit)

	rows, err := db.conn.Query(sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list score item names: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		var firstID int64
		if err := rows.Scan(&name, &firstID); err != nil {
			return nil, fmt.Errorf("failed to scan score item name: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate score item names: %w", err)
	}
	return names, nil
}

// ScoreLeaderboardEntry is one user's holding of a thing.
type ScoreLeaderboardEntry struct {
	UserID string
	Count  int64
}

// GetScoreLeaderboard returns the members holding the most of a thing in a
// guild, highest first, capped at limit; ties go to whoever got it first.
// name is the thing's first-given
// spelling, or "" when nobody holds it.
func (db *DB) GetScoreLeaderboard(guildID, thing string, limit int) (name string, entries []ScoreLeaderboardEntry, err error) {
	return db.GetScoreLeaderboardInCollection(guildID, "", thing, limit)
}

// GetScoreLeaderboardInCollection is GetScoreLeaderboard for a named collection.
func (db *DB) GetScoreLeaderboardInCollection(guildID, collection, thing string, limit int) (name string, entries []ScoreLeaderboardEntry, err error) {
	key := scoreItemKey(thing)
	ckey := ScoreCollectionKey(collection)
	err = db.conn.QueryRow(
		`SELECT name FROM score_items s WHERE guild_id = ? AND collection_key = ? AND name_key = ? ORDER BY id ASC LIMIT 1`,
		guildID, ckey, key,
	).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("failed to look up score leaderboard thing: %w", err)
	}

	rows, err := db.conn.Query(`
		SELECT user_id, count FROM score_items s
		WHERE guild_id = ? AND collection_key = ? AND name_key = ?
		ORDER BY count DESC, id ASC
		LIMIT ?
	`, guildID, ckey, key, limit)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get score leaderboard: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var e ScoreLeaderboardEntry
		if err := rows.Scan(&e.UserID, &e.Count); err != nil {
			return "", nil, fmt.Errorf("failed to scan score leaderboard: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return "", nil, fmt.Errorf("failed to iterate score leaderboard: %w", err)
	}
	return name, entries, nil
}

// GetScoreRank returns how many of a thing a user holds and their leaderboard
// rank: one more than the number of members who hold
// strictly more, so ties share a rank. count is 0 when the user holds none.
func (db *DB) GetScoreRank(guildID, thing, userID string) (count int64, rank int, err error) {
	return db.GetScoreRankInCollection(guildID, "", thing, userID)
}

// GetScoreRankInCollection is GetScoreRank for a named collection.
func (db *DB) GetScoreRankInCollection(guildID, collection, thing, userID string) (count int64, rank int, err error) {
	key := scoreItemKey(thing)
	ckey := ScoreCollectionKey(collection)
	err = db.conn.QueryRow(
		`SELECT count FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = ? AND name_key = ?`,
		guildID, userID, ckey, key,
	).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("failed to look up score rank: %w", err)
	}
	err = db.conn.QueryRow(
		`SELECT COUNT(*) + 1 FROM score_items s WHERE guild_id = ? AND collection_key = ? AND name_key = ? AND count > ?`,
		guildID, ckey, key, count,
	).Scan(&rank)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to compute score rank: %w", err)
	}
	return count, rank, nil
}

// PurgeScoreMember deletes everything a user holds in a guild, across every
// collection, e.g. after they leave it.
func (db *DB) PurgeScoreMember(guildID, userID string) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"score_items", "advent_pieces"} {
		if _, err := tx.Exec(
			`DELETE FROM `+table+` WHERE guild_id = ? AND user_id = ?`,
			guildID, userID,
		); err != nil {
			return fmt.Errorf("failed to purge score member: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE thing_gifts SET status='unavailable' WHERE guild_id=? AND (sender=? OR recipient=?) AND status IN ('draft','open')`, guildID, userID, userID); err != nil {
		return err
	}
	// Keep the empty wallet until the next allowance so rejoining cannot pay twice.
	if _, err := tx.Exec(`UPDATE vending_wallets SET regular=0,bonus=0 WHERE guild_id=? AND user_id=?`, guildID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameResult reports what RenameScoreItem did.
type RenameResult int

const (
	// RenameApplied means the thing was renamed for everyone holding it.
	RenameApplied RenameResult = iota
	// RenameNotHeld means nobody holds the thing; nothing changed.
	RenameNotHeld
	// RenameOverflow means merging into an existing thing would push someone's
	// total past an int64; nothing changed.
	RenameOverflow
)

// RenameScoreItem renames a general thing for everyone in a guild. Holders who
// already have the new thing get the counts merged. The new spelling becomes
// the display name for everyone holding it. people is how many users held the
// old thing.
func (db *DB) RenameScoreItem(guildID, from, to string) (result RenameResult, people int, err error) {
	if from, err = validateScoreItem(from, 1); err != nil {
		return 0, 0, err
	}
	if to, err = validateScoreItem(to, 1); err != nil {
		return 0, 0, err
	}
	fromKey, toKey := scoreItemKey(from), scoreItemKey(to)

	tx, err := db.conn.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin rename transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	type holding struct {
		userID string
		count  int64
	}
	rows, err := tx.Query(
		`SELECT user_id, count FROM score_items WHERE guild_id = ? AND collection_key = '' AND name_key = ?`,
		guildID, fromKey,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to look up score items to rename: %w", err)
	}
	var held []holding
	for rows.Next() {
		var h holding
		if err := rows.Scan(&h.userID, &h.count); err != nil {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("failed to scan score item to rename: %w", err)
		}
		held = append(held, h)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("failed to iterate score items to rename: %w", err)
	}
	if len(held) == 0 {
		return RenameNotHeld, 0, nil
	}

	if fromKey != toKey {
		for _, h := range held {
			var existing int64
			err := tx.QueryRow(
				`SELECT count FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = '' AND name_key = ?`,
				guildID, h.userID, toKey,
			).Scan(&existing)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				_, err = tx.Exec(
					`UPDATE score_items SET name_key = ?, updated_at = CURRENT_TIMESTAMP
					 WHERE guild_id = ? AND user_id = ? AND collection_key = '' AND name_key = ?`,
					toKey, guildID, h.userID, fromKey,
				)
			case err != nil:
				return 0, 0, fmt.Errorf("failed to look up rename target: %w", err)
			case existing > math.MaxInt64-h.count:
				return RenameOverflow, 0, nil
			default:
				if _, err = tx.Exec(
					`UPDATE score_items SET count = count + ?, updated_at = CURRENT_TIMESTAMP
					 WHERE guild_id = ? AND user_id = ? AND collection_key = '' AND name_key = ?`,
					h.count, guildID, h.userID, toKey,
				); err == nil {
					_, err = tx.Exec(
						`DELETE FROM score_items WHERE guild_id = ? AND user_id = ? AND collection_key = '' AND name_key = ?`,
						guildID, h.userID, fromKey,
					)
				}
			}
			if err != nil {
				return 0, 0, fmt.Errorf("failed to rename score item: %w", err)
			}
		}
	}

	if _, err := tx.Exec(
		`UPDATE score_items SET name = ?, updated_at = CURRENT_TIMESTAMP WHERE guild_id = ? AND collection_key = '' AND name_key = ?`,
		to, guildID, toKey,
	); err != nil {
		return 0, 0, fmt.Errorf("failed to respell score item: %w", err)
	}
	if err := reconcileThings(tx, guildID, fromKey, to); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("failed to commit rename: %w", err)
	}
	return RenameApplied, len(held), nil
}

// WipeScoreItem removes a general thing from everyone in a guild, as if it was never
// given. people is how many users held it.
func (db *DB) WipeScoreItem(guildID, thing string) (people int, err error) {
	if thing, err = validateScoreItem(thing, 1); err != nil {
		return 0, err
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`DELETE FROM score_items WHERE guild_id = ? AND collection_key = '' AND name_key = ?`,
		guildID, scoreItemKey(thing),
	)
	if err != nil {
		return 0, fmt.Errorf("failed to wipe score item: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to count wiped score items: %w", err)
	}
	// A newly stocked or requested thing may not have a holder yet.
	if err := reconcileThings(tx, guildID, scoreItemKey(thing), ""); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// ListScoreCollections returns the named collections with things held in a
// guild, alphabetically, each spelled as it was first given. The general
// things bucket ("") is not included.
func (db *DB) ListScoreCollections(guildID string) ([]string, error) {
	rows, err := db.conn.Query(`
		SELECT collection, MIN(id) FROM score_items
		WHERE guild_id = ? AND collection_key != ''
		GROUP BY collection_key ORDER BY collection_key
	`, guildID)
	if err != nil {
		return nil, fmt.Errorf("failed to list score collections: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		var firstID int64
		if err := rows.Scan(&name, &firstID); err != nil {
			return nil, fmt.Errorf("failed to scan score collection: %w", err)
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// migrateScoreItems rebuilds a score_items table created before collections
// existed. Its old UNIQUE (guild_id, user_id, name_key) key can't be altered
// in place, so the table is copied into the new shape in one transaction.
// Existing rows become general things (collection "").
func (db *DB) migrateScoreItems() error {
	hasCollection, err := tableHasColumn(db.conn, "score_items", "collection")
	if err != nil {
		return err
	}
	if !hasCollection {
		tx, err := db.conn.Begin()
		if err != nil {
			return fmt.Errorf("failed to begin score_items migration: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, stmt := range []string{
			`CREATE TABLE score_items_new (
				id             INTEGER PRIMARY KEY,
				guild_id       TEXT NOT NULL,
				user_id        TEXT NOT NULL,
				name           TEXT NOT NULL,
				name_key       TEXT NOT NULL,
				count          INTEGER NOT NULL,
				created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
				collection     TEXT NOT NULL DEFAULT '',
				collection_key TEXT NOT NULL DEFAULT '',
				UNIQUE (guild_id, user_id, collection_key, name_key)
			)`,
			`INSERT INTO score_items_new (id, guild_id, user_id, name, name_key, count, created_at, updated_at, collection, collection_key)
			 SELECT id, guild_id, user_id, name, name_key, count, created_at, updated_at, '', '' FROM score_items`,
			`DROP TABLE score_items`,
			`ALTER TABLE score_items_new RENAME TO score_items`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("failed to migrate score_items: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("failed to commit score_items migration: %w", err)
		}
	}
	if _, err := db.conn.Exec(`CREATE INDEX IF NOT EXISTS idx_score_items_guild_collection ON score_items(guild_id, collection_key)`); err != nil {
		return fmt.Errorf("failed to index score_items collections: %w", err)
	}
	return nil
}

// tableHasColumn reports whether a table has a column.
func tableHasColumn(q queryer, table, column string) (bool, error) {
	rows, err := q.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, fmt.Errorf("failed to read %s schema: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	found := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, fmt.Errorf("failed to scan %s schema: %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	return found, rows.Err()
}
