package gamesubs

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func embedRuneLen(e *discordgo.MessageEmbed) int {
	total := utf8.RuneCountInString(e.Title) + utf8.RuneCountInString(e.Description)
	if e.Footer != nil {
		total += utf8.RuneCountInString(e.Footer.Text)
	}
	if e.Author != nil {
		total += utf8.RuneCountInString(e.Author.Name)
	}
	for _, f := range e.Fields {
		total += utf8.RuneCountInString(f.Name) + utf8.RuneCountInString(f.Value)
	}
	return total
}

func assertValidDiscordMessages(t *testing.T, msgs []RenderedMessage) {
	t.Helper()
	require.NotEmpty(t, msgs)
	require.LessOrEqual(t, len(msgs), maxDigestMessages)
	for i, rm := range msgs {
		require.NotNil(t, rm.Message)
		require.NotNil(t, rm.Message.AllowedMentions)
		require.Empty(t, rm.Message.AllowedMentions.Parse)
		require.NotEmpty(t, rm.Message.Embeds)
		require.LessOrEqual(t, len(rm.Message.Embeds), 10)

		msgTotal := 0
		for j, e := range rm.Message.Embeds {
			require.LessOrEqual(t, utf8.RuneCountInString(e.Title), maxEmbedTitleLen, "msg %d embed %d title", i, j)
			require.LessOrEqual(t, utf8.RuneCountInString(e.Description), maxEmbedDescLen, "msg %d embed %d desc", i, j)
			require.LessOrEqual(t, len(e.Fields), maxEmbedFields, "msg %d embed %d field count", i, j)
			if e.Footer != nil {
				require.LessOrEqual(t, utf8.RuneCountInString(e.Footer.Text), maxEmbedFooterLen, "msg %d embed %d footer", i, j)
			}
			for k, f := range e.Fields {
				require.LessOrEqual(t, utf8.RuneCountInString(f.Name), maxEmbedFieldName, "msg %d embed %d field %d name", i, j, k)
				require.LessOrEqual(t, utf8.RuneCountInString(f.Value), maxEmbedFieldLen, "msg %d embed %d field %d value", i, j, k)
			}
			msgTotal += embedRuneLen(e)
		}
		require.LessOrEqual(t, msgTotal, maxMessageEmbedLen, "msg %d total embed runes exceeded safe budget", i)
	}
}

func TestRenderDigestMessagesPairsCompactServicesIntoOneMessage(t *testing.T) {
	digest := FilteredDigest{
		Criteria: FilterCriteria{Services: ServiceBoth, List: ListDigest, Market: "US"},
		Sections: []DigestSection{
			{
				Service:      ServiceXbox,
				Kind:         SectionXboxAdded,
				TotalMatched: 2,
				Games: []Game{
					{
						Service: ServiceXbox, ItemID: "X1", ItemIDs: []string{"X1"},
						Title: "ARC Raiders", OnPC: true, OnXbox: true, Cloud: true,
						Tiers: []string{XboxTierPremium, XboxTierUltimate, XboxTierPC},
						Categories: []string{"Shooter"}, HasOnlineCoop: true,
						JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
						StoreURL: "https://www.xbox.com/games/store/-/X1",
					},
					{
						Service: ServiceXbox, ItemID: "X2", ItemIDs: []string{"X2"},
						Title: "Hela", OnPC: true, OnXbox: true,
						Tiers: []string{XboxTierUltimate, XboxTierPC},
						Categories: []string{"Adventure"},
						JoinDate: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
						StoreURL: "https://www.xbox.com/games/store/-/X2",
					},
				},
			},
			{
				Service:      ServicePlayStation,
				Kind:         SectionPSMonthly,
				TotalMatched: 1,
				Games: []Game{
					{
						Service: ServicePlayStation, ItemID: "10009018", ItemIDs: []string{"10009018"},
						Title: "Tony Hawk 3+4", OnPS5: true, OnPS4: true,
						Tiers: []string{PSTierEssential}, Categories: []string{"Sports"},
						StoreURL: "https://store.playstation.com/en-us/concept/10009018",
					},
				},
			},
		},
	}

	msgs := RenderDigestMessages(digest, false)
	assertValidDiscordMessages(t, msgs)
	require.Len(t, msgs, 1, "compact Xbox + PS Plus embeds should fit cleanly in one message")
	require.Len(t, msgs[0].Message.Embeds, 2)
	require.Equal(t, xboxGreenColor, msgs[0].Message.Embeds[0].Color)
	require.Equal(t, playStationBlueColor, msgs[0].Message.Embeds[1].Color)
	require.Contains(t, msgs[0].Message.Embeds[0].Description, "1 Premium+")
	require.Contains(t, msgs[0].Message.Embeds[0].Description, "1 Ultimate / PC")
	require.Contains(t, msgs[0].Message.Embeds[1].Description, "1 Essential+")
	require.Contains(t, msgs[0].Message.Embeds[0].Fields[0].Value, "`Premium+`")
	require.Contains(t, msgs[0].Message.Embeds[1].Fields[0].Value, "`Essential+`")
	require.Len(t, msgs[0].ShownItems, 3)
}

