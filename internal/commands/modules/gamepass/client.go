package gamepass

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/config"
)

const (
	defaultCatalogBaseURL        = "https://catalog.gamepass.com"
	defaultDisplayCatalogBaseURL = "https://displaycatalog.mp.microsoft.com"
	hydrationBatchSize           = 50
	displayCatalogBatchSize      = 50
)

// List kinds for requests, sections, and SQLite seen tracking.
const (
	ListAll     = "all"
	ListAdded   = "added"
	ListComing  = "coming"
	ListLeaving = "leaving"
	ListEAPlay  = "ea-play"
	ListUbisoft = "ubisoft"
	ListRiot    = "riot"
)

// Game Pass subscription tiers extracted from DisplayCatalog remediations.
const (
	TierUltimate  = "ultimate"
	TierPC        = "pc"
	TierPremium   = "premium"
	TierEssential = "essential"
	TierEAPlay    = "ea-play"
)

// Microsoft Game Pass catalog SIGL GUIDs.
const (
	siglConsoleAdded   = "f13cf6b4-57e6-4459-89df-6aec18cf0538"
	siglConsoleComing  = "095bda36-f5cd-43f2-9ee1-0a72f371fb96"
	siglConsoleLeaving = "393f05bf-e596-4ef6-9487-6d4fa0eab987"
	siglConsoleEAPlay  = "b8900d09-a491-44cc-916e-32b5acae621b"
	siglConsoleUbisoft = "aed03b50-b954-4ee4-a426-fe1686b64f85"

	siglPCAdded   = "3fdd7f57-7092-4b65-bd40-5a9dac1b2b84"
	siglPCComing  = "4165f752-d702-49c8-886b-fb57936f6bae"
	siglPCLeaving = "cc7fc951-d00f-410e-9e02-5e4628e04163"
	siglPCEAPlay  = "1d33fbb9-b895-4732-a8ca-a55c8b99fa2c"
	siglPCUbisoft = "7def2ea6-d4d8-405b-83cf-4e7229a7bf93"
	siglPCRiot    = "7008e21d-2b70-4fab-b6dc-a220ebae001f"
)

var subscriptionTierByBigID = map[string]string{
	"CFQ7TTC0KHS0": TierUltimate,
	"CFQ7TTC0K6L8": TierUltimate, // Console/Ultimate entitlement
	"CFQ7TTC0KGQ8": TierPC,
	"CFQ7TTC0P85B": TierPremium,
	"CFQ7TTC0K5DJ": TierEssential,
	"CFQ7TTC0K5DH": TierEAPlay,
}

var cfqBigIDRe = regexp.MustCompile(`CFQ7TTC0[A-Z0-9]+`)

// Game is a normalized, deduplicated Game Pass title ready for filtering and rendering.
type Game struct {
	StoreID         string   // primary Microsoft Store BigId (used for store link)
	StoreIDs        []string // all Store BigIds merged into this entry (console + PC siblings)
	Title           string
	Developer       string
	Publisher       string
	Categories      []string
	OnPC            bool
	OnXbox          bool
	Cloud           bool
	PlayAnywhere    bool
	IsEAPlay        bool
	Tiers           []string
	HasOnlineCoop   bool
	HasLocalCoop    bool
	HasOnlineMP     bool
	HasLocalMP      bool
	HasCrossPlay    bool
	HasSinglePlayer bool
	JoinDate        time.Time // date added to Game Pass (from ConsoleComingSoonDate / PCComingSoonDate)
	ComingDate      time.Time // date scheduled to join Game Pass
	LeaveDate       time.Time // exit date (only populated for Leaving Soon entries)
	ReleaseDate     time.Time // OriginalReleaseDate
	ImageURL        string
}

// StoreURL returns the auto-localizing Xbox Store URL for this game.
func (g Game) StoreURL() string {
	return "https://www.xbox.com/games/store/-/" + g.StoreID
}

// HasMultiplayer reports whether the game supports any co-op or multiplayer mode.
func (g Game) HasMultiplayer() bool {
	return g.HasOnlineCoop || g.HasLocalCoop || g.HasOnlineMP || g.HasLocalMP || g.HasCrossPlay
}

