package gamesubs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/config"
)

const (
	defaultPSImagicBaseURL  = "https://www.playstation.com"
	defaultPSGraphQLBaseURL = "https://web.np.playstation.com"

	psImagicMonthly  = "plus-monthly-games-list"
	psImagicCatalog  = "plus-games-list"
	psImagicClassics = "plus-classics-list"
	psImagicUbisoft  = "ubisoft-classics-list"
	psImagicTrials   = "plus-trials-list"

	psGQLCategoryGridOp   = "categoryGridRetrieve"
	psGQLCategoryGridHash = "9845afc0dbaab4965f6563fffc703f588c8e76792000e8610843b8d3ee9c4c09"

	psCatGameCatalog = "3a7006fe-e26f-49fe-87e5-4473d7ed0fb2"
	psCatClassics    = "8056ad23-7f30-485c-a628-b99f9d5aec5d"
	psCatUbisoft     = "db65f8d8-e606-49af-9a9a-23a05f55bd9a"
)

// PSClient fetches PlayStation Plus catalogs from Sony's imagic JSON API and
// optionally enriches ordering and multiplayer flags via PlayStation Store GraphQL.
type PSClient struct {
	httpClient     *http.Client
	imagicBaseURL  string
	graphqlBaseURL string
}

// NewPSClient constructs a PlayStation Plus API client.
func NewPSClient(httpClient *http.Client) *PSClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &PSClient{
		httpClient:     httpClient,
		imagicBaseURL:  defaultPSImagicBaseURL,
		graphqlBaseURL: defaultPSGraphQLBaseURL,
	}
}

type psImagicGroup struct {
	CatalogKey string         `json:"catalogKey"`
	Games      []psImagicGame `json:"games"`
}

type psImagicGame struct {
	ConceptID          int      `json:"conceptId"`
	Name               string   `json:"name"`
	NameEn             string   `json:"nameEn"`
	ConceptURL         string   `json:"conceptUrl"`
	ImageURL           string   `json:"imageUrl"`
	Genre              []string `json:"genre"`
	Device             []string `json:"device"`
	ReleaseDate        string   `json:"releaseDate"`
	ProductID          string   `json:"productId"`
	StreamingSupported bool     `json:"streamingSupported"`
	AgeRating          *struct {
		InteractiveElements []struct {
			Name string `json:"name"`
		} `json:"interactiveElements"`
	} `json:"ageRating"`
}

