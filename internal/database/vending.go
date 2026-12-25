package database

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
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

const (
	ShelfCount                    = 6
	vendingHistoryWeeks           = 8
	defaultProposalTimeoutMinutes = 5
)

type VendingSettings struct {
	Channel, Admin         string
	Ideas                  []string
	Day                    time.Weekday
	Hour, Minute           int
	Zone                   string
	Allowance, RegularCap  int64
	Bonuses                bool
	Cooldown               int
	AutoModifiers          bool
	ProposalTimeoutMinutes int64
	AutoStockLimit         int // Zero lets Lilly choose.
}

type VendingModifier struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
}

const (
	stickyPrompt  = "Some things are sticky this week. Choose which unpinned things are affected. For each, put the lowercase word sticky and one space before the full regular name. Copy the rest exactly, including every word, symbol and capital letter. No other changes to the name."
	secondsPrompt = "Some things arrived slightly damaged. Give affected items ordinary, recognizable imperfections. Sell them for one coin."
)

func starterModifiers() []VendingModifier {
	return []VendingModifier{
		{Name: "Low Tide", Prompt: "Halve the usual stock on each shelf, rounding up. Leave at least two of each thing."},
		{Name: "Sticky", Prompt: stickyPrompt},
		{Name: "Factory Seconds", Prompt: secondsPrompt},
		{Name: "Supply chain issues", Prompt: "One regular item didn't arrive. Even a bestseller can miss a delivery. Leave its shelf empty or find a questionable temporary substitute. Keep the regular for next week."},
	}
}

func upgradeStarterModifiers(mods []VendingModifier) []VendingModifier {
	for j, mod := range mods {
		switch mod {
		case VendingModifier{Name: "Sticky", Prompt: "Some things are sticky this week. Give a few of them suitably sticky names."}:
			mods[j].Prompt = stickyPrompt
		case VendingModifier{Name: "Factory Seconds", Prompt: "A few things arrived with very specific, harmless defects. Put the defect in the name and sell those things for one coin."}:
			mods[j].Prompt = secondsPrompt
		}
	}
	// Only extend an intact starter library. Don't recreate removed prompts.
	defaults := starterModifiers()
	if slices.Equal(mods, defaults[:3]) {
		return defaults
	}
	return mods
}

type VendingItem struct {
	Name, Color              string
	Price, Stock, Left, Sold int
	Pinned                   bool
	Skipped                  bool `json:",omitempty"`
}

type VendingShelf [ShelfCount]VendingItem

type VendingSale struct {
	Name        string
	Sold, Stock int
	Price       int `json:",omitempty"` // Zero means the old snapshot didn't record a price.
}

type VendingWeek struct {
	Regular bool
	Undated bool `json:",omitempty"`
	Sales   [ShelfCount]VendingSale
}

func vendingWeek(items VendingShelf, regular bool) VendingWeek {
	week := VendingWeek{Regular: regular}
	for j, item := range items {
		if item.Name != "" && !item.Skipped {
			week.Sales[j] = VendingSale{Name: item.Name, Sold: item.Sold, Stock: item.Stock, Price: item.Price}
		}
	}
	return week
}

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

// Only Lilly's additions have a known source. Don't retain the chat evidence.
type VendingAddition struct {
	FromChat       bool
	RotationReason string
}

type VendingProposal struct {
	Items      VendingShelf
	Reasons    [ShelfCount]string
	Additions  [ShelfCount]*VendingAddition
	Modifier   *VendingEffect
	Manual     bool
	Ideas      []VendingIdeaCount
	Considered []string `json:",omitempty"`
}

type VendingMessage struct {
	Channel, ID  string
	Dirty        bool
	PendingPanel bool `json:",omitempty"`
}

type RetiredVendingMessage struct {
	Channel string
	Status  string
}

