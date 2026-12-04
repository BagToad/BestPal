package gamesubs

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

const (
	xboxGreenColor       = 0x107C10
	playStationBlueColor = 0x003791
	neutralColor         = 0x5865F2

	maxEmbedFieldLen   = 1024
	maxEmbedFieldName  = 256
	maxEmbedTitleLen   = 256
	maxEmbedDescLen    = 4096
	maxEmbedFooterLen  = 2048
	maxEmbedFields     = 25
	maxMessageEmbedLen = 5600 // conservative ceiling under Discord's 6000-char total embed budget per message
	maxDigestMessages  = 5    // prevent channel flooding on huge unfiltered queries
	partSuffixReserve  = 20   // headroom for " · Part X/Y" appended after splitting
)

var markdownEscaper = strings.NewReplacer(
	"\\", "\\\\",
	"*", "\\*",
	"_", "\\_",
	"~", "\\~",
	"`", "\\`",
	"|", "\\|",
	"[", "\\[",
	"]", "\\]",
	"(", "\\(",
	")", "\\)",
	"<", "\\<",
	">", "\\>",
	"\r", " ",
	"\n", " ",
)

func escapeMarkdown(s string) string {
	return markdownEscaper.Replace(s)
}

// RenderedItem identifies a single game that actually appeared in a rendered
// Discord message, so callers only mark delivered titles as seen.
type RenderedItem struct {
	ListKind string
	ItemIDs  []string
	Title    string
}

// RenderedMessage is one Discord message payload plus the exact games rendered
// inside it.
type RenderedMessage struct {
	Message    *discordgo.MessageSend
	ShownItems []RenderedItem
}

// RenderDigestMessages formats a FilteredDigest into one or more Discord
// messages. Every returned message satisfies all Discord embed limits:
// <= 1024 runes per field, <= 25 fields per embed, and <= 5600 total runes
// across all embeds in a single message.
//
// Each service (Xbox Game Pass, PlayStation Plus) gets its own color-coded
// embed with a tier breakdown summary in its description. When both services
// fit within one message budget they are paired in one message; otherwise the
// renderer cleanly splits across continuation messages (up to maxDigestMessages)
// and only includes actually rendered games in ShownItems.
func RenderDigestMessages(digest FilteredDigest, scheduled bool) []RenderedMessage {
	footer := truncateRunes(formatFooter(digest.Criteria), maxEmbedFooterLen-partSuffixReserve)
	footerLen := utf8.RuneCountInString(footer)

	// Group sections by service in canonical order: Xbox first, then PlayStation.
	serviceOrder := []string{ServiceXbox, ServicePlayStation}
	byService := map[string][]DigestSection{}
	for _, sec := range digest.Sections {
		if len(sec.Games) == 0 {
			continue
		}
		byService[sec.Service] = append(byService[sec.Service], sec)
	}

	var activeServices []string
	for _, svc := range serviceOrder {
		if len(byService[svc]) > 0 {
			activeServices = append(activeServices, svc)
		}
	}

	if len(activeServices) == 0 {
		desc := "No subscription titles matched the selected criteria."
		if len(digest.Warnings) > 0 {
			desc += "\n\n⚠️ " + strings.Join(digest.Warnings, "\n⚠️ ")
		}
		embed := &discordgo.MessageEmbed{
			Title:       emptyDigestTitle(digest.Criteria, scheduled),
			Description: truncateRunes(desc, maxEmbedDescLen),
			Color:       emptyDigestColor(digest.Criteria),
			Footer:      &discordgo.MessageEmbedFooter{Text: footer},
		}
		return []RenderedMessage{{
			Message: &discordgo.MessageSend{
				Embeds:          []*discordgo.MessageEmbed{embed},
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			},
		}}
	}

	// Build each service into one or more standalone embeds, each fitting inside
	// a single message's budget on its own.
	type builtEmbed struct {
		embed     *discordgo.MessageEmbed
		charLen   int
		shown     []RenderedItem
		truncated bool
	}

	perEmbedLimit := maxMessageEmbedLen - partSuffixReserve
	var allEmbeds []builtEmbed
	remainingEmbedSlots := maxDigestMessages

	for svcIdx, svc := range activeServices {
		secs := byService[svc]
		if remainingEmbedSlots <= 0 {
			break
		}
		// Reserve at least 1 embed slot for a subsequent service so Xbox can't
		// starve PlayStation out of a combined run.
		otherServicesLeft := len(activeServices) - 1 - svcIdx
		maxForThisSvc := max(1, remainingEmbedSlots-otherServicesLeft)

		warnings := digest.Warnings
		if svcIdx > 0 {
			warnings = nil
		}

		svcEmbeds := renderServiceEmbeds(svc, secs, digest.Criteria, scheduled, footer, footerLen, perEmbedLimit, maxForThisSvc, warnings)
		for _, se := range svcEmbeds {
			allEmbeds = append(allEmbeds, builtEmbed{
				embed:     se.embed,
				charLen:   se.charLen,
				shown:     se.shown,
				truncated: se.truncated,
			})
		}
		remainingEmbedSlots -= len(svcEmbeds)
	}

	// Pack built embeds into Discord messages, ensuring the sum of embed runes
	// per message stays <= maxMessageEmbedLen - partSuffixReserve.
	var messages []RenderedMessage
	var curEmbeds []*discordgo.MessageEmbed
	var curShown []RenderedItem
	curLen := 0

	flush := func() {
		if len(curEmbeds) == 0 {
			return
		}
		messages = append(messages, RenderedMessage{
			Message: &discordgo.MessageSend{
				Embeds:          curEmbeds,
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			},
			ShownItems: curShown,
		})
		curEmbeds = nil
		curShown = nil
		curLen = 0
	}

	for _, be := range allEmbeds {
		if len(curEmbeds) > 0 && curLen+be.charLen > perEmbedLimit {
			flush()
		}
		curEmbeds = append(curEmbeds, be.embed)
		curShown = append(curShown, be.shown...)
		curLen += be.charLen
	}
	flush()

	// Stamp " · Part X/Y" on the last embed footer of each message when split
	// across multiple messages so readers know there are follow-ups.
	if len(messages) > 1 {
		totalParts := len(messages)
		for idx := range messages {
			embeds := messages[idx].Message.Embeds
			if len(embeds) == 0 {
				continue
			}
			last := embeds[len(embeds)-1]
			suffix := fmt.Sprintf(" · Part %d/%d", idx+1, totalParts)
			if last.Footer == nil {
				last.Footer = &discordgo.MessageEmbedFooter{Text: strings.TrimPrefix(suffix, " · ")}
			} else {
				last.Footer.Text += suffix
			}
		}
	}

	return messages
}

