package gamepass

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

const (
	xboxGreenColor    = 0x107C10
	maxEmbedFieldLen  = 1024
	maxEmbedFields    = 25
	maxEmbedTotalLen  = 5600 // conservative headroom under Discord's 6000-char embed limit
	maxDescriptionLen = 2048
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

// RenderDigestMessage builds a Discord message payload with safe mentions and
// bounded embed fields for the filtered Game Pass digest.
func RenderDigestMessage(digest FilteredDigest, scheduled bool) *discordgo.MessageSend {
	embed := RenderDigestEmbed(digest, scheduled)
	return &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{embed},
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}
}

// RenderDigestEmbed formats a FilteredDigest into a Discord embed that respects
// Discord's field and total character budgets.
func RenderDigestEmbed(digest FilteredDigest, scheduled bool) *discordgo.MessageEmbed {
	title := digestTitle(digest.Criteria, scheduled)
	embed := &discordgo.MessageEmbed{
		Title: title,
		Color: xboxGreenColor,
	}

	if thumb := leadThumbnail(digest); thumb != "" {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: thumb}
	}

	footer := formatFooter(digest.Criteria)
	embed.Footer = &discordgo.MessageEmbedFooter{Text: footer}

	budget := maxEmbedTotalLen - utf8.RuneCountInString(title) - utf8.RuneCountInString(footer)

	for _, sec := range digest.Sections {
		if len(sec.Games) == 0 || len(embed.Fields) >= maxEmbedFields {
			continue
		}

		lines := make([]string, 0, len(sec.Games))
		for _, g := range sec.Games {
			lines = append(lines, formatGameLine(sec.Kind, g))
		}

		hiddenByCap := sec.TotalMatched - len(sec.Games)
		contName := sectionLabel(sec.Kind) + " (cont.)"
		contNameLen := utf8.RuneCountInString(contName)

		idx := 0
		part := 0
		for idx < len(lines) && len(embed.Fields) < maxEmbedFields {
			fieldName := contName
			if part == 0 {
				fieldName = sectionHeading(sec.Kind, sec.TotalMatched)
			}
			nameLen := utf8.RuneCountInString(fieldName)
			if budget-nameLen < 120 {
				break
			}

			fieldMax := min(maxEmbedFieldLen, budget-nameLen)
			canContinue := len(embed.Fields)+1 < maxEmbedFields && (budget-nameLen-fieldMax) >= contNameLen+120

			var value string
			var consumed int
			if !canContinue {
				value, _ = packLines(lines[idx:], fieldMax, hiddenByCap)
				consumed = len(lines) - idx
			} else {
				value, consumed = packChunk(lines[idx:], fieldMax, hiddenByCap)
			}
			if value == "" || consumed == 0 {
				break
			}

			embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
				Name:   fieldName,
				Value:  value,
				Inline: false,
			})
			budget -= nameLen + utf8.RuneCountInString(value)
			idx += consumed
			part++
		}
	}

	if len(embed.Fields) == 0 {
		embed.Description = "No Game Pass titles matched the selected criteria."
	}

	return embed
}

func digestTitle(c FilterCriteria, scheduled bool) string {
	if scheduled {
		return "🎮 What's New on Xbox Game Pass"
	}
	switch c.List {
	case ListAdded:
		return "🎮 Recently Added to Xbox Game Pass"
	case ListComing:
		return "🎮 Coming Soon to Xbox Game Pass"
	case ListLeaving:
		return "🎮 Leaving Xbox Game Pass Soon"
	case ListEAPlay:
		return "🎮 EA Play on Xbox Game Pass"
	case ListUbisoft:
		return "🎮 Ubisoft on Xbox Game Pass"
	case ListRiot:
		return "🎮 Riot Games on PC Game Pass"
	default:
		return "🎮 Xbox Game Pass Digest"
	}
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
	case ListAdded:
		return "Added Recently"
	case ListComing:
		return "Coming Soon"
	case ListLeaving:
		return "Leaving Soon"
	case ListEAPlay:
		return "EA Play"
	case ListUbisoft:
		return "Ubisoft"
	case ListRiot:
		return "Riot Games"
	default:
		return kind
	}
}

func formatGameLine(kind string, g Game) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("• **[%s](%s)**", escapeMarkdown(g.Title), g.StoreURL()))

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
	case ListAdded:
		if !g.JoinDate.IsZero() {
			return fmt.Sprintf("<t:%d:d>", g.JoinDate.Unix())
		}
	case ListComing:
		if !g.ComingDate.IsZero() {
			return fmt.Sprintf("Arrives <t:%d:D>", g.ComingDate.Unix())
		}
		return "TBD"
	case ListLeaving:
		if !g.LeaveDate.IsZero() {
			return fmt.Sprintf("Leaves <t:%d:D>", g.LeaveDate.Unix())
		}
	default:
		if !g.ReleaseDate.IsZero() {
			return fmt.Sprintf("<t:%d:d>", g.ReleaseDate.Unix())
		}
	}
	return ""
}

// packChunk packs as many lines as fit into a single field when another
// continuation field is available. If all lines fit and extraHidden > 0, it
// appends the "+N more..." footer when room allows, or holds back the last
// line so the footer stays attached to content on the next field.
func packChunk(lines []string, maxRunes int, extraHidden int) (string, int) {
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
			kept = kept[:consumed-1]
			consumed--
		} else {
			value, _ := packLines(lines, maxRunes, extraHidden)
			return value, len(lines)
		}
	}
	return strings.Join(kept, "\n"), consumed
}

func packLines(lines []string, maxRunes int, extraHidden int) (string, int) {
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
			// If even the first line is too long, truncate it to fit.
			if len(kept) == 0 {
				kept = append(kept, truncateRunes(line, maxRunes-reserve))
			}
			break
		}
		kept = append(kept, line)
		used += sep + lineLen
	}

	hidden := (len(lines) - len(kept)) + extraHidden
	if hidden > 0 {
		kept = append(kept, fmt.Sprintf("*+%d more...*", hidden))
	}
	return strings.Join(kept, "\n"), len(kept)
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

func leadThumbnail(d FilteredDigest) string {
	for _, sec := range d.Sections {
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
		market = config.GamePassDefaultMarket
	}
	parts = append(parts, "Market: "+strings.ToUpper(market))

	switch c.Platforms {
	case config.GamePassPlatformsPC:
		parts = append(parts, "PC")
	case config.GamePassPlatformsConsole:
		parts = append(parts, "Xbox")
	default:
		parts = append(parts, "PC & Xbox")
	}

	if c.Days > 0 {
		parts = append(parts, fmt.Sprintf("Window: %dd", c.Days))
	} else if !c.Since.IsZero() || !c.Until.IsZero() {
		parts = append(parts, formatDateRange(c.Since, c.Until))
	}
	if c.Multiplayer != "" && c.Multiplayer != MultiplayerAny {
		parts = append(parts, "Mode: "+c.Multiplayer)
	}
	if c.Tier != "" && c.Tier != "any" {
		parts = append(parts, "Tier: "+c.Tier)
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