// HasCoop reports whether the game supports online or local co-op.
func (g Game) HasCoop() bool {
	return g.HasOnlineCoop || g.HasLocalCoop
}

// MatchesTier reports whether the game is playable on the requested Game Pass tier.
func (g Game) MatchesTier(tier string) bool {
	if tier == "" || tier == "any" {
		return true
	}
	if tier == TierUltimate {
		// Ultimate includes Console, PC, Premium, Essential, and EA Play.
		return len(g.Tiers) > 0 || g.IsEAPlay
	}
	if tier == TierEAPlay && g.IsEAPlay {
		return true
	}
	return slices.Contains(g.Tiers, tier)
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
	if g.Cloud {
		out = append(out, "Cloud")
	}
	return out
}

// FetchRequest specifies which Microsoft Game Pass catalog lists to fetch and hydrate.
type FetchRequest struct {
	List               string // all, added, coming, leaving, ea-play, ubisoft, riot
	Platforms          string // both, pc, console
	IncludeComingSoon  bool   // applies when List == "all"
	IncludeLeavingSoon bool   // applies when List == "all"
	Market             string
	Language           string
	RequireCloud       bool // fail instead of degrading if RemoteLowJade0 fails
	RequireTiers       bool // fail instead of degrading if DisplayCatalog fails
}

// Snapshot holds hydrated, deduplicated games grouped by section kind.
type Snapshot struct {
	Sections map[string][]Game // keyed by ListAdded, ListComing, ListLeaving, ListEAPlay, etc.
}

// CatalogFetcher is the interface Module uses to fetch live Game Pass data.
type CatalogFetcher interface {
	FetchSnapshot(ctx context.Context, req FetchRequest) (*Snapshot, error)
}

// Client talks directly to Microsoft's public Game Pass catalog and DisplayCatalog APIs.
type Client struct {
	httpClient            *http.Client
	catalogBaseURL        string
	displayCatalogBaseURL string
}

// NewClient constructs a Game Pass API client with sensible timeouts.
func NewClient() *Client {
	return &Client{
		httpClient:            &http.Client{Timeout: 20 * time.Second},
		catalogBaseURL:        defaultCatalogBaseURL,
		displayCatalogBaseURL: defaultDisplayCatalogBaseURL,
	}
}

type siglEntry struct {
	ID string `json:"id"`
}

type hydratedProduct struct {
	StoreID               string   `json:"StoreId"`
	ProductTitle          string   `json:"ProductTitle"`
	DeveloperName         string   `json:"DeveloperName"`
	PublisherName         string   `json:"PublisherName"`
	Categories            []string `json:"Categories"`
	AllowedPlatforms      []string `json:"AllowedPlatforms"`
	Attributes            []struct {
		Name string `json:"Name"`
	} `json:"Attributes"`
	OriginalReleaseDate   string `json:"OriginalReleaseDate"`
	ConsoleComingSoonDate string `json:"ConsoleComingSoonDate"`
	PCComingSoonDate      string `json:"PCComingSoonDate"`
	IsEAPlay              bool   `json:"IsEAPlay"`
	XPAEnabled            bool   `json:"XPAEnabled"`
	ImageTile             struct {
		URI string `json:"URI"`
	} `json:"ImageTile"`
	ImagePoster struct {
		URI string `json:"URI"`
	} `json:"ImagePoster"`
	ImageHero struct {
		URI string `json:"URI"`
	} `json:"ImageHero"`
}

type cloudProduct struct {
	StoreID       string `json:"StoreId"`
	XCloudTitleID string `json:"XCloudTitleId"`
	Streamability *struct {
		WithGPU bool `json:"WithGPU"`
	} `json:"Streamability"`
}

type displayCatalogInfo struct {
	Tiers     []string
	LeaveDate time.Time
}