type psGQLProduct struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Fetch retrieves the requested PlayStation Plus lists, deduplicates by concept
// ID, suppresses trial duplicates already in Extra, and enriches ordering and
// multiplayer support via Store GraphQL when available.
func (c *PSClient) Fetch(ctx context.Context, req FetchRequest) (map[string][]Game, error) {
	locale := resolvePSLocale(req.Market, req.Language)

	type listTarget struct {
		section    string
		imagicList string
		tier       string
		isTrial    bool
	}
	var targets []listTarget
	switch req.List {
	case "", ListDigest:
		targets = append(targets,
			listTarget{SectionPSMonthly, psImagicMonthly, PSTierEssential, false},
			listTarget{SectionPSCatalog, psImagicCatalog, PSTierExtra, false},
			listTarget{SectionPSClassics, psImagicClassics, PSTierPremium, false},
		)
		if req.IncludePSTrials {
			targets = append(targets, listTarget{SectionPSTrials, psImagicTrials, PSTierPremium, true})
		}
	case ListPSMonthly:
		targets = append(targets, listTarget{SectionPSMonthly, psImagicMonthly, PSTierEssential, false})
	case ListPSCatalog:
		targets = append(targets, listTarget{SectionPSCatalog, psImagicCatalog, PSTierExtra, false})
	case ListPSClassics:
		targets = append(targets, listTarget{SectionPSClassics, psImagicClassics, PSTierPremium, false})
	case ListPSUbisoft:
		targets = append(targets, listTarget{SectionPSUbisoft, psImagicUbisoft, PSTierExtra, false})
	case ListPSTrials:
		targets = append(targets, listTarget{SectionPSTrials, psImagicTrials, PSTierPremium, true})
	default:
		return map[string][]Game{}, nil
	}

	if len(targets) == 0 {
		return map[string][]Game{}, nil
	}

	// Step 1: Fetch all requested imagic lists in parallel.
	type imagicRes struct {
		target listTarget
		games  []psImagicGame
		err    error
	}
	imResults := make([]imagicRes, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(idx int, t listTarget) {
			defer wg.Done()
			games, err := c.fetchImagicList(ctx, locale, t.imagicList)
			imResults[idx] = imagicRes{target: t, games: games, err: err}
		}(i, tgt)
	}

	// Also fetch GraphQL ordering (top 100 newest Game Catalog entries) and
	// multiplayer facets in parallel so enrichment adds negligible latency.
	wantCatalog := hasPSTarget(targets, SectionPSCatalog)
	wantClassics := hasPSTarget(targets, SectionPSClassics)
	wantUbisoft := hasPSTarget(targets, SectionPSUbisoft)

	var (
		catalogOrder []psGQLProduct
		onlineMPIDs  = map[string]bool{}
		onlineMPName = map[string]bool{}
		localMPIDs   = map[string]bool{}
		localMPName  = map[string]bool{}
		mpMu         sync.Mutex
		mpErr        error
	)

	addMP := func(isOnline bool, prods []psGQLProduct) {
		mpMu.Lock()
		defer mpMu.Unlock()
		for _, p := range prods {
			if p.ID != "" {
				if isOnline {
					onlineMPIDs[p.ID] = true
				} else {
					localMPIDs[p.ID] = true
				}
			}
			if n := normalizePSTitle(p.Name); n != "" {
				if isOnline {
					onlineMPName[n] = true
				} else {
					localMPName[n] = true
				}
			}
		}
	}
	recordMPErr := func(err error) {
		if err == nil {
			return
		}
		mpMu.Lock()
		if mpErr == nil {
			mpErr = err
		}
		mpMu.Unlock()
	}

	if wantCatalog {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if prods, err := c.fetchGraphQLGrid(ctx, psCatGameCatalog, locale, 100, nil); err == nil {
				catalogOrder = prods
			}
		}()
	}

	type mpJob struct {
		catID    string
		filter   string
		isOnline bool
	}
	var mpJobs []mpJob
	if wantCatalog {
		mpJobs = append(mpJobs,
			mpJob{psCatGameCatalog, "productCompatibilityNotices:ONLINE_MULTI_PLAYER_SUPPORTED", true},
			mpJob{psCatGameCatalog, "productCompatibilityNotices:LOCAL_MULTI_PLAYER_SUPPORTED", false},
		)
	}
	if wantClassics {
		mpJobs = append(mpJobs,
			mpJob{psCatClassics, "productCompatibilityNotices:ONLINE_MULTI_PLAYER_SUPPORTED", true},
			mpJob{psCatClassics, "productCompatibilityNotices:LOCAL_MULTI_PLAYER_SUPPORTED", false},
		)
	}
	if wantUbisoft {
		mpJobs = append(mpJobs,
			mpJob{psCatUbisoft, "productCompatibilityNotices:ONLINE_MULTI_PLAYER_SUPPORTED", true},
			mpJob{psCatUbisoft, "productCompatibilityNotices:LOCAL_MULTI_PLAYER_SUPPORTED", false},
		)
	}
	for _, job := range mpJobs {
		wg.Add(1)
		go func(j mpJob) {
			defer wg.Done()
			prods, err := c.fetchGraphQLGrid(ctx, j.catID, locale, 250, []string{j.filter})
			if err != nil {
				recordMPErr(err)
				return
			}
			addMP(j.isOnline, prods)
		}(job)
	}

	wg.Wait()

	if mpErr != nil && req.RequirePSMP {
		return nil, fmt.Errorf("playstation multiplayer enrichment: %w", mpErr)
	}

	sections := map[string][]Game{}
	extraConcepts := map[string]bool{}
	for _, res := range imResults {
		if res.err != nil {
			return nil, fmt.Errorf("playstation fetch %s: %w", res.target.section, res.err)
		}
		games := buildPSSection(res.target.section, res.target.tier, res.target.isTrial, res.games, onlineMPIDs, onlineMPName, localMPIDs, localMPName)
		if res.target.section == SectionPSCatalog {
			games = orderByGraphQLNewest(games, catalogOrder)
			for _, g := range games {
				extraConcepts[g.ItemID] = true
			}
		}
		sections[res.target.section] = games
	}

	// If both Extra Game Catalog and Trials were fetched, omit trials for games
	// already included in full in Extra so they aren't downgraded to "Trial".
	if len(extraConcepts) > 0 && len(sections[SectionPSTrials]) > 0 {
		filtered := sections[SectionPSTrials][:0]
		for _, g := range sections[SectionPSTrials] {
			if !extraConcepts[g.ItemID] {
				filtered = append(filtered, g)
			}
		}
		sections[SectionPSTrials] = filtered
	}

	return sections, nil
}

func (c *PSClient) fetchImagicList(ctx context.Context, locale, categoryList string) ([]psImagicGame, error) {
	games, status, err := c.fetchImagicOnce(ctx, locale, categoryList)
	if err != nil && status == http.StatusNotFound && locale != config.GameSubsDefaultLanguage {
		// Fall back to en-us if Sony doesn't publish a localized imagic list for the market.
		games, _, err = c.fetchImagicOnce(ctx, config.GameSubsDefaultLanguage, categoryList)
	}
	return games, err
}

