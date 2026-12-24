package database

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// Each guild has one small, fixed-size cabinet. Saving it as one snapshot
// keeps a reviewed delivery indivisible. Wallets and receipts grow separately.
const vendingSchema = `
CREATE TABLE IF NOT EXISTS vending_machines (
    guild_id TEXT PRIMARY KEY,
    state TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS vending_wallets (
    guild_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    regular INTEGER NOT NULL CHECK(regular>=0),
    bonus INTEGER NOT NULL CHECK(bonus>=0),
    PRIMARY KEY (guild_id,user_id)
);
CREATE TABLE IF NOT EXISTS vending_ledger (
    id TEXT PRIMARY KEY,
    guild_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    before_total INTEGER NOT NULL,
    after_total INTEGER NOT NULL,
    created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_vending_history ON vending_ledger(guild_id,user_id,created);
`

const ShelfCount = 6

type VendingSettings struct {
	Channel, Admin                  string
	Ideas                           []string
	Day                             time.Weekday
	Hour, Minute                    int
	Zone                            string
	Allowance, RegularCap           int64
	Bonuses                         bool
	ReplaceAt, IncreaseAt, Cooldown int
	AutoModifiers                   bool
}

type VendingModifier struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
}

func starterModifiers() []VendingModifier {
	return []VendingModifier{
		{Name: "Low Tide", Prompt: "Halve the usual stock on each shelf, rounding up. Leave at least two of each thing."},
		{Name: "Sticky", Prompt: "Some things are sticky this week. Give a few of them suitably sticky names."},
		{Name: "Factory Seconds", Prompt: "A few things arrived with very specific, harmless defects. Put the defect in the name and sell those things for one coin."},
	}
}

type VendingItem struct {
	Name, Color              string
	Price, Stock, Left, Sold int
	Pinned                   bool
}

type VendingShelf [ShelfCount]VendingItem

// Items contains the actual things for sale. Keep the unmodified lineup
// for the next restock, never for rewriting a buyer's inventory.
type VendingEffect struct {
	Name string
	Base VendingShelf
}

type VendingIdeaCount struct {
	Channel     string
	Messages    int
	Unavailable bool
}

type VendingProposal struct {
	Items         VendingShelf
	Reasons       [ShelfCount]string
	Modifier      *VendingEffect
	Manual        bool
	Ideas         []VendingIdeaCount
	DistinctIdeas int
}

type VendingMessage struct {
	Channel, ID string
	Dirty       bool
}

type VendingMachine struct {
	Settings      VendingSettings
	Next, LastPay int64
	// Starting coins for members who have not yet made a purchase or adjustment.
	Unspent              int64
	Waiting, Maintenance bool
	Items                VendingShelf
	ExcludeSales         bool
	History              []VendingShelf
	WeeksSinceModifier   int
	Modifiers            []VendingModifier
	Modifier             *VendingEffect
	// nil follows the automatic setting, an empty choice skips one delivery,
	// and a saved prompt is a one-shot snapshot of the admin's selection.
	NextModifier             *VendingModifier
	Proposal                 *VendingProposal
	ReviewStatus, ReviewedBy string
	BuildingSince            int64
	// Separate tokens let a sale invalidate a stock editor without invalidating
	// other shoppers' quotes or a pending approval.
	SaleKey, EditKey, ReviewKey, ModifierKey string
	Panel, Review                            VendingMessage
}

func (m VendingMachine) Configured() bool {
	return m.Next != 0 && m.Settings.Channel != "" && m.Settings.Admin != ""
}

func (m VendingMachine) Closed(now time.Time) bool {
	return !m.Configured() || m.Waiting || m.Maintenance || now.Unix() >= m.Next
}

func (m *VendingMachine) InvalidateQuotes() {
	m.SaleKey = rand.Text()
	m.Panel.Dirty = true
}

