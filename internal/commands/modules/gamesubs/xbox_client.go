package gamesubs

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
	defaultXboxCatalogBaseURL    = "https://catalog.gamepass.com"
	defaultDisplayCatalogBaseURL = "https://displaycatalog.mp.microsoft.com"
	xboxHydrationBatchSize       = 50
	xboxDisplayCatalogBatchSize  = 50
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

var xboxTierByBigID = map[string]string{
	"CFQ7TTC0K5DJ": XboxTierEssential,
	"CFQ7TTC0P85B": XboxTierPremium,
	"CFQ7TTC0KHS0": XboxTierUltimate,
	"CFQ7TTC0K6L8": XboxTierUltimate, // Console entitlement carried by Ultimate
	"CFQ7TTC0KGQ8": XboxTierPC,
	"CFQ7TTC0K5DH": XboxTierEAPlay,
}

var cfqBigIDRe = regexp.MustCompile(`CFQ7TTC0[A-Z0-9]+`)

// XboxClient talks to Microsoft's Game Pass catalog and DisplayCatalog APIs.
type XboxClient struct {
	httpClient            *http.Client
	catalogBaseURL        string
	displayCatalogBaseURL string
}

// NewXboxClient constructs an Xbox Game Pass API client.
func NewXboxClient(httpClient *http.Client) *XboxClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &XboxClient{
		httpClient:            httpClient,
		catalogBaseURL:        defaultXboxCatalogBaseURL,
		displayCatalogBaseURL: defaultDisplayCatalogBaseURL,
	}
}

type xboxSIGLEntry struct {
	ID string `json:"id"`
}

