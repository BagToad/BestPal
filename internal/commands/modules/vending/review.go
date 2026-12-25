package vending

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gamerpal/internal/database"
)

func proposalSummary(st database.VendingMachine) string {
	p := st.Proposal
	before, regular := normalShelf(st), p.Items
	if p.Modifier != nil {
		regular = p.Modifier.Base
	}
	find := func(shelf database.VendingShelf, name string) int {
		return slices.IndexFunc(shelf[:], func(s database.VendingItem) bool { return strings.EqualFold(s.Name, name) })
	}

	var chat, requested, returning, added, outgoing, modified, keeping []string
	for j, offer := range p.Items {
		addition := p.Additions[j]
		// Compare the two regular lineups. A weekly variant doesn't evict its
		// regular, and moving an item to another slot isn't a rotation.
		if old := before[j]; old.Name != "" && find(regular, old.Name) < 0 {
			reason := "Replaced this week."
			switch {
			case offer.Name == "":
				reason = "Emptied by an admin."
			case addition != nil && addition.RotationReason != "":
				reason = reviewReason("Rotated it out", addition.RotationReason)
			case addition != nil:
				reason = "Made room for " + offer.Name + "."
			case p.Manual:
				reason = "Replaced by an admin."
			}
			outgoing = append(outgoing, reviewRow(codes[j], old, false, reason))
		}
		if offer.Name == "" {
			continue
		}

		i := find(before, regular[j].Name)
		group, action := &keeping, "No change"
		switch {
		case offer.Skipped:
			group, action = &outgoing, "Skipped this week"
			if p.Modifier != nil {
				group = &modified
			}
		case p.Modifier != nil && offer != regular[j]:
			group, action = &modified, "Applied "+p.Modifier.Name
		case i >= 0:
			if st.Items[i].Skipped {
				group, action = &returning, "Brought it back"
			} else if i != j {
				action = "Moved it from " + codes[i]
			}
		case addition == nil:
			// Manual and older drafts have no evidence of where the item came from.
			group, action = &added, "Added it"
		case itemIndex(p.Considered, offer.Name) >= 0:
			group, action = &requested, "Picked this request"
		case addition.FromChat:
			group, action = &chat, "Added it"
		default:
			group, action = &returning, "Brought it back"
		}
		if !offer.Skipped && i >= 0 {
			action = offerChange(before[i], offer, action)
		}
		*group = append(*group, reviewRow(codes[j], offer, !offer.Skipped, reviewReason(action, p.Reasons[j])))
	}

	var sections []string
	section := func(title string, rows []string) {
		if len(rows) > 0 {
			sections = append(sections, title+"\n"+strings.Join(rows, "\n\n"))
		}
	}
	section("**New from chat**", chat)
	section("**Requested**", requested)
	section("**Returning**", returning)
	section("**Added**", added)
	section("**Rotating out**", outgoing)
	if p.Modifier != nil {
		if len(modified) == 0 {
			modified = append(modified, "No shelves changed yet.")
		}
		section("**Modifier this week** · "+clean(p.Modifier.Name), modified)
	}
	section("**Keeping**", keeping)
	sections = append(sections, fmt.Sprintf("**Total stock: %d**", quantity(fill(*p))))
	return strings.Join(sections, "\n\n")
}

func reviewRow(code string, item database.VendingItem, offered bool, reason string) string {
	row := fmt.Sprintf("- **%s** | %s", clean(item.Name), code)
	if offered {
		row += fmt.Sprintf("\n  cost: %d\n  stock: %d", item.Price, item.Stock)
	}
	return row + "\n  reason: " + clean(reason)
}

func offerChange(old, offer database.VendingItem, unchanged string) string {
	changed := func(label string, from, to int) string {
		verb := "Raised"
		if to < from {
			verb = "Lowered"
		}
		return fmt.Sprintf("%s %s from %d to %d", verb, label, from, to)
	}
	switch {
	case old.Price != offer.Price && old.Stock != offer.Stock:
		return fmt.Sprintf("Changed the price from %d to %d and stock from %d to %d", old.Price, offer.Price, old.Stock, offer.Stock)
	case old.Price != offer.Price:
		return changed("the price", old.Price, offer.Price)
	case old.Stock != offer.Stock:
		return changed("stock", old.Stock, offer.Stock)
	case old.Color != offer.Color:
		return "Changed the shelf colour from " + old.Color + " to " + offer.Color
	default:
		return unchanged
	}
}

func reviewReason(action, why string) string {
	why = strings.TrimSpace(why)
	why = strings.TrimPrefix(strings.TrimPrefix(why, "Because "), "because ")
	if why == "" {
		return action + "."
	}
	if last, _ := utf8.DecodeLastRuneInString(why); !strings.ContainsRune(".!?", last) {
		why += "."
	}
	first, size := utf8.DecodeRuneInString(why)
	// Admin edits and older proposals already supply complete sentences.
	if action == "No change" || unicode.IsUpper(first) {
		return action + ". " + string(unicode.ToUpper(first)) + why[size:]
	}
	return action + " because " + why
}
