package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	errNoStore = errors.New("config: no guild store configured")
	errNoGuild = errors.New("config: no guild bound")
)

// GuildConfig is a guild-bound view over *Config. Per-guild settings resolve in
// this order: a stored override for the guild, then the env var / built-in
// default (the existing viper-backed value). Until an admin saves an override,
// behavior is identical to reading from Config directly, which makes the whole
// per-guild layer an additive no-op.
//
// GuildConfig embeds *Config so it also exposes the global getters and Logger.
// The per-guild getters defined on GuildConfig shadow the thin delegators of
// the same name on *Config.
type GuildConfig struct {
	*Config
	guildID string
}

// ForGuild returns a guild-bound view for the given guild ID. A nil store
// (e.g. mock configs in tests) or empty guild ID transparently falls back to
// env/default reads.
func (c *Config) ForGuild(guildID string) *GuildConfig {
	return &GuildConfig{Config: c, guildID: guildID}
}

// PrimaryGuild returns a view bound to the configured GamerPals server. Used by
// bootstrap, schedulers, and services that have no interaction/event guild in
// scope. In the bot's single-active-guild model this is the operating guild.
func (c *Config) PrimaryGuild() *GuildConfig {
	return c.ForGuild(c.GetGamerPalsServerID())
}

// GuildID returns the guild this view is bound to.
func (gc *GuildConfig) GuildID() string { return gc.guildID }

// OverrideValue returns the stored per-guild override for a key and whether one
// exists. Used by the config panel to show whether a value is customized.
func (gc *GuildConfig) OverrideValue(key string) (string, bool) {
	return gc.override(key)
}

// EnvString returns the env/file/default string value for a key, ignoring any
// stored override. Used by the panel to show the fallback a reset reverts to.
func (gc *GuildConfig) EnvString(key string) string {
	return gc.v.GetString(key)
}

// SetOverride persists a per-guild override, recording the editor's user ID,
// and updates the in-memory cache so the next read reflects it immediately.
func (gc *GuildConfig) SetOverride(key, value, updatedBy string) error {
	if gc.store == nil {
		return errNoStore
	}
	if gc.guildID == "" {
		return errNoGuild
	}
	if err := gc.store.SetGuildConfigValue(gc.guildID, key, value, updatedBy); err != nil {
		return err
	}
	gc.cacheStore(gc.guildID, key, value)
	return nil
}

// ClearOverride removes a per-guild override, reverting the key to env/default,
// and updates the in-memory cache.
func (gc *GuildConfig) ClearOverride(key string) error {
	if gc.store == nil {
		return errNoStore
	}
	if gc.guildID == "" {
		return errNoGuild
	}
	if err := gc.store.DeleteGuildConfigValue(gc.guildID, key); err != nil {
		return err
	}
	gc.cacheClear(gc.guildID, key)
	return nil
}

// override returns the stored override value for a key and whether it exists.
// Missing store, missing guild, or a read error all resolve to "no override"
// so reads degrade to env/default rather than failing.
func (gc *GuildConfig) override(key string) (string, bool) {
	return gc.lookupOverride(gc.guildID, key)
}

// lookupOverride resolves a single override from the per-guild cache, loading
// the guild's full override set from the store on first access. All map access
// happens under the lock; on a store error it degrades to "no override" without
// caching, so a later call retries.
func (c *Config) lookupOverride(guildID, key string) (string, bool) {
	if c.store == nil || guildID == "" {
		return "", false
	}

	c.overrideCacheMu.RLock()
	if m, ok := c.overrideCache[guildID]; ok {
		v, found := m[key]
		c.overrideCacheMu.RUnlock()
		return v, found
	}
	c.overrideCacheMu.RUnlock()

	c.overrideCacheMu.Lock()
	defer c.overrideCacheMu.Unlock()
	// Re-check: another goroutine may have loaded while we waited for the lock.
	m, ok := c.overrideCache[guildID]
	if !ok {
		loaded, err := c.store.AllGuildConfig(guildID)
		if err != nil {
			c.Logger.Warnf("guild config: load overrides for guild %s failed: %v", guildID, err)
			return "", false
		}
		if loaded == nil {
			loaded = map[string]string{}
		}
		if c.overrideCache == nil {
			c.overrideCache = map[string]map[string]string{}
		}
		c.overrideCache[guildID] = loaded
		m = loaded
	}
	v, found := m[key]
	return v, found
}