type xboxHydratedProduct struct {
	StoreID               string   `json:"StoreId"`
	ProductTitle          string   `json:"ProductTitle"`
	DeveloperName         string   `json:"DeveloperName"`
	PublisherName         string   `json:"PublisherName"`
	Categories            []string `json:"Categories"`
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

type xboxCloudProduct struct {
	StoreID       string `json:"StoreId"`
	XCloudTitleID string `json:"XCloudTitleId"`
	Streamability *struct {
		WithGPU bool `json:"WithGPU"`
	} `json:"Streamability"`
}

type xboxDCInfo struct {
	Tiers     []string
	LeaveDate time.Time
}

// Fetch fetches the requested Xbox Game Pass sections, hydrates console/PC
// metadata + cloud + DisplayCatalog tier/leave dates in parallel, and merges
// sibling console/PC editions.
func (c *XboxClient) Fetch(ctx context.Context, req FetchRequest) (map[string][]Game, error) {
	platforms := req.XboxPlatforms
	if platforms == "" {
		platforms = config.GameSubsXboxPlatformsBoth
	}
	market := req.Market
	if market == "" {
		market = config.GameSubsDefaultMarket
	}
	lang := req.Language
	if lang == "" {
		lang = config.GameSubsDefaultLanguage
	}

	wantCon := platforms != config.GameSubsXboxPlatformsPC
	wantPC := platforms != config.GameSubsXboxPlatformsConsole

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
	case "", ListDigest:
		addPair(SectionXboxAdded, siglConsoleAdded, siglPCAdded)
		if req.IncludeComingSoon {
			addPair(SectionXboxComing, siglConsoleComing, siglPCComing)
		}
		if req.IncludeLeavingSoon {
			addPair(SectionXboxLeaving, siglConsoleLeaving, siglPCLeaving)
		}
	case ListXboxAdded:
		addPair(SectionXboxAdded, siglConsoleAdded, siglPCAdded)
	case ListXboxComing:
		addPair(SectionXboxComing, siglConsoleComing, siglPCComing)
	case ListXboxLeaving:
		addPair(SectionXboxLeaving, siglConsoleLeaving, siglPCLeaving)
	case ListXboxEAPlay:
		addPair(SectionXboxEAPlay, siglConsoleEAPlay, siglPCEAPlay)
	case ListXboxUbisoft:
		addPair(SectionXboxUbisoft, siglConsoleUbisoft, siglPCUbisoft)
	case ListXboxRiot:
		addPair(SectionXboxRiot, "", siglPCRiot)
	default:
		return map[string][]Game{}, nil
	}

	if len(targets) == 0 {
		return map[string][]Game{}, nil
	}

	type siglRes struct {
		target siglTarget
		ids    []string
		err    error
	}
	results := make([]siglRes, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(idx int, t siglTarget) {
			defer wg.Done()
			ids, err := c.fetchSIGL(ctx, t.guid, market, lang)
			results[idx] = siglRes{target: t, ids: ids, err: err}
		}(i, tgt)
	}
	wg.Wait()

	sectionConIDs := map[string][]string{}
	sectionPCIDs := map[string][]string{}
	conUnique := map[string]bool{}
	pcUnique := map[string]bool{}
	allUnique := map[string]bool{}
	dcUnique := map[string]bool{}
	var conIDs, pcIDs, allIDs, dcIDs []string

	for _, res := range results {
		if res.err != nil {
			return nil, fmt.Errorf("xbox fetch %s: %w", res.target.section, res.err)
		}
		for _, id := range res.ids {
			if !allUnique[id] {
				allUnique[id] = true
				allIDs = append(allIDs, id)
			}
			// Always fetch DisplayCatalog for live sections so every game shows
			// its exact tier badge; Coming Soon items have empty remediations.
			if res.target.section != SectionXboxComing && !dcUnique[id] {
				dcUnique[id] = true
				dcIDs = append(dcIDs, id)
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
		return map[string][]Game{}, nil
	}

	var (
		conMeta   map[string]xboxHydratedProduct
		pcMeta    map[string]xboxHydratedProduct
		cloudMeta map[string]xboxCloudProduct
		dcMeta    map[string]xboxDCInfo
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
			conMeta, conErr = c.hydrateProducts(ctx, conIDs, "MobileDetailsForConsole", market, lang)
		}()
	}
	if len(pcIDs) > 0 {
		hwg.Add(1)
		go func() {
			defer hwg.Done()
			pcMeta, pcErr = c.hydrateProducts(ctx, pcIDs, "MobileDetailsForPC", market, lang)
		}()
	}
	hwg.Add(1)
	go func() {
		defer hwg.Done()
		cloudMeta, cloudErr = c.hydrateCloud(ctx, allIDs, market, lang)
	}()
	if len(dcIDs) > 0 {
		hwg.Add(1)
		go func() {
			defer hwg.Done()
			dcMeta, dcErr = c.fetchDisplayCatalog(ctx, dcIDs, market, lang)
		}()
	}
	hwg.Wait()

	if conErr != nil {
		return nil, fmt.Errorf("xbox hydrate console: %w", conErr)
	}
	if pcErr != nil {
		return nil, fmt.Errorf("xbox hydrate pc: %w", pcErr)
	}
	if cloudErr != nil && req.RequireCloud {
		return nil, fmt.Errorf("xbox hydrate cloud: %w", cloudErr)
	}
	if dcErr != nil && req.RequireXboxTiers {
		return nil, fmt.Errorf("xbox displaycatalog tiers: %w", dcErr)
	}

	sections := map[string][]Game{}
	seenSec := map[string]bool{}
	for _, tgt := range targets {
		if seenSec[tgt.section] {
			continue
		}
		seenSec[tgt.section] = true
		sections[tgt.section] = buildXboxSection(
			tgt.section,
			sectionConIDs[tgt.section],
			sectionPCIDs[tgt.section],
			conMeta,
			pcMeta,
			cloudMeta,
			dcMeta,
		)
	}
	return sections, nil
}

func (c *XboxClient) fetchSIGL(ctx context.Context, guid, market, language string) ([]string, error) {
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
	var entries []xboxSIGLEntry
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

func (c *XboxClient) hydrateProducts(ctx context.Context, ids []string, hydration, market, language string) (map[string]xboxHydratedProduct, error) {
	out := make(map[string]xboxHydratedProduct, len(ids))
	for start := 0; start < len(ids); start += xboxHydrationBatchSize {
		end := min(start+xboxHydrationBatchSize, len(ids))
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
			Products map[string]xboxHydratedProduct `json:"Products"`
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

func (c *XboxClient) hydrateCloud(ctx context.Context, ids []string, market, language string) (map[string]xboxCloudProduct, error) {
	out := make(map[string]xboxCloudProduct, len(ids))
	for start := 0; start < len(ids); start += xboxHydrationBatchSize {
		end := min(start+xboxHydrationBatchSize, len(ids))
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
			Products map[string]xboxCloudProduct `json:"Products"`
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

func (c *XboxClient) fetchDisplayCatalog(ctx context.Context, ids []string, market, language string) (map[string]xboxDCInfo, error) {
	out := make(map[string]xboxDCInfo, len(ids))
	for start := 0; start < len(ids); start += xboxDisplayCatalogBatchSize {
		end := min(start+xboxDisplayCatalogBatchSize, len(ids))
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
			out[prod.ProductID] = extractXboxDCInfo(prod.DisplaySkuAvailabilities)
		}
	}
	return out, nil
}

func extractXboxDCInfo(skus []struct {
	Availabilities []json.RawMessage `json:"Availabilities"`
}) xboxDCInfo {
	var info xboxDCInfo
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
				if tier, ok := xboxTierByBigID[id]; ok && !tierSeen[tier] {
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

func buildXboxSection(
	section string,
	conIDs, pcIDs []string,
	conMeta, pcMeta map[string]xboxHydratedProduct,
	cloudMeta map[string]xboxCloudProduct,
	dcMeta map[string]xboxDCInfo,
) []Game {
	conSet := make(map[string]bool, len(conIDs))
	for _, id := range conIDs {
		conSet[id] = true
	}
	pcSet := make(map[string]bool, len(pcIDs))
	for _, id := range pcIDs {
		pcSet[id] = true
	}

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
		// Only read metadata from platforms belonging to THIS section so a game
		// that is Added on console and Coming Soon on PC keeps accurate per-section dates.
		var cm, pm xboxHydratedProduct
		var hasCon, hasPC bool
		if conSet[id] {
			cm, hasCon = conMeta[id]
		}
		if pcSet[id] {
			pm, hasPC = pcMeta[id]
		}
		if !hasCon && !hasPC {
			continue
		}

		title := firstNonEmpty(cm.ProductTitle, pm.ProductTitle)
		if title == "" {
			continue
		}

		g := Game{
			Service:      ServiceXbox,
			ItemID:       id,
			ItemIDs:      []string{id},
			Title:        title,
			Developer:    firstNonEmpty(cm.DeveloperName, pm.DeveloperName),
			Publisher:    firstNonEmpty(cm.PublisherName, pm.PublisherName),
			Categories:   mergeStrings(cm.Categories, pm.Categories),
			OnXbox:       conSet[id],
			OnPC:         pcSet[id],
			PlayAnywhere: cm.XPAEnabled || pm.XPAEnabled,
			IsEAPlay:     cm.IsEAPlay || pm.IsEAPlay,
			ReleaseDate:  earliestValidTime(parseCatalogTime(cm.OriginalReleaseDate), parseCatalogTime(pm.OriginalReleaseDate)),
			StoreURL:     "https://www.xbox.com/games/store/-/" + id,
			ImageURL:     normalizeImageURI(firstNonEmpty(cm.ImageTile.URI, pm.ImageTile.URI, cm.ImageHero.URI, pm.ImageHero.URI, cm.ImagePoster.URI, pm.ImagePoster.URI)),
		}

		conDate := parseCatalogTime(cm.ConsoleComingSoonDate)
		pcDate := parseCatalogTime(pm.PCComingSoonDate)
		switch section {
		case SectionXboxAdded:
			g.JoinDate = latestValidTime(conDate, pcDate)
		case SectionXboxComing:
			// Never fall back to OriginalReleaseDate for Coming Soon; keep zero so renderer shows TBD.
			g.ComingDate = earliestValidTime(conDate, pcDate)
		}

		applyXboxAttributes(&g, cm.Attributes)
		applyXboxAttributes(&g, pm.Attributes)

		if cl, ok := cloudMeta[id]; ok {
			if cl.XCloudTitleID != "" || (cl.Streamability != nil && cl.Streamability.WithGPU) {
				g.Cloud = true
			}
		}

		if dc, ok := dcMeta[id]; ok {
			g.Tiers = append([]string(nil), dc.Tiers...)
			if section == SectionXboxLeaving {
				g.LeaveDate = dc.LeaveDate
			}
		}

		rawGames = append(rawGames, g)
	}

	return dedupeXboxSiblings(rawGames)
}

func applyXboxAttributes(g *Game, attrs []struct {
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

var xboxPlatformSuffixes = []string{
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

func normalizeXboxSiblingTitle(title string) (norm string, strippedSuffix bool) {
	s := strings.ToLower(strings.TrimSpace(title))
	s = strings.ReplaceAll(s, "™", "")
	s = strings.ReplaceAll(s, "®", "")
	s = strings.Join(strings.Fields(s), " ")
	for {
		changed := false
		for _, suf := range xboxPlatformSuffixes {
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

func dedupeXboxSiblings(games []Game) []Game {
	type entry struct {
		idx      int
		stripped bool
	}
	out := make([]Game, 0, len(games))
	byNorm := make(map[string]entry, len(games))

	for _, g := range games {
		norm, stripped := normalizeXboxSiblingTitle(g.Title)
		if existing, ok := byNorm[norm]; ok {
			prev := &out[existing.idx]
			complementary := (prev.OnXbox && !prev.OnPC && g.OnPC && !g.OnXbox) ||
				(prev.OnPC && !prev.OnXbox && g.OnXbox && !g.OnPC)
			if complementary || stripped || existing.stripped {
				mergeXboxSibling(prev, existing.stripped, g, stripped)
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

func mergeXboxSibling(dst *Game, dstStripped bool, src Game, srcStripped bool) {
	if dstStripped && !srcStripped {
		dst.Title = src.Title
		dst.ItemID = src.ItemID
		dst.StoreURL = src.StoreURL
		if src.ImageURL != "" {
			dst.ImageURL = src.ImageURL
		}
	}
	for _, id := range src.ItemIDs {
		if !slices.Contains(dst.ItemIDs, id) {
			dst.ItemIDs = append(dst.ItemIDs, id)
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

// parseCatalogTime parses ISO-8601 timestamps from storefront APIs and discards
// placeholder sentinel dates like 9998-12-30 or 1753-01-01.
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