// FetchSnapshot fetches the requested SIGL lists, hydrates product metadata in
// parallel, enriches cloud/tier/exit-date details, and deduplicates sibling editions.
func (c *Client) FetchSnapshot(ctx context.Context, req FetchRequest) (*Snapshot, error) {
	if req.List == "" {
		req.List = ListAll
	}
	if req.Platforms == "" {
		req.Platforms = config.GamePassPlatformsBoth
	}
	if req.Market == "" {
		req.Market = config.GamePassDefaultMarket
	}
	if req.Language == "" {
		req.Language = config.GamePassDefaultLanguage
	}

	wantCon := req.Platforms != config.GamePassPlatformsPC
	wantPC := req.Platforms != config.GamePassPlatformsConsole

	type siglTarget struct {
		section string
		isPC    bool
		guid    string
	}
	var targets []siglTarget
	addPair := func(section, conGUID, pcGUID string) {
		if wantCon && conGUID != "" {
			targets = append(targets, siglTarget{section: section, isPC: false, guid: conGUID})
		}
		if wantPC && pcGUID != "" {
			targets = append(targets, siglTarget{section: section, isPC: true, guid: pcGUID})
		}
	}

	switch req.List {
	case ListAll:
		addPair(ListAdded, siglConsoleAdded, siglPCAdded)
		if req.IncludeComingSoon {
			addPair(ListComing, siglConsoleComing, siglPCComing)
		}
		if req.IncludeLeavingSoon {
			addPair(ListLeaving, siglConsoleLeaving, siglPCLeaving)
		}
	case ListAdded:
		addPair(ListAdded, siglConsoleAdded, siglPCAdded)
	case ListComing:
		addPair(ListComing, siglConsoleComing, siglPCComing)
	case ListLeaving:
		addPair(ListLeaving, siglConsoleLeaving, siglPCLeaving)
	case ListEAPlay:
		addPair(ListEAPlay, siglConsoleEAPlay, siglPCEAPlay)
	case ListUbisoft:
		addPair(ListUbisoft, siglConsoleUbisoft, siglPCUbisoft)
	case ListRiot:
		addPair(ListRiot, "", siglPCRiot)
	default:
		return nil, fmt.Errorf("unknown gamepass list %q", req.List)
	}

	if len(targets) == 0 {
		return &Snapshot{Sections: map[string][]Game{}}, nil
	}

	// Step 1: Fetch all required SIGLs in parallel.
	type siglResult struct {
		target siglTarget
		ids    []string
		err    error
	}
	results := make([]siglResult, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(idx int, t siglTarget) {
			defer wg.Done()
			ids, err := c.fetchSIGL(ctx, t.guid, req.Market, req.Language)
			results[idx] = siglResult{target: t, ids: ids, err: err}
		}(i, tgt)
	}
	wg.Wait()

	sectionConIDs := map[string][]string{}
	sectionPCIDs := map[string][]string{}
	conUnique := map[string]bool{}
	pcUnique := map[string]bool{}
	allUnique := map[string]bool{}
	var conIDs, pcIDs, allIDs []string

	for _, res := range results {
		if res.err != nil {
			return nil, fmt.Errorf("fetch %s list: %w", res.target.section, res.err)
		}
		for _, id := range res.ids {
			if !allUnique[id] {
				allUnique[id] = true
				allIDs = append(allIDs, id)
			}
			if res.target.isPC {
				if !pcUnique[id] {
					pcUnique[id] = true
					pcIDs = append(pcIDs, id)
				}
			} else {
				if !conUnique[id] {
					conUnique[id] = true
					conIDs = append(conIDs, id)
				}
			}
		}
		if res.target.isPC {
			sectionPCIDs[res.target.section] = res.ids
		} else {
			sectionConIDs[res.target.section] = res.ids
		}
	}

	if len(allIDs) == 0 {
		return &Snapshot{Sections: map[string][]Game{}}, nil
	}

	// Step 2: Hydrate console details, PC details, cloud info, and DisplayCatalog in parallel.
	var (
		conMeta   map[string]hydratedProduct
		pcMeta    map[string]hydratedProduct
		cloudMeta map[string]cloudProduct
		dcMeta    map[string]displayCatalogInfo
		conErr    error
		pcErr     error
		cloudErr  error
		dcErr     error
	)

	var hwg sync.WaitGroup
	if len(conIDs) > 0 {
		hwg.Add(1)
		go func() {
			defer hwg.Done()
			conMeta, conErr = c.hydrateProducts(ctx, conIDs, "MobileDetailsForConsole", req.Market, req.Language)
		}()
	}
	if len(pcIDs) > 0 {
		hwg.Add(1)
		go func() {
			defer hwg.Done()
			pcMeta, pcErr = c.hydrateProducts(ctx, pcIDs, "MobileDetailsForPC", req.Market, req.Language)
		}()
	}
	hwg.Add(1)
	go func() {
		defer hwg.Done()
		cloudMeta, cloudErr = c.hydrateCloud(ctx, allIDs, req.Market, req.Language)
	}()

	var dcIDs []string
	if req.RequireTiers {
		dcIDs = allIDs
	} else {
		dcIDs = mergeStrings(sectionConIDs[ListLeaving], sectionPCIDs[ListLeaving])
	}
	if len(dcIDs) > 0 {
		hwg.Add(1)
		go func() {
			defer hwg.Done()
			dcMeta, dcErr = c.fetchDisplayCatalog(ctx, dcIDs, req.Market, req.Language)
		}()
	}
	hwg.Wait()

	if conErr != nil {
		return nil, fmt.Errorf("hydrate console products: %w", conErr)
	}
	if pcErr != nil {
		return nil, fmt.Errorf("hydrate pc products: %w", pcErr)
	}
	if cloudErr != nil && req.RequireCloud {
		return nil, fmt.Errorf("hydrate cloud status: %w", cloudErr)
	}
	if dcErr != nil && req.RequireTiers {
		return nil, fmt.Errorf("fetch display catalog tiers: %w", dcErr)
	}

	// Step 3: Assemble and deduplicate each section.
	sections := map[string][]Game{}
	seenSections := map[string]bool{}
	for _, tgt := range targets {
		if seenSections[tgt.section] {
			continue
		}
		seenSections[tgt.section] = true
		sections[tgt.section] = buildSection(
			tgt.section,
			sectionConIDs[tgt.section],
			sectionPCIDs[tgt.section],
			conMeta,
			pcMeta,
			cloudMeta,
			dcMeta,
		)
	}

	return &Snapshot{Sections: sections}, nil
}

