package gamesubs

import (
	"context"
	"slices"
	"time"

	"gamerpal/internal/config"
)

// Service identifiers.
const (
	ServiceBoth        = config.GameSubsServiceBoth
	ServiceXbox        = config.GameSubsServiceXbox
	ServicePlayStation = config.GameSubsServicePlayStation
)

// Request-level list selectors accepted by /gamesubs run and FetchRequest.
const (
	ListDigest      = "digest"
	ListXboxAdded   = "xbox_added"
	ListXboxComing  = "xbox_coming"
	ListXboxLeaving = "xbox_leaving"
	ListXboxEAPlay  = "xbox_ea_play"
	ListXboxUbisoft = "xbox_ubisoft"
	ListXboxRiot    = "xbox_riot"
	ListPSMonthly   = "ps_monthly"
	ListPSCatalog   = "ps_catalog"
	ListPSClassics  = "ps_classics"
	ListPSUbisoft   = "ps_ubisoft"
	ListPSTrials    = "ps_trials"
)

// Namespaced section & SQLite list_kind keys.
const (
	SectionXboxAdded   = "xbox:added"
	SectionXboxComing  = "xbox:coming"
	SectionXboxLeaving = "xbox:leaving"
	SectionXboxEAPlay  = "xbox:ea_play"
	SectionXboxUbisoft = "xbox:ubisoft"
	SectionXboxRiot    = "xbox:riot"

	SectionPSMonthly  = "ps:monthly"
	SectionPSCatalog  = "ps:catalog"
	SectionPSClassics = "ps:classics"
	SectionPSUbisoft  = "ps:ubisoft"
	SectionPSTrials   = "ps:trials"
)

// Raw per-game tier entitlements.
const (
	XboxTierEssential = "essential"
	XboxTierPremium   = "premium"
	XboxTierUltimate  = "ultimate"
	XboxTierPC        = "pc"
	XboxTierEAPlay    = "ea-play"

	PSTierEssential = "essential"
	PSTierExtra     = "extra"
	PSTierPremium   = "premium"
)

// Filter-level tier values accepted by /gamesubs run and guild config.
const (
	TierFilterAny            = config.GameSubsTierAny
	TierFilterEssential      = "essential" // Xbox Essential or PS Essential
	TierFilterMid            = "mid"       // Xbox Premium or PS Extra
	TierFilterTop            = "top"       // Xbox Ultimate or PS Premium
	TierFilterXboxEssential  = config.GameSubsXboxTierEssential
	TierFilterXboxPremium    = config.GameSubsXboxTierPremium
	TierFilterXboxUltimate   = config.GameSubsXboxTierUltimate
	TierFilterXboxUltOnly    = config.GameSubsXboxTierUltimateOnly
	TierFilterXboxPC         = config.GameSubsXboxTierPC
	TierFilterXboxEAPlay     = config.GameSubsXboxTierEAPlay
	TierFilterPSEssential    = config.GameSubsPSTierEssential
	TierFilterPSExtra        = config.GameSubsPSTierExtra
	TierFilterPSExtraOnly    = config.GameSubsPSTierExtraOnly
	TierFilterPSPremium      = config.GameSubsPSTierPremium
	TierFilterPSPremiumOnly  = config.GameSubsPSTierPremiumOnly
)

// Game is a normalized, deduplicated title from either Xbox Game Pass or
// PlayStation Plus ready for filtering and rendering.
type Game struct {
	Service         string   // ServiceXbox or ServicePlayStation
	ItemID          string   // primary Store BigId (Xbox) or ConceptId string (PS)
	ItemIDs         []string // all merged IDs (e.g. Console + PC Store BigIds)
	Title           string
	Developer       string
	Publisher       string
	Categories      []string
	OnPC            bool
	OnXbox          bool
	OnPS5           bool
	OnPS4           bool
	Cloud           bool
	PlayAnywhere    bool
	IsEAPlay        bool
	IsTrial         bool
	Tiers           []string // normalized tier entitlements for this service
	HasOnlineCoop   bool
	HasLocalCoop    bool
	HasOnlineMP     bool
	HasLocalMP      bool
	HasCrossPlay    bool
	HasSinglePlayer bool
	JoinDate        time.Time // Xbox Game Pass addition date
	ComingDate      time.Time // Xbox Game Pass upcoming date
	LeaveDate       time.Time // Xbox Game Pass departure date
	ReleaseDate     time.Time // Store original release date
	StoreURL        string
	ImageURL        string
}