type serviceEmbedResult struct {
	embed     *discordgo.MessageEmbed
	charLen   int
	shown     []RenderedItem
	truncated bool
}

func renderServiceEmbeds(
	service string,
	sections []DigestSection,
	criteria FilterCriteria,
	scheduled bool,
	footer string,
	footerLen int,
	perEmbedLimit int,
	maxEmbeds int,
	warnings []string,
) []serviceEmbedResult {
	baseTitle := serviceDigestTitle(service, criteria, scheduled)
	contTitle := truncateRunes(baseTitle+" (cont.)", maxEmbedTitleLen)
	color := serviceColor(service)
	thumb := serviceLeadThumbnail(sections)
	summaryDesc := buildServiceDescription(service, sections, warnings)

	var results []serviceEmbedResult
	var cur *discordgo.MessageEmbed
	var curShown []RenderedItem
	curUsed := 0

	startEmbed := func() bool {
		if len(results) >= maxEmbeds {
			return false
		}
		isFirst := len(results) == 0 && cur == nil
		title := contTitle
		desc := ""
		if isFirst {
			title = baseTitle
			desc = summaryDesc
		}
		e := &discordgo.MessageEmbed{
			Title:       truncateRunes(title, maxEmbedTitleLen),
			Description: truncateRunes(desc, maxEmbedDescLen),
			Color:       color,
			Footer:      &discordgo.MessageEmbedFooter{Text: footer},
		}
		if isFirst && thumb != "" {
			e.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: thumb}
		}
		cur = e
		curShown = nil
		curUsed = utf8.RuneCountInString(e.Title) + utf8.RuneCountInString(e.Description) + footerLen
		return true
	}

	finishEmbed := func(truncated bool) {
		if cur == nil || len(cur.Fields) == 0 {
			cur = nil
			curShown = nil
			curUsed = 0
			return
		}
		results = append(results, serviceEmbedResult{
			embed:     cur,
			charLen:   curUsed,
			shown:     curShown,
			truncated: truncated,
		})
		cur = nil
		curShown = nil
		curUsed = 0
	}

	if !startEmbed() {
		return nil
	}

	for secIdx, sec := range sections {
		lines := make([]string, len(sec.Games))
		for i, g := range sec.Games {
			lines[i] = formatGameLine(sec.Kind, g)
		}
		hiddenByCap := sec.TotalMatched - len(sec.Games)
		headName := truncateRunes(sectionHeading(sec.Kind, sec.TotalMatched), maxEmbedFieldName)
		contName := truncateRunes(sectionLabel(sec.Kind)+" (cont.)", maxEmbedFieldName)
		contNameLen := utf8.RuneCountInString(contName)

		idx := 0
		part := 0
		for idx < len(lines) {
			fieldName := contName
			if part == 0 {
				fieldName = headName
			}
			nameLen := utf8.RuneCountInString(fieldName)

			// If the current embed can't take another field (25-field cap or too
			// little rune budget left), roll over to a fresh embed if slots remain.
			if len(cur.Fields) >= maxEmbedFields || perEmbedLimit-curUsed-nameLen < 140 {
				if len(results)+1 >= maxEmbeds {
					// No more embed slots: mark remaining items in this & later sections
					// as omitted on the last field if possible, and stop.
					appendTruncationNote(cur, &curUsed, perEmbedLimit, remainingUnrendered(sections, secIdx, idx))
					finishEmbed(true)
					return results
				}
				finishEmbed(false)
				if !startEmbed() {
					return results
				}
				// Recompute name length (same fieldName).
			}

			avail := perEmbedLimit - curUsed - nameLen
			fieldMax := min(maxEmbedFieldLen, avail)

			hasMoreFieldsInThisEmbed := len(cur.Fields)+1 < maxEmbedFields && (avail-fieldMax) >= contNameLen+140
			hasMoreEmbeds := len(results)+1 < maxEmbeds
			canContinue := hasMoreFieldsInThisEmbed || hasMoreEmbeds

			var value string
			var consumed int
			if !canContinue {
				value, consumed = packFinalField(lines[idx:], fieldMax, hiddenByCap)
			} else {
				value, consumed = packChunkField(lines[idx:], fieldMax, hiddenByCap)
			}

			if value == "" || consumed == 0 {
				if hasMoreEmbeds && len(cur.Fields) > 0 {
					finishEmbed(false)
					if !startEmbed() {
						return results
					}
					continue
				}
				appendTruncationNote(cur, &curUsed, perEmbedLimit, remainingUnrendered(sections, secIdx, idx))
				finishEmbed(true)
				return results
			}

			cur.Fields = append(cur.Fields, &discordgo.MessageEmbedField{
				Name:   fieldName,
				Value:  value,
				Inline: false,
			})
			curUsed += nameLen + utf8.RuneCountInString(value)

			// Record ONLY the games whose lines were actually placed in this field.
			for k := idx; k < idx+consumed && k < len(sec.Games); k++ {
				g := sec.Games[k]
				curShown = append(curShown, RenderedItem{
					ListKind: sec.Kind,
					ItemIDs:  append([]string(nil), g.ItemIDs...),
					Title:    g.Title,
				})
			}

			idx += consumed
			part++
			if !canContinue && idx < len(lines) {
				// Final field already included "+N more..." for the omitted lines.
				finishEmbed(true)
				return results
			}
		}
	}

	finishEmbed(false)
	return results
}

