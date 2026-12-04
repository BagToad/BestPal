package gamepass

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestParseDateBound(t *testing.T) {
	now := time.Date(2026, 12, 3, 15, 30, 0, 0, time.UTC)

	d, err := ParseDateBound("2026-12-01", now, time.UTC, false)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), d)

	d, err = ParseDateBound("2026-12-03", now, time.UTC, true)
	require.NoError(t, err)
	require.Equal(t, 23, d.Hour())
	require.Equal(t, 59, d.Minute())

	d, err = ParseDateBound("month", now, time.UTC, false)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), d)

	d, err = ParseDateBound("7d", now, time.UTC, false)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), d)

	d, err = ParseDateBound("2w", now, time.UTC, true)
	require.NoError(t, err)
	require.Equal(t, 17, d.Day())
	require.Equal(t, time.December, d.Month())

	_, err = ParseDateBound("yesterday-ish", now, time.UTC, false)
	require.Error(t, err)
}

func TestApplyFiltersCriteriaAndUnseen(t *testing.T) {
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	snap := &Snapshot{
		Sections: map[string][]Game{
			ListAdded: {
				{
					StoreID: "A1", StoreIDs: []string{"A1"}, Title: "ARC Raiders",
					OnPC: true, OnXbox: true, Cloud: true, PlayAnywhere: true,
					Categories: []string{"Shooter"}, Tiers: []string{TierUltimate, TierPC, TierPremium},
					HasOnlineCoop: true, HasCrossPlay: true,
					JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
				},
				{
					StoreID: "A2", StoreIDs: []string{"A2", "A2PC"}, Title: "Old RPG",
					OnPC: true, OnXbox: true,
					Categories: []string{"Role playing"}, Tiers: []string{TierEssential},
					HasSinglePlayer: true,
					JoinDate:        time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC),
				},
			},
			ListComing: {
				{
					StoreID: "C1", StoreIDs: []string{"C1"}, Title: "Tomorrow Co-op",
					OnPC: true, HasOnlineCoop: true,
					ComingDate: time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC),
				},
				{
					StoreID: "C2", StoreIDs: []string{"C2"}, Title: "Next Year Game",
					OnXbox:     true,
					ComingDate: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
				},
			},
			ListLeaving: {
				{
					StoreID: "L1", StoreIDs: []string{"L1"}, Title: "Leaving Soon",
					OnXbox:    true,
					LeaveDate: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
				},
			},
		},
	}

	// Days=7: includes Dec 3 added, Dec 4 coming, Dec 9 leaving; excludes Nov 10 added & Feb 2027 coming.
	d := ApplyFilters(snap, FilterCriteria{
		List:               ListAll,
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		Days:               7,
		MaxItems:           10,
	}, nil, now, time.UTC)
	require.Len(t, d.Sections, 3)
	require.Len(t, d.Sections[0].Games, 1)
	require.Equal(t, "A1", d.Sections[0].Games[0].StoreID)
	require.Len(t, d.Sections[1].Games, 1)
	require.Equal(t, "C1", d.Sections[1].Games[0].StoreID)
	require.Len(t, d.Sections[2].Games, 1)
	require.Equal(t, "L1", d.Sections[2].Games[0].StoreID)

	// Attribute filters: coop + cloud + play_anywhere + tier + category.
	yes := true
	d = ApplyFilters(snap, FilterCriteria{
		List:         ListAdded,
		Multiplayer:  MultiplayerCoop,
		Tier:         TierPremium,
		Category:     "shoot",
		PlayAnywhere: &yes,
		Cloud:        &yes,
	}, nil, now, time.UTC)
	require.Len(t, d.Sections, 1)
	require.Len(t, d.Sections[0].Games, 1)
	require.Equal(t, "A1", d.Sections[0].Games[0].StoreID)

	// Unseen diff recognizes sibling Store IDs.
	seen := map[string]map[string]bool{
		ListAdded: {"A2PC": true},
	}
	d = ApplyFilters(snap, FilterCriteria{
		List:       ListAdded,
		OnlyUnseen: true,
	}, seen, now, time.UTC)
	require.Len(t, d.Sections, 1)
	require.Len(t, d.Sections[0].Games, 1)
	require.Equal(t, "A1", d.Sections[0].Games[0].StoreID)
}

func TestRenderDigestEmbedRespectsLimitsAndEscapesMarkdown(t *testing.T) {
	var many []Game
	for i := range 40 {
		many = append(many, Game{
			StoreID:       fmt.Sprintf("ID%02d", i),
			StoreIDs:      []string{fmt.Sprintf("ID%02d", i)},
			Title:         fmt.Sprintf("Game [%d] *Special* %s", i, strings.Repeat("X", 20)),
			OnPC:          true,
			OnXbox:        true,
			Cloud:         true,
			Categories:    []string{"Action & adventure", "Shooter"},
			HasOnlineCoop: true,
			HasCrossPlay:  true,
			JoinDate:      time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			ImageURL:      "https://store-images.s-microsoft.com/thumb.jpg",
		})
	}

	digest := FilteredDigest{
		Criteria: FilterCriteria{List: ListAdded, Market: "US", Platforms: "both"},
		Sections: []DigestSection{{Kind: ListAdded, Games: many[:25], TotalMatched: len(many)}},
	}

	msg := RenderDigestMessage(digest, true)
	require.NotNil(t, msg.AllowedMentions)
	require.Empty(t, msg.AllowedMentions.Parse)
	require.Len(t, msg.Embeds, 1)

	embed := msg.Embeds[0]
	require.Equal(t, "https://store-images.s-microsoft.com/thumb.jpg", embed.Thumbnail.URL)
	require.Greater(t, len(embed.Fields), 1)
	totalLen := utf8.RuneCountInString(embed.Title) + utf8.RuneCountInString(embed.Footer.Text)
	for _, f := range embed.Fields {
		require.LessOrEqual(t, utf8.RuneCountInString(f.Value), maxEmbedFieldLen)
		totalLen += utf8.RuneCountInString(f.Name) + utf8.RuneCountInString(f.Value)
	}
	require.LessOrEqual(t, totalLen, maxEmbedTotalLen)
	require.Contains(t, embed.Fields[0].Value, `Game \[0\] \*Special\*`)
	require.Contains(t, embed.Fields[len(embed.Fields)-1].Value, "more...*")
}