// HasMultiplayer reports whether the game supports any co-op or multiplayer mode.
func (g Game) HasMultiplayer() bool {
	return g.HasOnlineCoop || g.HasLocalCoop || g.HasOnlineMP || g.HasLocalMP || g.HasCrossPlay
}

// HasCoop reports whether the game supports online or local co-op.
func (g Game) HasCoop() bool {
	return g.HasOnlineCoop || g.HasLocalCoop
}

// TierBadge returns a concise label showing the minimum subscription tier(s)
// that unlock this game.
func (g Game) TierBadge() string {
	switch g.Service {
	case ServiceXbox:
		return g.xboxTierBadge()
	case ServicePlayStation:
		return g.psTierBadge()
	default:
		return ""
	}
}

func (g Game) xboxTierBadge() string {
	hasEss := slices.Contains(g.Tiers, XboxTierEssential)
	hasPrem := slices.Contains(g.Tiers, XboxTierPremium)
	hasUlt := slices.Contains(g.Tiers, XboxTierUltimate)
	hasPC := slices.Contains(g.Tiers, XboxTierPC)
	hasEA := g.IsEAPlay || slices.Contains(g.Tiers, XboxTierEAPlay)

	switch {
	case hasEss:
		return "Essential+"
	case hasPrem:
		return "Premium+"
	case hasEA && hasPC:
		return "Ultimate / PC / EA Play"
	case hasEA:
		return "Ultimate / EA Play"
	case hasUlt && hasPC:
		return "Ultimate / PC"
	case hasUlt:
		return "Ultimate"
	case hasPC:
		return "PC / Ultimate"
	default:
		return ""
	}
}

func (g Game) psTierBadge() string {
	switch {
	case slices.Contains(g.Tiers, PSTierEssential):
		return "Essential+"
	case slices.Contains(g.Tiers, PSTierExtra):
		return "Extra+"
	case slices.Contains(g.Tiers, PSTierPremium) && g.IsTrial:
		return "Premium Trial"
	case slices.Contains(g.Tiers, PSTierPremium):
		return "Premium"
	default:
		return ""
	}
}

// MatchesTier reports whether the game satisfies the requested tier filter.
func (g Game) MatchesTier(tier string) bool {
	if tier == "" || tier == TierFilterAny {
		return true
	}
	if g.Service == ServiceXbox {
		return g.matchesXboxTier(tier)
	}
	if g.Service == ServicePlayStation {
		return g.matchesPSTier(tier)
	}
	return false
}

func (g Game) matchesXboxTier(tier string) bool {
	hasEss := slices.Contains(g.Tiers, XboxTierEssential)
	hasPrem := slices.Contains(g.Tiers, XboxTierPremium)
	hasUlt := slices.Contains(g.Tiers, XboxTierUltimate)
	hasPC := slices.Contains(g.Tiers, XboxTierPC)
	hasEA := g.IsEAPlay || slices.Contains(g.Tiers, XboxTierEAPlay)
	hasAny := len(g.Tiers) > 0 || g.IsEAPlay

	switch tier {
	case TierFilterEssential, TierFilterXboxEssential:
		return hasEss
	case TierFilterMid, TierFilterXboxPremium:
		return hasEss || hasPrem
	case TierFilterTop, TierFilterXboxUltimate:
		return hasAny
	case TierFilterXboxUltOnly:
		// Day-one / Ultimate / EA Play / PC-only titles not included in Essential or Premium.
		return !hasEss && !hasPrem && (hasUlt || hasPC || hasEA)
	case TierFilterXboxPC:
		return hasPC || (hasEA && g.OnPC)
	case TierFilterXboxEAPlay:
		return hasEA
	case TierFilterPSEssential, TierFilterPSExtra, TierFilterPSExtraOnly, TierFilterPSPremium, TierFilterPSPremiumOnly:
		// PlayStation-specific tier filter excludes Xbox games.
		return false
	default:
		return true
	}
}

func (g Game) matchesPSTier(tier string) bool {
	hasEss := slices.Contains(g.Tiers, PSTierEssential)
	hasExtra := slices.Contains(g.Tiers, PSTierExtra)
	hasPrem := slices.Contains(g.Tiers, PSTierPremium)

	switch tier {
	case TierFilterEssential, TierFilterPSEssential:
		return hasEss
	case TierFilterMid, TierFilterPSExtra:
		return hasEss || hasExtra
	case TierFilterPSExtraOnly:
		return hasExtra && !hasEss
	case TierFilterTop, TierFilterPSPremium:
		return hasEss || hasExtra || hasPrem
	case TierFilterPSPremiumOnly:
		return hasPrem && !hasEss && !hasExtra
	case TierFilterXboxEssential, TierFilterXboxPremium, TierFilterXboxUltimate, TierFilterXboxUltOnly, TierFilterXboxPC, TierFilterXboxEAPlay:
		// Xbox-specific tier filter excludes PlayStation games.
		return false
	default:
		return true
	}
}