func remainingUnrendered(sections []DigestSection, curSecIdx, curLineIdx int) int {
	n := 0
	for i := curSecIdx; i < len(sections); i++ {
		sec := sections[i]
		start := 0
		if i == curSecIdx {
			start = curLineIdx
		}
		if start < len(sec.Games) {
			n += len(sec.Games) - start
		}
		n += sec.TotalMatched - len(sec.Games)
	}
	return n
}

func appendTruncationNote(embed *discordgo.MessageEmbed, used *int, limit, omitted int) {
	if embed == nil || len(embed.Fields) == 0 || omitted <= 0 {
		return
	}
	last := embed.Fields[len(embed.Fields)-1]
	note := fmt.Sprintf("\n*+%d more omitted due to message limit...*", omitted)
	noteLen := utf8.RuneCountInString(note)
	curFieldLen := utf8.RuneCountInString(last.Value)
	if curFieldLen+noteLen <= maxEmbedFieldLen && *used+noteLen <= limit {
		last.Value += note
		*used += noteLen
	}
}

// packChunkField packs as many lines as fit into one field when continuation
// fields/embeds remain available. Returns the field text and exact number of
// input lines rendered.
func packChunkField(lines []string, maxRunes int, extraHidden int) (string, int) {
	if len(lines) == 0 || maxRunes <= 0 {
		return "", 0
	}
	var kept []string
	used := 0
	for _, line := range lines {
		sep := 0
		if len(kept) > 0 {
			sep = 1
		}
		lineLen := utf8.RuneCountInString(line)
		if used+sep+lineLen > maxRunes {
			if len(kept) == 0 {
				kept = append(kept, truncateRunes(line, maxRunes))
			}
			break
		}
		kept = append(kept, line)
		used += sep + lineLen
	}

	consumed := len(kept)
	if consumed == len(lines) && extraHidden > 0 {
		suffix := fmt.Sprintf("*+%d more...*", extraHidden)
		suffixLen := 1 + utf8.RuneCountInString(suffix)
		if used+suffixLen <= maxRunes {
			kept = append(kept, suffix)
		} else if consumed > 1 {
			// Hold back the last line so the "+N more..." footer stays attached
			// to content on the continuation field.
			kept = kept[:consumed-1]
			consumed--
		} else {
			return packFinalField(lines, maxRunes, extraHidden)
		}
	}
	return strings.Join(kept, "\n"), consumed
}