func TestRenderDigestMessagesSplitsAcrossMultipleMessagesAndTracksExactShownItems(t *testing.T) {
	// Generate 45 bulky Xbox games + 45 bulky PlayStation games (far exceeding 1 embed / 6000 chars).
	var xboxGames, psGames []Game
	for i := 1; i <= 45; i++ {
		xboxGames = append(xboxGames, Game{
			Service: ServiceXbox, ItemID: fmt.Sprintf("X%03d", i), ItemIDs: []string{fmt.Sprintf("X%03d", i)},
			Title:         fmt.Sprintf("Xbox Long Title Entry Number %02d [Special]", i),
			OnPC:          true, OnXbox: true, Cloud: true,
			Tiers:         []string{XboxTierPremium, XboxTierUltimate, XboxTierPC},
			Categories:    []string{"Action & adventure", "Role playing"},
			HasOnlineCoop: true, HasCrossPlay: true,
			JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			StoreURL: fmt.Sprintf("https://www.xbox.com/games/store/-/X%03d", i),
		})
		psGames = append(psGames, Game{
			Service: ServicePlayStation, ItemID: fmt.Sprintf("PS%03d", i), ItemIDs: []string{fmt.Sprintf("PS%03d", i)},
			Title:      fmt.Sprintf("PlayStation Long Title Entry Number %02d *Deluxe*", i),
			OnPS5:      true, OnPS4: true, Cloud: true,
			Tiers:      []string{PSTierExtra},
			Categories: []string{"Action", "RPG"},
			HasOnlineMP: true,
			StoreURL:   fmt.Sprintf("https://store.playstation.com/en-us/concept/%d", 10000+i),
		})
	}

	digest := FilteredDigest{
		Criteria: FilterCriteria{Services: ServiceBoth, List: ListDigest, Market: "US"},
		Sections: []DigestSection{
			{Service: ServiceXbox, Kind: SectionXboxAdded, Games: xboxGames, TotalMatched: len(xboxGames), AllMatched: xboxGames},
			{Service: ServicePlayStation, Kind: SectionPSCatalog, Games: psGames, TotalMatched: len(psGames), AllMatched: psGames},
		},
	}

	msgs := RenderDigestMessages(digest, true)
	assertValidDiscordMessages(t, msgs)
	require.Greater(t, len(msgs), 1, "90 bulky titles must split cleanly across multiple messages")

	// Verify BOTH Xbox and PlayStation appear (Xbox cannot starve PlayStation).
	seenXbox, seenPS := 0, 0
	var allText strings.Builder
	for idx, rm := range msgs {
		lastEmbed := rm.Message.Embeds[len(rm.Message.Embeds)-1]
		require.Contains(t, lastEmbed.Footer.Text, fmt.Sprintf("Part %d/%d", idx+1, len(msgs)))
		for _, it := range rm.ShownItems {
			if it.ListKind == SectionXboxAdded {
				seenXbox++
			}
			if it.ListKind == SectionPSCatalog {
				seenPS++
			}
		}
		for _, e := range rm.Message.Embeds {
			for _, f := range e.Fields {
				allText.WriteString(f.Value)
				allText.WriteByte('\n')
			}
		}
	}
	require.Equal(t, 45, seenXbox, "all 45 Xbox titles should fit across split messages")
	require.Equal(t, 45, seenPS, "all 45 PlayStation titles should fit across split messages")
	require.Contains(t, allText.String(), `\[Special\]`)
	require.Contains(t, allText.String(), `\*Deluxe\*`)
}

