package gamepass

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Multiplayer filter modes.
const (
	MultiplayerAny          = "any"
	MultiplayerCoop         = "coop"
	MultiplayerAnyMP        = "multiplayer"
	MultiplayerCrossPlay    = "crossplay"
	MultiplayerSinglePlayer = "singleplayer"
)

// FilterCriteria controls which games from a Snapshot survive into the digest.
type FilterCriteria struct {
	List               string // all, added, coming, leaving, ea-play, ubisoft, riot
	Platforms          string // both, pc, console
	Market             string
	Language           string
	IncludeComingSoon  bool
	IncludeLeavingSoon bool

	Since time.Time // inclusive lower bound (calendar start of day in loc)
	Until time.Time // inclusive upper bound (calendar end of day in loc)
	Days  int       // relative window: last N days for added, next N days for coming/leaving

	Multiplayer  string // any, coop, multiplayer, crossplay, singleplayer
	Tier         string // any, ultimate, pc, premium, essential, ea-play
	Category     string // case-insensitive substring match against Categories
	PlayAnywhere *bool
	Cloud        *bool

	OnlyUnseen bool
	MaxItems   int
}

// DigestSection is one filtered, capped section ready to render.
type DigestSection struct {
	Kind         string
	Games        []Game
	TotalMatched int
}

// FilteredDigest is the output of ApplyFilters across all requested sections.
type FilteredDigest struct {
	Sections []DigestSection
	Criteria FilterCriteria
}

// TotalShown returns the number of games included across all sections (after MaxItems caps).
func (d FilteredDigest) TotalShown() int {
	n := 0
	for _, s := range d.Sections {
		n += len(s.Games)
	}
	return n
}

// TotalMatched returns the total number of games that matched before MaxItems truncation.
func (d FilteredDigest) TotalMatched() int {
	n := 0
	for _, s := range d.Sections {
		n += s.TotalMatched
	}
	return n
}

// ParseDateBound parses user-supplied date criteria for since/until options.
// Accepted formats:
//   - "YYYY-MM-DD" (calendar date in loc)
//   - "today" (today in loc)
//   - "month" / "this-month" (1st of current month in loc)
//   - "Nd" (e.g. "7d", "30d"): N days ago for since, or N days ahead for until
//   - "Nw" (e.g. "2w"): N weeks ago for since, or N weeks ahead for until
func ParseDateBound(raw string, now time.Time, loc *time.Location, isEnd bool) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return time.Time{}, nil
	}

	localNow := now.In(loc)
	dayStart := func(y int, m time.Month, d int) time.Time {
		if isEnd {
			return time.Date(y, m, d, 23, 59, 59, int(time.Second-time.Nanosecond), loc)
		}
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}

	switch s {
	case "today":
		return dayStart(localNow.Year(), localNow.Month(), localNow.Day()), nil
	case "month", "this-month":
		if isEnd {
			// Last day of current month.
			firstNext := time.Date(localNow.Year(), localNow.Month()+1, 1, 0, 0, 0, 0, loc)
			last := firstNext.AddDate(0, 0, -1)
			return dayStart(last.Year(), last.Month(), last.Day()), nil
		}
		return dayStart(localNow.Year(), localNow.Month(), 1), nil
	}

	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return dayStart(t.Year(), t.Month(), t.Day()), nil
	}

	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "w") {
		unit := s[len(s)-1]
		numStr := strings.TrimSpace(s[:len(s)-1])
		n, err := strconv.Atoi(numStr)
		if err == nil && n >= 0 && n <= 3650 {
			days := n
			if unit == 'w' {
				days = n * 7
			}
			var target time.Time
			if isEnd {
				target = localNow.AddDate(0, 0, days)
			} else {
				target = localNow.AddDate(0, 0, -days)
			}
			return dayStart(target.Year(), target.Month(), target.Day()), nil
		}
	}

	return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD, today, month, 7d, or 2w", raw)
}

// sectionOrder defines display order of sections in a digest.
var sectionOrder = []string{
	ListAdded,
	ListComing,
	ListLeaving,
	ListEAPlay,
	ListUbisoft,
	ListRiot,
}