type VendingMachine struct {
	Settings      VendingSettings
	Next, LastPay int64
	// Starting coins for members who have not yet made a purchase or adjustment.
	Unspent              int64
	Waiting, Maintenance bool
	Items                VendingShelf
	StarterNames         []string
	ExcludeSales         bool
	Weeks                []VendingWeek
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
	Retired                                  map[string]RetiredVendingMessage `json:",omitempty"`
	LastControlAudit                         int64                            `json:",omitempty"`
	Suggestions                              []string                         `json:",omitempty"`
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

func (m VendingMachine) ReviewClosed() bool {
	return m.ReviewStatus == "approved" || m.ReviewStatus == "rejected" || m.ReviewStatus == "invalidated"
}

func (m VendingMachine) ReviewFailed() bool {
	return m.ReviewStatus == "failed" || m.ReviewStatus == "invalid-order" || m.ReviewStatus == "timed-out"
}

// Failed attempts still have a live recovery card, even without a draft.
func (m *VendingMachine) InvalidateReview() bool {
	if m.Proposal == nil && m.BuildingSince == 0 && !m.ReviewFailed() {
		return false
	}
	m.Proposal = nil
	m.BuildingSince = 0
	m.ChangeReview("invalidated")
	return true
}

// Record the old address in the same transaction that replaces it. A failed
// Discord edit must remain retryable even if the bot restarts.
func (m *VendingMachine) RetireMessage(post VendingMessage, status string) {
	if post.ID == "" || post.Channel == "" {
		return
	}
	if m.Retired == nil {
		m.Retired = make(map[string]RetiredVendingMessage)
	}
	if prior, pending := m.Retired[post.ID]; !pending || status == "rejected" && prior.Status != "approved" && prior.Status != "repost" {
		m.Retired[post.ID] = RetiredVendingMessage{Channel: post.Channel, Status: status}
	}
}

func (m *VendingMachine) RetireReview() {
	if !m.ReviewClosed() || m.Review.Dirty || m.Review.PendingPanel {
		m.RetireMessage(m.Review, m.ReviewStatus)
	}
	m.Review = VendingMessage{}
}

func (m *VendingMachine) ChangeReview(status string) {
	if status == "building" || status == "due" {
		m.RetireReview()
	} else {
		m.Review.Dirty = true
	}
	m.ReviewStatus = status
	m.ReviewKey = rand.Text()
}

func loadVending(q queryer, guild string) (VendingMachine, error) {
	var raw string
	// Old machines used the same six starters. An explicitly empty list means
	// all six were wiped, so don't repopulate it on the next read.
	starters := []string{"warm cinnamon roll", "hotdog", "student loans", "glass of choccy milk", "hotel mattress", "ducks"}
	err := q.QueryRow(`SELECT state FROM vending_machines WHERE guild_id=?`, guild).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return VendingMachine{
			Settings: VendingSettings{Day: time.Friday, Hour: 18, Zone: "America/Chicago", Allowance: 1, RegularCap: 3,
				Cooldown: 3, AutoModifiers: true, ProposalTimeoutMinutes: defaultProposalTimeoutMinutes},
			Weeks: []VendingWeek{}, StarterNames: starters,
			EditKey: "setup", Waiting: true, WeeksSinceModifier: 100, Unspent: 1, Modifiers: starterModifiers(),
		}, nil
	}
	if err != nil {
		return VendingMachine{}, err
	}
	m := VendingMachine{StarterNames: starters}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, fmt.Errorf("read machine: %w", err)
	}
	if m.Settings.ProposalTimeoutMinutes == 0 {
		m.Settings.ProposalTimeoutMinutes = defaultProposalTimeoutMinutes
	}
	if m.Weeks == nil {
		// Previously only the last two ordinary deliveries were saved.
		var old struct {
			History       []VendingShelf
			Settings      struct{ AllowLow bool }
			WeeksSinceLow int
			Low           bool
			Proposal      *struct{ Low bool }
		}
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return m, fmt.Errorf("read legacy vending machine: %w", err)
		}
		m.Weeks = make([]VendingWeek, len(old.History))
		for j, items := range old.History {
			m.Weeks[j] = vendingWeek(items, true)
			// Intervening modifier weeks weren't recorded, so the age is unknown.
			m.Weeks[j].Undated = true
		}
		if m.Modifiers != nil {
			m.Modifiers = upgradeStarterModifiers(m.Modifiers)
			return m, nil
		}
		// Older snapshots stored a Low flag instead of the reviewed quantities.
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
	// A missed or partial week ages prior offers without recording zero demand.
	var week VendingWeek
	if !m.Waiting && !m.Maintenance && !m.ExcludeSales {
		week = vendingWeek(m.Items, m.Modifier == nil)
	}
	m.Weeks = append([]VendingWeek{week}, m.Weeks[:min(len(m.Weeks), vendingHistoryWeeks-1)]...)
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
	if s.Skipped || s.Left < 1 {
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
	if err != nil {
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
		m.InvalidateReview()
		changed = true
	}
	if changed {
		m.EditKey = rand.Text()
	}
	// A request for the old name must not bring a moderated thing back.
	matches := func(name string) bool { return scoreItemKey(name) == key }
	if to == "" && slices.ContainsFunc(m.StarterNames, matches) {
		m.StarterNames = slices.DeleteFunc(m.StarterNames, matches)
		changed = true
	}
	if slices.ContainsFunc(m.Suggestions, matches) {
		m.Suggestions = slices.DeleteFunc(m.Suggestions, matches)
		if m.Proposal != nil {
			m.Proposal.Considered = slices.DeleteFunc(m.Proposal.Considered, matches)
		}
		changed = true
	}
	// Keep the shop totals, but don't revive a wiped name or count a merged
	// thing twice in the same week.
	toKey := scoreItemKey(to)
	for i := range m.Weeks {
		sales := m.Weeks[i].Sales[:]
		for j, sale := range sales {
			if scoreItemKey(sale.Name) != key {
				continue
			}
			if toKey != key && slices.ContainsFunc(sales, func(s VendingSale) bool { return scoreItemKey(s.Name) == toKey }) {
				sales[j].Name = ""
			} else {
				sales[j].Name = to
			}
			changed = true
		}
	}
	if !changed {
		return nil
	}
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
