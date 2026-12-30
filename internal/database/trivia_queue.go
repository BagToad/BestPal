package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func (db *DB) RenameTriviaGame(gameID int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrTriviaGameNameRequired
	}
	res, err := db.conn.Exec(`UPDATE trivia_games SET name = ? WHERE id = ? AND status = ?`, name, gameID, TriviaGameStatusActive)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrTriviaGameEnded
	}
	return err
}

func (db *DB) CloseTriviaEnrollment(gameID int64) error {
	res, err := db.conn.Exec(`UPDATE trivia_games SET enrollment_closed = 1 WHERE id = ? AND status = ? AND team_mode = 1`, gameID, TriviaGameStatusActive)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrTriviaGameEnded
	}
	return err
}

func (db *DB) JoinTriviaGame(gameID int64, userID string) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	var teamMode bool
	if err := tx.QueryRow(`SELECT status, team_mode FROM trivia_games WHERE id = ?`, gameID).Scan(&status, &teamMode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTriviaGameNotFound
		}
		return err
	}
	if status != TriviaGameStatusActive {
		return ErrTriviaGameEnded
	}
	if teamMode {
		return ErrTriviaNotOnTeam
	}
	if err := joinTriviaGamePlayerTx(tx, gameID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func joinTriviaGamePlayerTx(tx *sql.Tx, gameID int64, userID string) error {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM trivia_game_players WHERE game_id = ? AND user_id = ?)`, gameID, userID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM trivia_game_players WHERE game_id = ?`, gameID).Scan(&count); err != nil {
		return err
	}
	if count >= MaxTriviaPlayers {
		return ErrTriviaGameFull
	}
	_, err := tx.Exec(`INSERT INTO trivia_game_players (game_id, user_id, joined_at) VALUES (?, ?, ?)`, gameID, userID, time.Now().UTC().Unix())
	return err
}

func (db *DB) GetTriviaPlayers(gameID int64) ([]TriviaPlayer, error) {
	rows, err := db.conn.Query(`SELECT user_id, score FROM trivia_game_players WHERE game_id = ? ORDER BY score DESC, user_id ASC`, gameID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var players []TriviaPlayer
	for rows.Next() {
		var player TriviaPlayer
		if err := rows.Scan(&player.UserID, &player.Score); err != nil {
			return nil, err
		}
		players = append(players, player)
	}
	return players, rows.Err()
}

// ClaimNextTriviaRound leaves a durable posting record until Discord confirms the
// message. A queued question's timer does not run while it waits.
func (db *DB) ClaimNextTriviaRound(gameID int64) (*TriviaRound, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	if err := tx.QueryRow(`SELECT status FROM trivia_games WHERE id = ?`, gameID).Scan(&status); err != nil {
		return nil, err
	}
	if status != TriviaGameStatusActive {
		return nil, ErrTriviaGameEnded
	}
	var blocking int
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM trivia_rounds
		WHERE game_id = ? AND (status IN (?, ?) OR (status = ? AND announcement_sent = 0))
	`, gameID, TriviaRoundStatusOpen, TriviaRoundStatusFailed, TriviaRoundStatusClosed).Scan(&blocking); err != nil {
		return nil, err
	}
	if blocking > 0 {
		return nil, nil
	}

	var id int64
	var roundStatus string
	err = tx.QueryRow(`
		SELECT id, status FROM trivia_rounds
		WHERE game_id = ? AND status IN (?, ?)
		ORDER BY id LIMIT 1
	`, gameID, TriviaRoundStatusPosting, TriviaRoundStatusQueued).Scan(&id, &roundStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if roundStatus == TriviaRoundStatusQueued {
		rows, err := tx.Query(`SELECT user_id FROM trivia_game_players WHERE game_id = ? ORDER BY user_id`, gameID)
		if err != nil {
			return nil, err
		}
		users := []string{}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			users = append(users, uid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(users)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE trivia_rounds SET status = ?, notification_user_ids = ? WHERE id = ?`, TriviaRoundStatusPosting, string(raw), id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return db.GetTriviaRound(id)
}

func (db *DB) PublishTriviaRound(roundID int64, messageID string, postedAt time.Time) (*TriviaRound, error) {
	res, err := db.conn.Exec(`
		UPDATE trivia_rounds
		SET message_id = ?, status = ?, pin_pending = 1,
		    ends_at = CASE WHEN duration_seconds > 0 THEN ? + duration_seconds ELSE NULL END
		WHERE id = ? AND status = ?
	`, messageID, TriviaRoundStatusOpen, postedAt.Unix(), roundID, TriviaRoundStatusPosting)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrTriviaRoundClosed
	}
	return db.GetTriviaRound(roundID)
}

