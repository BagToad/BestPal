package database

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const giftSchema = `
CREATE TABLE IF NOT EXISTS thing_gifts (
    id TEXT PRIMARY KEY,
    guild_id TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    message_id TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL,
    recipient TEXT NOT NULL,
    name TEXT NOT NULL,
    name_key TEXT NOT NULL,
    quantity INTEGER NOT NULL CHECK (quantity > 0),
    expires INTEGER NOT NULL,
    status TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_open_gift ON thing_gifts(guild_id, sender) WHERE status='open';
`

type Gift struct {
	ID, GuildID, ChannelID, MessageID string
	Sender, Recipient, Name, Status   string
	Count, Expires                    int64
}

var (
	ErrGiftClosed   = errors.New("that gift is no longer available")
	ErrGiftPending  = errors.New("withdraw your open offer before posting another")
	ErrGiftHoldings = errors.New("you no longer have enough of that thing")
	ErrGiftActor    = errors.New("you cannot do that with this offer")
)

const giftColumns = `id,guild_id,channel_id,message_id,sender,recipient,name,quantity,expires,status`

func scanGift(row interface{ Scan(...any) error }) (g Gift, err error) {
	err = row.Scan(&g.ID, &g.GuildID, &g.ChannelID, &g.MessageID, &g.Sender, &g.Recipient, &g.Name, &g.Count, &g.Expires, &g.Status)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrGiftClosed
	}
	return
}

func (db *DB) Gift(guild, id string) (Gift, error) {
	return scanGift(db.conn.QueryRow(`SELECT `+giftColumns+` FROM thing_gifts WHERE guild_id=? AND id=?`, guild, id))
}

func (db *DB) DraftGift(g Gift, now time.Time) (Gift, error) {
	if g.ID == "" || g.GuildID == "" || g.ChannelID == "" || g.Sender == "" || g.Recipient == "" || g.Sender == g.Recipient || g.Count < 1 {
		return Gift{}, ErrGiftActor
	}
	key := scoreItemKey(g.Name)
	// Copy the spelling from the holding, not the sender's free text.
	res, err := db.conn.Exec(`INSERT INTO thing_gifts (id,guild_id,channel_id,sender,recipient,name,name_key,quantity,expires,status)
		SELECT ?,guild_id,?,user_id,?,name,name_key,?,?,'draft' FROM score_items
		WHERE guild_id=? AND user_id=? AND collection_key='' AND name_key=? AND count>=?`,
		g.ID, g.ChannelID, g.Recipient, g.Count, now.Add(10*time.Minute).Unix(), g.GuildID, g.Sender, key, g.Count)
	if err != nil {
		return Gift{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Gift{}, err
	} else if n == 0 {
		return Gift{}, ErrGiftHoldings
	}
	return db.Gift(g.GuildID, g.ID)
}

// ActOnGift serializes offers and transfers with grants, purchases and wipes.
// A terminal row stays until its Discord message has been updated.
func (db *DB) ActOnGift(guild, id, actor, channel, message, action string, now time.Time) (Gift, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return Gift{}, err
	}
	defer func() { _ = tx.Rollback() }()
	g, err := scanGift(tx.QueryRow(`SELECT `+giftColumns+` FROM thing_gifts WHERE guild_id=? AND id=?`, guild, id))
	if err != nil {
		return Gift{}, err
	}
	if channel != g.ChannelID || now.Unix() >= g.Expires {
		return Gift{}, ErrGiftClosed
	}
	switch action {
	case "post", "cancel":
		if g.Status != "draft" {
			return Gift{}, ErrGiftClosed
		}
		if actor != g.Sender {
			return Gift{}, ErrGiftActor
		}
		g.Status = "cancelled"
		if action == "post" {
			if _, err = tx.Exec(`UPDATE thing_gifts SET status='expired' WHERE guild_id=? AND sender=? AND status='open' AND expires<=?`, guild, actor, now.Unix()); err != nil {
				return Gift{}, err
			}
			var busy, held bool
			err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM thing_gifts WHERE guild_id=? AND sender=? AND status='open'),
				EXISTS(SELECT 1 FROM score_items WHERE guild_id=? AND user_id=? AND collection_key='' AND name_key=? AND count>=?)`,
				guild, actor, guild, actor, scoreItemKey(g.Name), g.Count).Scan(&busy, &held)
			if err != nil {
				return Gift{}, err
			}
			if busy {
				return Gift{}, ErrGiftPending
			}
			if !held {
				return Gift{}, ErrGiftHoldings
			}
			g.Status = "open"
			g.Expires = now.Add(10 * time.Minute).Unix()
		}
	case "withdraw", "pass", "accept":
		if g.Status != "open" || g.MessageID == "" || g.MessageID != message {
			return Gift{}, ErrGiftClosed
		}
		if action == "withdraw" {
			if actor != g.Sender {
				return Gift{}, ErrGiftActor
			}
			g.Status = "withdrawn"
		} else {
			if actor != g.Recipient {
				return Gift{}, ErrGiftActor
			}
			g.Status = "passed"
		}
		if action == "accept" {
			result, _, err := removeScoreItem(tx, guild, g.Sender, "", g.Name, g.Count)
			if err != nil {
				return Gift{}, err
			}
			g.Status = "unavailable"
			if result == TakeApplied {
				added, err := addScoreItem(tx, guild, g.Recipient, "", g.Name, g.Count)
				if err != nil {
					return Gift{}, err
				}
				if added != GiveApplied {
					return Gift{}, fmt.Errorf("recipient inventory overflow")
				}
				g.Status = "accepted"
			}
		}
	default:
		return Gift{}, ErrGiftActor
	}
	if _, err := tx.Exec(`UPDATE thing_gifts SET status=?,expires=? WHERE id=?`, g.Status, g.Expires, id); err != nil {
		return Gift{}, err
	}
	return g, tx.Commit()
}

func (db *DB) BindGift(id, message string) error {
	res, err := db.conn.Exec(`UPDATE thing_gifts SET message_id=? WHERE id=? AND status='open' AND message_id=''`, message, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrGiftClosed
	}
	return err
}

func (db *DB) ForgetGift(id string) error {
	_, err := db.conn.Exec(`DELETE FROM thing_gifts WHERE id=?`, id)
	return err
}

// A deleted offer has no buttons left to withdraw it or receipt to update.
func (db *DB) ForgetDeletedGifts(guild, channel string, messages []string) error {
	if len(messages) == 0 {
		return nil
	}
	args := []any{guild, channel}
	for _, id := range messages {
		args = append(args, id)
	}
	_, err := db.conn.Exec(`DELETE FROM thing_gifts WHERE guild_id=? AND channel_id=? AND status='open'
		AND message_id<>'' AND message_id IN (?`+strings.Repeat(",?", len(messages)-1)+`)`, args...)
	return err
}

func (db *DB) ClosedGifts(now time.Time) ([]Gift, error) {
	if _, err := db.conn.Exec(`UPDATE thing_gifts SET status='expired' WHERE status IN ('draft','open') AND expires<=?`, now.Unix()); err != nil {
		return nil, err
	}
	rows, err := db.conn.Query(`SELECT ` + giftColumns + ` FROM thing_gifts WHERE status NOT IN ('open','draft')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var gifts []Gift
	for rows.Next() {
		g, err := scanGift(rows)
		if err != nil {
			return nil, err
		}
		gifts = append(gifts, g)
	}
	return gifts, rows.Err()
}
