package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const triviaSchema = `
CREATE TABLE IF NOT EXISTS trivia_games (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id         TEXT NOT NULL,
	channel_id       TEXT NOT NULL,
	creator_id       TEXT NOT NULL,
	name             TEXT NOT NULL DEFAULT '',
	lobby_message_id TEXT NOT NULL DEFAULT '',
	team_mode        BOOLEAN NOT NULL DEFAULT 1,
	enrollment_closed BOOLEAN NOT NULL DEFAULT 0,
	pin_pending      BOOLEAN NOT NULL DEFAULT 0,
	status                  TEXT NOT NULL DEFAULT 'active',
	created_at              INTEGER NOT NULL,
	ended_at                INTEGER,
	final_standings_json    TEXT NOT NULL DEFAULT '',
	ended_announcement_sent BOOLEAN NOT NULL DEFAULT 0,
	ended_announcement_sent_chunks INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_trivia_games_channel_status ON trivia_games(channel_id, status);
CREATE INDEX IF NOT EXISTS idx_trivia_games_channel_creator_status ON trivia_games(channel_id, creator_id, status);

CREATE TABLE IF NOT EXISTS trivia_teams (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	game_id    INTEGER NOT NULL,
	name       TEXT NOT NULL,
	emoji      TEXT NOT NULL DEFAULT '',
	score      INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	FOREIGN KEY (game_id) REFERENCES trivia_games(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_trivia_teams_game ON trivia_teams(game_id);

CREATE TABLE IF NOT EXISTS trivia_team_members (
	game_id   INTEGER NOT NULL,
	team_id   INTEGER NOT NULL,
	user_id   TEXT NOT NULL,
	joined_at INTEGER NOT NULL,
	PRIMARY KEY (game_id, user_id),
	FOREIGN KEY (game_id) REFERENCES trivia_games(id) ON DELETE CASCADE,
	FOREIGN KEY (team_id) REFERENCES trivia_teams(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_trivia_team_members_team ON trivia_team_members(team_id);

CREATE TABLE IF NOT EXISTS trivia_game_players (
	game_id   INTEGER NOT NULL,
	user_id   TEXT NOT NULL,
	score     INTEGER NOT NULL DEFAULT 0,
	joined_at INTEGER NOT NULL,
	PRIMARY KEY (game_id, user_id),
	FOREIGN KEY (game_id) REFERENCES trivia_games(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS trivia_rounds (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id     TEXT NOT NULL,
	channel_id   TEXT NOT NULL,
	message_id   TEXT NOT NULL DEFAULT '',
	creator_id   TEXT NOT NULL,
	game_id      INTEGER,
	title        TEXT NOT NULL DEFAULT '',
	question     TEXT NOT NULL,
	photo_url    TEXT NOT NULL DEFAULT '',
	multi_select BOOLEAN NOT NULL DEFAULT 0,
	duration_seconds         INTEGER NOT NULL DEFAULT 0,
	team_results_json        TEXT NOT NULL DEFAULT '',
	notification_user_ids    TEXT NOT NULL DEFAULT '[]',
	notification_sent_chunks INTEGER NOT NULL DEFAULT 0,
	notification_payload     TEXT NOT NULL DEFAULT '',
	pin_pending              BOOLEAN NOT NULL DEFAULT 0,
	status                   TEXT NOT NULL DEFAULT 'open',
	ends_at                  INTEGER,
	created_at               INTEGER NOT NULL,
	closed_at                INTEGER,
	announcement_sent        BOOLEAN NOT NULL DEFAULT 0,
	announcement_payload     TEXT NOT NULL DEFAULT '',
	announcement_sent_chunks INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY (game_id) REFERENCES trivia_games(id) ON DELETE SET NULL
);

CREATE INDEX IF NOT EXISTS idx_trivia_rounds_status_ends ON trivia_rounds(status, ends_at);
CREATE INDEX IF NOT EXISTS idx_trivia_rounds_game ON trivia_rounds(game_id);

CREATE TABLE IF NOT EXISTS trivia_options (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	round_id   INTEGER NOT NULL,
	position   INTEGER NOT NULL,
	label      TEXT NOT NULL,
	emoji      TEXT NOT NULL DEFAULT '',
	image_url  TEXT NOT NULL DEFAULT '',
	is_correct BOOLEAN NOT NULL DEFAULT 0,
	FOREIGN KEY (round_id) REFERENCES trivia_rounds(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_trivia_options_round ON trivia_options(round_id, position);

CREATE TABLE IF NOT EXISTS trivia_votes (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	round_id        INTEGER NOT NULL,
	user_id         TEXT NOT NULL,
	option_ids_json TEXT NOT NULL,
	is_correct      BOOLEAN NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	UNIQUE (round_id, user_id),
	FOREIGN KEY (round_id) REFERENCES trivia_rounds(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_trivia_votes_round ON trivia_votes(round_id);
`

var (
	ErrTriviaRoundNotFound    = errors.New("trivia round not found")
	ErrTriviaRoundClosed      = errors.New("trivia round is already closed")
	ErrTriviaAlreadyVoted     = errors.New("user has already locked in a vote for this round")
	ErrTriviaGameNotFound     = errors.New("trivia game not found")
	ErrTriviaGameEnded        = errors.New("trivia game has already ended")
	ErrTriviaGameNameRequired = errors.New("a trivia game name is required")
	ErrTriviaEnrollmentClosed = errors.New("team enrollment is closed")
	ErrTriviaTeamFull         = errors.New("that team already has at least two more players than another team")
	ErrTriviaNotOnTeam        = errors.New("join a team before voting")
	ErrTriviaTeamNotFound     = errors.New("trivia team not found in this game")
	ErrTriviaGameHasOpenRound = errors.New("close the game's current question before ending it")
)

const (
	TriviaRoundStatusOpen      = "open"
	TriviaRoundStatusClosed    = "closed"
	TriviaRoundStatusQueued    = "queued"
	TriviaRoundStatusPosting   = "posting"
	TriviaRoundStatusFailed    = "failed"
	TriviaRoundStatusCancelled = "cancelled"

	TriviaGameStatusActive = "active"
	TriviaGameStatusEnded  = "ended"
)