// packFinalField packs lines into the last available field when no further
// continuation is possible, always leaving room for "*+N more...*" if any lines
// or extraHidden entries remain. Returns the field text and the exact count of
// input lines that were rendered (never counting omitted lines).
func packFinalField(lines []string, maxRunes int, extraHidden int) (string, int) {
	if len(lines) == 0 || maxRunes <= 0 {
		return "", 0
	}
	var kept []string
	used := 0
	for i, line := range lines {
		sep := 0
		if len(kept) > 0 {
			sep = 1
		}
		lineLen := utf8.RuneCountInString(line)
		remaining := (len(lines) - 1 - i) + extraHidden
		reserve := 0
		if remaining > 0 {
			reserve = utf8.RuneCountInString(fmt.Sprintf("\n*+%d more...*", remaining))
		}
		if used+sep+lineLen+reserve > maxRunes {
			if len(kept) == 0 {
				avail := maxRunes - reserve
				if avail > 10 {
					kept = append(kept, truncateRunes(line, avail))
				}
			}
			break
		}
		kept = append(kept, line)
		used += sep + lineLen
	}

	consumed := len(kept)
	hidden := (len(lines) - consumed) + extraHidden
	if hidden > 0 {
		kept = append(kept, fmt.Sprintf("*+%d more...*", hidden))
	}
	return strings.Join(kept, "\n"), consumed
}

func buildServiceDescription(service string, sections []DigestSection, warnings []string) string {
	var parts []string
	if summary := formatTierBreakdown(service, sections); summary != "" {
		parts = append(parts, summary)
	}
	for _, w := range warnings {
		parts = append(parts, "⚠️ "+w)
	}
	return strings.Join(parts, "\n")
}

// formatTierBreakdown computes a compact tier breakdown across all matched
// titles for a service so users see immediately which tier unlocks what.
func formatTierBreakdown(service string, sections []DigestSection) string {
	counts := map[string]int{}
	seenIDs := map[string]bool{}
	total := 0
	unknown := 0

	for _, sec := range sections {
		source := sec.AllMatched
		if len(source) == 0 {
			source = sec.Games
		}
		for _, g := range source {
			key := sec.Kind + ":" + g.ItemID
			if seenIDs[key] {
				continue
			}
			seenIDs[key] = true
			total++
			badge := g.TierBadge()
			if badge == "" {
				unknown++
				continue
			}
			counts[badge]++
		}
	}
	if total == 0 {
		return ""
	}

	var order []string
	if service == ServiceXbox {
		order = []string{
			"Essential+",
			"Premium+",
			"Ultimate / PC",
			"Ultimate",
			"PC / Ultimate",
			"Ultimate / PC / EA Play",
			"Ultimate / EA Play",
		}
	} else {
		order = []string{
			"Essential+",
			"Extra+",
			"Premium",
			"Premium Trial",
		}
	}

	var buckets []string
	for _, label := range order {
		if n := counts[label]; n > 0 {
			buckets = append(buckets, fmt.Sprintf("%d %s", n, label))
		}
	}
	if unknown > 0 {
		buckets = append(buckets, fmt.Sprintf("%d Tier TBD", unknown))
	}
	if len(buckets) == 0 {
		return ""
	}
	return "**Tier breakdown:** " + strings.Join(buckets, " · ")
}

