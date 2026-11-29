package advent

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
)

// memberPageSize is the most members Discord returns per list request.
const memberPageSize = 1000

// exportMember is how a user appears in the export's name columns.
type exportMember struct {
	Username    string
	DisplayName string
}

// exportRow is one player's export data.
type exportRow struct {
	Standing standing
	User     database.AdventUser
	Holdings Holdings
}

// sanitizeCell neutralizes spreadsheet formula injection.
func sanitizeCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return "'" + s
	}
	return s
}

func memberName(mem *discordgo.Member) string {
	if mem.Nick != "" {
		return mem.Nick
	}
	if mem.User != nil && mem.User.GlobalName != "" {
		return mem.User.GlobalName
	}
	if mem.User != nil {
		return mem.User.Username
	}
	return ""
}

// buildExportCSV renders one row per player in rank order. When
// membersComplete is false, players missing from members get in_server=unknown.
func buildExportCSV(rows []exportRow, members map[string]exportMember, membersComplete bool) ([]byte, error) {
	header := []string{"rank", "user_id", "username", "display_name", "in_server", "points",
		"total_completed_sets", "small_sets_completed", "large_sets_completed", "high_value_sets_completed",
		"total_duds", "doors_opened", "bonus_doors_opened", "bonus_doors_unused", "trades_completed"}
	for _, s := range sets {
		header = append(header, sanitizeCell(s.Name))
	}
	for _, d := range dudItems {
		header = append(header, sanitizeCell(d.Name))
	}
	header = append(header, "first_seen_utc")

	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(header); err != nil {
		return nil, err
	}
	i64 := func(n int64) string { return strconv.FormatInt(n, 10) }
	for _, r := range rows {
		id := r.Standing.UserID
		mem, inServer := members[id]
		in := "no"
		switch {
		case inServer:
			in = "yes"
		case !membersComplete:
			in = "unknown"
		}
		sc := r.Standing.Score
		rec := []string{strconv.Itoa(r.Standing.Rank), id, sanitizeCell(mem.Username), sanitizeCell(mem.DisplayName), in,
			i64(sc.Points), i64(sc.Sets), i64(sc.ByTier[TierSmall]), i64(sc.ByTier[TierLarge]), i64(sc.ByTier[TierHighValue]),
			i64(sc.Duds), i64(r.User.DoorsOpened), i64(r.User.BonusDoorsOpened), i64(r.User.BonusDoorsAvailable), i64(r.User.TradesCompleted)}
		for _, s := range sets {
			rec = append(rec, i64(sc.Completed[s.ID]))
		}
		for _, d := range dudItems {
			rec = append(rec, i64(held(r.Holdings, d.Name)))
		}
		first := ""
		if !r.User.FirstSeen.IsZero() {
			first = r.User.FirstSeen.UTC().Format("2006-01-02 15:04:05")
		}
		rec = append(rec, first)
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}

// exportRows joins standings, holdings and advent_users. Anyone with an
// advent_users row but no items still gets a row.
func (m *Module) exportRows(guildID, collection string) ([]exportRow, error) {
	all, err := m.standings(guildID, collection)
	if err != nil {
		return nil, err
	}
	holdings, err := m.store.AdventCollectionHoldings(guildID, collection)
	if err != nil {
		return nil, err
	}
	users, err := m.store.ListAdventUsers(guildID)
	if err != nil {
		return nil, err
	}
	byID := map[string]database.AdventUser{}
	for _, u := range users {
		byID[u.UserID] = u
	}
	seen := map[string]bool{}
	var rows []exportRow
	for _, st := range all {
		seen[st.UserID] = true
		rows = append(rows, exportRow{Standing: st, User: byID[st.UserID], Holdings: holdings[st.UserID]})
	}
	lastRank := len(all) + 1
	if n := len(all); n > 0 && all[n-1].Score.Points == 0 {
		lastRank = all[n-1].Rank
	}
	for _, u := range users {
		if !seen[u.UserID] {
			rows = append(rows, exportRow{Standing: standing{UserID: u.UserID, Score: scoreHoldings(nil), Rank: lastRank}, User: u})
		}
	}
	return rows, nil
}

// guildMembers maps current member IDs to names, paging until every wanted
// ID is found or the list runs out.
func (m *Module) guildMembers(s *discordgo.Session, guildID string, want map[string]bool) (map[string]exportMember, error) {
	out := map[string]exportMember{}
	after := ""
	for len(out) < len(want) {
		page, err := m.ops.GuildMembers(s, guildID, after, memberPageSize)
		if err != nil {
			return out, err
		}
		for _, mem := range page {
			if mem.User == nil {
				continue
			}
			if want[mem.User.ID] {
				out[mem.User.ID] = exportMember{Username: mem.User.Username, DisplayName: memberName(mem)}
			}
			after = mem.User.ID
		}
		if len(page) < memberPageSize {
			break
		}
	}
	return out, nil
}

func (m *Module) handleExport(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	if !isMod(i) {
		m.respondEphemeral(s, i, "❌ You need Ban Members to do that.")
		return
	}
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		m.config.Logger.Errorf("advent: failed to defer /advent-export: %v", err)
		return
	}
	edit := func(content string, files ...*discordgo.File) {
		if err := m.ops.EditResponse(s, i.Interaction, &discordgo.WebhookEdit{
			Content:         &content,
			Files:           files,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		}); err != nil {
			m.config.Logger.Errorf("advent: failed to send /advent-export: %v", err)
		}
	}
	collection := m.config.ForGuild(i.GuildID).GetAdventCollectionName()
	rows, err := m.exportRows(i.GuildID, collection)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to load export: %v", err)
		edit("❌ Failed to load Advent Calendar data.")
		return
	}
	if len(rows) == 0 {
		edit("🎄 Nobody has any Advent Calendar data yet.")
		return
	}
	want := make(map[string]bool, len(rows))
	for _, r := range rows {
		want[r.Standing.UserID] = true
	}
	members, err := m.guildMembers(s, i.GuildID, want)
	note := ""
	if err != nil {
		m.config.Logger.Warnf("advent: export member lookup failed: %v", err)
		note = "\n⚠️ Couldn't load the full member list, so some names are blank and in_server is `unknown` for anyone not found."
	}
	data, err := buildExportCSV(rows, members, err == nil)
	if err != nil {
		m.config.Logger.Errorf("advent: failed to build export: %v", err)
		edit("❌ Failed to build the CSV.")
		return
	}
	name := fmt.Sprintf("advent-export-%s.csv", m.now().UTC().Format("20060102-150405"))
	people := "people"
	if len(rows) == 1 {
		people = "person"
	}
	edit(fmt.Sprintf("🎄 Advent Calendar export: %d %s.%s", len(rows), people, note),
		&discordgo.File{Name: name, ContentType: "text/csv", Reader: bytes.NewReader(data)})
}
