package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// Advent calendar persistence. Set pieces live in advent_pieces; soulbound
// duds live in score_items under the event's collection so they show up in
// /things. The other tables hold the event's own state. Times are unix seconds.

const adventSchema = `
CREATE TABLE IF NOT EXISTS advent_state (
	guild_id          TEXT PRIMARY KEY,
	channel_id        TEXT NOT NULL DEFAULT '',
	panel_message_id  TEXT NOT NULL DEFAULT '',
	log_message_id    TEXT NOT NULL DEFAULT '',
	log_day           INTEGER NOT NULL DEFAULT 0,
	log_part          INTEGER NOT NULL DEFAULT 1,
	last_rendered_day INTEGER NOT NULL DEFAULT 0,
	frozen            BOOLEAN NOT NULL DEFAULT 0,
	day_offset        INTEGER NOT NULL DEFAULT 0,
	prev_log_message_id TEXT NOT NULL DEFAULT '',
	prev_log_day        INTEGER NOT NULL DEFAULT 0,
	prev_log_part       INTEGER NOT NULL DEFAULT 1,
	updated_at        DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS advent_users (
	guild_id              TEXT NOT NULL,
	user_id               TEXT NOT NULL,
	bonus_doors_available INTEGER NOT NULL DEFAULT 0,
	doors_opened          INTEGER NOT NULL DEFAULT 0,
	bonus_doors_opened    INTEGER NOT NULL DEFAULT 0,
	trades_completed      INTEGER NOT NULL DEFAULT 0,
	first_seen_at         INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (guild_id, user_id)
);

CREATE TABLE IF NOT EXISTS advent_pieces (
	guild_id TEXT NOT NULL,
	user_id  TEXT NOT NULL,
	name_key TEXT NOT NULL,
	name     TEXT NOT NULL,
	count    INTEGER NOT NULL,
	PRIMARY KEY (guild_id, user_id, name_key)
);

CREATE TABLE IF NOT EXISTS advent_door_claims (
	guild_id   TEXT NOT NULL,
	user_id    TEXT NOT NULL,
	day_number INTEGER NOT NULL,
	opened_at  INTEGER NOT NULL,
	PRIMARY KEY (guild_id, user_id, day_number)
);

CREATE TABLE IF NOT EXISTS advent_log_entries (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id   TEXT NOT NULL,
	day_number INTEGER NOT NULL,
	part       INTEGER NOT NULL DEFAULT 0,
	at         INTEGER NOT NULL,
	text       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_advent_log_entries_lookup
	ON advent_log_entries(guild_id, day_number, part, id);

CREATE TABLE IF NOT EXISTS advent_trades (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id    TEXT NOT NULL,
	channel_id  TEXT NOT NULL,
	message_id  TEXT NOT NULL DEFAULT '',
	proposer_id TEXT NOT NULL,
	target_id   TEXT NOT NULL,
	give_json   TEXT NOT NULL,
	want_json   TEXT NOT NULL,
	collection  TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT 'pending',
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	resolved_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_advent_trades_status_exp
	ON advent_trades(status, expires_at);

CREATE TABLE IF NOT EXISTS advent_bonus_drops (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id   TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	message_id TEXT NOT NULL DEFAULT '',
	role_id    TEXT NOT NULL DEFAULT '',
	label      TEXT NOT NULL DEFAULT '',
	created_by TEXT NOT NULL,
	active     BOOLEAN NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS advent_bonus_drop_claims (
	drop_id    INTEGER NOT NULL,
	user_id    TEXT NOT NULL,
	claimed_at INTEGER NOT NULL,
	PRIMARY KEY (drop_id, user_id)
);
`

// State
// -----

// AdventState is a guild's calendar panel and rollover bookkeeping.
type AdventState struct {
	GuildID         string
	ChannelID       string
	PanelMessageID  string
	LogMessageID    string
	LogDay          int
	LogPart         int
	LastRenderedDay int
	Frozen          bool
	DayOffset       int
	// The previous day's last log message, kept so lines that land just
	// after a rollover still reach it.
	PrevLogMessageID string
	PrevLogDay       int
	PrevLogPart      int
}

// GetAdventState returns a guild's state, or a fresh one when none is stored.
func (db *DB) GetAdventState(guildID string) (AdventState, error) {
	st := AdventState{GuildID: guildID, LogPart: 1}
	err := db.conn.QueryRow(
		`SELECT channel_id, panel_message_id, log_message_id, log_day, log_part, last_rendered_day, frozen, day_offset,
			prev_log_message_id, prev_log_day, prev_log_part
		 FROM advent_state WHERE guild_id = ?`, guildID,
	).Scan(&st.ChannelID, &st.PanelMessageID, &st.LogMessageID, &st.LogDay, &st.LogPart, &st.LastRenderedDay, &st.Frozen, &st.DayOffset,
		&st.PrevLogMessageID, &st.PrevLogDay, &st.PrevLogPart)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("failed to load advent state: %w", err)
	}
	return st, nil
}