func serviceDigestTitle(service string, c FilterCriteria, scheduled bool) string {
	if scheduled {
		if service == ServiceXbox {
			return "🟩 What's New on Xbox Game Pass"
		}
		return "🟦 What's New on PlayStation Plus"
	}
	if service == ServiceXbox {
		switch c.List {
		case ListXboxAdded:
			return "🟩 Recently Added to Xbox Game Pass"
		case ListXboxComing:
			return "🟩 Coming Soon to Xbox Game Pass"
		case ListXboxLeaving:
			return "🟩 Leaving Xbox Game Pass Soon"
		case ListXboxEAPlay:
			return "🟩 EA Play on Xbox Game Pass"
		case ListXboxUbisoft:
			return "🟩 Ubisoft on Xbox Game Pass"
		case ListXboxRiot:
			return "🟩 Riot Games on PC Game Pass"
		default:
			return "🟩 Xbox Game Pass"
		}
	}
	switch c.List {
	case ListPSMonthly:
		return "🟦 PlayStation Plus Monthly Games"
	case ListPSCatalog:
		return "🟦 PlayStation Plus Game Catalog"
	case ListPSClassics:
		return "🟦 PlayStation Plus Classics Catalog"
	case ListPSUbisoft:
		return "🟦 Ubisoft+ Classics on PlayStation Plus"
	case ListPSTrials:
		return "🟦 PlayStation Plus Game Trials"
	default:
		return "🟦 PlayStation Plus"
	}
}

func emptyDigestTitle(c FilterCriteria, scheduled bool) string {
	if scheduled {
		return "🎮 Game Subscriptions Digest"
	}
	switch c.Services {
	case ServiceXbox:
		return serviceDigestTitle(ServiceXbox, c, false)
	case ServicePlayStation:
		return serviceDigestTitle(ServicePlayStation, c, false)
	default:
		return "🎮 Game Subscriptions Digest"
	}
}

func emptyDigestColor(c FilterCriteria) int {
	switch c.Services {
	case ServiceXbox:
		return xboxGreenColor
	case ServicePlayStation:
		return playStationBlueColor
	default:
		return neutralColor
	}
}

func serviceColor(service string) int {
	if service == ServiceXbox {
		return xboxGreenColor
	}
	return playStationBlueColor
}

func sectionHeading(kind string, total int) string {
	label := sectionLabel(kind)
	if total > 0 {
		return fmt.Sprintf("%s (%d)", label, total)
	}
	return label
}

func sectionLabel(kind string) string {
	switch kind {
	case SectionXboxAdded:
		return "Added Recently"
	case SectionXboxComing:
		return "Coming Soon"
	case SectionXboxLeaving:
		return "Leaving Soon"
	case SectionXboxEAPlay:
		return "EA Play"
	case SectionXboxUbisoft:
		return "Ubisoft"
	case SectionXboxRiot:
		return "Riot Games"
	case SectionPSMonthly:
		return "Monthly Games (Essential)"
	case SectionPSCatalog:
		return "Game Catalog (Extra)"
	case SectionPSClassics:
		return "Classics Catalog (Premium)"
	case SectionPSUbisoft:
		return "Ubisoft+ Classics (Extra)"
	case SectionPSTrials:
		return "Game Trials (Premium)"
	default:
		return kind
	}
}