// TriviaGame represents an active or completed trivia session in a channel.
type TriviaGame struct {
	ID                          int64
	GuildID                     string
	ChannelID                   string
	CreatorID                   string
	Name                        string
	LobbyMessageID              string
	TeamMode                    bool
	EnrollmentClosed            bool
	Status                      string
	CreatedAt                   time.Time
	EndedAt                     *time.Time
	FinalStandingsJSON          string
	EndedAnnouncementSent       bool
	EndedAnnouncementSentChunks int
	FailedRoundID               int64
}

// migrateTrivia applies additive schema migrations for existing trivia tables.
func (db *DB) migrateTrivia() error {
	rows, err := db.conn.Query(`PRAGMA table_info(trivia_games)`)
	if err != nil {
		return fmt.Errorf("check trivia_games schema: %w", err)
	}
	hasName := false
	hasFinalStandings := false
	hasEndedAnnouncementSent := false
	for rows.Next() {
		var cid int
		var colName, ctype string
		var notnull int
		var dfltValue *string
		var pk int
		if err := rows.Scan(&cid, &colName, &ctype, &notnull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan trivia_games table_info: %w", err)
		}
		switch colName {
		case "name":
			hasName = true
		case "final_standings_json":
			hasFinalStandings = true
		case "ended_announcement_sent":
			hasEndedAnnouncementSent = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !hasName {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_games ADD COLUMN name TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add name column to trivia_games: %w", err)
		}
	}
	if !hasFinalStandings {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_games ADD COLUMN final_standings_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add final_standings_json column to trivia_games: %w", err)
		}
	}
	if !hasEndedAnnouncementSent {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_games ADD COLUMN ended_announcement_sent BOOLEAN NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add ended_announcement_sent column to trivia_games: %w", err)
		}
		if _, err := db.conn.Exec(`UPDATE trivia_games SET ended_announcement_sent = 1 WHERE status = ?`, TriviaGameStatusEnded); err != nil {
			return fmt.Errorf("backfill ended_announcement_sent on ended trivia_games: %w", err)
		}
	}
	// Allow a single host to run multiple active team games in the same channel.
	if _, err := db.conn.Exec(`DROP INDEX IF EXISTS idx_trivia_games_active_host`); err != nil {
		return fmt.Errorf("drop legacy unique trivia game index: %w", err)
	}

	rrows, err := db.conn.Query(`PRAGMA table_info(trivia_rounds)`)
	if err != nil {
		return fmt.Errorf("check trivia_rounds schema: %w", err)
	}
	hasTitle := false
	hasAnnouncementSent := false
	hasAnnouncementPayload := false
	hasAnnouncementSentChunks := false
	for rrows.Next() {
		var cid int
		var colName, ctype string
		var notnull int
		var dfltValue *string
		var pk int
		if err := rrows.Scan(&cid, &colName, &ctype, &notnull, &dfltValue, &pk); err != nil {
			_ = rrows.Close()
			return fmt.Errorf("scan trivia_rounds table_info: %w", err)
		}
		switch colName {
		case "title":
			hasTitle = true
		case "announcement_sent":
			hasAnnouncementSent = true
		case "announcement_payload":
			hasAnnouncementPayload = true
		case "announcement_sent_chunks":
			hasAnnouncementSentChunks = true
		}
	}
	if err := rrows.Close(); err != nil {
		return err
	}
	if !hasTitle {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_rounds ADD COLUMN title TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add title column to trivia_rounds: %w", err)
		}
	}
	if !hasAnnouncementSent {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_rounds ADD COLUMN announcement_sent BOOLEAN NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add announcement_sent column to trivia_rounds: %w", err)
		}
		// Existing already-closed rounds were already delivered before this column existed.
		if _, err := db.conn.Exec(`UPDATE trivia_rounds SET announcement_sent = 1 WHERE status = ?`, TriviaRoundStatusClosed); err != nil {
			return fmt.Errorf("backfill announcement_sent on closed trivia_rounds: %w", err)
		}
	}
	if !hasAnnouncementPayload {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_rounds ADD COLUMN announcement_payload TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add announcement_payload column to trivia_rounds: %w", err)
		}
	}
	if !hasAnnouncementSentChunks {
		if _, err := db.conn.Exec(`ALTER TABLE trivia_rounds ADD COLUMN announcement_sent_chunks INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add announcement_sent_chunks column to trivia_rounds: %w", err)
		}
	}
	for _, column := range []struct{ table, name, definition string }{
		{"trivia_games", "team_mode", "BOOLEAN NOT NULL DEFAULT 1"},
		{"trivia_games", "enrollment_closed", "BOOLEAN NOT NULL DEFAULT 0"},
		{"trivia_games", "pin_pending", "BOOLEAN NOT NULL DEFAULT 0"},
		{"trivia_games", "ended_announcement_sent_chunks", "INTEGER NOT NULL DEFAULT 0"},
		{"trivia_rounds", "duration_seconds", "INTEGER NOT NULL DEFAULT 0"},
		{"trivia_rounds", "team_results_json", "TEXT NOT NULL DEFAULT ''"},
		{"trivia_rounds", "notification_user_ids", "TEXT NOT NULL DEFAULT '[]'"},
		{"trivia_rounds", "notification_sent_chunks", "INTEGER NOT NULL DEFAULT 0"},
		{"trivia_rounds", "notification_payload", "TEXT NOT NULL DEFAULT ''"},
		{"trivia_rounds", "pin_pending", "BOOLEAN NOT NULL DEFAULT 0"},
	} {
		var count int
		if err := db.conn.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, column.table, column.name).Scan(&count); err != nil {
			return fmt.Errorf("check %s.%s: %w", column.table, column.name, err)
		}
		if count == 0 {
			if _, err := db.conn.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", column.table, column.name, column.definition)); err != nil {
				return fmt.Errorf("add %s.%s: %w", column.table, column.name, err)
			}
		}
	}
	if _, err := db.conn.Exec(`
		INSERT OR IGNORE INTO trivia_game_players (game_id, user_id, joined_at)
		SELECT game_id, user_id, joined_at FROM trivia_team_members
	`); err != nil {
		return fmt.Errorf("enroll existing trivia players: %w", err)
	}
	if _, err := db.conn.Exec(`
		UPDATE trivia_games SET pin_pending = 1 WHERE status = 'active' AND lobby_message_id <> '';
		UPDATE trivia_rounds SET pin_pending = 1 WHERE status = 'open' AND message_id <> '';
	`); err != nil {
		return fmt.Errorf("schedule active trivia pins: %w", err)
	}
	return nil
}

// TriviaTeam represents one team inside a TriviaGame.
type TriviaTeam struct {
	ID        int64
	GameID    int64
	Name      string
	Emoji     string
	Score     int
	MemberIDs []string
}

// TriviaRound represents a single trivia question round.
type TriviaRound struct {
	ID                     int64
	GuildID                string
	ChannelID              string
	MessageID              string
	CreatorID              string
	GameID                 *int64
	GameName               string
	TeamMode               bool
	Title                  string
	Question               string
	PhotoURL               string
	MultiSelect            bool
	Status                 string
	EndsAt                 *time.Time
	CreatedAt              time.Time
	ClosedAt               *time.Time
	AnnouncementSent       bool
	AnnouncementPayload    string
	AnnouncementSentChunks int
	Options                []TriviaOption
	DurationSeconds        int
	TeamResultsJSON        string
	NotificationUserIDs    []string
	NotificationSentChunks int
	NotificationPayload    string
}

// TriviaOption represents one selectable answer option for a TriviaRound.
type TriviaOption struct {
	ID        int64
	RoundID   int64
	Position  int
	Label     string
	Emoji     string
	ImageURL  string
	IsCorrect bool
}

// TriviaVote represents one user's locked-in answer for a TriviaRound.
type TriviaVote struct {
	ID        int64
	RoundID   int64
	UserID    string
	OptionIDs []int64
	IsCorrect bool
	CreatedAt time.Time
}

// TriviaRoundResults holds the vote breakdown for a round (live for host or revealed after close).
type TriviaRoundResults struct {
	Round            *TriviaRound
	TotalVoters      int
	OptionVoteCounts map[int64]int
	OptionVoters     map[int64][]string
	CorrectUserIDs   []string
	TeamPointsAdded  map[int64]int
	TeamResults      []TriviaTeamResult
}

type TriviaTeamResult struct {
	TeamID      int64
	Name        string
	Emoji       string
	OptionIDs   []int64
	IsCorrect   bool
	Tied        bool
	VoterCount  int
	MemberCount int
}

type TriviaPlayer struct {
	UserID string
	Score  int
}

// CreateTriviaRound inserts a new open or queued round and its options atomically.
func (db *DB) CreateTriviaRound(round *TriviaRound, options []TriviaOption) (*TriviaRound, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin trivia round tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	createdAt := round.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	var gameID any
	teamMode := false
	if round.GameID != nil {
		var status, name, guildID, channelID, creatorID string
		err := tx.QueryRow(`SELECT status, name, team_mode, guild_id, channel_id, creator_id FROM trivia_games WHERE id = ?`, *round.GameID).
			Scan(&status, &name, &teamMode, &guildID, &channelID, &creatorID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrTriviaGameNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("check trivia game status: %w", err)
		}
		if status != TriviaGameStatusActive {
			return nil, ErrTriviaGameEnded
		}
		if guildID != round.GuildID || channelID != round.ChannelID || creatorID != round.CreatorID {
			return nil, ErrTriviaGameNotFound
		}
		if strings.TrimSpace(name) == "" {
			return nil, ErrTriviaGameNameRequired
		}
		round.GameName = name
		gameID = *round.GameID
	}
	status := TriviaRoundStatusOpen
	if round.Status == TriviaRoundStatusQueued {
		if gameID == nil {
			return nil, ErrTriviaGameNotFound
		}
		status = TriviaRoundStatusQueued
	}
	var endsAt any
	if round.EndsAt != nil && status == TriviaRoundStatusOpen {
		endsAt = round.EndsAt.Unix()
	}

	res, err := tx.Exec(`
		INSERT INTO trivia_rounds (guild_id, channel_id, message_id, creator_id, game_id, title, question, photo_url, multi_select, status, ends_at, created_at, duration_seconds)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, round.GuildID, round.ChannelID, round.MessageID, round.CreatorID, gameID, round.Title, round.Question, round.PhotoURL, round.MultiSelect, status, endsAt, createdAt.Unix(), round.DurationSeconds)
	if err != nil {
		return nil, fmt.Errorf("insert trivia round: %w", err)
	}

	roundID, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("get trivia round id: %w", err)
	}

	insertedOpts, err := insertTriviaOptions(tx, roundID, options)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit trivia round: %w", err)
	}

	out := *round
	out.ID = roundID
	out.Status = status
	out.TeamMode = teamMode
	out.CreatedAt = createdAt
	out.Options = insertedOpts
	return &out, nil
}

