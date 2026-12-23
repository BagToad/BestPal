package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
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
		if _, ok := MatchOption(opts, s); ok {
			return nil
		}
		return fmt.Errorf("must be one of the listed options")
	}
}

// MatchOption resolves canonical values before considering legacy aliases.
func MatchOption(opts []Option, value string) (Option, bool) {
	for _, opt := range opts {
		if opt.Value == value {
			return opt, true
		}
	}
	for _, opt := range opts {
		if slices.Contains(opt.Aliases, value) {
			return opt, true
		}
	}
	return Option{}, false
}

// ValidateEnumList accepts a CSV list with no repeated canonical choices.
func ValidateEnumList(opts []Option) func(string) error {
	return func(raw string) error {
		seen := make(map[string]bool)
		for _, value := range splitTrimCSV(raw) {
			opt, ok := MatchOption(opts, value)
			if !ok {
				return fmt.Errorf("must use only the listed options")
			}
			if seen[opt.Value] {
				return fmt.Errorf("select each option only once")
			}
			seen[opt.Value] = true
		}
		return nil
	}
}

// ValidateValue checks a raw string against a setting, using the setting's
// custom Validate if present, otherwise validating by Kind. Channel and role
// IDs are sourced from Discord selects and are not re-validated here.
func ValidateValue(s Setting, raw string) error {
	if s.Kind == KindEnum && len(s.EnumOptions) > 0 {
		if err := ValidateEnum(s.EnumOptions)(raw); err != nil {
			return err
		}
	}
	if s.Kind == KindEnumList {
		if err := ValidateEnumList(s.EnumOptions)(raw); err != nil {
			return err
		}
	}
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

// ValidateValueForGuild preserves input validation and then applies any
// additional validation that depends on the editing guild.
func ValidateValueForGuild(s Setting, guildID, raw string) error {
	if err := ValidateValue(s, raw); err != nil {
		return err
	}
	if s.ValidateForGuild != nil {
		return s.ValidateForGuild(guildID, raw)
	}
	return nil
}
