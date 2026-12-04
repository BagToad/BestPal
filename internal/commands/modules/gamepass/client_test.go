package gamepass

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

func TestClientFetchSnapshotHydrationAndSiblingDedupe(t *testing.T) {
	siglResponses := map[string][]map[string]string{
		siglConsoleAdded: {
			{"siglId": siglConsoleAdded, "title": "Recently added"},
			{"id": "ARC1"},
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
			{"id": "TROPCON"},
			{"id": "TBD1"},
		},
		siglPCComing: {
			{"siglId": siglPCComing, "title": "Coming to Game Pass"},
			{"id": "TROPPC"},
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
			id := r.URL.Query().Get("id")
			resp, ok := siglResponses[id]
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
			hyd := r.URL.Query().Get("hydration")
			switch hyd {
			case "MobileDetailsForConsole":
				prods := map[string]any{
					"ARC1": map[string]any{
						"StoreId":               "ARC1",
						"ProductTitle":          "ARC Raiders",
						"Categories":            []string{"Action & adventure", "Shooter"},
						"Attributes":            []map[string]string{{"Name": "XblOnlineCoop"}, {"Name": "XblCrossPlatformCoop"}},
						"ConsoleComingSoonDate": "2026-12-03T10:00:00Z",
						"OriginalReleaseDate":   "2025-10-30T10:00:00Z",
						"XPAEnabled":            true,
						"ImageTile":             map[string]string{"URI": "//store-images.s-microsoft.com/arc.jpg"},
					},
					"BF6CON": map[string]any{
						"StoreId":               "BF6CON",
						"ProductTitle":          "Battlefield™ 6",
						"Categories":            []string{"Shooter"},
						"Attributes":            []map[string]string{{"Name": "XblOnlineMultiPlayer"}},
						"ConsoleComingSoonDate": "",
						"IsEAPlay":              true,
					},
					"TROPCON": map[string]any{
						"StoreId":               "TROPCON",
						"ProductTitle":          "Tropico 7",
						"Categories":            []string{"Strategy"},
						"ConsoleComingSoonDate": "2027-01-28T14:00:00Z",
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
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterMap(prods, body.Products)})
			case "MobileDetailsForPC":
				prods := map[string]any{
					"ARC1": map[string]any{
						"StoreId":          "ARC1",
						"ProductTitle":     "ARC Raiders",
						"PCComingSoonDate": "2026-12-03T10:00:00Z",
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
						"Attributes":       []map[string]string{{"Name": "XblOnlineCoop"}},
						"PCComingSoonDate": "2026-12-03T18:00:00Z",
					},
					"TROPPC": map[string]any{
						"StoreId":          "TROPPC",
						"ProductTitle":     "Tropico 7 (PC)",
						"Categories":       []string{"Strategy"},
						"PCComingSoonDate": "2027-01-28T14:00:00Z",
					},
					"MSPC": map[string]any{
						"StoreId":      "MSPC",
						"ProductTitle": "Monster Sanctuary (Windows Version)",
						"Categories":   []string{"Role playing"},
					},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterMap(prods, body.Products)})
			case "RemoteLowJade0":
				prods := map[string]any{
					"ARC1": map[string]any{
						"StoreId":       "ARC1",
						"XCloudTitleId": "ARCRAIDERS",
						"Streamability": map[string]bool{"WithGPU": true},
					},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Products": filterMap(prods, body.Products)})
			default:
				http.Error(w, "bad hydration", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer catalogSrv.Close()

	dcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("bigIds"), ",")
		var out []any
		for _, id := range ids {
			switch id {
			case "ARC1":
				out = append(out, dcFixture(id, "2026-12-16T20:00:00Z", "CFQ7TTC0K6L8", "CFQ7TTC0KGQ8", "CFQ7TTC0P85B"))
			case "MSCON":
				out = append(out, dcFixture(id, "2026-12-10T00:00:00Z", "CFQ7TTC0K6L8", "CFQ7TTC0K5DJ"))
			case "MSPC":
				out = append(out, dcFixture(id, "2026-12-16T00:00:00Z", "CFQ7TTC0KGQ8", "CFQ7TTC0K5DJ"))
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Products": out})
	}))
	defer dcSrv.Close()

	client := &Client{
		httpClient:            catalogSrv.Client(),
		catalogBaseURL:        catalogSrv.URL,
		displayCatalogBaseURL: dcSrv.URL,
	}

	snap, err := client.FetchSnapshot(context.Background(), FetchRequest{
		List:               ListAll,
		Platforms:          "both",
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		Market:             "US",
		Language:           "en-us",
		RequireTiers:       true,
	})
	require.NoError(t, err)

	// Added: ARC Raiders + merged Battlefield 6 (console+PC) + Dumpster Gang (PC-only) = 3.
	added := snap.Sections[ListAdded]
	require.Len(t, added, 3)

	require.Equal(t, "ARC Raiders", added[0].Title)
	require.True(t, added[0].OnPC && added[0].OnXbox && added[0].Cloud && added[0].PlayAnywhere)
	require.True(t, added[0].HasOnlineCoop && added[0].HasCrossPlay)
	require.Equal(t, "https://store-images.s-microsoft.com/arc.jpg", added[0].ImageURL)
	require.Equal(t, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), added[0].JoinDate)
	require.True(t, added[0].LeaveDate.IsZero(), "non-leaving games must not populate LeaveDate from rolling license windows")
	require.True(t, added[0].MatchesTier(TierPremium))

	// Sibling console + PC edition merged into one entry using the cleaner title and PC join date.
	require.Equal(t, "Battlefield™ 6", added[1].Title)
	require.True(t, added[1].OnPC && added[1].OnXbox && added[1].IsEAPlay)
	require.ElementsMatch(t, []string{"BF6CON", "BF6PC"}, added[1].StoreIDs)
	require.Equal(t, time.Date(2026, 10, 13, 15, 0, 0, 0, time.UTC), added[1].JoinDate)

	// PC-only game gets join date from MobileDetailsForPC.
	require.Equal(t, "Dumpster Gang", added[2].Title)
	require.True(t, added[2].OnPC && !added[2].OnXbox)
	require.Equal(t, time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC), added[2].JoinDate)

	// Coming: Tropico 7 merged with Tropico 7 (PC); sentinel 9998-12-30 scrubbed to zero.
	coming := snap.Sections[ListComing]
	require.Len(t, coming, 2)
	require.Equal(t, "Tropico 7", coming[0].Title)
	require.True(t, coming[0].OnPC && coming[0].OnXbox)
	require.Equal(t, time.Date(2027, 1, 28, 14, 0, 0, 0, time.UTC), coming[0].ComingDate)
	require.Equal(t, "The Expanse", coming[1].Title)
	require.True(t, coming[1].ComingDate.IsZero(), "missing/sentinel coming date must stay zero (TBD), not fall back to OriginalReleaseDate")

	// Leaving: Monster Sanctuary merged with Windows Version, keeping earlier exit date (Dec 10).
	leaving := snap.Sections[ListLeaving]
	require.Len(t, leaving, 1)
	require.Equal(t, "Monster Sanctuary", leaving[0].Title)
	require.True(t, leaving[0].OnPC && leaving[0].OnXbox)
	require.ElementsMatch(t, []string{"MSCON", "MSPC"}, leaving[0].StoreIDs)
	require.Equal(t, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), leaving[0].LeaveDate)
	require.True(t, leaving[0].MatchesTier(TierEssential))
}

func TestClientFetchSnapshotPropagatesHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := &Client{
		httpClient:            srv.Client(),
		catalogBaseURL:        srv.URL,
		displayCatalogBaseURL: srv.URL,
	}

	_, err := client.FetchSnapshot(context.Background(), FetchRequest{List: ListAdded, Platforms: "console"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "503")
}

func filterMap(all map[string]any, wanted []string) map[string]any {
	out := map[string]any{}
	for _, id := range wanted {
		if v, ok := all[id]; ok {
			out[id] = v
		}
	}
	return out
}

func dcFixture(productID, endDate string, subBigIDs ...string) map[string]any {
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