func insertTriviaOptions(tx *sql.Tx, roundID int64, options []TriviaOption) ([]TriviaOption, error) {
	insertedOpts := make([]TriviaOption, 0, len(options))
	for idx, opt := range options {
		pos := opt.Position
		if pos == 0 {
			pos = idx + 1
		}
		optRes, err := tx.Exec(`
			INSERT INTO trivia_options (round_id, position, label, emoji, image_url, is_correct)
			VALUES (?, ?, ?, ?, ?, ?)
		`, roundID, pos, opt.Label, opt.Emoji, opt.ImageURL, opt.IsCorrect)
		if err != nil {
			return nil, fmt.Errorf("insert trivia option %d: %w", pos, err)
		}
		optID, err := optRes.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("get trivia option id: %w", err)
		}
		opt.ID = optID
		opt.RoundID = roundID
		opt.Position = pos
		insertedOpts = append(insertedOpts, opt)
	}

	return insertedOpts, nil
}

// SetTriviaRoundMessageID stores the posted Discord message ID for a round.
func (db *DB) SetTriviaRoundMessageID(roundID int64, messageID string) error {
	_, err := db.conn.Exec(`UPDATE trivia_rounds SET message_id = ? WHERE id = ?`, messageID, roundID)
	return err
}

// GetTriviaRound loads a trivia round and its ordered options.
func (db *DB) GetTriviaRound(roundID int64) (*TriviaRound, error) {
	var r TriviaRound
	var gameID sql.NullInt64
	var endsAt sql.NullInt64
	var closedAt sql.NullInt64
	var createdAt int64
	var notificationUsers string

	err := db.conn.QueryRow(`
		SELECT r.id, r.guild_id, r.channel_id, r.message_id, r.creator_id, r.game_id, COALESCE(g.name, ''), COALESCE(g.team_mode, 0), r.title, r.question, r.photo_url, r.multi_select, r.status, r.ends_at, r.created_at, r.closed_at, r.announcement_sent, r.announcement_payload, r.announcement_sent_chunks,
		       r.duration_seconds, r.team_results_json, r.notification_user_ids, r.notification_sent_chunks, r.notification_payload
		FROM trivia_rounds r
		LEFT JOIN trivia_games g ON g.id = r.game_id
		WHERE r.id = ?
	`, roundID).Scan(&r.ID, &r.GuildID, &r.ChannelID, &r.MessageID, &r.CreatorID, &gameID, &r.GameName, &r.TeamMode, &r.Title, &r.Question, &r.PhotoURL, &r.MultiSelect, &r.Status, &endsAt, &createdAt, &closedAt, &r.AnnouncementSent, &r.AnnouncementPayload, &r.AnnouncementSentChunks,
		&r.DurationSeconds, &r.TeamResultsJSON, &notificationUsers, &r.NotificationSentChunks, &r.NotificationPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTriviaRoundNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query trivia round: %w", err)
	}
	if err := json.Unmarshal([]byte(notificationUsers), &r.NotificationUserIDs); err != nil {
		return nil, fmt.Errorf("decode trivia notification players: %w", err)
	}

	if gameID.Valid {
		v := gameID.Int64
		r.GameID = &v
	}
	if endsAt.Valid {
		t := time.Unix(endsAt.Int64, 0).UTC()
		r.EndsAt = &t
	}
	if closedAt.Valid {
		t := time.Unix(closedAt.Int64, 0).UTC()
		r.ClosedAt = &t
	}
	r.CreatedAt = time.Unix(createdAt, 0).UTC()

	rows, err := db.conn.Query(`
		SELECT id, round_id, position, label, emoji, image_url, is_correct
		FROM trivia_options
		WHERE round_id = ?
		ORDER BY position ASC, id ASC
	`, roundID)
	if err != nil {
		return nil, fmt.Errorf("query trivia options: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var opt TriviaOption
		if err := rows.Scan(&opt.ID, &opt.RoundID, &opt.Position, &opt.Label, &opt.Emoji, &opt.ImageURL, &opt.IsCorrect); err != nil {
			return nil, fmt.Errorf("scan trivia option: %w", err)
		}
		r.Options = append(r.Options, opt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &r, nil
}

// RecordTriviaVote locks in a user's vote for an open round.
// Returns total voter count after recording, or ErrTriviaRoundClosed / ErrTriviaAlreadyVoted.
func (db *DB) RecordTriviaVote(roundID int64, userID string, optionIDs []int64, isCorrect bool) (int, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin trivia vote tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	var gameID sql.NullInt64
	err = tx.QueryRow(`SELECT status, game_id FROM trivia_rounds WHERE id = ?`, roundID).Scan(&status, &gameID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrTriviaRoundNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("check trivia round status: %w", err)
	}
	if status != TriviaRoundStatusOpen {
		return 0, ErrTriviaRoundClosed
	}
	if gameID.Valid {
		var gameStatus string
		var teamMode, enrollmentClosed bool
		if err := tx.QueryRow(`SELECT status, team_mode, enrollment_closed FROM trivia_games WHERE id = ?`, gameID.Int64).
			Scan(&gameStatus, &teamMode, &enrollmentClosed); err != nil {
			return 0, err
		}
		if gameStatus != TriviaGameStatusActive {
			return 0, ErrTriviaGameEnded
		}
		if teamMode {
			var count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM trivia_team_members WHERE game_id = ? AND user_id = ?`, gameID.Int64, userID).Scan(&count); err != nil {
				return 0, err
			}
			if count == 0 {
				if enrollmentClosed {
					return 0, ErrTriviaEnrollmentClosed
				}
				return 0, ErrTriviaNotOnTeam
			}
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO trivia_game_players (game_id, user_id, joined_at) VALUES (?, ?, ?)`, gameID.Int64, userID, time.Now().UTC().Unix()); err != nil {
			return 0, fmt.Errorf("enroll trivia voter: %w", err)
		}
	}

	var existing int
	err = tx.QueryRow(`SELECT COUNT(1) FROM trivia_votes WHERE round_id = ? AND user_id = ?`, roundID, userID).Scan(&existing)
	if err != nil {
		return 0, fmt.Errorf("check existing trivia vote: %w", err)
	}
	if existing > 0 {
		return 0, ErrTriviaAlreadyVoted
	}

	sortedIDs := slices.Clone(optionIDs)
	slices.Sort(sortedIDs)
	raw, err := json.Marshal(sortedIDs)
	if err != nil {
		return 0, fmt.Errorf("marshal vote option ids: %w", err)
	}

	_, err = tx.Exec(`
		INSERT INTO trivia_votes (round_id, user_id, option_ids_json, is_correct, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, roundID, userID, string(raw), isCorrect, time.Now().UTC().Unix())
	if err != nil {
		return 0, fmt.Errorf("insert trivia vote: %w", err)
	}

	var total int
	if err := tx.QueryRow(`SELECT COUNT(1) FROM trivia_votes WHERE round_id = ?`, roundID).Scan(&total); err != nil {
		return 0, fmt.Errorf("count trivia voters: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit trivia vote: %w", err)
	}
	return total, nil
}

// CountTriviaVoters returns how many unique users have voted in a round.
func (db *DB) CountTriviaVoters(roundID int64) (int, error) {
	var total int
	err := db.conn.QueryRow(`SELECT COUNT(1) FROM trivia_votes WHERE round_id = ?`, roundID).Scan(&total)
	return total, err
}

// GetTriviaRoundResults returns the current vote breakdown for a round (open or closed).
func (db *DB) GetTriviaRoundResults(roundID int64) (*TriviaRoundResults, error) {
	round, err := db.GetTriviaRound(roundID)
	if err != nil {
		return nil, err
	}

	counts := make(map[int64]int)
	voters := make(map[int64][]string)
	var correctUsers []string
	totalVoters := 0

	rows, err := db.conn.Query(`
		SELECT user_id, option_ids_json, is_correct
		FROM trivia_votes
		WHERE round_id = ?
		ORDER BY created_at ASC, id ASC
	`, roundID)
	if err != nil {
		return nil, fmt.Errorf("query trivia votes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var userID, rawIDs string
		var isCorrect bool
		if err := rows.Scan(&userID, &rawIDs, &isCorrect); err != nil {
			return nil, fmt.Errorf("scan trivia vote: %w", err)
		}
		totalVoters++
		var optIDs []int64
		if err := json.Unmarshal([]byte(rawIDs), &optIDs); err != nil {
			return nil, fmt.Errorf("decode trivia vote: %w", err)
		}
		for _, oid := range optIDs {
			counts[oid]++
			voters[oid] = append(voters[oid], userID)
		}
		if isCorrect {
			correctUsers = append(correctUsers, userID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := &TriviaRoundResults{
		Round:            round,
		TotalVoters:      totalVoters,
		OptionVoteCounts: counts,
		OptionVoters:     voters,
		CorrectUserIDs:   correctUsers,
		TeamPointsAdded:  make(map[int64]int),
	}
	if round.TeamResultsJSON != "" {
		if err := json.Unmarshal([]byte(round.TeamResultsJSON), &out.TeamResults); err != nil {
			return nil, fmt.Errorf("decode trivia team results: %w", err)
		}
		for _, team := range out.TeamResults {
			if team.IsCorrect {
				out.TeamPointsAdded[team.TeamID] = 1
			}
		}
	} else if round.TeamMode && round.GameID != nil && round.Status == TriviaRoundStatusOpen {
		teams, err := db.GetTriviaTeams(*round.GameID)
		if err != nil {
			return nil, err
		}
		voted := make(map[string]bool)
		for _, ids := range voters {
			for _, id := range ids {
				voted[id] = true
			}
		}
		for _, team := range teams {
			result := TriviaTeamResult{TeamID: team.ID, Name: team.Name, Emoji: team.Emoji, MemberCount: len(team.MemberIDs)}
			for _, id := range team.MemberIDs {
				if voted[id] {
					result.VoterCount++
				}
			}
			out.TeamResults = append(out.TeamResults, result)
		}
	}
	return out, nil
}

// CloseTriviaRound atomically transitions an open round to closed, tallies final results,
// and awards team points if the round belongs to an active team game.
// Returns ErrTriviaRoundClosed if the round was already closed.
func (db *DB) CloseTriviaRound(roundID int64, now time.Time) (*TriviaRoundResults, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin close trivia round tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`
		UPDATE trivia_rounds
		SET status = ?, closed_at = ?, pin_pending = 1
		WHERE id = ? AND status = ?
	`, TriviaRoundStatusClosed, now.Unix(), roundID, TriviaRoundStatusOpen)
	if err != nil {
		return nil, fmt.Errorf("close trivia round: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		// Distinguish not-found vs already-closed.
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM trivia_rounds WHERE id = ?`, roundID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, ErrTriviaRoundNotFound
		}
		return nil, ErrTriviaRoundClosed
	}

	var gameID sql.NullInt64
	if err := tx.QueryRow(`SELECT game_id FROM trivia_rounds WHERE id = ?`, roundID).Scan(&gameID); err != nil {
		return nil, fmt.Errorf("read round game_id: %w", err)
	}

	counts := make(map[int64]int)
	voters := make(map[int64][]string)
	var correctUsers []string
	totalVoters := 0
	votesByUser := make(map[string]TriviaVote)

	vrows, err := tx.Query(`
		SELECT user_id, option_ids_json, is_correct
		FROM trivia_votes
		WHERE round_id = ?
		ORDER BY created_at ASC, id ASC
	`, roundID)
	if err != nil {
		return nil, fmt.Errorf("query trivia votes: %w", err)
	}
	for vrows.Next() {
		var userID, rawIDs string
		var isCorrect bool
		if err := vrows.Scan(&userID, &rawIDs, &isCorrect); err != nil {
			_ = vrows.Close()
			return nil, fmt.Errorf("scan trivia vote: %w", err)
		}
		totalVoters++
		var optIDs []int64
		if err := json.Unmarshal([]byte(rawIDs), &optIDs); err != nil {
			_ = vrows.Close()
			return nil, fmt.Errorf("decode trivia vote: %w", err)
		}
		for _, oid := range optIDs {
			counts[oid]++
			voters[oid] = append(voters[oid], userID)
		}
		votesByUser[userID] = TriviaVote{OptionIDs: optIDs, IsCorrect: isCorrect}
		if isCorrect {
			correctUsers = append(correctUsers, userID)
		}
	}
	if err := vrows.Err(); err != nil {
		_ = vrows.Close()
		return nil, err
	}
	if err := vrows.Close(); err != nil {
		return nil, err
	}

	teamPointsAdded := make(map[int64]int)
	var teamResults []TriviaTeamResult
	if gameID.Valid {
		var gameStatus string
		var teamMode bool
		if err := tx.QueryRow(`SELECT status, team_mode FROM trivia_games WHERE id = ?`, gameID.Int64).Scan(&gameStatus, &teamMode); err != nil {
			return nil, err
		}
		if gameStatus == TriviaGameStatusActive && teamMode {
			teams, err := getTriviaTeamsTx(tx, gameID.Int64)
			if err != nil {
				return nil, err
			}
			for _, team := range teams {
				result := TriviaTeamResult{TeamID: team.ID, Name: team.Name, Emoji: team.Emoji, MemberCount: len(team.MemberIDs)}
				type answer struct {
					vote  TriviaVote
					count int
				}
				answers := make(map[string]*answer)
				for _, uid := range team.MemberIDs {
					vote, ok := votesByUser[uid]
					if !ok {
						continue
					}
					result.VoterCount++
					key, err := json.Marshal(vote.OptionIDs)
					if err != nil {
						return nil, err
					}
					if answers[string(key)] == nil {
						answers[string(key)] = &answer{vote: vote}
					}
					answers[string(key)].count++
				}
				var tied []TriviaVote
				most := 0
				for _, a := range answers {
					if a.count > most {
						most = a.count
						tied = nil
					}
					if a.count == most {
						tied = append(tied, a.vote)
					}
				}
				if len(tied) > 0 {
					chosen := tied[rand.IntN(len(tied))]
					result.OptionIDs = chosen.OptionIDs
					result.IsCorrect = chosen.IsCorrect
					result.Tied = len(tied) > 1
				}
				if result.IsCorrect {
					teamPointsAdded[team.ID] = 1
					if _, err := tx.Exec(`UPDATE trivia_teams SET score = score + 1 WHERE id = ?`, team.ID); err != nil {
						return nil, fmt.Errorf("update trivia team score: %w", err)
					}
				}
				teamResults = append(teamResults, result)
			}
			raw, err := json.Marshal(teamResults)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`UPDATE trivia_rounds SET team_results_json = ? WHERE id = ?`, string(raw), roundID); err != nil {
				return nil, err
			}
		} else if gameStatus == TriviaGameStatusActive {
			for _, uid := range correctUsers {
				if _, err := tx.Exec(`UPDATE trivia_game_players SET score = score + 1 WHERE game_id = ? AND user_id = ?`, gameID.Int64, uid); err != nil {
					return nil, fmt.Errorf("update trivia player score: %w", err)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit close trivia round: %w", err)
	}

	round, err := db.GetTriviaRound(roundID)
	if err != nil {
		return nil, err
	}

	return &TriviaRoundResults{
		Round:            round,
		TotalVoters:      totalVoters,
		OptionVoteCounts: counts,
		OptionVoters:     voters,
		CorrectUserIDs:   correctUsers,
		TeamPointsAdded:  teamPointsAdded,
		TeamResults:      teamResults,
	}, nil
}

// ListExpiredTriviaRoundIDs returns IDs of open rounds whose ends_at <= now.
func (db *DB) ListExpiredTriviaRoundIDs(now time.Time) ([]int64, error) {
	rows, err := db.conn.Query(`
		SELECT id
		FROM trivia_rounds
		WHERE status = ? AND ends_at IS NOT NULL AND ends_at <= ?
		ORDER BY ends_at ASC
	`, TriviaRoundStatusOpen, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// MarkTriviaRoundAnnouncementSent marks a closed round's Discord reveal delivery as complete.
func (db *DB) MarkTriviaRoundAnnouncementSent(roundID int64) error {
	_, err := db.conn.Exec(`UPDATE trivia_rounds SET announcement_sent = 1 WHERE id = ?`, roundID)
	return err
}

// SaveTriviaRoundAnnouncementProgress persists the serialized announcement chunks and
// how many chunks have been successfully delivered so retries resume without duplicates.
func (db *DB) SaveTriviaRoundAnnouncementProgress(roundID int64, payloadJSON string, sentChunks int, done bool) error {
	_, err := db.conn.Exec(`
		UPDATE trivia_rounds
		SET announcement_payload = ?, announcement_sent_chunks = ?, announcement_sent = ?
		WHERE id = ?
	`, payloadJSON, sentChunks, done, roundID)
	return err
}

// ListPendingAnnouncementTriviaRoundIDs returns IDs of closed rounds whose reveal
// announcement has not yet been confirmed delivered.
func (db *DB) ListPendingAnnouncementTriviaRoundIDs() ([]int64, error) {
	rows, err := db.conn.Query(`
		SELECT id
		FROM trivia_rounds
		WHERE status = ? AND announcement_sent = 0
		ORDER BY closed_at ASC, id ASC
	`, TriviaRoundStatusClosed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CreateTriviaGame starts a named game. An empty team list creates an individual game.
func (db *DB) CreateTriviaGame(guildID, channelID, creatorID, name string, teams []TriviaTeam) (*TriviaGame, []TriviaTeam, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil, ErrTriviaGameNameRequired
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, nil, fmt.Errorf("begin create trivia game tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	res, err := tx.Exec(`
		INSERT INTO trivia_games (guild_id, channel_id, creator_id, name, status, created_at, team_mode)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, guildID, channelID, creatorID, name, TriviaGameStatusActive, now.Unix(), len(teams) > 0)
	if err != nil {
		return nil, nil, fmt.Errorf("insert trivia game: %w", err)
	}
	gameID, err := res.LastInsertId()
	if err != nil {
		return nil, nil, err
	}

	outTeams := make([]TriviaTeam, 0, len(teams))
	for _, t := range teams {
		tres, err := tx.Exec(`
			INSERT INTO trivia_teams (game_id, name, emoji, score, created_at)
			VALUES (?, ?, ?, 0, ?)
		`, gameID, t.Name, t.Emoji, now.Unix())
		if err != nil {
			return nil, nil, fmt.Errorf("insert trivia team %q: %w", t.Name, err)
		}
		tid, err := tres.LastInsertId()
		if err != nil {
			return nil, nil, err
		}
		t.ID = tid
		t.GameID = gameID
		t.Score = 0
		outTeams = append(outTeams, t)
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit create trivia game: %w", err)
	}

	return &TriviaGame{
		ID:        gameID,
		GuildID:   guildID,
		ChannelID: channelID,
		CreatorID: creatorID,
		Name:      name,
		TeamMode:  len(teams) > 0,
		Status:    TriviaGameStatusActive,
		CreatedAt: now,
	}, outTeams, nil
}

// SetTriviaGameLobbyMessageID records the Discord message ID of the team lobby.
func (db *DB) SetTriviaGameLobbyMessageID(gameID int64, messageID string) error {
	_, err := db.conn.Exec(`UPDATE trivia_games SET lobby_message_id = ?, pin_pending = 1 WHERE id = ?`, messageID, gameID)
	return err
}

// GetActiveTriviaGameByCreator returns the newest active game hosted by creatorID, or nil.
func (db *DB) GetActiveTriviaGameByCreator(channelID, creatorID string) (*TriviaGame, error) {
	var g TriviaGame
	var createdAt int64
	var endedAt sql.NullInt64
	err := db.conn.QueryRow(`
		SELECT id, guild_id, channel_id, creator_id, name, lobby_message_id, team_mode, enrollment_closed, status, created_at, ended_at
		FROM trivia_games
		WHERE channel_id = ? AND creator_id = ? AND status = ?
		ORDER BY id DESC
		LIMIT 1
	`, channelID, creatorID, TriviaGameStatusActive).Scan(&g.ID, &g.GuildID, &g.ChannelID, &g.CreatorID, &g.Name, &g.LobbyMessageID, &g.TeamMode, &g.EnrollmentClosed, &g.Status, &createdAt, &endedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.CreatedAt = time.Unix(createdAt, 0).UTC()
	if endedAt.Valid {
		t := time.Unix(endedAt.Int64, 0).UTC()
		g.EndedAt = &t
	}
	return &g, nil
}

// ListActiveTriviaGamesByCreator returns the host's active games in a channel, newest first.
func (db *DB) ListActiveTriviaGamesByCreator(channelID, creatorID string) ([]TriviaGame, error) {
	rows, err := db.conn.Query(`
		SELECT id, guild_id, channel_id, creator_id, name, lobby_message_id, team_mode, enrollment_closed, status, created_at, ended_at
		FROM trivia_games
		WHERE channel_id = ? AND creator_id = ? AND status = ?
		ORDER BY id DESC
	`, channelID, creatorID, TriviaGameStatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var games []TriviaGame
	for rows.Next() {
		var g TriviaGame
		var createdAt int64
		var endedAt sql.NullInt64
		if err := rows.Scan(&g.ID, &g.GuildID, &g.ChannelID, &g.CreatorID, &g.Name, &g.LobbyMessageID, &g.TeamMode, &g.EnrollmentClosed, &g.Status, &createdAt, &endedAt); err != nil {
			return nil, err
		}
		g.CreatedAt = time.Unix(createdAt, 0).UTC()
		if endedAt.Valid {
			t := time.Unix(endedAt.Int64, 0).UTC()
			g.EndedAt = &t
		}
		games = append(games, g)
	}
	return games, rows.Err()
}

// ListActiveTriviaGamesByChannel returns all active games in a channel, newest first.
func (db *DB) ListActiveTriviaGamesByChannel(channelID string) ([]TriviaGame, error) {
	rows, err := db.conn.Query(`
		SELECT id, guild_id, channel_id, creator_id, name, lobby_message_id, team_mode, enrollment_closed, status, created_at, ended_at
		FROM trivia_games
		WHERE channel_id = ? AND status = ?
		ORDER BY id DESC
	`, channelID, TriviaGameStatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var games []TriviaGame
	for rows.Next() {
		var g TriviaGame
		var createdAt int64
		var endedAt sql.NullInt64
		if err := rows.Scan(&g.ID, &g.GuildID, &g.ChannelID, &g.CreatorID, &g.Name, &g.LobbyMessageID, &g.TeamMode, &g.EnrollmentClosed, &g.Status, &createdAt, &endedAt); err != nil {
			return nil, err
		}
		g.CreatedAt = time.Unix(createdAt, 0).UTC()
		if endedAt.Valid {
			t := time.Unix(endedAt.Int64, 0).UTC()
			g.EndedAt = &t
		}
		games = append(games, g)
	}
	return games, rows.Err()
}

// GetTriviaGame loads a trivia game by ID.
func (db *DB) GetTriviaGame(gameID int64) (*TriviaGame, error) {
	var g TriviaGame
	var createdAt int64
	var endedAt sql.NullInt64
	err := db.conn.QueryRow(`
		SELECT id, guild_id, channel_id, creator_id, name, lobby_message_id, team_mode, enrollment_closed, status, created_at, ended_at, final_standings_json, ended_announcement_sent, ended_announcement_sent_chunks
		FROM trivia_games
		WHERE id = ?
	`, gameID).Scan(&g.ID, &g.GuildID, &g.ChannelID, &g.CreatorID, &g.Name, &g.LobbyMessageID, &g.TeamMode, &g.EnrollmentClosed, &g.Status, &createdAt, &endedAt, &g.FinalStandingsJSON, &g.EndedAnnouncementSent, &g.EndedAnnouncementSentChunks)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTriviaGameNotFound
	}
	if err != nil {
		return nil, err
	}
	g.CreatedAt = time.Unix(createdAt, 0).UTC()
	if endedAt.Valid {
		t := time.Unix(endedAt.Int64, 0).UTC()
		g.EndedAt = &t
	}
	return &g, nil
}

// MarkTriviaGameEndedAnnouncementSent marks an ended team game's final standings delivery as complete.
func (db *DB) MarkTriviaGameEndedAnnouncementSent(gameID int64) error {
	_, err := db.conn.Exec(`UPDATE trivia_games SET ended_announcement_sent = 1 WHERE id = ?`, gameID)
	return err
}

// ListPendingEndedTriviaGameIDs returns IDs of ended team games whose final standings
// announcement has not yet been confirmed delivered.
func (db *DB) ListPendingEndedTriviaGameIDs() ([]int64, error) {
	rows, err := db.conn.Query(`
		SELECT id
		FROM trivia_games
		WHERE status = ? AND ended_announcement_sent = 0
		ORDER BY ended_at ASC, id ASC
	`, TriviaGameStatusEnded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ParseFinalStandings decodes a persisted final_standings_json snapshot.
func ParseFinalStandings(raw string) ([]TriviaTeam, error) {
	if raw == "" {
		return nil, nil
	}
	var teams []TriviaTeam
	if err := json.Unmarshal([]byte(raw), &teams); err != nil {
		return nil, err
	}
	return teams, nil
}

// GetTriviaTeams returns all teams and their member IDs for a game, ordered by ID.
func (db *DB) GetTriviaTeams(gameID int64) ([]TriviaTeam, error) {
	rows, err := db.conn.Query(`
		SELECT id, game_id, name, emoji, score
		FROM trivia_teams
		WHERE game_id = ?
		ORDER BY id ASC
	`, gameID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var teams []TriviaTeam
	byID := make(map[int64]int)
	for rows.Next() {
		var t TriviaTeam
		if err := rows.Scan(&t.ID, &t.GameID, &t.Name, &t.Emoji, &t.Score); err != nil {
			return nil, err
		}
		byID[t.ID] = len(teams)
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	mrows, err := db.conn.Query(`
		SELECT team_id, user_id
		FROM trivia_team_members
		WHERE game_id = ?
		ORDER BY joined_at ASC
	`, gameID)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()

	for mrows.Next() {
		var teamID int64
		var userID string
		if err := mrows.Scan(&teamID, &userID); err != nil {
			return nil, err
		}
		if idx, ok := byID[teamID]; ok {
			teams[idx].MemberIDs = append(teams[idx].MemberIDs, userID)
		}
	}
	return teams, mrows.Err()
}

func getTriviaTeamsTx(tx *sql.Tx, gameID int64) ([]TriviaTeam, error) {
	rows, err := tx.Query(`
		SELECT id, game_id, name, emoji, score
		FROM trivia_teams
		WHERE game_id = ?
		ORDER BY id ASC
	`, gameID)
	if err != nil {
		return nil, err
	}

	var teams []TriviaTeam
	byID := make(map[int64]int)
	for rows.Next() {
		var t TriviaTeam
		if err := rows.Scan(&t.ID, &t.GameID, &t.Name, &t.Emoji, &t.Score); err != nil {
			_ = rows.Close()
			return nil, err
		}
		byID[t.ID] = len(teams)
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	mrows, err := tx.Query(`
		SELECT team_id, user_id
		FROM trivia_team_members
		WHERE game_id = ?
		ORDER BY joined_at ASC
	`, gameID)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()

	for mrows.Next() {
		var teamID int64
		var userID string
		if err := mrows.Scan(&teamID, &userID); err != nil {
			return nil, err
		}
		if idx, ok := byID[teamID]; ok {
			teams[idx].MemberIDs = append(teams[idx].MemberIDs, userID)
		}
	}
	return teams, mrows.Err()
}

// JoinTriviaTeam assigns (or moves) a user to a team in an active trivia game atomically.
func (db *DB) JoinTriviaTeam(gameID, teamID int64, userID string) error {
	return db.assignTriviaTeam(gameID, teamID, userID, false)
}

// MoveTriviaTeamMember lets the host override enrollment and team size limits.
func (db *DB) MoveTriviaTeamMember(gameID, teamID int64, userID string) error {
	return db.assignTriviaTeam(gameID, teamID, userID, true)
}

func (db *DB) assignTriviaTeam(gameID, teamID int64, userID string, hostOverride bool) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("begin join trivia team tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	var closed bool
	err = tx.QueryRow(`SELECT status, enrollment_closed FROM trivia_games WHERE id = ?`, gameID).Scan(&status, &closed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTriviaGameNotFound
	}
	if err != nil {
		return err
	}
	if status != TriviaGameStatusActive {
		return ErrTriviaGameEnded
	}
	if closed && !hostOverride {
		return ErrTriviaEnrollmentClosed
	}
	teams, err := getTriviaTeamsTx(tx, gameID)
	if err != nil {
		return err
	}
	var selected *TriviaTeam
	minOthers := int(^uint(0) >> 1)
	for idx := range teams {
		t := &teams[idx]
		if t.ID == teamID {
			selected = t
			continue
		}
		size := len(t.MemberIDs)
		if slices.Contains(t.MemberIDs, userID) {
			size--
		}
		minOthers = min(minOthers, size)
	}
	if selected == nil {
		return ErrTriviaTeamNotFound
	}
	if !hostOverride && !slices.Contains(selected.MemberIDs, userID) && len(selected.MemberIDs)-minOthers >= 2 {
		return ErrTriviaTeamFull
	}

	if _, err := tx.Exec(`
		INSERT INTO trivia_team_members (game_id, team_id, user_id, joined_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(game_id, user_id) DO UPDATE SET team_id = excluded.team_id, joined_at = excluded.joined_at
	`, gameID, teamID, userID, time.Now().UTC().Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO trivia_game_players (game_id, user_id, joined_at) VALUES (?, ?, ?)`, gameID, userID, time.Now().UTC().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// EndTriviaGame snapshots final team scores, clears teams, and cancels queued
// questions atomically. Individual player scores remain available after ending.
func (db *DB) EndTriviaGame(gameID int64, now time.Time) ([]TriviaTeam, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin end trivia game tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var open int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM trivia_rounds WHERE game_id = ? AND status = ?`, gameID, TriviaRoundStatusOpen).Scan(&open); err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, ErrTriviaGameHasOpenRound
	}
	res, err := tx.Exec(`
		UPDATE trivia_games
		SET status = ?, ended_at = ?, pin_pending = 1
		WHERE id = ? AND status = ?
	`, TriviaGameStatusEnded, now.Unix(), gameID, TriviaGameStatusActive)
	if err != nil {
		return nil, fmt.Errorf("end trivia game: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM trivia_games WHERE id = ?`, gameID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, ErrTriviaGameNotFound
		}
		return nil, ErrTriviaGameEnded
	}

	teams, err := getTriviaTeamsTx(tx, gameID)
	if err != nil {
		return nil, fmt.Errorf("snapshot trivia teams: %w", err)
	}

	standingsBytes, err := json.Marshal(teams)
	if err != nil {
		return nil, fmt.Errorf("marshal final trivia standings: %w", err)
	}
	if _, err := tx.Exec(`
		UPDATE trivia_games
		SET final_standings_json = ?, ended_announcement_sent = 0, ended_announcement_sent_chunks = 0
		WHERE id = ?
	`, string(standingsBytes), gameID); err != nil {
		return nil, fmt.Errorf("persist final trivia standings: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM trivia_team_members WHERE game_id = ?`, gameID); err != nil {
		return nil, fmt.Errorf("clear trivia team members: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM trivia_teams WHERE game_id = ?`, gameID); err != nil {
		return nil, fmt.Errorf("clear trivia teams: %w", err)
	}
	if _, err := tx.Exec(`UPDATE trivia_rounds SET status = ? WHERE game_id = ? AND status IN (?, ?, ?)`,
		TriviaRoundStatusCancelled, gameID, TriviaRoundStatusQueued, TriviaRoundStatusPosting, TriviaRoundStatusFailed); err != nil {
		return nil, fmt.Errorf("cancel queued trivia questions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit end trivia game: %w", err)
	}
	return teams, nil
}