// cacheStore updates the cached override for a loaded guild. If the guild is not
// loaded, it is a no-op: the value is already persisted, and the next read will
// load the full set (including this write) from the store.
func (c *Config) cacheStore(guildID, key, value string) {
	c.overrideCacheMu.Lock()
	defer c.overrideCacheMu.Unlock()
	if m, ok := c.overrideCache[guildID]; ok {
		m[key] = value
	}
}

// cacheClear removes a cached override for a loaded guild (no-op if unloaded).
func (c *Config) cacheClear(guildID, key string) {
	c.overrideCacheMu.Lock()
	defer c.overrideCacheMu.Unlock()
	if m, ok := c.overrideCache[guildID]; ok {
		delete(m, key)
	}
}

func (gc *GuildConfig) resolveString(key string) string {
	if v, ok := gc.override(key); ok {
		return v
	}
	return gc.v.GetString(key)
}

func (gc *GuildConfig) resolveBool(key string) bool {
	if v, ok := gc.override(key); ok {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return gc.v.GetBool(key)
}

// resolveInt reports the resolved integer and whether the key is set anywhere
// (override or viper). The bool mirrors viper.IsSet semantics so getters can
// apply their own "unset" defaults.
func (gc *GuildConfig) resolveInt(key string) (int, bool) {
	if v, ok := gc.override(key); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	if gc.v.IsSet(key) {
		return gc.v.GetInt(key), true
	}
	return 0, false
}

func (gc *GuildConfig) resolveDuration(key string) time.Duration {
	if v, ok := gc.override(key); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
			return d
		}
	}
	return gc.v.GetDuration(key)
}

// Shared server channels / categories
// -----

func (gc *GuildConfig) GetGamerPalsModActionLogChannelID() string {
	return gc.resolveString(KeyModActionLogChannelID)
}

func (gc *GuildConfig) GetGamerpalsLogChannelID() string {
	return gc.resolveString(KeyLogChannelID)
}

func (gc *GuildConfig) GetGamerPalsVoiceSyncCategoryID() string {
	return gc.resolveString(KeyVoiceSyncCategoryID)
}

func (gc *GuildConfig) GetGamerPalsHelpDeskChannelID() string {
	return gc.resolveString(KeyHelpDeskChannelID)
}

func (gc *GuildConfig) GetEventFeedChannelID() string {
	return gc.resolveString(KeyEventFeedChannelID)
}

// GetEventFeedEnabled reports whether event feed posts (new event and
// pre-event reminders) are on. Defaults to true.
func (gc *GuildConfig) GetEventFeedEnabled() bool {
	return gc.resolveBool(KeyEventFeedEnabled)
}

// GetEventFeedNotification1 returns how long before an event starts the first
// reminder is posted. Defaults to 1h; 0 turns this reminder off.
func (gc *GuildConfig) GetEventFeedNotification1() time.Duration {
	return gc.resolveDuration(KeyEventFeedNotification1)
}

// GetEventFeedNotification2 returns how long before an event starts the second
// reminder is posted. Defaults to 24h; 0 turns this reminder off.
func (gc *GuildConfig) GetEventFeedNotification2() time.Duration {
	return gc.resolveDuration(KeyEventFeedNotification2)
}

// Introductions
// -----

func (gc *GuildConfig) GetGamerPalsIntroductionsForumChannelID() string {
	return gc.resolveString(KeyIntroductionsForumChannelID)
}

func (gc *GuildConfig) GetIntroFeedChannelID() string {
	return gc.resolveString(KeyIntroFeedChannelID)
}

// GetIntroFeedRateLimitHours returns the hours between allowed feed posts per
// user. A value <= 0 (or unset) means the 48-hour default.
func (gc *GuildConfig) GetIntroFeedRateLimitHours() int {
	hours, ok := gc.resolveInt(KeyIntroFeedRateLimitHours)
	if !ok || hours <= 0 {
		return 48
	}
	return hours
}

// GetIntroFeedBoosterRateLimitHours returns the hours between allowed feed
// posts for boosters. A value <= 0 means boosters use the standard rate limit.
func (gc *GuildConfig) GetIntroFeedBoosterRateLimitHours() int {
	hours, _ := gc.resolveInt(KeyIntroFeedBoosterRateLimit)
	return hours
}

// LFG
// -----

func (gc *GuildConfig) GetGamerPalsLFGForumChannelID() string {
	return gc.resolveString(KeyLFGForumChannelID)
}

