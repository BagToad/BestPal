package gamesubs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestXboxClientHydrationTiersSectionDateIsolationAndDedupe(t *testing.T) {
	siglResponses := map[string][]map[string]string{
		siglConsoleAdded: {
			{"siglId": siglConsoleAdded, "title": "Recently added"},
			{"id": "ARC1"},
			{"id": "SPLIT1"}, // Added on console, Coming Soon on PC!
			{"id": "BF6CON"},
		},
		siglPCAdded: {
			{"siglId": siglPCAdded, "title": "Recently added"},
			{"id": "ARC1"},
			{"id": "BF6PC"},
			{"id": "DUMP1"},
		},
		siglConsoleComing: {
			{"siglId": siglConsoleComing, "title": "Coming to Game Pass"},
			{"id": "TBD1"},
		},
		siglPCComing: {
			{"siglId": siglPCComing, "title": "Coming to Game Pass"},
			{"id": "SPLIT1"}, // Coming Soon on PC while already Added on console!
		},
		siglConsoleLeaving: {
			{"siglId": siglConsoleLeaving, "title": "Leaving soon"},
			{"id": "MSCON"},
		},
		siglPCLeaving: {
			{"siglId": siglPCLeaving, "title": "Leaving soon"},
			{"id": "MSPC"},
		},
	}

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sigls/v2":
			resp, ok := siglResponses[r.URL.Query().Get("id")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/products":
			var body struct {
				Products []string `json:"Products"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			switch r.URL.Query().Get("hydration") {
			case "MobileDetailsForConsole":
				prods := map[string]any{
					"ARC1": map[string]any{
						"StoreId":               "ARC1",
						"ProductTitle":          "ARC Raiders",
						"Categories":            []string{"Action & adventure", "Shooter"},
						"Attributes":            []map[string]string{{"Name": "XblOnlineCoop"}, {"Name": "XblCrossPlatformCoop"}},
						"ConsoleComingSoonDate": "2026-12-03T10:00:00Z",
						"XPAEnabled":            true,
						"ImageTile":             map[string]string{"URI": "//store-images.s-microsoft.com/arc.jpg"},
					},
					"SPLIT1": map[string]any{
						"StoreId":               "SPLIT1",
						"ProductTitle":          "Split Platform Game",
						"Categories":            []string{"Strategy"},
						"ConsoleComingSoonDate": "2026-11-15T10:00:00Z",
					},
					"BF6CON": map[string]any{
						"StoreId":      "BF6CON",
						"ProductTitle": "Battlefield™ 6",
						"Categories":   []string{"Shooter"},
						"IsEAPlay":     true,
					},
					"TBD1": map[string]any{
						"StoreId":               "TBD1",
						"ProductTitle":          "The Expanse",
						"Categories":            []string{"Role playing"},
						"ConsoleComingSoonDate": "9998-12-30T00:00:00Z",
						"OriginalReleaseDate":   "2019-05-01T00:00:00Z",
					},
					"MSCON": map[string]any{
						"StoreId":      "MSCON",
						"ProductTitle": "Monster Sanctuary",
						"Categories":   []string{"Role playing"},
					},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterJSONMap(prods, body.Products)})
			case "MobileDetailsForPC":
				prods := map[string]any{
					"ARC1": map[string]any{
						"StoreId":          "ARC1",
						"ProductTitle":     "ARC Raiders",
						"PCComingSoonDate": "2026-12-03T10:00:00Z",
					},
					"SPLIT1": map[string]any{
						"StoreId":          "SPLIT1",
						"ProductTitle":     "Split Platform Game",
						"Categories":       []string{"Strategy"},
						"PCComingSoonDate": "2027-01-20T10:00:00Z",
					},
					"BF6PC": map[string]any{
						"StoreId":          "BF6PC",
						"ProductTitle":     "Battlefield™ 6 - PC",
						"Categories":       []string{"Shooter"},
						"PCComingSoonDate": "2026-10-13T15:00:00Z",
						"IsEAPlay":         true,
					},
					"DUMP1": map[string]any{
						"StoreId":          "DUMP1",
						"ProductTitle":     "Dumpster Gang",
						"Categories":       []string{"Simulation"},
						"PCComingSoonDate": "2026-12-03T18:00:00Z",
					},
					"MSPC": map[string]any{
						"StoreId":      "MSPC",
						"ProductTitle": "Monster Sanctuary (Windows Version)",
						"Categories":   []string{"Role playing"},
					},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterJSONMap(prods, body.Products)})
			case "RemoteLowJade0":
				prods := map[string]any{
					"ARC1": map[string]any{"StoreId": "ARC1", "XCloudTitleId": "ARCRAIDERS"},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterJSONMap(prods, body.Products)})
			}
		}
	}))
	defer catalogSrv.Close()

	dcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("bigIds"), ",")
		var out []any
		for _, id := range ids {
			switch id {
			case "ARC1":
				out = append(out, xboxDCFixture(id, "2026-12-16T20:00:00Z", "CFQ7TTC0K6L8", "CFQ7TTC0KGQ8", "CFQ7TTC0P85B"))
			case "SPLIT1":
				out = append(out, xboxDCFixture(id, "2027-12-01T00:00:00Z", "CFQ7TTC0K6L8"))
			case "DUMP1":
				out = append(out, xboxDCFixture(id, "2027-12-01T00:00:00Z", "CFQ7TTC0KGQ8"))
			case "MSCON":
				out = append(out, xboxDCFixture(id, "2026-12-10T00:00:00Z", "CFQ7TTC0K5DJ", "CFQ7TTC0P85B", "CFQ7TTC0K6L8"))
			case "MSPC":
				out = append(out, xboxDCFixture(id, "2026-12-16T00:00:00Z", "CFQ7TTC0K5DJ", "CFQ7TTC0KGQ8"))
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Products": out})
	}))
	defer dcSrv.Close()

	client := &XboxClient{
		httpClient:            catalogSrv.Client(),
		catalogBaseURL:        catalogSrv.URL,
		displayCatalogBaseURL: dcSrv.URL,
	}

	// Note: RequireXboxTiers is false — DisplayCatalog should STILL populate tiers on all live sections.
	sections, err := client.Fetch(context.Background(), FetchRequest{
		Services:           ServiceXbox,
		List:               ListDigest,
		XboxPlatforms:      "both",
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
	})
	require.NoError(t, err)

	added := sections[SectionXboxAdded]
	require.Len(t, added, 4)

	// ARC Raiders: Premium+ tier populated without needing RequireXboxTiers.
	require.Equal(t, "ARC Raiders", added[0].Title)
	require.Equal(t, "Premium+", added[0].TierBadge())
	require.True(t, added[0].MatchesTier(TierFilterXboxPremium))
	require.False(t, added[0].MatchesTier(TierFilterXboxEssential))
	require.False(t, added[0].MatchesTier(TierFilterXboxUltOnly))
	require.True(t, added[0].LeaveDate.IsZero(), "rolling license window on Added game must not become LeaveDate")

	// SPLIT1 in Added (console only) must use Nov 15 console date, NOT Jan 2027 PC coming-soon date!
	require.Equal(t, "Split Platform Game", added[1].Title)
	require.True(t, added[1].OnXbox && !added[1].OnPC)
	require.Equal(t, time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC), added[1].JoinDate)
	require.Equal(t, "Ultimate", added[1].TierBadge())
	require.True(t, added[1].MatchesTier(TierFilterXboxUltOnly))

	// Sibling Battlefield 6 merged cleanly.
	require.Equal(t, "Battlefield™ 6", added[2].Title)
	require.ElementsMatch(t, []string{"BF6CON", "BF6PC"}, added[2].ItemIDs)
	require.Equal(t, "Ultimate / EA Play", added[2].TierBadge())

	// PC-only Dumpster Gang.
	require.Equal(t, "Dumpster Gang", added[3].Title)
	require.Equal(t, "PC / Ultimate", added[3].TierBadge())
	require.True(t, added[3].MatchesTier(TierFilterXboxPC))

	// Coming Soon: TBD1 keeps zero ComingDate (never falls back to 2019 OriginalReleaseDate);
	// SPLIT1 (PC only in Coming) uses Jan 2027 PC date, NOT Nov 2026 console date!
	coming := sections[SectionXboxComing]
	require.Len(t, coming, 2)
	require.Equal(t, "The Expanse", coming[0].Title)
	require.True(t, coming[0].ComingDate.IsZero())
	require.Equal(t, "Split Platform Game", coming[1].Title)
	require.True(t, coming[1].OnPC && !coming[1].OnXbox)
	require.Equal(t, time.Date(2027, 1, 20, 10, 0, 0, 0, time.UTC), coming[1].ComingDate)

	// Leaving Soon: Monster Sanctuary merged with Windows Version, Essential+ tier & earlier Dec 10 exit date.
	leaving := sections[SectionXboxLeaving]
	require.Len(t, leaving, 1)
	require.Equal(t, "Monster Sanctuary", leaving[0].Title)
	require.Equal(t, "Essential+", leaving[0].TierBadge())
	require.Equal(t, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), leaving[0].LeaveDate)
}

func TestPSClientDedupeGraphQLOrderingMPAndTrialSuppression(t *testing.T) {
	imagicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cat := r.URL.Query().Get("categoryList")
		switch cat {
		case psImagicMonthly:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"catalogKey": "T", "games": []map[string]any{
					{
						"conceptId": 10009018, "name": "Tony Hawk 3+4", "conceptUrl": "https://store.playstation.com/en-us/concept/10009018",
						"device": []string{"PS4", "PS5"}, "genre": []string{"SPORTS"}, "productId": "UP-TH34",
						"ageRating": map[string]any{"interactiveElements": []map[string]string{{"name": "ESRB_USERS_INTERACT"}}},
					},
				}},
			})
		case psImagicCatalog:
			// A-Z order in imagic, with a duplicate conceptId for PS4 & PS5 editions.
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"catalogKey": "A", "games": []map[string]any{
					{"conceptId": 100, "name": "Alpha Older Game", "device": []string{"PS4"}, "genre": []string{"ACTION"}, "productId": "P-ALPHA-4"},
					{"conceptId": 100, "name": "Alpha Older Game", "device": []string{"PS5"}, "genre": []string{"ADVENTURE"}, "productId": "P-ALPHA-5"},
				}},
				{"catalogKey": "D", "games": []map[string]any{
					{"conceptId": 200, "name": "Death Stranding 2", "device": []string{"PS5"}, "genre": []string{"ACTION"}, "productId": "P-DS2", "streamingSupported": true},
				}},
			})
		case psImagicClassics:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"catalogKey": "S", "games": []map[string]any{
					{"conceptId": 300, "name": "Sly Cooper", "device": []string{"PS4", "PS5"}, "genre": []string{"ACTION"}, "productId": "P-SLY"},
				}},
			})
		case psImagicTrials:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"catalogKey": "D", "games": []map[string]any{
					{"conceptId": 200, "name": "Death Stranding 2", "device": []string{"PS5"}, "genre": []string{"ACTION"}, "productId": "P-DS2"}, // overlaps Extra -> should be suppressed
					{"conceptId": 400, "name": "Baldur's Gate 3", "device": []string{"PS5"}, "genre": []string{"ROLE_PLAYING_GAMES"}, "productId": "P-BG3"},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer imagicSrv.Close()

	gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vars := r.URL.Query().Get("variables")
		var prods []map[string]string
		switch {
		case strings.Contains(vars, psCatGameCatalog) && strings.Contains(vars, "ONLINE_MULTI_PLAYER_SUPPORTED"):
			prods = []map[string]string{{"id": "P-DS2", "name": "Death Stranding 2"}}
		case strings.Contains(vars, psCatGameCatalog) && strings.Contains(vars, "LOCAL_MULTI_PLAYER_SUPPORTED"):
			prods = []map[string]string{}
		case strings.Contains(vars, psCatGameCatalog):
			// Newest-added-first order puts Death Stranding 2 ahead of Alpha Older Game.
			prods = []map[string]string{
				{"id": "P-DS2", "name": "Death Stranding 2"},
				{"id": "P-ALPHA-5", "name": "Alpha Older Game"},
			}
		case strings.Contains(vars, psCatClassics) && strings.Contains(vars, "LOCAL_MULTI_PLAYER_SUPPORTED"):
			prods = []map[string]string{{"id": "P-SLY", "name": "Sly Cooper"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"categoryGridRetrieve": map[string]any{"products": prods},
			},
		})
	}))
	defer gqlSrv.Close()

	ps := &PSClient{
		httpClient:     imagicSrv.Client(),
		imagicBaseURL:  imagicSrv.URL,
		graphqlBaseURL: gqlSrv.URL,
	}

	sections, err := ps.Fetch(context.Background(), FetchRequest{
		Services:        ServicePlayStation,
		List:            ListDigest,
		IncludePSTrials: true,
		Market:          "US",
		Language:        "en-us",
	})
	require.NoError(t, err)

	// Monthly Games: Essential+ + online MP via ESRB_USERS_INTERACT.
	monthly := sections[SectionPSMonthly]
	require.Len(t, monthly, 1)
	require.Equal(t, "Essential+", monthly[0].TierBadge())
	require.True(t, monthly[0].HasOnlineMP)

	// Game Catalog: deduplicated conceptId 100 (merged PS4+PS5), ordered newest-first (DS2 before Alpha), Extra+ tier.
	catalog := sections[SectionPSCatalog]
	require.Len(t, catalog, 2)
	require.Equal(t, "Death Stranding 2", catalog[0].Title)
	require.Equal(t, "Extra+", catalog[0].TierBadge())
	require.True(t, catalog[0].HasOnlineMP && catalog[0].Cloud)
	require.Equal(t, "Alpha Older Game", catalog[1].Title)
	require.True(t, catalog[1].OnPS4 && catalog[1].OnPS5)

	// Classics: Premium tier + local MP from GraphQL.
	classics := sections[SectionPSClassics]
	require.Len(t, classics, 1)
	require.Equal(t, "Premium", classics[0].TierBadge())
	require.True(t, classics[0].HasLocalMP)

	// Trials: DS2 suppressed because it's already a full Extra game; BG3 remains as Premium Trial.
	trials := sections[SectionPSTrials]
	require.Len(t, trials, 1)
	require.Equal(t, "Baldur's Gate 3", trials[0].Title)
	require.Equal(t, "Premium Trial", trials[0].TierBadge())
}

func TestCompositeClientDegradesGracefullyWhenOneServiceFails(t *testing.T) {
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	okPS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"catalogKey": "A", "games": []map[string]any{
				{"conceptId": 1, "name": "Amnesia", "device": []string{"PS4"}, "genre": []string{"HORROR"}},
			}},
		})
	}))
	defer okPS.Close()

	c := &Client{
		Xbox: &XboxClient{httpClient: failSrv.Client(), catalogBaseURL: failSrv.URL, displayCatalogBaseURL: failSrv.URL},
		PS:   &PSClient{httpClient: okPS.Client(), imagicBaseURL: okPS.URL, graphqlBaseURL: failSrv.URL},
	}

	snap, err := c.FetchSnapshot(context.Background(), FetchRequest{Services: ServiceBoth, List: ListDigest})
	require.NoError(t, err)
	require.Len(t, snap.Warnings, 1)
	require.Contains(t, snap.Warnings[0], "Xbox Game Pass unavailable")
	require.NotEmpty(t, snap.Sections[SectionPSMonthly])
}

func filterJSONMap(all map[string]any, wanted []string) map[string]any {
	out := map[string]any{}
	for _, id := range wanted {
		if v, ok := all[id]; ok {
			out[id] = v
		}
	}
	return out
}

func xboxDCFixture(productID, endDate string, subBigIDs ...string) map[string]any {
	var avs []any
	for _, sub := range subBigIDs {
		avs = append(avs, map[string]any{
			"Actions": []string{"License", "Browse", "Details"},
			"Conditions": map[string]any{
				"StartDate": "2026-12-01T00:00:00Z",
				"EndDate":   endDate,
			},
			"OrderManagementData": map[string]any{
				"Price": map[string]any{"ListPrice": 0},
			},
			"Remediations": []map[string]string{{"BigId": sub}},
		})
	}
	return map[string]any{
		"ProductId": productID,
		"DisplaySkuAvailabilities": []any{
			map[string]any{"Availabilities": avs},
		},
	}
}