func (db *DB) triviaIDs(query string, args ...any) ([]int64, error) {
	rows, err := db.conn.Query(query, args...)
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

func (db *DB) ListOpenTriviaRoundIDs(gameID int64) ([]int64, error) {
	return db.triviaIDs(`SELECT id FROM trivia_rounds WHERE game_id = ? AND status = ? ORDER BY id`, gameID, TriviaRoundStatusOpen)
}

func (db *DB) ListPostedOpenTriviaRoundIDs() ([]int64, error) {
	return db.triviaIDs(`SELECT id FROM trivia_rounds WHERE status = ? AND message_id <> '' ORDER BY id`, TriviaRoundStatusOpen)
}

func (db *DB) ListReadyTriviaGameIDs() ([]int64, error) {
	return db.triviaIDs(`
		SELECT g.id FROM trivia_games g
		WHERE g.status = ? AND EXISTS (
			SELECT 1 FROM trivia_rounds r WHERE r.game_id = g.id AND r.status IN (?, ?)
		) AND NOT EXISTS (
			SELECT 1 FROM trivia_rounds r WHERE r.game_id = g.id AND
			(r.status IN (?, ?) OR (r.status = ? AND r.announcement_sent = 0))
		) ORDER BY g.id
	`, TriviaGameStatusActive, TriviaRoundStatusQueued, TriviaRoundStatusPosting, TriviaRoundStatusOpen, TriviaRoundStatusFailed, TriviaRoundStatusClosed)
}

func (db *DB) GetFailedTriviaRound(gameID int64) (*TriviaRound, error) {
	var id int64
	err := db.conn.QueryRow(`SELECT id FROM trivia_rounds WHERE game_id = ? AND status = ? ORDER BY id LIMIT 1`, gameID, TriviaRoundStatusFailed).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return db.GetTriviaRound(id)
}

func (db *DB) MarkTriviaRoundFailed(roundID int64) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.Exec(`UPDATE trivia_rounds SET status = ?, ends_at = NULL WHERE id = ? AND status = ? AND message_id = ''`,
		TriviaRoundStatusFailed, roundID, TriviaRoundStatusPosting)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTriviaRoundClosed
	}
	if _, err := tx.Exec(`UPDATE trivia_games SET pin_pending = 1 WHERE id = (SELECT game_id FROM trivia_rounds WHERE id = ?)`, roundID); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateQueuedTriviaRound edits an unposted question without changing its queue position.