func (gc *GuildConfig) GetLFGNowPanelChannelID() string {
	return gc.resolveString(KeyLFGNowPanelChannelID)
}

func (gc *GuildConfig) GetLFGNowRoleID() string {
	return gc.resolveString(KeyLFGNowRoleID)
}

func (gc *GuildConfig) GetLFGNowRoleDuration() time.Duration {
	return gc.resolveDuration(KeyLFGNowRoleDuration)
}

// New Pals
// -----

func (gc *GuildConfig) GetNewPalsSystemEnabled() bool {
	return gc.resolveBool(KeyNewPalsSystemEnabled)
}

func (gc *GuildConfig) GetNewPalsRoleID() string {
	return gc.resolveString(KeyNewPalsRoleID)
}

func (gc *GuildConfig) GetNewPalsChannelID() string {
	return gc.resolveString(KeyNewPalsChannelID)
}

func (gc *GuildConfig) GetNewPalsKeepRoleDuration() time.Duration {
	return gc.resolveDuration(KeyNewPalsKeepRoleDuration)
}

func (gc *GuildConfig) GetNewPalsTimeBetweenWelcomeMessages() time.Duration {
	return gc.resolveDuration(KeyNewPalsTimeBetweenMsgs)
}

// 1984
// -----

func (gc *GuildConfig) GetGamerPals1984LogChannelID() string {
	return gc.resolveString(Key1984LogChannelID)
}

// Translate
// -----

// GetTranslateLanguage returns the configured translate style, defaulting to
// "random" when unset.
func (gc *GuildConfig) GetTranslateLanguage() string {
	if lang := gc.resolveString(KeyTranslateLanguage); lang != "" {
		return lang
	}
	return "random"
}

// ScamGuard
// -----

func (gc *GuildConfig) GetScamGuardEnabled() bool {
	return gc.resolveBool(KeyScamGuardEnabled)
}

// GetScamGuardHashThreshold returns the max Hamming distance for a match.
// Defaults to 8 when unset or negative, and is capped at 16.
func (gc *GuildConfig) GetScamGuardHashThreshold() int {
	t, ok := gc.resolveInt(KeyScamGuardHashThreshold)
	if !ok || t < 0 {
		return 8
	}
	if t > 16 {
		return 16
	}
	return t
}

// GetScamGuardAction returns "log", "delete", or "timeout" (default).
func (gc *GuildConfig) GetScamGuardAction() string {
	switch a := strings.ToLower(strings.TrimSpace(gc.resolveString(KeyScamGuardAction))); a {
	case "log", "delete", "timeout":
		return a
	default:
		return "timeout"
	}
}

// GetScamGuardTimeoutDuration returns the timeout applied on a match, defaulting
// to 168h (7 days) when unset or non-positive.
func (gc *GuildConfig) GetScamGuardTimeoutDuration() time.Duration {
	d := gc.resolveDuration(KeyScamGuardTimeoutDuration)
	if d <= 0 {
		return 168 * time.Hour
	}
	return d
}

// GetScamGuardLogChannelID returns the scamguard log channel, falling back to
// the mod action log channel when unset.
func (gc *GuildConfig) GetScamGuardLogChannelID() string {
	if id := gc.resolveString(KeyScamGuardLogChannelID); id != "" {
		return id
	}
	return gc.GetGamerPalsModActionLogChannelID()
}

// Agent gating
// -----

func (gc *GuildConfig) GetCopilotAgentRoleID() string {
	return gc.resolveString(KeyCopilotAgentRoleID)
}

func (gc *GuildConfig) GetCopilotAgentExcludeRoleID() string {
	return gc.resolveString(KeyCopilotAgentExcludeRoleID)
}