func (c *Client) fetchSIGL(ctx context.Context, guid, market, language string) ([]string, error) {
	u := fmt.Sprintf("%s/sigls/v2?id=%s&language=%s&market=%s",
		strings.TrimRight(c.catalogBaseURL, "/"),
		url.QueryEscape(guid),
		url.QueryEscape(language),
		url.QueryEscape(market),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
	}
	var entries []siglEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("decode sigl: %w", err)
	}
	if len(entries) <= 1 {
		return nil, nil
	}
	ids := make([]string, 0, len(entries)-1)
	for _, e := range entries[1:] {
		if e.ID != "" {
			ids = append(ids, e.ID)
		}
	}
	return ids, nil
}

func (c *Client) hydrateProducts(ctx context.Context, ids []string, hydration, market, language string) (map[string]hydratedProduct, error) {
	out := make(map[string]hydratedProduct, len(ids))
	for start := 0; start < len(ids); start += hydrationBatchSize {
		end := min(start+hydrationBatchSize, len(ids))
		batch := ids[start:end]
		u := fmt.Sprintf("%s/products?market=%s&language=%s&hydration=%s",
			strings.TrimRight(c.catalogBaseURL, "/"),
			url.QueryEscape(market),
			url.QueryEscape(language),
			url.QueryEscape(hydration),
		)
		payload, err := json.Marshal(map[string][]string{"Products": batch})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
		}
		var parsed struct {
			Products map[string]hydratedProduct `json:"Products"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode products (%s): %w", hydration, err)
		}
		for id, p := range parsed.Products {
			out[id] = p
		}
	}
	return out, nil
}

func (c *Client) hydrateCloud(ctx context.Context, ids []string, market, language string) (map[string]cloudProduct, error) {
	out := make(map[string]cloudProduct, len(ids))
	for start := 0; start < len(ids); start += hydrationBatchSize {
		end := min(start+hydrationBatchSize, len(ids))
		batch := ids[start:end]
		u := fmt.Sprintf("%s/products?market=%s&language=%s&hydration=RemoteLowJade0",
			strings.TrimRight(c.catalogBaseURL, "/"),
			url.QueryEscape(market),
			url.QueryEscape(language),
		)
		payload, err := json.Marshal(map[string][]string{"Products": batch})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
		}
		var parsed struct {
			Products map[string]cloudProduct `json:"Products"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode cloud products: %w", err)
		}
		for id, p := range parsed.Products {
			out[id] = p
		}
	}
	return out, nil
}