// MultiplayerTags returns concise human-readable co-op/multiplayer labels.
func (g Game) MultiplayerTags() []string {
	var tags []string
	switch {
	case g.HasOnlineCoop && g.HasLocalCoop:
		tags = append(tags, "Online & Local Co-op")
	case g.HasOnlineCoop:
		tags = append(tags, "Online Co-op")
	case g.HasLocalCoop:
		tags = append(tags, "Local Co-op")
	}
	switch {
	case g.HasOnlineMP && g.HasLocalMP:
		tags = append(tags, "Online & Local Multiplayer")
	case g.HasOnlineMP && !g.HasOnlineCoop:
		tags = append(tags, "Online Multiplayer")
	case g.HasOnlineMP:
		tags = append(tags, "Multiplayer")
	case g.HasLocalMP && !g.HasLocalCoop:
		tags = append(tags, "Local Multiplayer")
	}
	if g.HasCrossPlay {
		tags = append(tags, "Cross-play")
	}
	return tags
}

// PlatformBadges returns concise platform tags for rendering.
func (g Game) PlatformBadges() []string {
	var out []string
	if g.OnPC {
		out = append(out, "PC")
	}
	if g.OnXbox {
		out = append(out, "Xbox")
	}
	if g.OnPS5 {
		out = append(out, "PS5")
	}
	if g.OnPS4 {
		out = append(out, "PS4")
	}
	if g.Cloud {
		out = append(out, "Cloud")
	}
	return out
}

// SectionService returns the owning service ("xbox" or "playstation") for a section key.
func SectionService(section string) string {
	switch section {
	case SectionXboxAdded, SectionXboxComing, SectionXboxLeaving, SectionXboxEAPlay, SectionXboxUbisoft, SectionXboxRiot:
		return ServiceXbox
	case SectionPSMonthly, SectionPSCatalog, SectionPSClassics, SectionPSUbisoft, SectionPSTrials:
		return ServicePlayStation
	default:
		return ""
	}
}

// ListService returns the implied service for a request list selector, or "" for ListDigest.
func ListService(list string) string {
	switch list {
	case ListXboxAdded, ListXboxComing, ListXboxLeaving, ListXboxEAPlay, ListXboxUbisoft, ListXboxRiot:
		return ServiceXbox
	case ListPSMonthly, ListPSCatalog, ListPSClassics, ListPSUbisoft, ListPSTrials:
		return ServicePlayStation
	default:
		return ""
	}
}

// AllSectionKinds lists every trackable section key in canonical display order.
var AllSectionKinds = []string{
	SectionXboxAdded,
	SectionXboxComing,
	SectionXboxLeaving,
	SectionXboxEAPlay,
	SectionXboxUbisoft,
	SectionXboxRiot,
	SectionPSMonthly,
	SectionPSCatalog,
	SectionPSClassics,
	SectionPSUbisoft,
	SectionPSTrials,
}

// FetchRequest specifies which Xbox Game Pass and/or PlayStation Plus catalogs
// to fetch and enrich.
type FetchRequest struct {
	Services           string // both, xbox, playstation
	List               string // digest, or a specific List* constant
	XboxPlatforms      string // both, pc, console
	IncludeComingSoon  bool
	IncludeLeavingSoon bool
	IncludePSTrials    bool
	Market             string
	Language           string
	RequireCloud       bool // fail Xbox fetch if cloud enrichment fails
	RequireXboxTiers   bool // fail Xbox fetch if DisplayCatalog fails
	RequirePSMP        bool // fail PS fetch if GraphQL multiplayer enrichment fails
}

// Snapshot holds hydrated, deduplicated games grouped by section key plus any
// non-fatal upstream warnings (e.g. one service failed while the other worked).
type Snapshot struct {
	Sections map[string][]Game
	Warnings []string
}

// CatalogFetcher fetches live subscription catalog snapshots.
type CatalogFetcher interface {
	FetchSnapshot(ctx context.Context, req FetchRequest) (*Snapshot, error)
}