// GetCopilotAgentReplyChannelAllowlist returns the allowlisted channel IDs. A
// stored override is parsed as CSV; otherwise the env var/viper value is used
// (mirroring the single-element CSV split viper applies to env values).
func (gc *GuildConfig) GetCopilotAgentReplyChannelAllowlist() []string {
	if v, ok := gc.override(KeyCopilotAgentReplyAllowlist); ok {
		return splitTrimCSV(v)
	}
	raw := gc.v.GetStringSlice(KeyCopilotAgentReplyAllowlist)
	if _, fromEnv := os.LookupEnv("GAMERPAL_COPILOT_AGENT_REPLY_CHANNEL_ALLOWLIST"); fromEnv && len(raw) == 1 {
		raw = strings.Split(raw[0], ",")
	}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// GetCopilotAgentBrainChannelID returns the channel whose messages are loaded
// as extra moderator guidance for the agent. Empty means the feature is off.
func (gc *GuildConfig) GetCopilotAgentBrainChannelID() string {
	return gc.resolveString(KeyCopilotAgentBrainChannelID)
}

// Brain guidance caps used when the per-guild values are unset or non-positive.
const (
	defaultBrainMaxItems = 50
	defaultBrainMaxChars = 4000
)

// GetCopilotAgentBrainMaxItems returns the cap on how many brain-channel
// messages become guidance items. Defaults to 50 when unset or non-positive.
func (gc *GuildConfig) GetCopilotAgentBrainMaxItems() int {
	n, ok := gc.resolveInt(KeyCopilotAgentBrainMaxItems)
	if !ok || n <= 0 {
		return defaultBrainMaxItems
	}
	return n
}

// GetCopilotAgentBrainMaxChars returns the cap on total guidance characters
// injected into the prompt. Defaults to 4000 when unset or non-positive.
func (gc *GuildConfig) GetCopilotAgentBrainMaxChars() int {
	n, ok := gc.resolveInt(KeyCopilotAgentBrainMaxChars)
	if !ok || n <= 0 {
		return defaultBrainMaxChars
	}
	return n
}

// GetCopilotAgentModel returns the agent model, defaulting to "gpt-5.5".
func (gc *GuildConfig) GetCopilotAgentModel() string {
	if v := gc.resolveString(KeyCopilotAgentModel); v != "" {
		return v
	}
	return "gpt-5.5"
}

// Trick or Treat
// -----

// GetTrickOrTreatEnabled reports whether candy bowls spawn on their own.
func (gc *GuildConfig) GetTrickOrTreatEnabled() bool {
	return gc.resolveBool(KeyTrickOrTreatEnabled)
}

// GetTrickOrTreatChannels returns the channels candy bowls spawn in.
func (gc *GuildConfig) GetTrickOrTreatChannels() []string {
	if v, ok := gc.override(KeyTrickOrTreatChannels); ok {
		return splitTrimCSV(v)
	}
	return splitTrimCSV(strings.Join(gc.v.GetStringSlice(KeyTrickOrTreatChannels), ","))
}

// GetTrickOrTreatSpawnInterval returns the average time between spawn rolls,
// defaulting to one hour.
func (gc *GuildConfig) GetTrickOrTreatSpawnInterval() time.Duration {
	if d := gc.resolveDuration(KeyTrickOrTreatSpawnInterval); d > 0 {
		return d
	}
	return time.Hour
}

// GetTrickOrTreatCandyPerClaim returns how many candies a "Grab a Treat!"
// claim awards before any bonus. A value <= 0 (or unset) means the default of 1.
func (gc *GuildConfig) GetTrickOrTreatCandyPerClaim() int {
	n, ok := gc.resolveInt(KeyTrickOrTreatCandyPerClaim)
	if !ok || n <= 0 {
		return 1
	}
	return n
}

// Slide puzzle
// -----

// Slide puzzle grid bounds. The grid is GridSize x GridSize tiles.
const (
	SlidePuzzleMinGrid     = 2
	SlidePuzzleMaxGrid     = 8
	slidePuzzleDefaultGrid = 5
	// SlidePuzzleMinRound is the shortest allowed voting round.
	SlidePuzzleMinRound     = time.Minute
	slidePuzzleDefaultRound = 8 * time.Hour
)

// GetSlidePuzzleGridSize returns the tiles per side used when a puzzle is set
// up or reset. Out-of-range values fall back to the default of 5.
func (gc *GuildConfig) GetSlidePuzzleGridSize() int {
	n, ok := gc.resolveInt(KeySlidePuzzleGridSize)
	if !ok || n < SlidePuzzleMinGrid || n > SlidePuzzleMaxGrid {
		return slidePuzzleDefaultGrid
	}
	return n
}

// GetSlidePuzzleRoundDuration returns how long each voting round lasts before
// the top-voted move is made. Values under a minute fall back to 8h.
func (gc *GuildConfig) GetSlidePuzzleRoundDuration() time.Duration {
	d := gc.resolveDuration(KeySlidePuzzleRoundDuration)
	if d < SlidePuzzleMinRound {
		return slidePuzzleDefaultRound
	}
	return d
}

// Advent calendar
// -----

// Advent calendar defaults and bounds.
const (
	AdventDefaultStartDate      = "2026-12-01"
	AdventDefaultTotalDays      = 25
	AdventMinTotalDays          = 1
	AdventMaxTotalDays          = 31
	AdventDefaultTimezone       = "UTC"
	AdventDefaultItemsPerDoor   = 5
	AdventMinItemsPerDoor       = 2
	AdventMaxItemsPerDoor       = 20
	AdventDefaultPostTradeHours = 48
	AdventMaxPostTradeHours     = 168
	AdventDefaultCollection     = "Holiday 2026"
	AdventMaxCollectionLen      = 60
	adventDateLayout            = "2006-01-02"
)

// GetAdventEnabled reports whether doors, trades and bonus claims are live.
func (gc *GuildConfig) GetAdventEnabled() bool {
	return gc.resolveBool(KeyAdventEnabled)
}

// GetAdventChannelID returns the channel the calendar panel lives in.
func (gc *GuildConfig) GetAdventChannelID() string {
	return gc.resolveString(KeyAdventChannelID)
}

// GetAdventResetLocation returns the timezone daily doors reset in. Invalid
// zones fall back to UTC.
func (gc *GuildConfig) GetAdventResetLocation() *time.Location {
	loc, err := time.LoadLocation(strings.TrimSpace(gc.resolveString(KeyAdventResetTimezone)))
	if err != nil {
		return time.UTC
	}
	return loc
}

// GetAdventResetHour returns the local hour (0–23) doors reset at.
func (gc *GuildConfig) GetAdventResetHour() int {
	n, ok := gc.resolveInt(KeyAdventResetHour)
	if !ok || n < 0 || n > 23 {
		return 0
	}
	return n
}

// GetAdventStartDate returns the calendar date Day 1 begins on (midnight in
// the reset timezone). Invalid dates fall back to the default.
func (gc *GuildConfig) GetAdventStartDate() time.Time {
	loc := gc.GetAdventResetLocation()
	t, err := time.ParseInLocation(adventDateLayout, strings.TrimSpace(gc.resolveString(KeyAdventStartDate)), loc)
	if err != nil {
		t, _ = time.ParseInLocation(adventDateLayout, AdventDefaultStartDate, loc)
	}
	return t
}

// GetAdventTotalDays returns how many doors the calendar has.
func (gc *GuildConfig) GetAdventTotalDays() int {
	n, ok := gc.resolveInt(KeyAdventTotalDays)
	if !ok || n < AdventMinTotalDays || n > AdventMaxTotalDays {
		return AdventDefaultTotalDays
	}
	return n
}

// GetAdventItemsPerDoor returns how many items a daily door gives.
func (gc *GuildConfig) GetAdventItemsPerDoor() int {
	n, ok := gc.resolveInt(KeyAdventItemsPerDoor)
	if !ok || n < AdventMinItemsPerDoor || n > AdventMaxItemsPerDoor {
		return AdventDefaultItemsPerDoor
	}
	return n
}

// GetAdventPostTradeHours returns how long trading stays open after the
// final day ends.
func (gc *GuildConfig) GetAdventPostTradeHours() int {
	n, ok := gc.resolveInt(KeyAdventPostTradeHours)
	if !ok || n < 0 || n > AdventMaxPostTradeHours {
		return AdventDefaultPostTradeHours
	}
	return n
}

// GetAdventCollectionName returns the /score collection soulbound duds live in.
func (gc *GuildConfig) GetAdventCollectionName() string {
	name := strings.TrimSpace(gc.resolveString(KeyAdventCollectionName))
	if name == "" || len([]rune(name)) > AdventMaxCollectionLen {
		return AdventDefaultCollection
	}
	return name
}

// Squads
// -----

// Squad visibility modes.
const (
	SquadVisibilityPublicReadOnly = "public_readonly"
	SquadVisibilityPrivate        = "private"
)

// Squad size bounds and timing defaults.
const (
	SquadsMinMinSize = 2
	SquadsMaxMaxSize = 25

	squadsDefaultTarget        = 6
	squadsDefaultMin           = 3
	squadsDefaultMax           = 8
	squadsDefaultMatchInterval = time.Hour
	squadsDefaultFallback      = 48 * time.Hour
	squadsDefaultUnmatched     = 7 * 24 * time.Hour
	squadsDefaultYoung         = 7 * 24 * time.Hour
	squadsDefaultQuietWarn     = 7 * 24 * time.Hour
	squadsDefaultQuietDelete   = 3 * 24 * time.Hour
)

// GetSquadsEnabled reports whether people can join squads and the matcher runs.
func (gc *GuildConfig) GetSquadsEnabled() bool { return gc.resolveBool(KeySquadsEnabled) }

// GetSquadsIntroButton reports whether new intro posts get a "Join a squad"
// button (only while squads are enabled).
func (gc *GuildConfig) GetSquadsIntroButton() bool { return gc.resolveBool(KeySquadsIntroButton) }

// GetSquadsCategoryID returns the category new squad channels are created in.
func (gc *GuildConfig) GetSquadsCategoryID() string { return gc.resolveString(KeySquadsCategoryID) }

// GetSquadsModRoleID returns the role that can always see squad channels.
func (gc *GuildConfig) GetSquadsModRoleID() string { return gc.resolveString(KeySquadsModRoleID) }

// GetSquadsThreadChannelID returns the channel new squads are created in as
// private threads. Empty means new squads get their own channel.
func (gc *GuildConfig) GetSquadsThreadChannelID() string {
	return gc.resolveString(KeySquadsThreadChannelID)
}

// GetSquadsFeedbackChannelID returns the channel squad exit surveys are posted to.
func (gc *GuildConfig) GetSquadsFeedbackChannelID() string {
	return gc.resolveString(KeySquadsFeedbackChannelID)
}

// GetSquadsBlockedRoleID returns the role mods apply to keep someone out of squads.
func (gc *GuildConfig) GetSquadsBlockedRoleID() string {
	return gc.resolveString(KeySquadsBlockedRoleID)
}

// GetSquadsVisibility returns public_readonly (everyone reads, members post)
// or private (only members and mods can see the channel).
func (gc *GuildConfig) GetSquadsVisibility() string {
	if gc.resolveString(KeySquadsVisibility) == SquadVisibilityPrivate {
		return SquadVisibilityPrivate
	}
	return SquadVisibilityPublicReadOnly
}

// GetSquadsSizes returns the minimum, target and maximum squad sizes, clamped
// so that 2 <= min <= target <= max <= 25.
func (gc *GuildConfig) GetSquadsSizes() (minSize, target, maxSize int) {
	get := func(key string, def int) int {
		if n, ok := gc.resolveInt(key); ok && n >= SquadsMinMinSize && n <= SquadsMaxMaxSize {
			return n
		}
		return def
	}
	minSize = get(KeySquadsMinSize, squadsDefaultMin)
	target = max(get(KeySquadsTargetSize, squadsDefaultTarget), minSize)
	maxSize = max(get(KeySquadsMaxSize, squadsDefaultMax), target)
	return minSize, target, maxSize
}

func (gc *GuildConfig) squadDuration(key string, def time.Duration) time.Duration {
	if d := gc.resolveDuration(key); d >= time.Minute {
		return d
	}
	return def
}

// GetSquadsMatchInterval returns how often the matcher runs.
func (gc *GuildConfig) GetSquadsMatchInterval() time.Duration {
	return gc.squadDuration(KeySquadsMatchInterval, squadsDefaultMatchInterval)
}

// GetSquadsFallbackAfter returns how long someone waits for an ideal match
// before the matcher relaxes the rules (young squads, nearby regions/ages,
// smaller squads).
func (gc *GuildConfig) GetSquadsFallbackAfter() time.Duration {
	return gc.squadDuration(KeySquadsFallbackAfter, squadsDefaultFallback)
}

// GetSquadsUnmatchedAfter returns how long someone can wait unmatched before
// they're taken out of the queue and DMed to pick their games again.
func (gc *GuildConfig) GetSquadsUnmatchedAfter() time.Duration {
	return gc.squadDuration(KeySquadsUnmatchedAfter, squadsDefaultUnmatched)
}

// GetSquadsYoungFor returns how long a new squad keeps accepting late joiners.
func (gc *GuildConfig) GetSquadsYoungFor() time.Duration {
	return gc.squadDuration(KeySquadsYoungFor, squadsDefaultYoung)
}

// GetSquadsQuietWarnAfter returns how long a squad channel can be quiet before
// it gets a deletion warning.
func (gc *GuildConfig) GetSquadsQuietWarnAfter() time.Duration {
	return gc.squadDuration(KeySquadsQuietWarnAfter, squadsDefaultQuietWarn)
}

// GetSquadsQuietDeleteAfter returns how long after the warning a still-quiet
// squad is deleted.
func (gc *GuildConfig) GetSquadsQuietDeleteAfter() time.Duration {
	return gc.squadDuration(KeySquadsQuietDeleteAfter, squadsDefaultQuietDelete)
}

// SquadRegionKeys lists the region role settings in a fixed order.
var SquadRegionKeys = []string{
	KeySquadsRegionNARoleID, KeySquadsRegionSARoleID, KeySquadsRegionEURoleID,
	KeySquadsRegionAFRoleID, KeySquadsRegionASRoleID, KeySquadsRegionOCRoleID,
}

// SquadAgeKeys lists the age group role settings, youngest first. Adjacent
// entries are neighbours for the matcher's fallback.
var SquadAgeKeys = []string{
	KeySquadsAge1RoleID, KeySquadsAge2RoleID, KeySquadsAge3RoleID,
	KeySquadsAge4RoleID, KeySquadsAge5RoleID,
}

// SquadPlatformKeys lists the platform role settings.
var SquadPlatformKeys = []string{
	KeySquadsPlatformPCRoleID, KeySquadsPlatformXboxRoleID, KeySquadsPlatformPSRoleID,
	KeySquadsPlatformSwitchRoleID, KeySquadsPlatformMobileRoleID,
}

// GetSquadRoles returns key -> role ID for the given role settings, skipping
// unset ones.
func (gc *GuildConfig) GetSquadRoles(keys []string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		if v := strings.TrimSpace(gc.resolveString(k)); v != "" {
			out[k] = v
		}
	}
	return out
}

