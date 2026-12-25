package vending

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"gamerpal/internal/agentctx"
	"gamerpal/internal/database"
	copilot "github.com/github/copilot-sdk/go"
)

// Bound the part of a stock report populated by direct requests.
const maxSuggestions = 50

type vendingRequest struct {
	Item string `json:"item" jsonschema:"Exact plain item name from the current message, 1 to 100 characters."`
}

type requestResult struct {
	Status string `json:"status"`
}

func (m *Module) AgentTools() []copilot.Tool {
	if m == nil || m.db == nil || m.cfg == nil {
		return nil
	}
	tool := copilot.DefineTool("suggestionForVending",
		`Note a thing a member asks Lilly for ("can I have a horse?") or wants stocked, even if they don't mention vending. Use their exact item name. This suggests a thing for Lilly's Pad, never grants or reserves it. Not for player-to-player gifts. Status: noted, invalid, full, unavailable.`,
		func(p vendingRequest, inv copilot.ToolInvocation) (requestResult, error) {
			caller, ok := agentctx.CallerForSession(inv.SessionID)
			if !ok || caller.UserID == "" || caller.GuildID == "" || caller.GuildID != m.cfg.GetGamerPalsServerID() {
				return requestResult{Status: "unavailable"}, nil
			}
			name := database.NormalizeScoreItemName(customEmoji.ReplaceAllString(p.Item, ":$1:"))
			text := database.NormalizeScoreItemName(customEmoji.ReplaceAllString(caller.Message, ":$1:"))
			if name == "" || !safeText(name) || sensitive.MatchString(name) {
				return requestResult{Status: "invalid"}, nil
			}
			// Require the whole requested phrase, not e.g. "hat" in "that".
			phrase := regexp.MustCompile(`(?i)(?:^|[^\pL\pN_])(` + regexp.QuoteMeta(name) + `)(?:$|[^\pL\pN_])`)
			match := phrase.FindStringSubmatch(text)
			if match == nil {
				return requestResult{Status: "invalid"}, nil
			}
			name = match[1]
			status := "noted"
			err := m.db.UpdateVending(caller.GuildID, func(st *database.VendingMachine) error {
				if !st.Configured() {
					return database.ErrVendingClosed
				}
				if itemIndex(st.Suggestions, name) >= 0 {
					return nil
				}
				if len(st.Suggestions) >= maxSuggestions {
					status = "full"
					return nil
				}
				st.Suggestions = append(st.Suggestions, name)
				return nil
			})
			if err != nil {
				if !errors.Is(err, database.ErrVendingClosed) {
					m.cfg.Logger.Errorf("vending: save suggestion: %v", err)
				}
				return requestResult{Status: "unavailable"}, nil
			}
			return requestResult{Status: status}, nil
		})
	tool.SkipPermission = true
	return []copilot.Tool{tool}
}

func itemIndex(names []string, name string) int {
	return slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(name, n) })
}