func formatGameLine(kind string, g Game) string {
	var parts []string
	if g.StoreURL != "" {
		parts = append(parts, fmt.Sprintf("• **[%s](%s)**", escapeMarkdown(g.Title), g.StoreURL))
	} else {
		parts = append(parts, fmt.Sprintf("• **%s**", escapeMarkdown(g.Title)))
	}

	if tier := g.TierBadge(); tier != "" {
		parts = append(parts, "`"+tier+"`")
	}

	if badges := g.PlatformBadges(); len(badges) > 0 {
		formatted := make([]string, len(badges))
		for i, b := range badges {
			formatted[i] = "`" + b + "`"
		}
		parts = append(parts, strings.Join(formatted, " "))
	}

	if len(g.Categories) > 0 {
		cat := g.Categories[0]
		if len(g.Categories) > 1 && strings.EqualFold(cat, "Action & adventure") && !strings.EqualFold(g.Categories[1], "Other") {
			cat = g.Categories[1]
		}
		parts = append(parts, escapeMarkdown(cat))
	}

	if mp := g.MultiplayerTags(); len(mp) > 0 {
		parts = append(parts, "*"+strings.Join(mp, ", ")+"*")
	}

	if dateStr := formatDateBadge(kind, g); dateStr != "" {
		parts = append(parts, dateStr)
	}

	return strings.Join(parts, " · ")
}

func formatDateBadge(kind string, g Game) string {
	switch kind {
	case SectionXboxAdded:
		if !g.JoinDate.IsZero() {
			return fmt.Sprintf("<t:%d:d>", g.JoinDate.Unix())
		}
	case SectionXboxComing:
		if !g.ComingDate.IsZero() {
			return fmt.Sprintf("Arrives <t:%d:D>", g.ComingDate.Unix())
		}
		return "TBD"
	case SectionXboxLeaving:
		if !g.LeaveDate.IsZero() {
			return fmt.Sprintf("Leaves <t:%d:D>", g.LeaveDate.Unix())
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 3 {
		return "..."
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-3]) + "..."
}

func serviceLeadThumbnail(sections []DigestSection) string {
	for _, sec := range sections {
		for _, g := range sec.Games {
			if g.ImageURL != "" {
				return g.ImageURL
			}
		}
	}
	return ""
}

func formatFooter(c FilterCriteria) string {
	var parts []string
	market := c.Market
	if market == "" {
		market = config.GameSubsDefaultMarket
	}
	parts = append(parts, "Market: "+strings.ToUpper(market))

	switch c.Services {
	case ServiceXbox:
		parts = append(parts, "Xbox Game Pass")
	case ServicePlayStation:
		parts = append(parts, "PlayStation Plus")
	default:
		parts = append(parts, "Xbox & PS Plus")
	}

	if c.Days > 0 {
		parts = append(parts, fmt.Sprintf("Window: %dd", c.Days))
	} else if !c.Since.IsZero() || !c.Until.IsZero() {
		parts = append(parts, formatDateRange(c.Since, c.Until))
	}
	if c.PlatformFilter != "" && c.PlatformFilter != PlatformFilterAny {
		parts = append(parts, "Platform: "+c.PlatformFilter)
	}
	if c.Tier != "" && c.Tier != TierFilterAny {
		parts = append(parts, "Tier: "+c.Tier)
	}
	if c.Multiplayer != "" && c.Multiplayer != MultiplayerAny {
		parts = append(parts, "Mode: "+c.Multiplayer)
	}
	if c.Category != "" {
		parts = append(parts, "Genre: "+c.Category)
	}
	if c.PlayAnywhere != nil {
		if *c.PlayAnywhere {
			parts = append(parts, "Play Anywhere")
		} else {
			parts = append(parts, "Non-Play Anywhere")
		}
	}
	if c.Cloud != nil {
		if *c.Cloud {
			parts = append(parts, "Cloud")
		} else {
			parts = append(parts, "Non-Cloud")
		}
	}
	if c.OnlyUnseen {
		parts = append(parts, "Unseen only")
	}
	return strings.Join(parts, " · ")
}

func formatDateRange(since, until time.Time) string {
	switch {
	case !since.IsZero() && !until.IsZero():
		return fmt.Sprintf("%s to %s", since.Format("2006-01-02"), until.Format("2006-01-02"))
	case !since.IsZero():
		return "Since " + since.Format("2006-01-02")
	default:
		return "Until " + until.Format("2006-01-02")
	}
}
