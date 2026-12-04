package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Reusable validators for setting descriptors and the panel write path. They
// parse the same way the typed getters do, so a value accepted here resolves
// cleanly later.

// ValidateDuration accepts a Go duration string (e.g. "48h", "30m").
func ValidateDuration(s string) error {
	if _, err := time.ParseDuration(strings.TrimSpace(s)); err != nil {
		return fmt.Errorf("must be a duration like 48h or 30m")
	}
	return nil
}

// ValidateNonNegativeInt accepts an integer >= 0.
func ValidateNonNegativeInt(s string) error {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("must be a whole number")
	}
	if n < 0 {
		return fmt.Errorf("must be zero or greater")
	}
	return nil
}

// ValidateIntRange returns a validator that accepts an integer in [lo, hi].
func ValidateIntRange(lo, hi int) func(string) error {
	return func(s string) error {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("must be a whole number")
		}
		if n < lo || n > hi {
			return fmt.Errorf("must be between %d and %d", lo, hi)
		}
		return nil
	}
}

// ValidateDate accepts a calendar date written YYYY-MM-DD.
func ValidateDate(s string) error {
	if _, err := time.Parse(adventDateLayout, strings.TrimSpace(s)); err != nil {
		return fmt.Errorf("must be a date like 2026-12-01")
	}
	return nil
}

// ValidateTimezone accepts an IANA timezone name such as America/New_York.
func ValidateTimezone(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Errorf("must be a timezone like UTC or America/New_York")
	}
	if _, err := time.LoadLocation(s); err != nil {
		return fmt.Errorf("must be a timezone like UTC or America/New_York")
	}
	return nil
}

// ValidateCollectionName accepts a non-empty /score collection name of at
// most AdventMaxCollectionLen characters.
func ValidateCollectionName(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Errorf("must not be empty")
	}
	if len([]rune(s)) > AdventMaxCollectionLen {
		return fmt.Errorf("must be at most %d characters", AdventMaxCollectionLen)
	}
	return nil
}

// GameSubsMinScheduleGap prevents misconfigured cron expressions from polling
// upstream endpoints too frequently.
const GameSubsMinScheduleGap = 15 * time.Minute

// ValidateCron accepts a standard 5-field cron expression or descriptor
// (e.g. "0 17 * * 2", "@daily", "@weekly") that matches valid calendar dates
// and never fires twice within GameSubsMinScheduleGap across a multi-day span.
func ValidateCron(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Errorf("must be a cron expression like 0 17 * * 2 or @weekly")
	}
	sched, err := cron.ParseStandard(s)
	if err != nil {
		return fmt.Errorf("must be a 5-field cron expression like 0 17 * * 2 or @weekly")
	}
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	prev := sched.Next(ref)
	if prev.IsZero() {
		return fmt.Errorf("cron expression never matches a valid date")
	}
	// Sample consecutive occurrences across a full week (up to 700 runs) so
	// uneven lists like "0,1,30 * * * *" or midnight wrap-arounds like
	// "55 23 * * *" + "0 0 * * *" are caught.
	horizon := prev.Add(8 * 24 * time.Hour)
	for range 700 {
		next := sched.Next(prev)
		if next.IsZero() {
			break
		}
		if next.Sub(prev) < GameSubsMinScheduleGap {
			return fmt.Errorf("must run at most once every %s", GameSubsMinScheduleGap)
		}
		if next.After(horizon) {
			break
		}
		prev = next
	}
	return nil
}

var (
	marketRe = regexp.MustCompile(`^[A-Za-z]{2}$`)
	localeRe = regexp.MustCompile(`^[A-Za-z]{2,3}-[A-Za-z0-9]{2,4}$`)
)

// ValidateMarket accepts a 2-letter Xbox Store market code (e.g. US, GB, CA).
func ValidateMarket(s string) error {
	if !marketRe.MatchString(strings.TrimSpace(s)) {
		return fmt.Errorf("must be a 2-letter country code like US, GB, or CA")
	}
	return nil
}

// ValidateLocale accepts an Xbox Store language locale (e.g. en-us, en-gb).
func ValidateLocale(s string) error {
	if !localeRe.MatchString(strings.TrimSpace(s)) {
		return fmt.Errorf("must be a locale like en-us or en-gb")
	}
	return nil
}

// ValidateBool accepts a parseable boolean.
func ValidateBool(s string) error {
	if _, err := strconv.ParseBool(strings.TrimSpace(s)); err != nil {
		return fmt.Errorf("must be true or false")
	}
	return nil
}

// ValidateEnum returns a validator that accepts only one of the option values.
func ValidateEnum(opts []Option) func(string) error {
	return func(s string) error {
		for _, o := range opts {
			if o.Value == s {
				return nil
			}
		}
		return fmt.Errorf("must be one of the listed options")
	}
}

// ValidateValue checks a raw string against a setting, using the setting's
// custom Validate if present, otherwise validating by Kind. Picker kinds
// (channel/role/category/list) are sourced from Discord selects and are not
// re-validated here.
func ValidateValue(s Setting, raw string) error {
	if s.Validate != nil {
		return s.Validate(raw)
	}
	switch s.Kind {
	case KindBool:
		return ValidateBool(raw)
	case KindInt:
		return ValidateNonNegativeInt(raw)
	case KindDuration:
		return ValidateDuration(raw)
	case KindEnum:
		return ValidateEnum(s.EnumOptions)(raw)
	default:
		return nil
	}
}