// SaveAdventState stores a guild's state.
func (db *DB) SaveAdventState(st AdventState) error {
	if _, err := db.conn.Exec(
		`INSERT INTO advent_state (guild_id, channel_id, panel_message_id, log_message_id, log_day, log_part, last_rendered_day, frozen, day_offset,
			prev_log_message_id, prev_log_day, prev_log_part, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT (guild_id) DO UPDATE SET
			channel_id = excluded.channel_id,
			panel_message_id = excluded.panel_message_id,
			log_message_id = excluded.log_message_id,
			log_day = excluded.log_day,
			log_part = excluded.log_part,
			last_rendered_day = excluded.last_rendered_day,
			frozen = excluded.frozen,
			day_offset = excluded.day_offset,
			prev_log_message_id = excluded.prev_log_message_id,
			prev_log_day = excluded.prev_log_day,
			prev_log_part = excluded.prev_log_part,
			updated_at = CURRENT_TIMESTAMP`,
		st.GuildID, st.ChannelID, st.PanelMessageID, st.LogMessageID, st.LogDay, st.LogPart, st.LastRenderedDay, st.Frozen, st.DayOffset,
		st.PrevLogMessageID, st.PrevLogDay, st.PrevLogPart,
	); err != nil {
		return fmt.Errorf("failed to save advent state: %w", err)
	}
	return nil
}

// Users
// -----

// AdventUser is one player's event counters.
type AdventUser struct {
	UserID              string
	BonusDoorsAvailable int64
	DoorsOpened         int64
	BonusDoorsOpened    int64
	TradesCompleted     int64
	FirstSeen           time.Time
}

func ensureAdventUser(q queryer, guildID, userID string, now time.Time) error {
	if _, err := q.Exec(
		`INSERT OR IGNORE INTO advent_users (guild_id, user_id, first_seen_at) VALUES (?, ?, ?)`,
		guildID, userID, now.Unix(),
	); err != nil {
		return fmt.Errorf("failed to create advent user: %w", err)
	}
	return nil
}

func scanAdventUser(sc interface{ Scan(...any) error }) (AdventUser, error) {
	var u AdventUser
	var first int64
	err := sc.Scan(&u.UserID, &u.BonusDoorsAvailable, &u.DoorsOpened, &u.BonusDoorsOpened, &u.TradesCompleted, &first)
	if first > 0 {
		u.FirstSeen = time.Unix(first, 0)
	}
	return u, err
}

const adventUserColumns = `user_id, bonus_doors_available, doors_opened, bonus_doors_opened, trades_completed, first_seen_at`

