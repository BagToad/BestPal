package vending

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
)

const (
	maxModifiers      = 23 // Leave two of Discord's 25 choices for automatic and none.
	maxModifierName   = 40
	maxModifierPrompt = 400
)

func automaticStatus(st database.VendingMachine) string {
	if !st.Settings.AutoModifiers {
		return "Off"
	}
	if st.WeeksSinceModifier < st.Settings.Cooldown {
		return "On cooldown"
	}
	return "On"
}

func modifierList(st database.VendingMachine) *data {
	var rows []discordgo.MessageComponent
	if len(st.Modifiers) > 0 {
		menu := discordgo.SelectMenu{CustomID: prefix + "mod-view:" + st.ModifierKey, Placeholder: "View, edit or delete a prompt"}
		for j, mod := range st.Modifiers {
			menu.Options = append(menu.Options, discordgo.SelectMenuOption{Label: mod.Name, Value: strconv.Itoa(j)})
		}
		rows = append(rows, row(menu))
	}
	add := button("mod-add:"+st.ModifierKey, "Add modifier", discordgo.PrimaryButton)
	add.Disabled = len(st.Modifiers) >= maxModifiers
	rows = append(rows, row(add, secondary("manage", "Back")))
	return message(fmt.Sprintf("**Restock modifiers** · %d/%d\nAdmins can queue one prompt under **Next delivery**. Library changes won't affect live stock, existing drafts or queued prompts.", len(st.Modifiers), maxModifiers), rows...)
}

func modifierForm(id string, mod database.VendingModifier) *data {
	return form("mod-save:"+id, "Restock modifier",
		field("name", "Name shown to players", mod.Name, maxModifierName),
		discordgo.Label{Label: "Instructions for Lilly", Description: "Describe this week's items, prices or quantities. Don't include personal details.",
			Component: discordgo.TextInput{CustomID: "prompt", Style: discordgo.TextInputParagraph, Value: mod.Prompt,
				Placeholder: "Some things are sticky this week.", MaxLength: maxModifierPrompt, Required: new(true)}})
}

func (m *Module) modifierLibrary(i *discordgo.InteractionCreate, action, arg string) (*data, error) {
	st, err := m.db.Vending(i.GuildID)
	if err != nil {
		return nil, err
	}
	if action == "modifiers" {
		return modifierList(st), nil
	}
	key, index, _ := strings.Cut(arg, ":")
	if key != st.ModifierKey {
		return nil, database.ErrVendingStale
	}
	if action == "mod-add" {
		if len(st.Modifiers) >= maxModifiers {
			return message("Delete a modifier before adding another."), nil
		}
		return modifierForm(key+":new", database.VendingModifier{}), nil
	}
	if action == "mod-view" {
		values := i.MessageComponentData().Values
		if len(values) != 1 {
			return nil, database.ErrVendingStale
		}
		index = values[0]
	}
	j, err := strconv.Atoi(index)
	add := action == "mod-save" && index == "new"
	if !add && (err != nil || j < 0 || j >= len(st.Modifiers)) {
		return nil, database.ErrVendingStale
	}
	save := func(mods []database.VendingModifier, notice string) (*data, error) {
		var out *data
		err := m.db.UpdateVending(i.GuildID, func(cur *database.VendingMachine) error {
			if cur.ModifierKey != key {
				return database.ErrVendingStale
			}
			cur.Modifiers = mods
			cur.ModifierKey = rand.Text()
			out = modifierList(*cur)
			out.Content = notice + "\n" + out.Content
			return nil
		})
		return out, err
	}
	switch action {
	case "mod-view":
		mod := st.Modifiers[j]
		id := ":" + key + ":" + index
		return message("**"+clean(mod.Name)+"**\n"+clean(mod.Prompt), row(
			button("mod-edit"+id, "Edit", discordgo.PrimaryButton), button("mod-delete"+id, "Delete", discordgo.DangerButton), secondary("modifiers", "Back"))), nil
	case "mod-edit":
		return modifierForm(arg, st.Modifiers[j]), nil
	case "mod-delete":
		return m.confirm(i, "mod", "Delete modifier", message("Delete **"+clean(st.Modifiers[j].Name)+"** from the library? An already queued copy will still apply."), func() (*data, error) {
			return save(slices.Delete(st.Modifiers, j, j+1), "Modifier deleted.")
		}), nil
	case "mod-save":
		v := valuesOf(i)
		mod := database.VendingModifier{Name: database.NormalizeScoreItemName(v.one("name")), Prompt: strings.Join(strings.Fields(v.one("prompt")), " ")}
		if mod.Name == "" || mod.Prompt == "" || !plainText(mod.Name, maxModifierName) || !plainText(mod.Prompt, maxModifierPrompt) {
			return message("Give the modifier a short name and plain instructions without links, mentions or IDs."), nil
		}
		for k, other := range st.Modifiers {
			if (add || k != j) && strings.EqualFold(mod.Name, other.Name) {
				return message("That modifier name is already in use."), nil
			}
		}
		if add {
			if len(st.Modifiers) >= maxModifiers {
				return message("Delete a modifier before adding another."), nil
			}
			return save(append(st.Modifiers, mod), "Modifier added.")
		}
		st.Modifiers[j] = mod
		return save(st.Modifiers, "Modifier updated.")
	}
	return nil, database.ErrVendingStale
}