func (c *PSClient) fetchImagicOnce(ctx context.Context, locale, categoryList string) ([]psImagicGame, int, error) {
	u := fmt.Sprintf("%s/bin/imagic/gameslist?locale=%s&categoryList=%s",
		strings.TrimRight(c.imagicBaseURL, "/"),
		url.QueryEscape(locale),
		url.QueryEscape(categoryList),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
	}
	var groups []psImagicGroup
	if err := json.Unmarshal(body, &groups); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode imagic %s: %w", categoryList, err)
	}
	var out []psImagicGame
	for _, grp := range groups {
		out = append(out, grp.Games...)
	}
	return out, resp.StatusCode, nil
}

func (c *PSClient) fetchGraphQLGrid(ctx context.Context, catID, locale string, size int, filterBy []string) ([]psGQLProduct, error) {
	if filterBy == nil {
		filterBy = []string{}
	}
	varsBytes, err := json.Marshal(map[string]any{
		"id":           catID,
		"pageArgs":     map[string]int{"size": size, "offset": 0},
		"sortBy":       nil,
		"filterBy":     filterBy,
		"facetOptions": []string{},
	})
	if err != nil {
		return nil, err
	}
	extBytes, err := json.Marshal(map[string]any{
		"persistedQuery": map[string]any{
			"version":    1,
			"sha256Hash": psGQLCategoryGridHash,
		},
	})
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("operationName", psGQLCategoryGridOp)
	params.Set("variables", string(varsBytes))
	params.Set("extensions", string(extBytes))

	u := fmt.Sprintf("%s/api/graphql/v1/op?%s", strings.TrimRight(c.graphqlBaseURL, "/"), params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-psn-store-locale-override", locale)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, trimSnippet(body))
	}
	var parsed struct {
		Data struct {
			CategoryGridRetrieve *struct {
				Products []psGQLProduct `json:"products"`
			} `json:"categoryGridRetrieve"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode graphql: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("graphql error: %s", parsed.Errors[0].Message)
	}
	if parsed.Data.CategoryGridRetrieve == nil {
		return nil, nil
	}
	return parsed.Data.CategoryGridRetrieve.Products, nil
}

func buildPSSection(
	section, tier string,
	isTrial bool,
	raw []psImagicGame,
	onlineMPIDs, onlineMPName, localMPIDs, localMPName map[string]bool,
) []Game {
	out := make([]Game, 0, len(raw))
	byID := make(map[string]int, len(raw))

	for _, r := range raw {
		title := strings.TrimSpace(firstNonEmpty(r.Name, r.NameEn))
		if title == "" {
			continue
		}
		itemID := ""
		if r.ConceptID > 0 {
			itemID = strconv.Itoa(r.ConceptID)
		} else if r.ProductID != "" {
			itemID = r.ProductID
		}
		if itemID == "" {
			continue
		}

		var onPS5, onPS4 bool
		for _, dev := range r.Device {
			switch strings.ToUpper(strings.TrimSpace(dev)) {
			case "PS5":
				onPS5 = true
			case "PS4":
				onPS4 = true
			}
		}

		genres := formatPSGenres(r.Genre)
		normName := normalizePSTitle(title)
		hasOnlineMP := onlineMPIDs[r.ProductID] || onlineMPName[normName]
		hasLocalMP := localMPIDs[r.ProductID] || localMPName[normName]

		// For Monthly Games (which don't have a Store GraphQL category UUID),
		// fall back to ESRB_USERS_INTERACT as a multiplayer signal.
		if section == SectionPSMonthly && !hasOnlineMP && r.AgeRating != nil {
			for _, el := range r.AgeRating.InteractiveElements {
				if strings.EqualFold(el.Name, "ESRB_USERS_INTERACT") {
					hasOnlineMP = true
					break
				}
			}
		}

		storeURL := strings.TrimSpace(r.ConceptURL)
		if storeURL == "" && r.ConceptID > 0 {
			storeURL = fmt.Sprintf("https://store.playstation.com/en-us/concept/%d", r.ConceptID)
		}

		g := Game{
			Service:     ServicePlayStation,
			ItemID:      itemID,
			ItemIDs:     []string{itemID},
			Title:       title,
			Categories:  genres,
			OnPS5:       onPS5,
			OnPS4:       onPS4,
			Cloud:       r.StreamingSupported,
			IsTrial:     isTrial,
			Tiers:       []string{tier},
			HasOnlineMP: hasOnlineMP,
			HasLocalMP:  hasLocalMP,
			ReleaseDate: parseCatalogTime(r.ReleaseDate),
			StoreURL:    storeURL,
			ImageURL:    normalizeImageURI(r.ImageURL),
		}

		if idx, exists := byID[itemID]; exists {
			prev := &out[idx]
			prev.OnPS5 = prev.OnPS5 || g.OnPS5
			prev.OnPS4 = prev.OnPS4 || g.OnPS4
			prev.Cloud = prev.Cloud || g.Cloud
			prev.HasOnlineMP = prev.HasOnlineMP || g.HasOnlineMP
			prev.HasLocalMP = prev.HasLocalMP || g.HasLocalMP
			prev.Categories = mergeStrings(prev.Categories, g.Categories)
			prev.ReleaseDate = earliestValidTime(prev.ReleaseDate, g.ReleaseDate)
			if prev.ImageURL == "" {
				prev.ImageURL = g.ImageURL
			}
			continue
		}

		byID[itemID] = len(out)
		out = append(out, g)
	}

	return out
}

// orderByGraphQLNewest bubbles titles returned by Sony's Game Catalog GraphQL
// query (which is sorted newest-added-to-PS-Plus first) to the front while
// keeping remaining imagic entries in their original order afterward.
func orderByGraphQLNewest(games []Game, gqlOrder []psGQLProduct) []Game {
	if len(games) <= 1 || len(gqlOrder) == 0 {
		return games
	}
	rankByName := make(map[string]int, len(gqlOrder))
	for i, p := range gqlOrder {
		n := normalizePSTitle(p.Name)
		if n != "" {
			if _, exists := rankByName[n]; !exists {
				rankByName[n] = i
			}
		}
	}

	type indexed struct {
		game Game
		rank int
		orig int
	}
	items := make([]indexed, len(games))
	for i, g := range games {
		r, ok := rankByName[normalizePSTitle(g.Title)]
		if !ok {
			r = len(gqlOrder) + i
		}
		items[i] = indexed{game: g, rank: r, orig: i}
	}
	slices.SortStableFunc(items, func(a, b indexed) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return a.orig - b.orig
	})
	out := make([]Game, len(items))
	for i, it := range items {
		out[i] = it.game
	}
	return out
}

var psGenreLabels = map[string]string{
	"ACTION":                "Action",
	"ADVENTURE":             "Adventure",
	"ARCADE":                "Arcade",
	"BRAIN_TRAINING":        "Brain Training",
	"CASUAL":                "Casual",
	"DRIVING_RACING":        "Racing",
	"FAMILY":                "Family",
	"FIGHTING":              "Fighting",
	"FIRST_PERSON_SHOOTER":  "Shooter",
	"FITNESS":               "Fitness",
	"HORROR":                "Horror",
	"MUSIC_RHYTHM":          "Music & Rhythm",
	"PARTY":                 "Party",
	"PUZZLE":                "Puzzle",
	"RACING":                "Racing",
	"ROLE_PLAYING_GAMES":    "RPG",
	"SHOOTER":               "Shooter",
	"SIMULATION":            "Simulation",
	"SIMULATOR":             "Simulation",
	"SPORT":                 "Sports",
	"SPORTS":                "Sports",
	"STRATEGY":              "Strategy",
	"UNIQUE":                "Unique",
}

func formatPSGenres(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, g := range raw {
		key := strings.ToUpper(strings.TrimSpace(g))
		if key == "" {
			continue
		}
		label, ok := psGenreLabels[key]
		if !ok {
			parts := strings.Split(strings.ToLower(key), "_")
			for i, p := range parts {
				if len(p) > 0 {
					parts[i] = strings.ToUpper(p[:1]) + p[1:]
				}
			}
			label = strings.Join(parts, " ")
		}
		if !seen[label] {
			seen[label] = true
			out = append(out, label)
		}
	}
	return out
}

func normalizePSTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "™", "")
	s = strings.ReplaceAll(s, "®", "")
	return strings.Join(strings.Fields(s), " ")
}

func resolvePSLocale(market, language string) string {
	lang := strings.ToLower(strings.TrimSpace(language))
	mkt := strings.ToLower(strings.TrimSpace(market))
	if lang != "" {
		if mkt == "" {
			return lang
		}
		// If language already matches market (e.g. en-gb + GB) or uses a custom
		// non-default locale (e.g. ja-jp), keep it. If market changed while
		// language stayed at en-us, adapt the region suffix (e.g. en-gb).
		prefix, suffix, ok := strings.Cut(lang, "-")
		if ok && suffix != mkt && lang == config.GameSubsDefaultLanguage {
			return prefix + "-" + mkt
		}
		return lang
	}
	if mkt != "" {
		return "en-" + mkt
	}
	return config.GameSubsDefaultLanguage
}

func hasPSTarget[T interface{ ~struct{ section, imagicList, tier string; isTrial bool } }](targets []T, section string) bool {
	for _, t := range targets {
		if struct{ section, imagicList, tier string; isTrial bool }(t).section == section {
			return true
		}
	}
	return false
}