// ApplyFilters filters a Snapshot according to criteria and optional per-list
// seen Store ID sets.
func ApplyFilters(snap *Snapshot, criteria FilterCriteria, seenByKind map[string]map[string]bool, now time.Time, loc *time.Location) FilteredDigest {
	if loc == nil {
		loc = time.UTC
	}
	out := FilteredDigest{Criteria: criteria}
	if snap == nil {
		return out
	}

	var kinds []string
	switch criteria.List {
	case "", ListAll:
		kinds = append(kinds, ListAdded)
		if criteria.IncludeComingSoon {
			kinds = append(kinds, ListComing)
		}
		if criteria.IncludeLeavingSoon {
			kinds = append(kinds, ListLeaving)
		}
	default:
		kinds = []string{criteria.List}
	}

	for _, kind := range kinds {
		games := snap.Sections[kind]
		if len(games) == 0 {
			continue
		}
		seen := seenByKind[kind]
		since, until := effectiveDateWindow(kind, criteria, now, loc)
		hasDateFilter := !since.IsZero() || !until.IsZero()

		var matched []Game
		for _, g := range games {
			if criteria.OnlyUnseen && anyStoreIDSeen(g, seen) {
				continue
			}
			if hasDateFilter && !matchesDateWindow(kind, g, since, until) {
				continue
			}
			if !matchesAttributes(g, criteria) {
				continue
			}
			matched = append(matched, g)
		}

		if len(matched) == 0 {
			continue
		}
		total := len(matched)
		if criteria.MaxItems > 0 && len(matched) > criteria.MaxItems {
			matched = matched[:criteria.MaxItems]
		}
		out.Sections = append(out.Sections, DigestSection{
			Kind:         kind,
			Games:        matched,
			TotalMatched: total,
		})
	}
	return out
}

func effectiveDateWindow(kind string, c FilterCriteria, now time.Time, loc *time.Location) (time.Time, time.Time) {
	if !c.Since.IsZero() || !c.Until.IsZero() {
		return c.Since, c.Until
	}
	if c.Days <= 0 {
		return time.Time{}, time.Time{}
	}
	localNow := now.In(loc)
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	todayEnd := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 23, 59, 59, int(time.Second-time.Nanosecond), loc)

	switch kind {
	case ListComing, ListLeaving:
		end := todayEnd.AddDate(0, 0, c.Days)
		return todayStart, end
	default:
		start := todayStart.AddDate(0, 0, -c.Days)
		return start, todayEnd
	}
}

func relevantDate(kind string, g Game) time.Time {
	switch kind {
	case ListAdded:
		return g.JoinDate
	case ListComing:
		return g.ComingDate
	case ListLeaving:
		return g.LeaveDate
	default:
		return g.ReleaseDate
	}
}

func matchesDateWindow(kind string, g Game, since, until time.Time) bool {
	d := relevantDate(kind, g)
	if d.IsZero() {
		return false
	}
	if !since.IsZero() && d.Before(since) {
		return false
	}
	if !until.IsZero() && d.After(until) {
		return false
	}
	return true
}

func anyStoreIDSeen(g Game, seen map[string]bool) bool {
	if len(seen) == 0 {
		return false
	}
	if seen[g.StoreID] {
		return true
	}
	for _, id := range g.StoreIDs {
		if seen[id] {
			return true
		}
	}
	return false
}

func matchesAttributes(g Game, c FilterCriteria) bool {
	switch c.Multiplayer {
	case "", MultiplayerAny:
	case MultiplayerCoop:
		if !g.HasCoop() {
			return false
		}
	case MultiplayerAnyMP:
		if !g.HasMultiplayer() {
			return false
		}
	case MultiplayerCrossPlay:
		if !g.HasCrossPlay {
			return false
		}
	case MultiplayerSinglePlayer:
		if !g.HasSinglePlayer {
			return false
		}
	}

	if c.Tier != "" && c.Tier != "any" && !g.MatchesTier(c.Tier) {
		return false
	}

	if cat := strings.ToLower(strings.TrimSpace(c.Category)); cat != "" {
		found := false
		for _, gc := range g.Categories {
			if strings.Contains(strings.ToLower(gc), cat) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if c.PlayAnywhere != nil && g.PlayAnywhere != *c.PlayAnywhere {
		return false
	}
	if c.Cloud != nil && g.Cloud != *c.Cloud {
		return false
	}

	return true
}