// GetAdventUser returns a player's counters; zero values when unknown.
func (db *DB) GetAdventUser(guildID, userID string) (AdventUser, error) {
	u, err := scanAdventUser(db.conn.QueryRow(
		`SELECT `+adventUserColumns+` FROM advent_users WHERE guild_id = ? AND user_id = ?`, guildID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return AdventUser{UserID: userID}, nil
	}
	if err != nil {
		return u, fmt.Errorf("failed to load advent user: %w", err)
	}
	return u, nil
}

// ListAdventUsers returns every player with counters in a guild.
func (db *DB) ListAdventUsers(guildID string) ([]AdventUser, error) {
	rows, err := db.conn.Query(`SELECT `+adventUserColumns+` FROM advent_users WHERE guild_id = ? ORDER BY user_id`, guildID)
	if err != nil {
		return nil, fmt.Errorf("failed to list advent users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AdventUser
	for rows.Next() {
		u, err := scanAdventUser(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan advent user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GrantAdventBonusDoors queues count bonus doors for each user.
func (db *DB) GrantAdventBonusDoors(guildID string, userIDs []string, count int64, now time.Time) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin bonus door grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range userIDs {
		if err := ensureAdventUser(tx, guildID, id, now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE advent_users SET bonus_doors_available = bonus_doors_available + ? WHERE guild_id = ? AND user_id = ?`,
			count, guildID, id,
		); err != nil {
			return fmt.Errorf("failed to grant bonus doors: %w", err)
		}
	}
	return tx.Commit()
}

// Holdings
// -----

// AdventHoldings maps an item's lowercase name key to how many are held.
type AdventHoldings map[string]int64

var adventDudKeys = map[string]bool{}

// RegisterAdventDuds declares the soulbound dud names. Only these are read
// back from the event's score_items collection; everything else in holdings
// comes from advent_pieces. Call it at init, before any holdings are read.
func RegisterAdventDuds(names ...string) {
	for _, n := range names {
		adventDudKeys[scoreItemKey(n)] = true
	}
}

// IsAdventDud reports whether a name is a registered dud.
func IsAdventDud(name string) bool { return adventDudKeys[scoreItemKey(name)] }

// adventHoldingRows loads (user, key, count) rows for set pieces and
// registered duds. userID "" loads every user in the guild.
func adventHoldingRows(q queryer, guildID, userID, collection string, each func(user, key string, n int64)) error {
	queries := []struct {
		sql  string
		args []any
		duds bool
	}{
		{`SELECT user_id, name_key, count FROM advent_pieces WHERE guild_id = ?`, []any{guildID}, false},
		{`SELECT user_id, name_key, count FROM score_items WHERE guild_id = ? AND collection_key = ?`, []any{guildID, ScoreCollectionKey(collection)}, true},
	}
	for _, qq := range queries {
		sqlText, args := qq.sql, qq.args
		if userID != "" {
			sqlText += ` AND user_id = ?`
			args = append(args, userID)
		}
		rows, err := q.Query(sqlText, args...)
		if err != nil {
			return fmt.Errorf("failed to load holdings: %w", err)
		}
		for rows.Next() {
			var user, key string
			var n int64
			if err := rows.Scan(&user, &key, &n); err != nil {
				_ = rows.Close()
				return fmt.Errorf("failed to scan holdings: %w", err)
			}
			if qq.duds && !adventDudKeys[key] {
				continue
			}
			each(user, key, n)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return fmt.Errorf("failed to read holdings: %w", err)
		}
	}
	return nil
}

func adventHoldings(q queryer, guildID, userID, collection string) (AdventHoldings, error) {
	h := AdventHoldings{}
	err := adventHoldingRows(q, guildID, userID, collection, func(_, key string, n int64) { h[key] += n })
	if err != nil {
		return nil, err
	}
	return h, nil
}

// AdventUserHoldings returns a user's set pieces plus the duds they hold in
// the event's collection.
func (db *DB) AdventUserHoldings(guildID, userID, collection string) (AdventHoldings, error) {
	return adventHoldings(db.conn, guildID, userID, collection)
}

// AdventCollectionHoldings returns every user's holdings.
func (db *DB) AdventCollectionHoldings(guildID, collection string) (map[string]AdventHoldings, error) {
	out := map[string]AdventHoldings{}
	err := adventHoldingRows(db.conn, guildID, "", collection, func(user, key string, n int64) {
		if out[user] == nil {
			out[user] = AdventHoldings{}
		}
		out[user][key] += n
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// addAdventPiece adds count of a validated set piece inside a transaction.
func addAdventPiece(q queryer, guildID, userID, name string, count int64) (GiveResult, error) {
	key := scoreItemKey(name)
	var held int64
	err := q.QueryRow(`SELECT count FROM advent_pieces WHERE guild_id = ? AND user_id = ? AND name_key = ?`,
		guildID, userID, key).Scan(&held)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = q.Exec(`INSERT INTO advent_pieces (guild_id, user_id, name_key, name, count) VALUES (?, ?, ?, ?, ?)`,
			guildID, userID, key, name, count)
	case err != nil:
		return 0, fmt.Errorf("failed to look up piece: %w", err)
	case held > math.MaxInt64-count:
		return GiveOverflow, nil
	default:
		_, err = q.Exec(`UPDATE advent_pieces SET count = count + ? WHERE guild_id = ? AND user_id = ? AND name_key = ?`,
			count, guildID, userID, key)
	}
	if err != nil {
		return 0, fmt.Errorf("failed to add piece: %w", err)
	}
	return GiveApplied, nil
}

// removeAdventPiece removes count of a set piece inside a transaction; held
// is how many the user had.
func removeAdventPiece(q queryer, guildID, userID, name string, count int64) (TakeResult, int64, error) {
	key := scoreItemKey(name)
	var held int64
	err := q.QueryRow(`SELECT count FROM advent_pieces WHERE guild_id = ? AND user_id = ? AND name_key = ?`,
		guildID, userID, key).Scan(&held)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return TakeNotHeld, 0, nil
	case err != nil:
		return 0, 0, fmt.Errorf("failed to look up piece: %w", err)
	case held < count:
		return TakeInsufficient, held, nil
	case held == count:
		_, err = q.Exec(`DELETE FROM advent_pieces WHERE guild_id = ? AND user_id = ? AND name_key = ?`, guildID, userID, key)
	default:
		_, err = q.Exec(`UPDATE advent_pieces SET count = count - ? WHERE guild_id = ? AND user_id = ? AND name_key = ?`,
			count, guildID, userID, key)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("failed to remove piece: %w", err)
	}
	return TakeApplied, held, nil
}

// GiveAdventItem adds count of an item: duds go into the event's score_items
// collection, set pieces into advent_pieces.
func (db *DB) GiveAdventItem(guildID, userID, collection, name string, count int64) (GiveResult, error) {
	name, err := validateScoreItem(name, count)
	if err != nil {
		return 0, err
	}
	if IsAdventDud(name) {
		return db.GiveScoreItemInCollection(guildID, userID, collection, name, count)
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("failed to begin piece give: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := addAdventPiece(tx, guildID, userID, name, count)
	if err != nil || res != GiveApplied {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit piece give: %w", err)
	}
	return GiveApplied, nil
}

// TakeAdventItem removes count of an item from wherever it is stored.
func (db *DB) TakeAdventItem(guildID, userID, collection, name string, count int64) (TakeResult, int64, error) {
	name, err := validateScoreItem(name, count)
	if err != nil {
		return 0, 0, err
	}
	if IsAdventDud(name) {
		return db.TakeScoreItemInCollection(guildID, userID, collection, name, count)
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin piece take: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, held, err := removeAdventPiece(tx, guildID, userID, name, count)
	if err != nil || res != TakeApplied {
		return res, held, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("failed to commit piece take: %w", err)
	}
	return TakeApplied, held, nil
}

// Doors
// -----

// AdventDoorKind is which kind of door a click opened.
type AdventDoorKind int

const (
	// AdventDoorNone means no door was available.
	AdventDoorNone AdventDoorKind = iota
	// AdventDoorDaily is a calendar day's door (today's or yesterday's catch-up).
	AdventDoorDaily
	// AdventDoorBonus is a queued bonus door.
	AdventDoorBonus
)

// AdventDoor identifies the door being opened.
type AdventDoor struct {
	Kind AdventDoorKind
	Day  int // set for daily doors
}

// AdventPack is what a door rolled. Items are display names: registered duds
// go into the collection, everything else into advent_pieces. BonusDoor
// queues one more bonus door.
type AdventPack struct {
	Items     []string
	BonusDoor bool
	LogText   string
}

// AdventOpenRequest describes a door click. Days lists the daily doors that
// are open right now in priority order; the first one the user hasn't opened
// is used, otherwise a queued bonus door when AllowBonus. Roll builds the
// pack from the user's holdings before the open.
type AdventOpenRequest struct {
	GuildID    string
	UserID     string
	Collection string
	Days       []int
	AllowBonus bool
	LogDay     int
	Now        time.Time
	Roll       func(door AdventDoor, before AdventHoldings) (AdventPack, error)
}

// AdventOpenResult reports a door click. Door.Kind is AdventDoorNone when
// nothing was available. Claimed reports, for each requested day, whether the
// user has opened it (after this click).
type AdventOpenResult struct {
	Door                AdventDoor
	Pack                AdventPack
	Before              AdventHoldings
	Claimed             map[int]bool
	BonusDoorsAvailable int64
}

// OpenAdventDoor resolves and opens one door in a single transaction.
func (db *DB) OpenAdventDoor(req AdventOpenRequest) (AdventOpenResult, error) {
	res := AdventOpenResult{Claimed: map[int]bool{}}
	tx, err := db.conn.Begin()
	if err != nil {
		return res, fmt.Errorf("failed to begin door open: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureAdventUser(tx, req.GuildID, req.UserID, req.Now); err != nil {
		return res, err
	}
	for _, d := range req.Days {
		var n int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM advent_door_claims WHERE guild_id = ? AND user_id = ? AND day_number = ?`,
			req.GuildID, req.UserID, d,
		).Scan(&n); err != nil {
			return res, fmt.Errorf("failed to check door claim: %w", err)
		}
		res.Claimed[d] = n > 0
		if n == 0 && res.Door.Kind == AdventDoorNone {
			res.Door = AdventDoor{Kind: AdventDoorDaily, Day: d}
		}
	}
	if err := tx.QueryRow(
		`SELECT bonus_doors_available FROM advent_users WHERE guild_id = ? AND user_id = ?`,
		req.GuildID, req.UserID,
	).Scan(&res.BonusDoorsAvailable); err != nil {
		return res, fmt.Errorf("failed to load bonus doors: %w", err)
	}
	if res.Door.Kind == AdventDoorNone && req.AllowBonus && res.BonusDoorsAvailable > 0 {
		res.Door = AdventDoor{Kind: AdventDoorBonus}
	}
	if res.Door.Kind == AdventDoorNone {
		return res, nil
	}

	switch res.Door.Kind {
	case AdventDoorDaily:
		if _, err := tx.Exec(
			`INSERT INTO advent_door_claims (guild_id, user_id, day_number, opened_at) VALUES (?, ?, ?, ?)`,
			req.GuildID, req.UserID, res.Door.Day, req.Now.Unix(),
		); err != nil {
			return res, fmt.Errorf("failed to record door claim: %w", err)
		}
		res.Claimed[res.Door.Day] = true
		if _, err := tx.Exec(
			`UPDATE advent_users SET doors_opened = doors_opened + 1 WHERE guild_id = ? AND user_id = ?`,
			req.GuildID, req.UserID,
		); err != nil {
			return res, fmt.Errorf("failed to count door: %w", err)
		}
	case AdventDoorBonus:
		res.BonusDoorsAvailable--
		if _, err := tx.Exec(
			`UPDATE advent_users SET bonus_doors_available = bonus_doors_available - 1,
				doors_opened = doors_opened + 1, bonus_doors_opened = bonus_doors_opened + 1
			 WHERE guild_id = ? AND user_id = ?`,
			req.GuildID, req.UserID,
		); err != nil {
			return res, fmt.Errorf("failed to use bonus door: %w", err)
		}
	}

	if res.Before, err = adventHoldings(tx, req.GuildID, req.UserID, req.Collection); err != nil {
		return res, err
	}
	if res.Pack, err = req.Roll(res.Door, res.Before); err != nil {
		return res, err
	}
	for _, name := range res.Pack.Items {
		name, err := validateScoreItem(name, 1)
		if err != nil {
			return res, err
		}
		var result GiveResult
		if IsAdventDud(name) {
			result, err = addScoreItem(tx, req.GuildID, req.UserID, req.Collection, name, 1)
		} else {
			result, err = addAdventPiece(tx, req.GuildID, req.UserID, name, 1)
		}
		if err != nil {
			return res, err
		}
		if result != GiveApplied {
			return res, fmt.Errorf("item count overflow for %q", name)
		}
	}
	if res.Pack.BonusDoor {
		res.BonusDoorsAvailable++
		if _, err := tx.Exec(
			`UPDATE advent_users SET bonus_doors_available = bonus_doors_available + 1 WHERE guild_id = ? AND user_id = ?`,
			req.GuildID, req.UserID,
		); err != nil {
			return res, fmt.Errorf("failed to queue bonus door: %w", err)
		}
	}
	if res.Pack.LogText != "" {
		if _, err := tx.Exec(
			`INSERT INTO advent_log_entries (guild_id, day_number, part, at, text) VALUES (?, ?, 0, ?, ?)`,
			req.GuildID, req.LogDay, req.Now.Unix(), res.Pack.LogText,
		); err != nil {
			return res, fmt.Errorf("failed to log door: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("failed to commit door open: %w", err)
	}
	return res, nil
}

// Activity log
// -----

// AdventLogEntry is one line of a day's activity log. Part is 0 until the
// line has been placed in a log message.
type AdventLogEntry struct {
	ID   int64
	At   time.Time
	Part int
	Text string
}

// AdventLogEntries returns a day's log lines, oldest first.
func (db *DB) AdventLogEntries(guildID string, day int) ([]AdventLogEntry, error) {
	rows, err := db.conn.Query(
		`SELECT id, at, part, text FROM advent_log_entries WHERE guild_id = ? AND day_number = ? ORDER BY id`,
		guildID, day)
	if err != nil {
		return nil, fmt.Errorf("failed to load advent log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AdventLogEntry
	for rows.Next() {
		var e AdventLogEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.Part, &e.Text); err != nil {
			return nil, fmt.Errorf("failed to scan advent log: %w", err)
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AssignAdventLogPart places log lines in a log message part.
func (db *DB) AssignAdventLogPart(ids []int64, part int) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin log part assignment: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE advent_log_entries SET part = ? WHERE id = ?`, part, id); err != nil {
			return fmt.Errorf("failed to assign log part: %w", err)
		}
	}
	return tx.Commit()
}

// Trades
// -----

// Trade statuses.
const (
	AdventTradePending   = "pending"
	AdventTradeAccepted  = "accepted"
	AdventTradeDeclined  = "declined"
	AdventTradeCancelled = "cancelled"
	AdventTradeExpired   = "expired"
	AdventTradeFailed    = "failed"
)

// AdventTradeItem is one item line of a trade offer.
type AdventTradeItem struct {
	Name  string `json:"item_name"`
	Count int64  `json:"count"`
}

// AdventTrade is a trade offer between two players.
type AdventTrade struct {
	ID         int64
	GuildID    string
	ChannelID  string
	MessageID  string
	ProposerID string
	TargetID   string
	Give       []AdventTradeItem
	Want       []AdventTradeItem
	// Collection is the score collection the offer was made in.
	Collection string
	Status     string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

const adventTradeColumns = `id, guild_id, channel_id, message_id, proposer_id, target_id, give_json, want_json, collection, status, created_at, expires_at`

func scanAdventTrade(sc interface{ Scan(...any) error }) (AdventTrade, error) {
	var t AdventTrade
	var give, want string
	var created, expires int64
	if err := sc.Scan(&t.ID, &t.GuildID, &t.ChannelID, &t.MessageID, &t.ProposerID, &t.TargetID, &give, &want, &t.Collection, &t.Status, &created, &expires); err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt = time.Unix(created, 0), time.Unix(expires, 0)
	if err := json.Unmarshal([]byte(give), &t.Give); err != nil {
		return t, fmt.Errorf("bad trade give list: %w", err)
	}
	if err := json.Unmarshal([]byte(want), &t.Want); err != nil {
		return t, fmt.Errorf("bad trade want list: %w", err)
	}
	return t, nil
}

func queryAdventTrades(q queryer, where string, args ...any) ([]AdventTrade, error) {
	rows, err := q.Query(`SELECT `+adventTradeColumns+` FROM advent_trades WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to load trades: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AdventTrade
	for rows.Next() {
		t, err := scanAdventTrade(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan trade: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateAdventTrade stores a pending offer and returns its ID.
func (db *DB) CreateAdventTrade(t AdventTrade) (int64, error) {
	give, err := json.Marshal(t.Give)
	if err != nil {
		return 0, err
	}
	want, err := json.Marshal(t.Want)
	if err != nil {
		return 0, err
	}
	res, err := db.conn.Exec(
		`INSERT INTO advent_trades (guild_id, channel_id, message_id, proposer_id, target_id, give_json, want_json, collection, status, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		t.GuildID, t.ChannelID, t.MessageID, t.ProposerID, t.TargetID, string(give), string(want), t.Collection, t.CreatedAt.Unix(), t.ExpiresAt.Unix())
	if err != nil {
		return 0, fmt.Errorf("failed to create trade: %w", err)
	}
	return res.LastInsertId()
}

// SetAdventTradeMessage records where a trade's public card was posted.
func (db *DB) SetAdventTradeMessage(id int64, channelID, messageID string) error {
	if _, err := db.conn.Exec(`UPDATE advent_trades SET channel_id = ?, message_id = ? WHERE id = ?`, channelID, messageID, id); err != nil {
		return fmt.Errorf("failed to record trade message: %w", err)
	}
	return nil
}

// GetAdventTrade loads a trade.
func (db *DB) GetAdventTrade(id int64) (AdventTrade, bool, error) {
	t, err := scanAdventTrade(db.conn.QueryRow(`SELECT `+adventTradeColumns+` FROM advent_trades WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, fmt.Errorf("failed to load trade: %w", err)
	}
	return t, true, nil
}

// ResolveAdventTrade moves a pending trade to status. ok is false when the
// trade was no longer pending.
func (db *DB) ResolveAdventTrade(id int64, status string, now time.Time) (bool, error) {
	res, err := db.conn.Exec(
		`UPDATE advent_trades SET status = ?, resolved_at = ? WHERE id = ? AND status = 'pending'`,
		status, now.Unix(), id)
	if err != nil {
		return false, fmt.Errorf("failed to resolve trade: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// AdventAcceptStatus reports what AcceptAdventTrade did.
type AdventAcceptStatus int

const (
	// AdventAcceptDone means the items were swapped.
	AdventAcceptDone AdventAcceptStatus = iota
	// AdventAcceptNotPending means the trade was already resolved.
	AdventAcceptNotPending
	// AdventAcceptExpired means the offer ran out; it is now marked expired.
	AdventAcceptExpired
	// AdventAcceptInsufficient means someone no longer holds the items; the
	// trade is now marked failed.
	AdventAcceptInsufficient
	// AdventAcceptNeedsConfirm means the guard refused the swap (it would
	// break the target's set); nothing changed.
	AdventAcceptNeedsConfirm
)

// AdventAcceptResult reports a trade acceptance, with both players'
// holdings from just before the swap.
type AdventAcceptResult struct {
	Status         AdventAcceptStatus
	Trade          AdventTrade
	ProposerBefore AdventHoldings
	TargetBefore   AdventHoldings
}

func tradeNeeds(items []AdventTradeItem) map[string]int64 {
	need := map[string]int64{}
	for _, it := range items {
		need[scoreItemKey(it.Name)] += it.Count
	}
	return need
}

func holdsAll(h AdventHoldings, need map[string]int64) bool {
	for k, n := range need {
		if h[k] < n {
			return false
		}
	}
	return true
}

// AcceptAdventTrade re-verifies both sides' holdings and swaps the items in
// one transaction, in the collection the offer was made in (collection is
// the fallback for offers saved without one). A non-nil guard sees both sides' current holdings and can
// refuse the swap (AdventAcceptNeedsConfirm) without changing anything.
func (db *DB) AcceptAdventTrade(id int64, collection string, now time.Time, guard func(proposer, target AdventHoldings) bool) (AdventAcceptResult, error) {
	var res AdventAcceptResult
	tx, err := db.conn.Begin()
	if err != nil {
		return res, fmt.Errorf("failed to begin trade: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	t, err := scanAdventTrade(tx.QueryRow(`SELECT `+adventTradeColumns+` FROM advent_trades WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		res.Status = AdventAcceptNotPending
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("failed to load trade: %w", err)
	}
	res.Trade = t
	if t.Collection != "" {
		collection = t.Collection
	}
	if t.Status != AdventTradePending {
		res.Status = AdventAcceptNotPending
		return res, nil
	}
	finish := func(status AdventAcceptStatus, dbStatus string) (AdventAcceptResult, error) {
		if _, err := tx.Exec(`UPDATE advent_trades SET status = ?, resolved_at = ? WHERE id = ?`, dbStatus, now.Unix(), id); err != nil {
			return res, fmt.Errorf("failed to resolve trade: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return res, fmt.Errorf("failed to commit trade: %w", err)
		}
		res.Status = status
		res.Trade.Status = dbStatus
		return res, nil
	}
	if !now.Before(t.ExpiresAt) {
		return finish(AdventAcceptExpired, AdventTradeExpired)
	}
	if res.ProposerBefore, err = adventHoldings(tx, t.GuildID, t.ProposerID, collection); err != nil {
		return res, err
	}
	if res.TargetBefore, err = adventHoldings(tx, t.GuildID, t.TargetID, collection); err != nil {
		return res, err
	}
	if !holdsAll(res.ProposerBefore, tradeNeeds(t.Give)) || !holdsAll(res.TargetBefore, tradeNeeds(t.Want)) {
		return finish(AdventAcceptInsufficient, AdventTradeFailed)
	}
	if guard != nil && !guard(res.ProposerBefore, res.TargetBefore) {
		res.Status = AdventAcceptNeedsConfirm
		return res, nil
	}
	move := func(from, to string, items []AdventTradeItem) error {
		for _, it := range items {
			name, err := validateScoreItem(it.Name, it.Count)
			if err != nil {
				return err
			}
			if IsAdventDud(name) {
				return fmt.Errorf("trade item %q is soulbound", name)
			}
			if r, _, err := removeAdventPiece(tx, t.GuildID, from, name, it.Count); err != nil {
				return err
			} else if r != TakeApplied {
				return fmt.Errorf("trade item %q vanished mid-trade", name)
			}
			if r, err := addAdventPiece(tx, t.GuildID, to, name, it.Count); err != nil {
				return err
			} else if r != GiveApplied {
				return fmt.Errorf("trade item %q overflowed", name)
			}
		}
		return nil
	}
	if err := move(t.ProposerID, t.TargetID, t.Give); err != nil {
		return res, err
	}
	if err := move(t.TargetID, t.ProposerID, t.Want); err != nil {
		return res, err
	}
	for _, u := range []string{t.ProposerID, t.TargetID} {
		if err := ensureAdventUser(tx, t.GuildID, u, now); err != nil {
			return res, err
		}
		if _, err := tx.Exec(
			`UPDATE advent_users SET trades_completed = trades_completed + 1 WHERE guild_id = ? AND user_id = ?`,
			t.GuildID, u); err != nil {
			return res, fmt.Errorf("failed to count trade: %w", err)
		}
	}
	return finish(AdventAcceptDone, AdventTradeAccepted)
}

// resolvePendingTrades marks the matching pending trades with status and
// returns them.
func (db *DB) resolvePendingTrades(status string, now time.Time, where string, args ...any) ([]AdventTrade, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin trade sweep: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	trades, err := queryAdventTrades(tx, `status = 'pending' AND `+where, args...)
	if err != nil {
		return nil, err
	}
	for k := range trades {
		if _, err := tx.Exec(`UPDATE advent_trades SET status = ?, resolved_at = ? WHERE id = ?`, status, now.Unix(), trades[k].ID); err != nil {
			return nil, fmt.Errorf("failed to resolve trade: %w", err)
		}
		trades[k].Status = status
	}
	return trades, tx.Commit()
}

// ExpireAdventTrades marks pending trades past their expiry as expired.
func (db *DB) ExpireAdventTrades(now time.Time) ([]AdventTrade, error) {
	return db.resolvePendingTrades(AdventTradeExpired, now, `expires_at <= ?`, now.Unix())
}

// ExpireAllAdventTrades expires every pending trade in a guild, e.g. when
// the event freezes.
func (db *DB) ExpireAllAdventTrades(guildID string, now time.Time) ([]AdventTrade, error) {
	return db.resolvePendingTrades(AdventTradeExpired, now, `guild_id = ?`, guildID)
}

// CancelAdventTradesForUser cancels every pending trade involving a user.
func (db *DB) CancelAdventTradesForUser(guildID, userID string, now time.Time) ([]AdventTrade, error) {
	return db.resolvePendingTrades(AdventTradeCancelled, now, `guild_id = ? AND (proposer_id = ? OR target_id = ?)`, guildID, userID, userID)
}

// CountAcceptedAdventTrades returns how many trades completed in a guild.
func (db *DB) CountAcceptedAdventTrades(guildID string) (int64, error) {
	var n int64
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM advent_trades WHERE guild_id = ? AND status = 'accepted'`, guildID).Scan(&n); err != nil {
		return 0, fmt.Errorf("failed to count trades: %w", err)
	}
	return n, nil
}

// Bonus drops
// -----

// AdventBonusDrop is a moderator-posted "Claim Bonus Door" button.
type AdventBonusDrop struct {
	ID        int64
	GuildID   string
	ChannelID string
	MessageID string
	RoleID    string
	Label     string
	CreatedBy string
	Active    bool
	ExpiresAt time.Time
}

const adventDropColumns = `id, guild_id, channel_id, message_id, role_id, label, created_by, active, expires_at`

func scanAdventDrop(sc interface{ Scan(...any) error }) (AdventBonusDrop, error) {
	var d AdventBonusDrop
	var exp int64
	err := sc.Scan(&d.ID, &d.GuildID, &d.ChannelID, &d.MessageID, &d.RoleID, &d.Label, &d.CreatedBy, &d.Active, &exp)
	d.ExpiresAt = time.Unix(exp, 0)
	return d, err
}

// CreateAdventBonusDrop stores a drop and returns its ID.
func (db *DB) CreateAdventBonusDrop(d AdventBonusDrop, now time.Time) (int64, error) {
	res, err := db.conn.Exec(
		`INSERT INTO advent_bonus_drops (guild_id, channel_id, message_id, role_id, label, created_by, active, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		d.GuildID, d.ChannelID, d.MessageID, d.RoleID, d.Label, d.CreatedBy, now.Unix(), d.ExpiresAt.Unix())
	if err != nil {
		return 0, fmt.Errorf("failed to create bonus drop: %w", err)
	}
	return res.LastInsertId()
}

// SetAdventBonusDropMessage records a drop's posted message.
func (db *DB) SetAdventBonusDropMessage(id int64, messageID string) error {
	if _, err := db.conn.Exec(`UPDATE advent_bonus_drops SET message_id = ? WHERE id = ?`, messageID, id); err != nil {
		return fmt.Errorf("failed to record bonus drop message: %w", err)
	}
	return nil
}

// DeleteAdventBonusDrop removes a drop that never got posted.
func (db *DB) DeleteAdventBonusDrop(id int64) error {
	if _, err := db.conn.Exec(`DELETE FROM advent_bonus_drops WHERE id = ?`, id); err != nil {
		return fmt.Errorf("failed to delete bonus drop: %w", err)
	}
	return nil
}

// GetAdventBonusDrop loads a drop.
func (db *DB) GetAdventBonusDrop(id int64) (AdventBonusDrop, bool, error) {
	d, err := scanAdventDrop(db.conn.QueryRow(`SELECT `+adventDropColumns+` FROM advent_bonus_drops WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	if err != nil {
		return d, false, fmt.Errorf("failed to load bonus drop: %w", err)
	}
	return d, true, nil
}

// AdventClaimStatus reports what ClaimAdventBonusDrop did.
type AdventClaimStatus int

const (
	// AdventClaimDone means the user got a bonus door.
	AdventClaimDone AdventClaimStatus = iota
	// AdventClaimAlready means the user already claimed this drop.
	AdventClaimAlready
	// AdventClaimClosed means the drop is unknown, expired or inactive.
	AdventClaimClosed
)

// ClaimAdventBonusDrop gives a user one bonus door from a drop, once.
func (db *DB) ClaimAdventBonusDrop(id int64, guildID, userID string, now time.Time) (AdventClaimStatus, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("failed to begin bonus claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	d, err := scanAdventDrop(tx.QueryRow(`SELECT `+adventDropColumns+` FROM advent_bonus_drops WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return AdventClaimClosed, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to load bonus drop: %w", err)
	}
	if !d.Active || d.GuildID != guildID || !now.Before(d.ExpiresAt) {
		return AdventClaimClosed, nil
	}
	res, err := tx.Exec(`INSERT OR IGNORE INTO advent_bonus_drop_claims (drop_id, user_id, claimed_at) VALUES (?, ?, ?)`, id, userID, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("failed to record bonus claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AdventClaimAlready, nil
	}
	if err := ensureAdventUser(tx, guildID, userID, now); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`UPDATE advent_users SET bonus_doors_available = bonus_doors_available + 1 WHERE guild_id = ? AND user_id = ?`,
		guildID, userID); err != nil {
		return 0, fmt.Errorf("failed to grant bonus door: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit bonus claim: %w", err)
	}
	return AdventClaimDone, nil
}

// ExpireAdventBonusDrops deactivates active drops past expiry (all of a
// guild's when guildID is set) and returns them.
func (db *DB) ExpireAdventBonusDrops(guildID string, now time.Time) ([]AdventBonusDrop, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin bonus drop sweep: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query := `SELECT ` + adventDropColumns + ` FROM advent_bonus_drops WHERE active = 1 AND expires_at <= ?`
	args := []any{now.Unix()}
	if guildID != "" {
		query = `SELECT ` + adventDropColumns + ` FROM advent_bonus_drops WHERE active = 1 AND guild_id = ? AND expires_at <= ?`
		args = []any{guildID, now.Unix()}
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to load bonus drops: %w", err)
	}
	var drops []AdventBonusDrop
	for rows.Next() {
		d, err := scanAdventDrop(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("failed to scan bonus drop: %w", err)
		}
		drops = append(drops, d)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for k := range drops {
		if _, err := tx.Exec(`UPDATE advent_bonus_drops SET active = 0 WHERE id = ?`, drops[k].ID); err != nil {
			return nil, fmt.Errorf("failed to expire bonus drop: %w", err)
		}
		drops[k].Active = false
	}
	return drops, tx.Commit()
}

// Reset
// -----

// ResetAdvent wipes a guild's event data and the collection's items.
func (db *DB) ResetAdvent(guildID, collection string) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin advent reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM advent_bonus_drop_claims WHERE drop_id IN (SELECT id FROM advent_bonus_drops WHERE guild_id = ?)`, []any{guildID}},
		{`DELETE FROM advent_bonus_drops WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_trades WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_log_entries WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_door_claims WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_users WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_state WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM advent_pieces WHERE guild_id = ?`, []any{guildID}},
		{`DELETE FROM score_items WHERE guild_id = ? AND collection_key = ?`, []any{guildID, ScoreCollectionKey(collection)}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return fmt.Errorf("failed to reset advent: %w", err)
		}
	}
	return tx.Commit()
}

// migrateAdvent adds columns introduced after the advent tables first shipped.
func (db *DB) migrateAdvent() error {
	columns := []struct{ table, name, def string }{
		{"advent_state", "prev_log_message_id", "TEXT NOT NULL DEFAULT ''"},
		{"advent_state", "prev_log_day", "INTEGER NOT NULL DEFAULT 0"},
		{"advent_state", "prev_log_part", "INTEGER NOT NULL DEFAULT 1"},
		{"advent_trades", "collection", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range columns {
		ok, err := tableHasColumn(db.conn, c.table, c.name)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		if _, err := db.conn.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
			return fmt.Errorf("failed to add %s.%s: %w", c.table, c.name, err)
		}
	}
	return nil
}