func TestRenderDigestMessagesExcludesTruncatedTitlesFromShownItems(t *testing.T) {
	// 250 long titles will overflow maxDigestMessages (5) and must stop cleanly
	// without claiming omitted games in ShownItems.
	games := make([]Game, 250)
	for i := range games {
		games[i] = Game{
			Service: ServiceXbox, ItemID: fmt.Sprintf("HUGE%03d", i), ItemIDs: []string{fmt.Sprintf("HUGE%03d", i)},
			Title:         fmt.Sprintf("Extremely Verbose Game Pass Catalog Entry Number %03d Edition", i),
			OnPC:          true, OnXbox: true, Cloud: true,
			Tiers:         []string{XboxTierUltimate, XboxTierPC},
			Categories:    []string{"Role playing"},
			HasOnlineCoop: true, HasLocalCoop: true, HasCrossPlay: true,
			JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			StoreURL: fmt.Sprintf("https://www.xbox.com/games/store/-/HUGE%03d", i),
		}
	}

	msgs := RenderDigestMessages(FilteredDigest{
		Criteria: FilterCriteria{Services: ServiceXbox, List: ListXboxAdded, Market: "US"},
		Sections: []DigestSection{{Service: ServiceXbox, Kind: SectionXboxAdded, Games: games, TotalMatched: len(games), AllMatched: games}},
	}, true)
	assertValidDiscordMessages(t, msgs)
	require.Len(t, msgs, maxDigestMessages)

	shownCount := 0
	for _, rm := range msgs {
		shownCount += len(rm.ShownItems)
	}
	require.Greater(t, shownCount, 100)
	require.Less(t, shownCount, len(games), "some games should be omitted at the 5-message safety cap")

	lastEmbed := msgs[len(msgs)-1].Message.Embeds[len(msgs[len(msgs)-1].Message.Embeds)-1]
	lastField := lastEmbed.Fields[len(lastEmbed.Fields)-1]
	require.Contains(t, lastField.Value, "more")
}

func TestParseDateBoundAndTierFilters(t *testing.T) {
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	d, err := ParseDateBound("month", now, time.UTC, false)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), d)

	snap := &Snapshot{
		Sections: map[string][]Game{
			SectionXboxAdded: {
				{
					Service: ServiceXbox, ItemID: "XESS", ItemIDs: []string{"XESS"}, Title: "Morrowind",
					OnPC: true, OnXbox: true, Tiers: []string{XboxTierEssential, XboxTierPremium, XboxTierUltimate, XboxTierPC},
					JoinDate: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
				},
				{
					Service: ServiceXbox, ItemID: "XULT", ItemIDs: []string{"XULT"}, Title: "Hela",
					OnPC: true, OnXbox: true, Tiers: []string{XboxTierUltimate, XboxTierPC},
					JoinDate: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
				},
			},
			SectionPSMonthly: {
				{
					Service: ServicePlayStation, ItemID: "PS1", ItemIDs: []string{"PS1"}, Title: "Tony Hawk 3+4",
					OnPS5: true, OnPS4: true, Tiers: []string{PSTierEssential},
					ReleaseDate: time.Date(2025, 7, 8, 0, 0, 0, 0, time.UTC),
				},
			},
			SectionPSClassics: {
				{
					Service: ServicePlayStation, ItemID: "PS2", ItemIDs: []string{"PS2"}, Title: "Sly Cooper",
					OnPS5: true, Tiers: []string{PSTierPremium},
					ReleaseDate: time.Date(2024, 6, 11, 0, 0, 0, 0, time.UTC),
				},
			},
		},
	}

	// Cross-service "essential" + since:month keeps Xbox Essential (Dec 2) AND PS Monthly (Dec 2026 lineup even though released in 2025).
	fd := ApplyFilters(snap, FilterCriteria{
		Services: ServiceBoth,
		List:     ListDigest,
		Tier:     TierFilterEssential,
		Since:    d,
	}, nil, now, time.UTC)
	require.Len(t, fd.Sections, 2)
	require.Equal(t, "XESS", fd.Sections[0].Games[0].ItemID)
	require.Equal(t, "PS1", fd.Sections[1].Games[0].ItemID)

	// Xbox Ultimate-only returns only Hela (excludes Essential/Premium and PS games).
	fd = ApplyFilters(snap, FilterCriteria{
		Services: ServiceBoth,
		List:     ListDigest,
		Tier:     TierFilterXboxUltOnly,
	}, nil, now, time.UTC)
	require.Len(t, fd.Sections, 1)
	require.Len(t, fd.Sections[0].Games, 1)
	require.Equal(t, "XULT", fd.Sections[0].Games[0].ItemID)

	// PS Premium-only returns only Sly Cooper.
	fd = ApplyFilters(snap, FilterCriteria{
		Services: ServiceBoth,
		List:     ListDigest,
		Tier:     TierFilterPSPremiumOnly,
	}, nil, now, time.UTC)
	require.Len(t, fd.Sections, 1)
	require.Len(t, fd.Sections[0].Games, 1)
	require.Equal(t, "PS2", fd.Sections[0].Games[0].ItemID)
}