func modifierMenu(st database.VendingMachine) discordgo.SelectMenu {
	label := "Automatic (" + automaticStatus(st) + ")"
	if st.NextModifier != nil {
		label = st.NextModifier.Name
		if label == "" {
			label = "No modifier"
		}
	}
	menu := discordgo.SelectMenu{
		CustomID: prefix + "queue:" + st.ReviewKey, Placeholder: "Next restock: " + label,
		Options: []discordgo.SelectMenuOption{
			{Label: "Follow automatic setting", Value: "auto", Description: "Automatic modifiers: " + automaticStatus(st)},
			{Label: "No modifier", Value: "none", Description: "Skip modifiers for one restock"},
		},
	}
	for _, mod := range st.Modifiers {
		menu.Options = append(menu.Options, discordgo.SelectMenuOption{Label: mod.Name, Value: "use:" + mod.Name})
	}
	return menu
}

func (m *Module) queueModifier(i *discordgo.InteractionCreate, st database.VendingMachine) (*data, error) {
	values := i.MessageComponentData().Values
	if len(values) != 1 {
		return nil, database.ErrVendingStale
	}
	var next *database.VendingModifier
	var text string
	switch values[0] {
	case "auto":
		text = "Follow the automatic modifier setting: " + automaticStatus(st)
	case "none":
		next = &database.VendingModifier{}
		text = "Skip modifiers for the next restock."
	default:
		for _, mod := range st.Modifiers {
			if values[0] == "use:"+mod.Name {
				next = &mod
				break
			}
		}
		if next == nil {
			return nil, database.ErrVendingStale
		}
		text = "**" + clean(next.Name) + "** for the next restock only, even if automatic modifiers are off.\n" + clean(next.Prompt)
	}
	if st.Proposal != nil {
		text += "\nThis discards the current draft. Request a new one to see the changes."
	}
	return m.confirm(i, "admin", "Set next modifier", message(text), func() (*data, error) {
		err := m.changeDraft(i.GuildID, st.ReviewKey, func(cur *database.VendingMachine) error {
			if next != nil && next.Name != "" && !slices.Contains(cur.Modifiers, *next) {
				return database.ErrVendingStale
			}
			cur.NextModifier = next
			if cur.Proposal != nil {
				cur.Proposal = nil
				cur.ChangeReview("invalidated")
			} else {
				cur.ReviewKey = rand.Text()
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return message("Saved for the next restock. The live machine hasn't changed.",
			row(button("propose", "Ask Lilly", discordgo.PrimaryButton), secondary("next", "Next delivery"))), nil
	}), nil
}