func (db *DB) UpdateQueuedTriviaRound(round *TriviaRound, options []TriviaOption) (*TriviaRound, error) {
	if round.GameID == nil {
		return nil, ErrTriviaGameNotFound
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var status, gameStatus, name, guildID, channelID, creatorID string
	var gameID int64
	err = tx.QueryRow(`
		SELECT r.status, r.game_id, g.status, g.name, r.guild_id, r.channel_id, r.creator_id
		FROM trivia_rounds r JOIN trivia_games g ON g.id = r.game_id WHERE r.id = ?
	`, round.ID).Scan(&status, &gameID, &gameStatus, &name, &guildID, &channelID, &creatorID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTriviaRoundNotFound
	}
	if err != nil {
		return nil, err
	}
	if gameID != *round.GameID || guildID != round.GuildID || channelID != round.ChannelID || creatorID != round.CreatorID {
		return nil, ErrTriviaGameNotFound
	}
	if gameStatus != TriviaGameStatusActive {
		return nil, ErrTriviaGameEnded
	}
	if strings.TrimSpace(name) == "" {
		return nil, ErrTriviaGameNameRequired
	}
	if status != TriviaRoundStatusQueued && status != TriviaRoundStatusFailed {
		return nil, ErrTriviaRoundClosed
	}
	if _, err := tx.Exec(`
		UPDATE trivia_rounds SET status = ?, question = ?, photo_url = ?, multi_select = ?, duration_seconds = ?,
		    notification_user_ids = '[]', notification_payload = '', notification_sent_chunks = 0
		WHERE id = ?
	`, TriviaRoundStatusQueued, round.Question, round.PhotoURL, round.MultiSelect, round.DurationSeconds, round.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM trivia_options WHERE round_id = ?`, round.ID); err != nil {
		return nil, err
	}
	if _, err := insertTriviaOptions(tx, round.ID, options); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE trivia_games SET pin_pending = 1 WHERE id = ?`, gameID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return db.GetTriviaRound(round.ID)
}

func (db *DB) CancelQueuedTriviaRound(gameID, roundID int64) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.Exec(`UPDATE trivia_rounds SET status = ? WHERE id = ? AND game_id = ? AND status IN (?, ?)`,
		TriviaRoundStatusCancelled, roundID, gameID, TriviaRoundStatusQueued, TriviaRoundStatusFailed)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTriviaRoundClosed
	}
	if _, err := tx.Exec(`UPDATE trivia_games SET pin_pending = 1 WHERE id = ?`, gameID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListQueuedTriviaRounds returns editable questions without loading their answer options.
func (db *DB) ListQueuedTriviaRounds(gameID int64) ([]TriviaRound, error) {
	rows, err := db.conn.Query(`
		SELECT id, question, status, duration_seconds FROM trivia_rounds
		WHERE game_id = ? AND status IN (?, ?) ORDER BY id
	`, gameID, TriviaRoundStatusQueued, TriviaRoundStatusFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rounds []TriviaRound
	for rows.Next() {
		var round TriviaRound
		if err := rows.Scan(&round.ID, &round.Question, &round.Status, &round.DurationSeconds); err != nil {
			return nil, err
		}
		rounds = append(rounds, round)
	}
	return rounds, rows.Err()
}

func (db *DB) ListPendingTriviaRoundDeliveryIDs() ([]int64, error) {
	return db.triviaIDs(`
		SELECT id FROM trivia_rounds
		WHERE status = ? AND message_id <> '' AND notification_sent_chunks >= 0
		ORDER BY id
	`, TriviaRoundStatusOpen)
}

// The legacy notification counter also tracks completion of the question's initial update.
func (db *DB) MarkTriviaRoundDeliveryComplete(roundID int64) error {
	_, err := db.conn.Exec(`UPDATE trivia_rounds SET notification_sent_chunks = -1 WHERE id = ?`, roundID)
	return err
}

func (db *DB) SaveTriviaGameEndProgress(gameID int64, sentChunks int) error {
	_, err := db.conn.Exec(`UPDATE trivia_games SET ended_announcement_sent_chunks = MAX(ended_announcement_sent_chunks, ?) WHERE id = ?`, sentChunks, gameID)
	return err
}

type TriviaPin struct {
	RoundID   int64
	GameID    int64
	ChannelID string
	MessageID string
	Status    string
	Pin       bool
}

func (db *DB) ListPendingTriviaPins() ([]TriviaPin, error) {
	rows, err := db.conn.Query(`
		SELECT 0, id, channel_id, lobby_message_id, status, status = 'active'
		FROM trivia_games WHERE pin_pending = 1 AND lobby_message_id <> ''
		UNION ALL
		SELECT id, COALESCE(game_id, 0), channel_id, message_id, status, status = 'open'
		FROM trivia_rounds WHERE pin_pending = 1 AND message_id <> ''
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pins []TriviaPin
	for rows.Next() {
		var pin TriviaPin
		if err := rows.Scan(&pin.RoundID, &pin.GameID, &pin.ChannelID, &pin.MessageID, &pin.Status, &pin.Pin); err != nil {
			return nil, err
		}
		pins = append(pins, pin)
	}
	return pins, rows.Err()
}

func (db *DB) CompleteTriviaPin(pin TriviaPin) error {
	if pin.RoundID == 0 {
		_, err := db.conn.Exec(`UPDATE trivia_games SET pin_pending = 0 WHERE id = ? AND lobby_message_id = ? AND status = ?`, pin.GameID, pin.MessageID, pin.Status)
		return err
	}
	_, err := db.conn.Exec(`UPDATE trivia_rounds SET pin_pending = 0 WHERE id = ? AND message_id = ? AND status = ?`, pin.RoundID, pin.MessageID, pin.Status)
	return err
}

// RetireMissingTriviaMessage forgets only the missing target. Votes and scores are retained.
func (db *DB) RetireMissingTriviaMessage(pin TriviaPin, now time.Time) (bool, error) {
	var result sql.Result
	var err error
	if pin.RoundID == 0 {
		result, err = db.conn.Exec(`
			UPDATE trivia_games SET lobby_message_id = '', pin_pending = 0
			WHERE id = ? AND lobby_message_id = ?
		`, pin.GameID, pin.MessageID)
	} else {
		result, err = db.conn.Exec(`
			UPDATE trivia_rounds SET message_id = '', pin_pending = 0, notification_sent_chunks = -1,
			    status = CASE WHEN status = ? THEN ? ELSE status END,
			    closed_at = CASE WHEN status = ? THEN ? ELSE closed_at END
			WHERE id = ? AND message_id = ?
		`, TriviaRoundStatusOpen, TriviaRoundStatusCancelled, TriviaRoundStatusOpen, now.Unix(), pin.RoundID, pin.MessageID)
	}
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}
