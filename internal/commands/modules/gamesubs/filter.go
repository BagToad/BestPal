package gamesubs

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

// Platform filter modes for manual queries (extends Xbox's both/pc/console with PS5/PS4).
const (
	PlatformFilterAny     = "any"
	PlatformFilterPC      = "pc"
	PlatformFilterXbox    = "console"
	PlatformFilterPS5     = "ps5"
	PlatformFilterPS4     = "ps4"
)

// FilterCriteria controls which games from a Snapshot survive into the digest.
type FilterCriteria struct {
	Services           string // both, xbox, playstation
	List               string // digest, or a specific List* constant
	XboxPlatforms      string // both, pc, console (request-level)
	PlatformFilter     string // any, pc, console, ps5, ps4 (item-level)
	Market             string
	Language           string
	IncludeComingSoon  bool
	IncludeLeavingSoon bool
	IncludePSTrials    bool

	Since time.Time
	Until time.Time
	Days  int

	Multiplayer  string // any, coop, multiplayer, crossplay, singleplayer
	Tier         string // combined override (e.g. from /gamesubs run tier:...)
	XboxTier     string // per-service Xbox tier filter (used when Tier is empty/"any")
	PSTier       string // per-service PS tier filter (used when Tier is empty/"any")
	Category     string
	PlayAnywhere *bool
	Cloud        *bool

	OnlyUnseen bool
	MaxItems   int
}

// DigestSection is one filtered, capped section ready to render.
type DigestSection struct {
	Service      string
	Kind         string
	Games        []Game
	TotalMatched int
	AllMatched   []Game // full matched slice before MaxItems cap, used for tier summary counts
}

// FilteredDigest is the output of ApplyFilters across all requested sections.
type FilteredDigest struct {
	Sections []DigestSection
	Warnings []string
	Criteria FilterCriteria
}

// TotalShown returns the number of games remaining after MaxItems caps.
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
//   - "month" / "this-month" (1st or last day of current month in loc)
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
	dayBound := func(y int, m time.Month, d int) time.Time {
		if isEnd {
			return time.Date(y, m, d, 23, 59, 59, int(time.Second-time.Nanosecond), loc)
		}
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}

	switch s {
	case "today":
		return dayBound(localNow.Year(), localNow.Month(), localNow.Day()), nil
	case "month", "this-month":
		if isEnd {
			firstNext := time.Date(localNow.Year(), localNow.Month()+1, 1, 0, 0, 0, 0, loc)
			last := firstNext.AddDate(0, 0, -1)
			return dayBound(last.Year(), last.Month(), last.Day()), nil
		}
		return dayBound(localNow.Year(), localNow.Month(), 1), nil
	}

	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return dayBound(t.Year(), t.Month(), t.Day()), nil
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
			return dayBound(target.Year(), target.Month(), target.Day()), nil
		}
	}

	return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD, today, month, 7d, or 2w", raw)
}

// ApplyFilters filters a Snapshot according to criteria and optional per-section
// seen item ID sets.
func ApplyFilters(snap *Snapshot, criteria FilterCriteria, seenByKind map[string]map[string]bool, now time.Time, loc *time.Location) FilteredDigest {
	if loc == nil {
		loc = time.UTC
	}
	out := FilteredDigest{Criteria: criteria}
	if snap == nil {
		return out
	}
	out.Warnings = append([]string(nil), snap.Warnings...)

	kinds := orderedSectionsForCriteria(criteria)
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
			if criteria.OnlyUnseen && anyItemIDSeen(g, seen) {
				continue
			}
			if hasDateFilter && !matchesDateWindow(kind, g, since, until, now, loc) {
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
		shown := matched
		if criteria.MaxItems > 0 && len(shown) > criteria.MaxItems {
			shown = shown[:criteria.MaxItems]
		}
		out.Sections = append(out.Sections, DigestSection{
			Service:      SectionService(kind),
			Kind:         kind,
			Games:        shown,
			TotalMatched: total,
			AllMatched:   matched,
		})
	}
	return out
}

func orderedSectionsForCriteria(c FilterCriteria) []string {
	switch c.List {
	case ListXboxAdded:
		return []string{SectionXboxAdded}
	case ListXboxComing:
		return []string{SectionXboxComing}
	case ListXboxLeaving:
		return []string{SectionXboxLeaving}
	case ListXboxEAPlay:
		return []string{SectionXboxEAPlay}
	case ListXboxUbisoft:
		return []string{SectionXboxUbisoft}
	case ListXboxRiot:
		return []string{SectionXboxRiot}
	case ListPSMonthly:
		return []string{SectionPSMonthly}
	case ListPSCatalog:
		return []string{SectionPSCatalog}
	case ListPSClassics:
		return []string{SectionPSClassics}
	case ListPSUbisoft:
		return []string{SectionPSUbisoft}
	case ListPSTrials:
		return []string{SectionPSTrials}
	}

	wantXbox, wantPS := requestedServices(c.Services, c.List)
	var kinds []string
	if wantXbox {
		kinds = append(kinds, SectionXboxAdded)
		if c.IncludeComingSoon {
			kinds = append(kinds, SectionXboxComing)
		}
		if c.IncludeLeavingSoon {
			kinds = append(kinds, SectionXboxLeaving)
		}
	}
	if wantPS {
		kinds = append(kinds, SectionPSMonthly, SectionPSCatalog, SectionPSClassics)
		if c.IncludePSTrials {
			kinds = append(kinds, SectionPSTrials)
		}
	}
	return kinds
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
	case SectionXboxComing, SectionXboxLeaving:
		return todayStart, todayEnd.AddDate(0, 0, c.Days)
	default:
		return todayStart.AddDate(0, 0, -c.Days), todayEnd
	}
}

func relevantDate(kind string, g Game, now time.Time, loc *time.Location) time.Time {
	switch kind {
	case SectionXboxAdded:
		return g.JoinDate
	case SectionXboxComing:
		return g.ComingDate
	case SectionXboxLeaving:
		return g.LeaveDate
	case SectionPSMonthly:
		// Sony's monthly list is always the current calendar month's lineup,
		// so use the 1st of the current month rather than the game's original
		// store release year.
		localNow := now.In(loc)
		return time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, loc)
	default:
		return g.ReleaseDate
	}
}

func matchesDateWindow(kind string, g Game, since, until, now time.Time, loc *time.Location) bool {
	d := relevantDate(kind, g, now, loc)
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

func anyItemIDSeen(g Game, seen map[string]bool) bool {
	if len(seen) == 0 {
		return false
	}
	if seen[g.ItemID] {
		return true
	}
	for _, id := range g.ItemIDs {
		if seen[id] {
			return true
		}
	}
	return false
}

func matchesAttributes(g Game, c FilterCriteria) bool {
	switch c.PlatformFilter {
	case "", PlatformFilterAny:
	case PlatformFilterPC:
		if !g.OnPC {
			return false
		}
	case PlatformFilterXbox:
		if !g.OnXbox {
			return false
		}
	case PlatformFilterPS5:
		if !g.OnPS5 {
			return false
		}
	case PlatformFilterPS4:
		if !g.OnPS4 {
			return false
		}
	}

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

	// Tier filter: an explicit combined Tier overrides per-service defaults.
	effectiveTier := c.Tier
	if effectiveTier == "" || effectiveTier == TierFilterAny {
		if g.Service == ServiceXbox {
			effectiveTier = c.XboxTier
		} else if g.Service == ServicePlayStation {
			effectiveTier = c.PSTier
		}
	}
	if effectiveTier != "" && effectiveTier != TierFilterAny && !g.MatchesTier(effectiveTier) {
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