func (m *VendingMachine) ChangeReview(status string) {
	m.ReviewStatus = status
	m.ReviewKey = rand.Text()
	if status == "building" || status == "due" {
		// Keep the last delivery's message. Post the next one when it is ready.
		m.Review = VendingMessage{}
		return
	}
	m.Review.Dirty = true
}

func loadVending(q queryer, guild string) (VendingMachine, error) {
	var raw string
	err := q.QueryRow(`SELECT state FROM vending_machines WHERE guild_id=?`, guild).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return VendingMachine{
			Settings: VendingSettings{Day: time.Friday, Hour: 18, Zone: "America/Chicago", Allowance: 1, RegularCap: 1,
				ReplaceAt: 25, IncreaseAt: 80, Cooldown: 3, AutoModifiers: true},
			EditKey: "setup", Waiting: true, WeeksSinceModifier: 100, Unspent: 1, Modifiers: starterModifiers(),
		}, nil
	}
	if err != nil {
		return VendingMachine{}, err
	}
	var m VendingMachine
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, fmt.Errorf("read machine: %w", err)
	}
	if m.Modifiers == nil {
		// Older snapshots stored a Low flag instead of the reviewed quantities.
		// An intentionally emptied library is [] and must stay empty.
		var old struct {
			Settings      struct{ AllowLow bool }
			WeeksSinceLow int
			Low           bool
			Proposal      *struct{ Low bool }
		}
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return m, fmt.Errorf("read legacy vending modifiers: %w", err)
		}
		m.Modifiers = starterModifiers()
		m.Settings.AutoModifiers = old.Settings.AllowLow
		m.WeeksSinceModifier = old.WeeksSinceLow
		if old.Low {
			m.Modifier = &VendingEffect{Name: "Low Tide", Base: m.Items}
		}
		if old.Proposal != nil && old.Proposal.Low {
			m.Proposal.Modifier = &VendingEffect{Name: "Low Tide", Base: m.Proposal.Items}
			for j, item := range m.Proposal.Items {
				m.Proposal.Items[j].Stock = max(2, (item.Stock+1)/2)
			}
		}
	}
	return m, nil
}

func saveVending(tx *sql.Tx, guild string, m VendingMachine) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO vending_machines(guild_id,state) VALUES(?,?)
		ON CONFLICT(guild_id) DO UPDATE SET state=excluded.state`, guild, string(raw))
	return err
}

func (db *DB) Vending(guild string) (VendingMachine, error) { return loadVending(db.conn, guild) }

// UpdateVending runs fn under the SQLite transaction. Do not make Discord or
// other database calls in fn.
func (db *DB) UpdateVending(guild string, fn func(*VendingMachine) error) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := loadVending(tx, guild)
	if err != nil {
		return err
	}
	if err := fn(&m); err != nil {
		return err
	}
	if err := saveVending(tx, guild, m); err != nil {
		return err
	}
	return tx.Commit()
}

var (
	ErrVendingClosed  = errors.New("out of order")
	ErrVendingStale   = errors.New("the machine changed")
	ErrSoldOut        = errors.New("sold out")
	ErrNotEnoughCoins = errors.New("not enough coins")
)

// BeginRestock claims the scheduled boundary and credits wallets exactly
// once. Delivery, retries, timeouts and maintenance never grant allowances.
func (db *DB) BeginRestock(guild string, expected, next, now int64) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := loadVending(tx, guild)
	if err != nil {
		return err
	}
	if !m.Configured() || m.Next != expected || expected > now || next <= now {
		return ErrVendingStale
	}
	if !m.Waiting && m.Modifier == nil && !m.ExcludeSales {
		m.History = append([]VendingShelf{m.Items}, m.History...)
		if len(m.History) > 2 {
			m.History = m.History[:2]
		}
	}
	if !m.Waiting && m.Modifier == nil {
		m.WeeksSinceModifier++
	}
	m.LastPay, m.Next = expected, next
	m.Unspent = min(m.Settings.RegularCap, m.Unspent+m.Settings.Allowance)
	m.Waiting = true
	m.Proposal = nil
	m.ReviewedBy = ""
	m.BuildingSince = 0
	m.ChangeReview("due")
	m.InvalidateQuotes()
	m.EditKey = rand.Text()
	if _, err = tx.Exec(`UPDATE vending_wallets SET regular=min(?,regular+?),bonus=0 WHERE guild_id=?`, m.Settings.RegularCap, m.Settings.Allowance, guild); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM vending_ledger WHERE guild_id=? AND created<?`, guild, now-90*86400); err != nil {
		return err
	}
	if err := saveVending(tx, guild, m); err != nil {
		return err
	}
	return tx.Commit()
}