// Game Subscriptions (Xbox Game Pass + PlayStation Plus)
// -----

// Game Subscriptions service, platform, and tier defaults.
const (
	GameSubsServiceBoth        = "both"
	GameSubsServiceXbox        = "xbox"
	GameSubsServicePlayStation = "playstation"

	GameSubsXboxPlatformsBoth    = "both"
	GameSubsXboxPlatformsPC      = "pc"
	GameSubsXboxPlatformsConsole = "console"

	GameSubsTierAny = "any"

	GameSubsXboxTierEssential    = "xbox_essential"
	GameSubsXboxTierPremium      = "xbox_premium"
	GameSubsXboxTierUltimate     = "xbox_ultimate"
	GameSubsXboxTierUltimateOnly = "xbox_ultimate_only"
	GameSubsXboxTierPC           = "xbox_pc"
	GameSubsXboxTierEAPlay       = "xbox_ea_play"

	GameSubsPSTierEssential   = "ps_essential"
	GameSubsPSTierExtra       = "ps_extra"
	GameSubsPSTierExtraOnly   = "ps_extra_only"
	GameSubsPSTierPremium     = "ps_premium"
	GameSubsPSTierPremiumOnly = "ps_premium_only"

	GameSubsDefaultSchedule = "0 17 * * 2"
	GameSubsDefaultTimezone = "UTC"
	GameSubsDefaultMarket   = "US"
	GameSubsDefaultLanguage = "en-us"
	GameSubsDefaultMaxItems = 15
	GameSubsMinMaxItems     = 1
	GameSubsMaxMaxItems     = 50
)