func (c *Client) fetchDisplayCatalog(ctx context.Context, ids []string, market, language string) (map[string]displayCatalogInfo, error) {
	out := make(map[string]displayCatalogInfo, len(ids))
	for start := 0; start < len(ids); start += displayCatalogBatchSize {
		end := min(start+displayCatalogBatchSize, len(ids))
		batch := ids[start:end]
		u := fmt.Sprintf("%s/v7.0/products?bigIds=%s&market=%s&languages=%s&MS-CV=DGU1mcuYo0WMMp+F.1",
			strings.TrimRight(c.displayCatalogBaseURL, "/"),
			url.QueryEscape(strings.Join(batch, ",")),
			url.QueryEscape(market),
			url.QueryEscape(language),
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
		}
		var parsed struct {
			Products []struct {
				ProductID                string `json:"ProductId"`
				DisplaySkuAvailabilities []struct {
					Availabilities []json.RawMessage `json:"Availabilities"`
				} `json:"DisplaySkuAvailabilities"`
			} `json:"Products"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode displaycatalog: %w", err)
		}
		for _, prod := range parsed.Products {
			info := extractDisplayCatalogInfo(prod.DisplaySkuAvailabilities)
			out[prod.ProductID] = info
		}
	}
	return out, nil
}

func extractDisplayCatalogInfo(skus []struct {
	Availabilities []json.RawMessage `json:"Availabilities"`
}) displayCatalogInfo {
	var info displayCatalogInfo
	tierSeen := map[string]bool{}
	for _, sku := range skus {
		for _, raw := range sku.Availabilities {
			var av struct {
				Actions    []string `json:"Actions"`
				Conditions struct {
					EndDate string `json:"EndDate"`
				} `json:"Conditions"`
				OrderManagementData struct {
					Price struct {
						ListPrice float64 `json:"ListPrice"`
					} `json:"Price"`
				} `json:"OrderManagementData"`
			}
			if err := json.Unmarshal(raw, &av); err != nil {
				continue
			}
			if !slices.Contains(av.Actions, "License") || av.OrderManagementData.Price.ListPrice != 0 {
				continue
			}
			matches := cfqBigIDRe.FindAllString(string(raw), -1)
			if len(matches) == 0 {
				continue
			}
			for _, id := range matches {
				if tier, ok := subscriptionTierByBigID[id]; ok && !tierSeen[tier] {
					tierSeen[tier] = true
					info.Tiers = append(info.Tiers, tier)
				}
			}
			if end := parseCatalogTime(av.Conditions.EndDate); !end.IsZero() {
				if info.LeaveDate.IsZero() || end.Before(info.LeaveDate) {
					info.LeaveDate = end
				}
			}
		}
	}
	slices.Sort(info.Tiers)
	return info
}

func buildSection(
	section string,
	conIDs, pcIDs []string,
	conMeta, pcMeta map[string]hydratedProduct,
	cloudMeta map[string]cloudProduct,
	dcMeta map[string]displayCatalogInfo,
) []Game {
	conSet := make(map[string]bool, len(conIDs))
	for _, id := range conIDs {
		conSet[id] = true
	}
	pcSet := make(map[string]bool, len(pcIDs))
	for _, id := range pcIDs {
		pcSet[id] = true
	}

	// Preserve list order: console list first, then PC-only entries in PC list order.
	orderedIDs := make([]string, 0, len(conIDs)+len(pcIDs))
	addedID := make(map[string]bool, len(conIDs)+len(pcIDs))
	for _, id := range conIDs {
		if !addedID[id] {
			addedID[id] = true
			orderedIDs = append(orderedIDs, id)
		}
	}
	for _, id := range pcIDs {
		if !addedID[id] {
			addedID[id] = true
			orderedIDs = append(orderedIDs, id)
		}
	}

	var rawGames []Game
	for _, id := range orderedIDs {
		cm, hasCon := conMeta[id]
		pm, hasPC := pcMeta[id]
		if !hasCon && !hasPC {
			continue
		}
		primary := cm
		if !hasCon {
			primary = pm
		}
		title := strings.TrimSpace(primary.ProductTitle)
		if title == "" {
			title = strings.TrimSpace(pm.ProductTitle)
		}
		if title == "" {
			continue
		}

		g := Game{
			StoreID:      id,
			StoreIDs:     []string{id},
			Title:        title,
			Developer:    firstNonEmpty(cm.DeveloperName, pm.DeveloperName),
			Publisher:    firstNonEmpty(cm.PublisherName, pm.PublisherName),
			Categories:   mergeStrings(cm.Categories, pm.Categories),
			OnXbox:       conSet[id],
			OnPC:         pcSet[id],
			PlayAnywhere: cm.XPAEnabled || pm.XPAEnabled,
			IsEAPlay:     cm.IsEAPlay || pm.IsEAPlay,
			ReleaseDate:  earliestValidTime(parseCatalogTime(cm.OriginalReleaseDate), parseCatalogTime(pm.OriginalReleaseDate)),
			ImageURL:     normalizeImageURI(firstNonEmpty(cm.ImageTile.URI, pm.ImageTile.URI, cm.ImageHero.URI, pm.ImageHero.URI, cm.ImagePoster.URI, pm.ImagePoster.URI)),
		}

		conDate := parseCatalogTime(cm.ConsoleComingSoonDate)
		pcDate := parseCatalogTime(pm.PCComingSoonDate)
		switch section {
		case ListAdded:
			// For newly added games, prefer the most recent platform drop date if both exist,
			// so a game newly joining a second platform shows its latest drop date.
			g.JoinDate = latestValidTime(conDate, pcDate)
		case ListComing:
			g.ComingDate = earliestValidTime(conDate, pcDate)
			if g.ComingDate.IsZero() {
				g.ComingDate = g.ReleaseDate
			}
		}

		applyAttributes(&g, cm.Attributes)
		applyAttributes(&g, pm.Attributes)

		if cl, ok := cloudMeta[id]; ok {
			if cl.XCloudTitleID != "" || (cl.Streamability != nil && cl.Streamability.WithGPU) {
				g.Cloud = true
			}
		}

		if dc, ok := dcMeta[id]; ok {
			g.Tiers = append([]string(nil), dc.Tiers...)
			if section == ListLeaving {
				g.LeaveDate = dc.LeaveDate
			}
		}

		rawGames = append(rawGames, g)
	}

	return dedupeSiblingEditions(rawGames)
}

func applyAttributes(g *Game, attrs []struct {
	Name string `json:"Name"`
}) {
	for _, a := range attrs {
		switch a.Name {
		case "XblOnlineCoop":
			g.HasOnlineCoop = true
		case "XblCrossPlatformCoop":
			g.HasOnlineCoop = true
			g.HasCrossPlay = true
		case "XblLocalCoop", "SharedSplitScreen":
			g.HasLocalCoop = true
		case "XblOnlineMultiPlayer":
			g.HasOnlineMP = true
		case "XblCrossPlatformMultiPlayer":
			g.HasOnlineMP = true
			g.HasCrossPlay = true
		case "XblLocalMultiPlayer":
			g.HasLocalMP = true
		case "SinglePlayer":
			g.HasSinglePlayer = true
		}
	}
}

// platformSuffixes are edition labels Microsoft appends when PC and Console
// versions ship as separate Store BigIds.
var platformSuffixes = []string{
	" (windows version)",
	" (windows 10)",
	" (windows)",
	" - windows",
	" (pc)",
	" - pc",
	" (xbox series x|s)",
	" (xbox one)",
	" (xbox)",
	" - console",
	" console",
}

func normalizeSiblingTitle(title string) (norm string, strippedSuffix bool) {
	s := strings.ToLower(strings.TrimSpace(title))
	s = strings.ReplaceAll(s, "™", "")
	s = strings.ReplaceAll(s, "®", "")
	s = strings.Join(strings.Fields(s), " ")
	for {
		changed := false
		for _, suf := range platformSuffixes {
			if strings.HasSuffix(s, suf) {
				s = strings.TrimSpace(strings.TrimSuffix(s, suf))
				strippedSuffix = true
				changed = true
				break
			}
		}
		if !changed {
			break
		}
	}
	return s, strippedSuffix
}

// dedupeSiblingEditions collapses separate Console and PC Store IDs for the
// same title (e.g. "Battlefield 6" + "Battlefield 6 - PC" or "Monster Sanctuary"
// + "Monster Sanctuary (Windows Version)") into a single combined entry.
func dedupeSiblingEditions(games []Game) []Game {
	type entry struct {
		idx      int
		stripped bool
	}
	out := make([]Game, 0, len(games))
	byNorm := make(map[string]entry, len(games))

	for _, g := range games {
		norm, stripped := normalizeSiblingTitle(g.Title)
		if existing, ok := byNorm[norm]; ok {
			prev := &out[existing.idx]
			complementary := (prev.OnXbox && !prev.OnPC && g.OnPC && !g.OnXbox) ||
				(prev.OnPC && !prev.OnXbox && g.OnXbox && !g.OnPC)
			if complementary || stripped || existing.stripped {
				mergeSibling(prev, existing.stripped, g, stripped)
				if !stripped && existing.stripped {
					byNorm[norm] = entry{idx: existing.idx, stripped: false}
				}
				continue
			}
		}
		byNorm[norm] = entry{idx: len(out), stripped: stripped}
		out = append(out, g)
	}
	return out
}

func mergeSibling(dst *Game, dstStripped bool, src Game, srcStripped bool) {
	// Prefer the cleaner title without a platform suffix (e.g. "Football Manager 27" over "Football Manager 27 Console").
	if dstStripped && !srcStripped {
		dst.Title = src.Title
		dst.StoreID = src.StoreID
		if src.ImageURL != "" {
			dst.ImageURL = src.ImageURL
		}
	}
	for _, id := range src.StoreIDs {
		if !slices.Contains(dst.StoreIDs, id) {
			dst.StoreIDs = append(dst.StoreIDs, id)
		}
	}
	dst.OnPC = dst.OnPC || src.OnPC
	dst.OnXbox = dst.OnXbox || src.OnXbox
	dst.Cloud = dst.Cloud || src.Cloud
	dst.PlayAnywhere = dst.PlayAnywhere || src.PlayAnywhere
	dst.IsEAPlay = dst.IsEAPlay || src.IsEAPlay
	dst.HasOnlineCoop = dst.HasOnlineCoop || src.HasOnlineCoop
	dst.HasLocalCoop = dst.HasLocalCoop || src.HasLocalCoop
	dst.HasOnlineMP = dst.HasOnlineMP || src.HasOnlineMP
	dst.HasLocalMP = dst.HasLocalMP || src.HasLocalMP
	dst.HasCrossPlay = dst.HasCrossPlay || src.HasCrossPlay
	dst.HasSinglePlayer = dst.HasSinglePlayer || src.HasSinglePlayer
	dst.Categories = mergeStrings(dst.Categories, src.Categories)
	dst.Tiers = mergeStrings(dst.Tiers, src.Tiers)
	slices.Sort(dst.Tiers)
	dst.JoinDate = latestValidTime(dst.JoinDate, src.JoinDate)
	dst.ComingDate = earliestValidTime(dst.ComingDate, src.ComingDate)
	dst.LeaveDate = earliestValidTime(dst.LeaveDate, src.LeaveDate)
	dst.ReleaseDate = earliestValidTime(dst.ReleaseDate, src.ReleaseDate)
	if dst.ImageURL == "" {
		dst.ImageURL = src.ImageURL
	}
}

// parseCatalogTime parses ISO-8601 timestamps from Microsoft's catalog APIs and
// discards placeholder sentinel dates like 9998-12-30 or 1753-01-01.
func parseCatalogTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t, err = time.Parse("2006-01-02", raw)
		if err != nil {
			return time.Time{}
		}
	}
	if t.Year() < 1990 || t.Year() >= 9000 {
		return time.Time{}
	}
	return t.UTC()
}

func earliestValidTime(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case a.Before(b):
		return a
	default:
		return b
	}
}

func latestValidTime(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case a.After(b):
		return a
	default:
		return b
	}
}

func normalizeImageURI(uri string) string {
	uri = strings.TrimSpace(uri)
	if strings.HasPrefix(uri, "//") {
		return "https:" + uri
	}
	return uri
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func mergeStrings(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, v := range list {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func trimSnippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