type Wallet struct{ Regular, Bonus int64 }

func (w Wallet) Total() int64 { return w.Regular + w.Bonus }

func getWallet(q queryer, guild, user string, unspent int64) (Wallet, error) {
	var w Wallet
	err := q.QueryRow(`SELECT regular,bonus FROM vending_wallets WHERE guild_id=? AND user_id=?`, guild, user).Scan(&w.Regular, &w.Bonus)
	if errors.Is(err, sql.ErrNoRows) {
		return Wallet{Regular: unspent}, nil
	}
	return w, err
}

func (db *DB) VendingWallet(guild, user string) (Wallet, error) {
	m, err := db.Vending(guild)
	if err != nil {
		return Wallet{}, err
	}
	if !m.Configured() {
		return Wallet{}, ErrVendingClosed
	}
	return getWallet(db.conn, guild, user, m.Unspent)
}

type WalletEntry struct {
	ID, Guild, User, Actor, Reason string
	Before, After, Created         int64
}

func saveWallet(tx *sql.Tx, e WalletEntry, w Wallet) error {
	if _, err := tx.Exec(`INSERT INTO vending_wallets(guild_id,user_id,regular,bonus) VALUES(?,?,?,?)
		ON CONFLICT(guild_id,user_id) DO UPDATE SET regular=excluded.regular,bonus=excluded.bonus`,
		e.Guild, e.User, w.Regular, w.Bonus); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO vending_ledger(id,guild_id,user_id,actor,reason,before_total,after_total,created) VALUES(?,?,?,?,?,?,?,?)`,
		e.ID, e.Guild, e.User, e.Actor, e.Reason, e.Before, w.Total(), e.Created)
	return err
}

func (db *DB) WalletHistory(guild, user string) ([]WalletEntry, error) {
	rows, err := db.conn.Query(`SELECT actor,reason,before_total,after_total,created FROM vending_ledger
		WHERE guild_id=? AND user_id=? ORDER BY created DESC,rowid DESC LIMIT 10`, guild, user)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []WalletEntry
	for rows.Next() {
		var e WalletEntry
		if err := rows.Scan(&e.Actor, &e.Reason, &e.Before, &e.After, &e.Created); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (db *DB) AdjustWallet(e WalletEntry, before, after Wallet, bonusOnly bool, cycle int64) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := loadVending(tx, e.Guild)
	if err != nil {
		return err
	}
	if !m.Configured() || m.Next != cycle || m.Next <= e.Created {
		return ErrVendingStale
	}
	if bonusOnly && (!m.Settings.Bonuses || before.Regular != after.Regular || after.Bonus <= before.Bonus) {
		return ErrVendingStale
	}
	if after.Regular < 0 || after.Regular > m.Settings.RegularCap || after.Bonus < 0 || after.Bonus > math.MaxInt64-after.Regular || e.Reason == "" {
		return errors.New("invalid wallet change")
	}
	current, err := getWallet(tx, e.Guild, e.User, m.Unspent)
	if err != nil {
		return err
	}
	if current != before {
		return ErrVendingStale
	}
	e.Before = before.Total()
	if err := saveWallet(tx, e, after); err != nil {
		return err
	}
	return tx.Commit()
}

type VendingQuote struct {
	ID, Guild, User, Key, Name, Panel string
	Slot, Price                       int
	Expires                           int64
}

func (db *DB) Vend(q VendingQuote, now time.Time) (Wallet, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return Wallet{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := loadVending(tx, q.Guild)
	if err != nil {
		return Wallet{}, err
	}
	if m.Closed(now) {
		return Wallet{}, ErrVendingClosed
	}
	if q.ID == "" || q.User == "" || q.Expires <= now.Unix() || q.Key != m.SaleKey || q.Panel != m.Panel.ID || q.Slot < 0 || q.Slot >= len(m.Items) {
		return Wallet{}, ErrVendingStale
	}
	s := &m.Items[q.Slot]
	if q.Name == "" || s.Name != q.Name || s.Price != q.Price || q.Price < 1 {
		return Wallet{}, ErrVendingStale
	}
	if s.Left < 1 {
		return Wallet{}, ErrSoldOut
	}
	w, err := getWallet(tx, q.Guild, q.User, m.Unspent)
	if err != nil {
		return Wallet{}, err
	}
	price := int64(q.Price)
	if w.Total() < price {
		return w, ErrNotEnoughCoins
	}
	added, err := addScoreItem(tx, q.Guild, q.User, "", s.Name, 1)
	if err != nil {
		return Wallet{}, err
	}
	if added != GiveApplied {
		return Wallet{}, errors.New("not enough inventory space")
	}
	e := WalletEntry{ID: q.ID, Guild: q.Guild, User: q.User, Actor: q.User, Reason: "Bought " + s.Name, Before: w.Total(), Created: now.Unix()}
	bonus := min(w.Bonus, price)
	w.Bonus -= bonus
	w.Regular -= price - bonus
	s.Left--
	s.Sold++
	m.Panel.Dirty = true
	m.EditKey = rand.Text()
	if err = saveWallet(tx, e, w); err != nil {
		return Wallet{}, err
	}
	if err = saveVending(tx, q.Guild, m); err != nil {
		return Wallet{}, err
	}
	return w, tx.Commit()
}

// Moderation invalidates offers and review buttons in the same transaction
// as the underlying rename/wipe. A merge must not leave two slots for a name.
func reconcileThings(tx *sql.Tx, guild, key, to string) error {
	if _, err := tx.Exec(`UPDATE thing_gifts SET status='unavailable' WHERE guild_id=? AND name_key=? AND status IN ('draft','open')`, guild, key); err != nil {
		return err
	}
	m, err := loadVending(tx, guild)
	if err != nil || !m.Configured() {
		return err
	}
	changed := renameShelfItem(&m.Items, key, to)
	if m.Modifier != nil && renameShelfItem(&m.Modifier.Base, key, to) {
		changed = true
	}
	if changed {
		m.ExcludeSales = true
		m.InvalidateQuotes()
	}
	affected := false
	if m.Proposal != nil {
		affected = shelfContains(m.Proposal.Items, key)
		if m.Proposal.Modifier != nil {
			affected = affected || shelfContains(m.Proposal.Modifier.Base, key)
		}
	}
	if (m.Proposal != nil && (affected || changed)) || m.BuildingSince != 0 {
		m.Proposal = nil
		m.BuildingSince = 0
		m.ChangeReview("invalidated")
		changed = true
	}
	if !changed {
		return nil
	}
	m.EditKey = rand.Text()
	return saveVending(tx, guild, m)
}

func shelfContains(items VendingShelf, key string) bool {
	for _, item := range items {
		if scoreItemKey(item.Name) == key {
			return true
		}
	}
	return false
}

func renameShelfItem(items *VendingShelf, key, to string) bool {
	for j, item := range items {
		if scoreItemKey(item.Name) != key {
			continue
		}
		if to == "" || scoreItemKey(to) != key && shelfContains(*items, scoreItemKey(to)) {
			items[j] = VendingItem{Color: item.Color}
		} else {
			items[j].Name = to
		}
		return true
	}
	return false
}