// GetGameSubsEnabled reports whether scheduled game subscription digests are on.
func (gc *GuildConfig) GetGameSubsEnabled() bool {
	return gc.resolveBool(KeyGameSubsEnabled)
}

// GetGameSubsChannelID returns the channel scheduled digests post to.
func (gc *GuildConfig) GetGameSubsChannelID() string {
	return gc.resolveString(KeyGameSubsChannelID)
}

// GetGameSubsSchedule returns the cron expression controlling scheduled runs.
// Invalid or empty values fall back to GameSubsDefaultSchedule.
func (gc *GuildConfig) GetGameSubsSchedule() string {
	v := strings.TrimSpace(gc.resolveString(KeyGameSubsSchedule))
	if ValidateCron(v) == nil {
		return v
	}
	return GameSubsDefaultSchedule
}

// GetGameSubsLocation returns the timezone the schedule evaluates in.
// Invalid zones fall back to UTC.
func (gc *GuildConfig) GetGameSubsLocation() *time.Location {
	tz := strings.TrimSpace(gc.resolveString(KeyGameSubsTimezone))
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

// GetGameSubsTimezone returns the configured IANA timezone name, falling back
// to UTC when empty or invalid.
func (gc *GuildConfig) GetGameSubsTimezone() string {
	tz := strings.TrimSpace(gc.resolveString(KeyGameSubsTimezone))
	if tz != "" {
		if _, err := time.LoadLocation(tz); err == nil {
			return tz
		}
	}
	return GameSubsDefaultTimezone
}

// GetGameSubsServices returns "both", "xbox", or "playstation" (default "both").
func (gc *GuildConfig) GetGameSubsServices() string {
	switch strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsServices))) {
	case GameSubsServiceXbox:
		return GameSubsServiceXbox
	case GameSubsServicePlayStation:
		return GameSubsServicePlayStation
	default:
		return GameSubsServiceBoth
	}
}

// GetGameSubsXboxPlatforms returns "both", "pc", or "console" (default "both").
func (gc *GuildConfig) GetGameSubsXboxPlatforms() string {
	switch strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsXboxPlatforms))) {
	case GameSubsXboxPlatformsPC:
		return GameSubsXboxPlatformsPC
	case GameSubsXboxPlatformsConsole:
		return GameSubsXboxPlatformsConsole
	default:
		return GameSubsXboxPlatformsBoth
	}
}

// GetGameSubsXboxTier returns the configured Xbox Game Pass tier filter.
func (gc *GuildConfig) GetGameSubsXboxTier() string {
	switch strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsXboxTier))) {
	case GameSubsXboxTierEssential,
		GameSubsXboxTierPremium,
		GameSubsXboxTierUltimate,
		GameSubsXboxTierUltimateOnly,
		GameSubsXboxTierPC,
		GameSubsXboxTierEAPlay:
		return strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsXboxTier)))
	default:
		return GameSubsTierAny
	}
}

// GetGameSubsPSTier returns the configured PlayStation Plus tier filter.
func (gc *GuildConfig) GetGameSubsPSTier() string {
	switch strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsPSTier))) {
	case GameSubsPSTierEssential,
		GameSubsPSTierExtra,
		GameSubsPSTierExtraOnly,
		GameSubsPSTierPremium,
		GameSubsPSTierPremiumOnly:
		return strings.ToLower(strings.TrimSpace(gc.resolveString(KeyGameSubsPSTier)))
	default:
		return GameSubsTierAny
	}
}

// GetGameSubsIncludeComingSoon reports whether scheduled Xbox digests include Coming Soon.
func (gc *GuildConfig) GetGameSubsIncludeComingSoon() bool {
	return gc.resolveBool(KeyGameSubsIncludeComingSoon)
}

// GetGameSubsIncludeLeavingSoon reports whether scheduled Xbox digests include Leaving Soon.
func (gc *GuildConfig) GetGameSubsIncludeLeavingSoon() bool {
	return gc.resolveBool(KeyGameSubsIncludeLeavingSoon)
}

// GetGameSubsIncludePSTrials reports whether scheduled PS Plus digests include Premium Game Trials.
func (gc *GuildConfig) GetGameSubsIncludePSTrials() bool {
	return gc.resolveBool(KeyGameSubsIncludePSTrials)
}

// GetGameSubsMultiplayerOnly reports whether scheduled digests only include
// multiplayer/co-op titles.
func (gc *GuildConfig) GetGameSubsMultiplayerOnly() bool {
	return gc.resolveBool(KeyGameSubsMultiplayerOnly)
}

// GetGameSubsMarket returns the uppercased 2-letter storefront market code.
func (gc *GuildConfig) GetGameSubsMarket() string {
	v := strings.TrimSpace(gc.resolveString(KeyGameSubsMarket))
	if ValidateMarket(v) == nil {
		return strings.ToUpper(v)
	}
	return GameSubsDefaultMarket
}

// GetGameSubsLanguage returns the lowercased storefront language locale.
func (gc *GuildConfig) GetGameSubsLanguage() string {
	v := strings.TrimSpace(gc.resolveString(KeyGameSubsLanguage))
	if ValidateLocale(v) == nil {
		return strings.ToLower(v)
	}
	return GameSubsDefaultLanguage
}

// GetGameSubsMaxItems returns the maximum games shown per digest section.
func (gc *GuildConfig) GetGameSubsMaxItems() int {
	n, ok := gc.resolveInt(KeyGameSubsMaxItems)
	if !ok || n < GameSubsMinMaxItems || n > GameSubsMaxMaxItems {
		return GameSubsDefaultMaxItems
	}
	return n
}

// splitTrimCSV splits a comma-separated string, trimming entries and dropping
// empties. Returns nil when nothing remains.
func splitTrimCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
