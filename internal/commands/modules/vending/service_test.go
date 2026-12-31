package vending

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"gamerpal/internal/database"

	"github.com/bwmarrin/discordgo"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/require"
)

func TestRestorePanelsUpdatesOnlyThePublicTitleOnce(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	panel := `{"embeds":[{"title":"Lilly's Pad","description":"Restock soon","image":{"url":"attachment://machine.png"}}]}`
	edits := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/channels/3/messages/5"):
			return jsonResponse(`{"embeds":[{"title":"Manual restock"}]}`), nil
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			return jsonResponse(panel), nil
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			edits++
			panel = string(body)
			return jsonResponse(panel), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	require.NoError(t, m.restorePanels())
	require.NoError(t, m.restorePanels())
	require.Equal(t, 1, edits)
	var edit discordgo.MessageEdit
	require.NoError(t, json.Unmarshal([]byte(panel), &edit))
	require.Nil(t, edit.Attachments)
	require.Nil(t, edit.Components)
	require.NotNil(t, edit.Embeds)
	require.Len(t, *edit.Embeds, 1)
	embed := (*edit.Embeds)[0]
	require.Equal(t, "🐸", embed.Title)
	require.Equal(t, "Restock soon", embed.Description)
	require.Equal(t, &discordgo.MessageEmbedImage{URL: "attachment://machine.png"}, embed.Image)

	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.False(t, st.Review.Dirty, "an approved delivery is history")
	draft := starter(st)
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		cur.Proposal = &draft
		cur.ChangeReview("ready")
		cur.Review.Dirty = false
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	require.NoError(t, m.restorePanels())
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	before.Review.Dirty = true
	require.Equal(t, before, after, "only queue a refresh for the outdated review")
}

func TestRestorePanelsUpgradesArtworkInPlaceOnce(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		st.Items[0].Name = "🐄"
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	filename, edits := "lillys-pad-unifont.png", 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		require.True(t, strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"))
		if r.Method == http.MethodPatch {
			require.NoError(t, r.ParseMultipartForm(4<<20))
			defer r.MultipartForm.RemoveAll()
			filename = r.MultipartForm.File["files[0]"][0].Filename
			require.Contains(t, r.FormValue("payload_json"), "attachment://"+filename)
			edits++
		} else {
			require.Equal(t, http.MethodGet, r.Method)
		}
		return jsonResponse(fmt.Sprintf(`{"id":"4","attachments":[{"filename":%q}]}`, filename)), nil
	})
	require.NoError(t, m.restorePanels())
	require.NoError(t, m.restorePanels())
	require.Equal(t, 1, edits)
	require.Equal(t, "lillys-pad-winter.gif", filename)
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, before, after, "refreshing the image must not change the shop or its controls")
}

func TestRestoreUpgradesExistingShelfMenuWithoutReposting(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	panel := fmt.Sprintf(`{"components":[{"type":1,"components":[{"type":3,"custom_id":"vend:pick:%s"}]}]}`, st.SaleKey)
	edits := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		require.True(t, strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"))
		if r.Method == http.MethodPatch {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			panel = string(body)
			require.Contains(t, panel, `"vend:pick:`+st.SaleKey+`:`)
			require.NotContains(t, panel, `"attachments"`)
			require.NotContains(t, panel, `"embeds"`)
			edits++
		} else {
			require.Equal(t, http.MethodGet, r.Method)
		}
		return jsonResponse(panel), nil
	})
	require.NoError(t, m.restorePanels())
	require.NoError(t, m.restorePanels())
	require.Equal(t, 1, edits)
}

func submitCurrentOrder(tools []copilot.Tool) (string, error) {
	result, err := tools[0].Handler(copilot.ToolInvocation{Arguments: map[string]any{}})
	if err != nil {
		return "", err
	}
	var r report
	if err := json.Unmarshal([]byte(result.TextResultForLLM), &r); err != nil {
		return "", err
	}
	_, err = tools[1].Handler(copilot.ToolInvocation{Arguments: map[string]any{"shelves": orderRows(r)}})
	return "", err
}

func TestRestockEntryPointsStartAndResumeTheSameEditor(t *testing.T) {
	for _, entry := range []string{"next", "propose"} {
		t.Run(entry, func(t *testing.T) {
			m := testMachine(t)
			initial, err := m.db.Vending("1")
			require.NoError(t, err)
			next := component("9", "next", true)
			next.Message.Flags = discordgo.MessageFlagsEphemeral
			start, resume := next, vendingCommand("propose", discordgo.PermissionAdministrator)
			if entry == "propose" {
				start, resume = resume, start
			}
			s, err := discordgo.New("")
			require.NoError(t, err)
			var ack discordgo.InteractionResponse
			var edit string
			s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				switch r.Method {
				case "POST":
					return jsonResponse(`{}`), json.NewDecoder(r.Body).Decode(&ack)
				case "PATCH":
					if err := r.ParseMultipartForm(4 << 20); err != nil {
						return nil, err
					}
					defer r.MultipartForm.RemoveAll()
					edit = r.FormValue("payload_json")
					return jsonResponse(`{}`), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			calls := 0
			m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
				calls++
				if ack.Type == 0 {
					return "", fmt.Errorf("started drafting before acknowledging the interaction")
				}
				return submitCurrentOrder(tools)
			}
			m.handle(s, start)
			if entry == "next" {
				require.Equal(t, discordgo.InteractionResponseUpdateMessage, ack.Type)
			} else {
				require.Equal(t, discordgo.InteractionResponseDeferredChannelMessageWithSource, ack.Type)
				require.Equal(t, discordgo.MessageFlagsEphemeral, ack.Data.Flags)
			}
			draft, err := m.db.Vending("1")
			require.NoError(t, err)
			require.NotNil(t, draft.Proposal)
			require.Contains(t, edit, "attachment://preview.png")
			require.Contains(t, edit, "vend:force:"+draft.ReviewKey)
			edited, err := m.submitShelf(start, draft, "save-draft", draft.ReviewKey+":A2", answers{
				"stock": {"3"}, "name": {"hotdog"}, "price": {"2"}, "colour": {"Gold"},
			})
			require.NoError(t, err)
			resumed, err := dispatch(m, resume)
			require.NoError(t, err)
			require.Equal(t, edited.Embeds, resumed.Embeds)
			require.Equal(t, edited.Components, resumed.Components)
			require.Equal(t, 1, calls)
			after, err := m.db.Vending("1")
			require.NoError(t, err)
			require.Equal(t, 2, after.Proposal.Items[1].Price)
			require.Equal(t, initial.Items, after.Items)
		})
	}
}

func TestOpeningDuringRestockSharesThePendingDraft(t *testing.T) {
	m := testMachine(t)
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	release := make(chan struct{})
	m.ask = func(_ context.Context, _ string, _ []copilot.Tool) (string, error) {
		<-release
		return "", fmt.Errorf("unavailable")
	}
	build, err := m.startProposal("1", before.ReviewKey)
	require.NoError(t, err)
	t.Cleanup(func() {
		close(release)
		<-build.done
	})
	during, err := m.db.Vending("1")
	require.NoError(t, err)
	for _, key := range []string{before.ReviewKey, during.ReviewKey} {
		joined, err := m.startProposal("1", key)
		require.NoError(t, err)
		require.Same(t, build, joined)
	}
}

func TestRestockFailureOffersManualDraftInPlace(t *testing.T) {
	m := testMachine(t)
	m.ask = func(context.Context, string, []copilot.Tool) (string, error) {
		return "", fmt.Errorf("private session details")
	}
	out, err := dispatch(m, component("9", "next", true))
	require.NoError(t, err)
	require.Contains(t, out.Embeds[0].Description, "couldn't finish")
	require.NotContains(t, out.Embeds[0].Description, "timed out")
	require.NotContains(t, out.Embeds[0].Description, "private session details")
	manual, err := dispatch(m, component("9", firstButton(out), true))
	require.NoError(t, err)
	require.Contains(t, manual.Embeds[0].Description, "Early preview")
	resumed, err := dispatch(m, vendingCommand("propose", discordgo.PermissionAdministrator))
	require.NoError(t, err)
	require.Equal(t, manual.Components, resumed.Components)
}

func TestRestockRetryGetsItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMachine(t)
		require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
			st.Waiting = true
			return nil
		}))
		start := time.Now()
		attempts := 0
		m.ask = func(ctx context.Context, _ string, _ []copilot.Tool) (string, error) {
			attempts++
			if attempts == 1 {
				time.Sleep(4 * time.Minute)
				return "", nil // No valid order, so Lilly gets one retry.
			}
			<-ctx.Done()
			return "", fmt.Errorf("session stopped without wrapping the deadline")
		}
		out, err := dispatch(m, component("9", "next", true))
		require.NoError(t, err)
		require.Equal(t, 2, attempts)
		require.Equal(t, 9*time.Minute, time.Since(start))
		st, err := m.db.Vending("1")
		require.NoError(t, err)
		require.Zero(t, st.BuildingSince)
		require.True(t, st.Waiting)
		require.Nil(t, st.Proposal)
		require.Contains(t, out.Embeds[0].Description, "timed out")
		require.Contains(t, out.Embeds[0].Description, "Out of order")
		require.Equal(t, reviewMessage(st).Embeds, out.Embeds)
		require.Equal(t, "manual:"+st.ReviewKey, firstButton(out))
		require.True(t, st.InvalidateReview(), "settings changes must retire a timeout card")
	})
}

func TestTimedOutReplacementKeepsPreviousDraft(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	_, err = dispatch(m, component("9", "manual:"+st.ReviewKey, true))
	require.NoError(t, err)
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	m.ask = func(context.Context, string, []copilot.Tool) (string, error) {
		return "", fmt.Errorf("waiting for session: %w", context.DeadlineExceeded)
	}
	confirm, err := dispatch(m, component("9", "retry:"+before.ReviewKey, true))
	require.NoError(t, err)
	out, err := dispatch(m, component("9", firstButton(confirm), true))
	require.NoError(t, err)
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, before.Proposal, after.Proposal)
	require.Equal(t, before.Items, after.Items)
	require.Contains(t, out.Embeds[0].Description, "timed out")
	require.Contains(t, out.Embeds[0].Description, "previous draft is still here")
	require.Equal(t, reviewMessage(after).Embeds[0].Description, out.Embeds[0].Description)
}

func TestRestockRecoveryWaitsForBothAttempts(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		st.Settings.ProposalTimeoutMinutes = 7
		st.ChangeReview("building")
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		st.BuildingSince = friday.Unix()
		return nil
	}))
	mockDelivery(t, m, func(r *http.Request) (*http.Response, error) {
		return jsonResponse(`{"id":"5","channel_id":"3"}`), nil
	})
	m.now = func() time.Time { return friday.Add(14 * time.Minute) }
	require.NoError(t, m.tick())
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, "building", st.ReviewStatus)

	m.now = func() time.Time { return friday.Add(15 * time.Minute) }
	require.NoError(t, m.tick())
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.Zero(t, st.BuildingSince)
	require.Contains(t, reviewMessage(st).Embeds[0].Description, "timed out")
}

func TestReopeningShelfUsesSavedValuesAndFreshFields(t *testing.T) {
	for _, draft := range []bool{true, false} {
		t.Run(fmt.Sprintf("draft=%t", draft), func(t *testing.T) {
			m := testMachine(t)
			st, err := m.db.Vending("1")
			require.NoError(t, err)
			action := "edit:" + st.EditKey + ":A2"
			if draft {
				editor, err := dispatch(m, component("9", "manual:"+st.ReviewKey, true))
				require.NoError(t, err)
				edit := editor.Components[0].(discordgo.ActionsRow).Components[1].(discordgo.Button)
				require.Equal(t, "Edit A2", edit.Label)
				action = strings.TrimPrefix(edit.CustomID, prefix)
			}
			open := func() *data {
				t.Helper()
				out, err := dispatch(m, component("9", action, true))
				require.NoError(t, err)
				require.Contains(t, out.Title, "A2")
				require.LessOrEqual(t, len(out.CustomID), 100)
				return out
			}
			first := open()
			second := open()
			require.NotEqual(t, first.CustomID, second.CustomID)
			var fields []discordgo.MessageComponent
			for j, c := range second.Components {
				old := first.Components[j].(discordgo.Label).Component
				switch input := c.(discordgo.Label).Component.(type) {
				case discordgo.TextInput:
					require.NotEqual(t, old.(discordgo.TextInput).CustomID, input.CustomID)
					require.Equal(t, old.(discordgo.TextInput).Value, input.Value)
					fields = append(fields, &input)
				case discordgo.SelectMenu:
					require.NotEqual(t, old.(discordgo.SelectMenu).CustomID, input.CustomID)
					for _, opt := range input.Options {
						require.Equal(t, opt.Value == "Gold", opt.Default)
					}
					input.Values = []string{"Mint"}
					fields = append(fields, &input)
				}
			}
			save := component("9", "", true)
			save.Type = discordgo.InteractionModalSubmit
			save.Data = discordgo.ModalSubmitInteractionData{CustomID: second.CustomID, Components: fields}
			out, err := dispatch(m, save)
			require.NoError(t, err)
			if !draft {
				_, err = dispatch(m, component("9", firstButton(out), true))
				require.NoError(t, err)
			}
			after, err := m.db.Vending("1")
			require.NoError(t, err)
			if draft {
				require.Equal(t, "Mint", after.Proposal.Items[1].Color)
				require.Equal(t, st.Items, after.Items)
			} else {
				require.Equal(t, "Mint", after.Items[1].Color)
			}
			_, err = dispatch(m, save)
			require.ErrorIs(t, err, database.ErrVendingStale)
		})
	}
}

func TestManualOrderCanRepairMultiplePricesBeforeApproval(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Items[0].Price, st.Items[1].Price = 2, 3
		st.Settings.Bonuses, st.Settings.RegularCap = false, 1
		st.Waiting = true
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	_, err = dispatch(m, component("9", "manual:"+st.ReviewKey, true))
	require.NoError(t, err)
	for j := range 2 {
		st, err = m.db.Vending("1")
		require.NoError(t, err)
		item := st.Proposal.Items[j]
		out, err := m.submitShelf(component("9", "", true), st, "save-draft", st.ReviewKey+":"+codes[j], answers{
			"name": {item.Name}, "price": {"1"}, "stock": {"4"}, "colour": {item.Color},
		})
		require.NoError(t, err)
		require.NotEmpty(t, out.Embeds, out.Content)
		st, err = m.db.Vending("1")
		require.NoError(t, err)
		out, err = dispatch(m, component("9", "approve:"+st.ReviewKey, true))
		require.NoError(t, err)
		if j == 0 {
			require.Contains(t, out.Content, "Can't approve")
		}
	}
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.False(t, st.Waiting)
	require.Equal(t, 1, st.Items[0].Price)
	require.Equal(t, 1, st.Items[1].Price)
}

func TestAdminReplacementClearsPinButPriceEditsKeepIt(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Items[0].Pinned, st.Items[1].Pinned = true, true
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		return nil
	}))
	for j, name := range []string{"Warm cinnamon roll", "pretzel"} {
		st, err := m.db.Vending("1")
		require.NoError(t, err)
		_, err = m.submitShelf(component("9", "", true), st, "save-draft", st.ReviewKey+":"+codes[j], answers{
			"name": {name}, "price": {"2"}, "stock": {"4"}, "colour": {st.Items[j].Color},
		})
		require.NoError(t, err)
	}
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.NoError(t, approve(&st, "9", m.now(), true))
	require.True(t, st.Items[0].Pinned)
	require.Equal(t, "pretzel", st.Items[1].Name)
	require.False(t, st.Items[1].Pinned)
	require.True(t, stockReport(st, nil).Shelves[1].Replace)
}

func TestEmptyAnyDraftShelfBeforeApproval(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Waiting = true
		st.Items[0].Pinned = true
		st.Items[1] = database.VendingItem{}
		p := starter(*st)
		p.Modifier = &database.VendingEffect{Name: "Sticky", Base: p.Items}
		p.Items[2].Name = "sticky student loans"
		p.Items[1].Name = "umbrella"
		p.Additions[1] = &database.VendingAddition{FromChat: true}
		p.Reasons[1] = "a rainy day"
		st.Proposal = &p
		st.ChangeReview("ready")
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	editor, err := preview(before)
	require.NoError(t, err)
	require.Len(t, editor.Components, 5)
	menu := editor.Components[2].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
	require.Equal(t, "Empty a shelf", menu.Placeholder)
	require.Len(t, menu.Options, 6)
	first := strings.TrimPrefix(menu.CustomID, prefix)
	denied, err := dispatch(m, component("8", first, false, "A1"))
	require.NoError(t, err)
	require.Contains(t, denied.Content, "Administrator")
	st := before
	for j := range codes {
		menu := editor.Components[2].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
		editor, err = dispatch(m, component("9", strings.TrimPrefix(menu.CustomID, prefix), true, menu.Options[j].Value))
		require.NoError(t, err)
		st, err = m.db.Vending("1")
		require.NoError(t, err)
		require.Equal(t, before.Items, st.Items)
		require.Equal(t, database.VendingItem{}, st.Proposal.Items[j])
		require.Nil(t, st.Proposal.Additions[j])
		require.Empty(t, st.Proposal.Reasons[j])
		if st.Proposal.Modifier != nil {
			require.Equal(t, database.VendingItem{}, st.Proposal.Modifier.Base[j])
		}
		if j == 0 {
			require.Contains(t, editor.Embeds[0].Description, "Emptied by an admin")
			_, err = dispatch(m, component("9", first, true, "B3"))
			require.ErrorIs(t, err, database.ErrVendingStale)
		}
		if j == 4 {
			single := st
			require.NoError(t, approve(&single, "9", friday, false))
			require.Len(t, shelfPicker(single, false).Options, 1)
			require.Empty(t, normalShelf(single)[0].Name)
			require.Empty(t, starter(single).Items[0].Name)
		}
	}
	require.Contains(t, editor.Embeds[0].Description, "Total stock: 0")
	require.ErrorContains(t, approve(&st, "9", friday, false), "at least one shelf")
	require.True(t, st.Waiting)
	require.Equal(t, before.Items, st.Items)
}

func TestOpeningAtRolloverReplacesTheEarlyPreviewOnce(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		early := starter(*st)
		early.Items[1].Price = 2
		st.Proposal = &early
		st.ChangeReview("ready")
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	m.now = func() time.Time { return time.Unix(before.Next, 0) }
	calls := 0
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		calls++
		return submitCurrentOrder(tools)
	}
	// Both interactions read the same state just before the scheduled tick.
	for _, action := range []string{"next", "propose"} {
		out, err := m.admin(component("9", action, true), before, action, "")
		require.NoError(t, err)
		require.Contains(t, out.Embeds[0].Description, "Out of order until approved.")
		actions := out.Components[len(out.Components)-1].(discordgo.ActionsRow).Components
		require.Equal(t, "Approve restock", actions[0].(discordgo.Button).Label)
	}
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, 1, after.Proposal.Items[1].Price)
	require.Equal(t, before.Next, after.LastPay)
	require.Equal(t, before.Unspent+before.Settings.Allowance, after.Unspent)
}

func TestFridayRestockNeedsAdminApproval(t *testing.T) {
	m := testMachine(t)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	now := friday.AddDate(0, 0, 7)
	m.now = func() time.Time { return now }
	var mu sync.Mutex
	var draftSent, postedClosed, postedOpen bool
	var modelCalls, reviewPosts int
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"66560"}]`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3"):
			return jsonResponse(`{"id":"3","guild_id":"1","type":0,"permission_overwrites":[{"type":0,"id":"1","deny":"1024","allow":"0"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(body), "pending approval") {
				postedClosed = true
			}
			if strings.Contains(string(body), "Choose a thing") {
				postedOpen = true
			}
			return jsonResponse(`{"id":"4","channel_id":"2"}`), nil
		case strings.Contains(r.URL.Path, "/channels/3/messages"):
			var card discordgo.Message
			if err := json.NewDecoder(r.Body).Decode(&card); err != nil {
				return nil, err
			}
			if r.Method == "POST" {
				reviewPosts++
			}
			if len(card.Embeds) == 1 && strings.Contains(card.Embeds[0].Description, "Raised the price from 1 to 2") {
				draftSent = true
			}
			return jsonResponse(fmt.Sprintf(`{"id":"%d","channel_id":"3"}`, 43+reviewPosts)), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	m.ask = func(ctx context.Context, _ string, tools []copilot.Tool) (string, error) {
		mu.Lock()
		modelCalls++
		mu.Unlock()
		res, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
		if err != nil {
			return "", err
		}
		var r report
		if err := json.Unmarshal([]byte(res.TextResultForLLM), &r); err != nil {
			return "", err
		}
		var rows []map[string]any
		for _, item := range r.Shelves {
			price := item.Price
			if item.Code == "A2" {
				price = 2
			}
			rows = append(rows, map[string]any{"code": item.Code, "name": item.Name, "stock": item.Stock, "price": price, "reason": "Includes the bun."})
		}
		result, err := tools[1].Handler(copilot.ToolInvocation{ToolName: "submit_restock", Arguments: map[string]any{"shelves": rows, "modifier": ""}})
		if err != nil || result.ResultType != "success" {
			return "", fmt.Errorf("submission failed: %v %s", err, result.TextResultForLLM)
		}
		return "Draft ready.", nil
	}
	require.NoError(t, m.tick())
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return draftSent && postedClosed
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, m.tick())
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, st.Waiting)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, st.Proposal.Items[1].Price)
	require.Equal(t, "44", st.Review.ID)
	require.Equal(t, "4", st.Panel.ID)
	oldKey := st.ReviewKey
	view, err := dispatch(m, vendingCommand("propose", discordgo.PermissionAdministrator))
	require.NoError(t, err)
	actions := view.Components[len(view.Components)-1].(discordgo.ActionsRow).Components
	require.Equal(t, prefix+"approve:"+oldKey, actions[0].(discordgo.Button).CustomID)
	retry, err := dispatch(m, component("9", "retry:"+oldKey, true))
	require.NoError(t, err)
	_, err = dispatch(m, component("9", firstButton(retry), true))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, err := m.db.Vending("1")
		return err == nil && current.Review.ID == "45" && !current.Review.Dirty
	}, 5*time.Second, 10*time.Millisecond)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	stale, err := dispatch(m, component("9", "approve:"+oldKey, true))
	require.NoError(t, err)
	require.Contains(t, stale.Content, "proposal changed")
	out, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.Contains(t, out.Content, "Sales are open")
	require.Eventually(t, func() bool {
		st, err := m.db.Vending("1")
		return err == nil && !st.Panel.Dirty && !st.Review.Dirty && st.Items[1].Price == 2
	}, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.True(t, postedOpen)
	require.Equal(t, 2, modelCalls)
	require.Equal(t, 2, reviewPosts)
}

func mockDelivery(t *testing.T, m *Module, messages transport) {
	t.Helper()
	s, err := discordgo.New("")
	require.NoError(t, err)
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"0"}]`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3"):
			return jsonResponse(`{"id":"3","guild_id":"1","type":0}`), nil
		default:
			return messages(r)
		}
	})
	m.session = s
}

func TestApprovedRestockReportsPanelFailureUntilRetry(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Waiting = true
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	m.panelFile = closedPanelImage
	attempts := 0
	var receipts []string
	mockDelivery(t, m, func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			attempts++
			if attempts == 1 {
				res := jsonResponse(`{"message":"Missing Permissions","code":50013}`)
				res.StatusCode = http.StatusForbidden
				return res, nil
			}
			return jsonResponse(`{"id":"4","channel_id":"2"}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3/messages/5"):
			var edit discordgo.MessageEdit
			if err := json.NewDecoder(r.Body).Decode(&edit); err != nil {
				return nil, err
			}
			require.Empty(t, *edit.Components)
			receipts = append(receipts, (*edit.Embeds)[0].Description)
			return jsonResponse(`{"id":"5","channel_id":"3"}`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	reply, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.NotContains(t, reply.Content, "Sales are open")
	require.Contains(t, reply.Content, "retry")
	require.Len(t, receipts, 1)
	require.NotContains(t, receipts[0], "delivered")
	pending, err := m.db.Vending("1")
	require.NoError(t, err)
	require.True(t, pending.Panel.Dirty)
	require.Nil(t, pending.Proposal)
	require.NoError(t, m.tick())
	require.NoError(t, m.tick())
	require.Equal(t, 2, attempts)
	require.Len(t, receipts, 2)
	require.Contains(t, receipts[1], "24 units** delivered")
	published, err := m.db.Vending("1")
	require.NoError(t, err)
	require.False(t, published.Panel.Dirty)
	require.Equal(t, pending.Items, published.Items)
	require.Equal(t, pending.SaleKey, published.SaleKey)
}

func TestEachDraftReadsIdeasOnceAndReportsOnlyFilteredCounts(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Settings.Ideas = []string{"5", "6", "7"}
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	pages := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/roles"):
			return jsonResponse(`[{"id":"1","permissions":"66560"}]`), nil
		case strings.HasSuffix(path, "/channels/7"):
			return jsonResponse(`{"id":"7","guild_id":"1","type":0,"permission_overwrites":[{"type":0,"id":"1","deny":"1024","allow":"0"}]}`), nil
		case strings.HasSuffix(path, "/channels/5"), strings.HasSuffix(path, "/channels/6"):
			return jsonResponse(`{"guild_id":"1","type":0}`), nil
		case strings.HasSuffix(path, "/channels/5/messages"):
			page := pages % 5
			pages++
			require.Equal(t, "100", r.URL.Query().Get("limit"))
			before := ""
			if page != 0 {
				before = fmt.Sprint(1001 - page*100)
			}
			require.Equal(t, before, r.URL.Query().Get("before"))
			var messages []discordgo.Message
			for n := range 100 {
				messages = append(messages, discordgo.Message{ID: fmt.Sprint(1000 - page*100 - n), ChannelID: "5",
					Author: &discordgo.User{Username: "Moss"}, Timestamp: friday, Content: "🦗"})
			}
			b, err := json.Marshal(messages)
			return jsonResponse(string(b)), err
		case strings.HasSuffix(path, "/channels/6/messages"):
			require.Empty(t, r.URL.Query().Get("before"))
			return jsonResponse(`[
				{"channel_id":"6","author":{"username":"Fern"},"timestamp":"2026-12-25T17:00:00Z","content":"Hello Moss"},
				{"channel_id":"6","author":{},"timestamp":"2026-12-25T16:00:00Z","content":"https://example.org"},
				{"channel_id":"6","author":{"bot":true},"timestamp":"2026-12-25T15:00:00Z","content":"bot"},
				{"channel_id":"6","author":{},"timestamp":"2026-12-01T15:00:00Z","content":"too old"}
			]`), nil
		default:
			return nil, fmt.Errorf("unexpected request to %s", path)
		}
	})
	attempts := 0
	m.ask = func(_ context.Context, _ string, tools []copilot.Tool) (string, error) {
		attempts++
		for range 2 {
			result, err := tools[0].Handler(copilot.ToolInvocation{ToolName: "stock_report", Arguments: map[string]any{}})
			require.NoError(t, err)
			var r report
			require.NoError(t, json.Unmarshal([]byte(result.TextResultForLLM), &r))
			require.Len(t, r.RecentChat, 501)
			require.Equal(t, "500: 🦗", r.RecentChat[499])
			require.Equal(t, "501: Hello [member]", r.RecentChat[500])
		}
		var rows []map[string]any
		for j, item := range st.Items {
			rows = append(rows, map[string]any{"code": codes[j], "name": item.Name, "price": item.Price, "stock": item.Stock})
		}
		if attempts == 1 {
			rows[0]["reason"] = strings.Repeat("a", 101)
		} else if attempts == 3 {
			rows[0]["pinned"] = false
		}
		b, err := json.Marshal(map[string]any{"shelves": rows})
		return string(b), err
	}
	for n := 1; n <= 2; n++ {
		st.Proposal, err = m.buildProposal(t.Context(), "1", st)
		require.NoError(t, err)
		require.Equal(t, 2*n, attempts, "one retry for each invalid order")
		require.Equal(t, 5*n, pages)
		st.ChangeReview("ready")
		summary := reviewMessage(st).Embeds[0].Fields[0]
		require.Equal(t, "Ideas · 501 messages read", summary.Name)
		require.Contains(t, summary.Value, "<#5> · 500")
		require.Contains(t, summary.Value, "<#6> · 1")
		require.Contains(t, summary.Value, "<#7> · unavailable")
		state, err := json.Marshal(st)
		require.NoError(t, err)
		require.NotContains(t, string(state), "🦗")
		require.NotContains(t, string(state), "Hello [member]")
	}
}

func TestRestockReviewGroupsChangesAndKeepsTheirSources(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0] = database.VendingItem{}
	st.Items[1].Price, st.Items[1].Left = 2, 3
	st.Items[2].Stock, st.Items[2].Left = 2, 0
	r := stockReport(st, []database.ScoreItemStats{{ScoreItem: database.ScoreItem{Name: "tea", Count: 4}}})
	r.RecentChat = []string{"an umbrella would help", "forgot my umbrella"}
	rows := orderRows(r)
	rows[0] = map[string]any{"code": "A1", "name": "umbrella", "price": 1, "stock": 3, "evidence": []int{1, 2}, "reason": "chat mentioned it twice"}
	rows[1]["price"], rows[1]["reason"] = 1, "only 1 of 4 sold last week"
	rows[2]["stock"], rows[2]["reason"] = 4, "it sold out two weeks in a row"
	rows[3]["weekly"] = map[string]any{"name": "sticky glass of choccy milk", "price": 1, "stock": 4}
	rows[3]["reason"] = "someone spilled it"
	rows[4]["name"], rows[4]["reason"] = "tea", "all 4 sold last time"
	rows[4]["rotation_reason"] = "it has had three straight sellouts"
	rows[5]["reason"] = "we sold 3 of 4 at this price"
	raw, err := json.Marshal(map[string]any{"shelves": rows, "modifier": "Sticky"})
	require.NoError(t, err)
	st.Proposal, err = parseProposal(string(raw), st, r)
	require.NoError(t, err)
	st.ChangeReview("ready")
	require.NoError(t, m.db.UpdateVending("1", func(cur *database.VendingMachine) error {
		*cur = st
		return nil
	}))
	saved, err := m.db.Vending("1")
	require.NoError(t, err)
	card := reviewMessage(saved).Embeds[0]
	require.Equal(t, fmt.Sprintf(`Early preview. Next scheduled restock <t:%d:R>.

**New from chat**
- **umbrella** | A1
  cost: 1
  stock: 3
  reason: Added it because chat mentioned it twice.

**Returning**
- **tea** | B2
  cost: 1
  stock: 4
  reason: Brought it back because all 4 sold last time.

**Rotating out**
- **hotel mattress** | B2
  reason: Rotated it out because it has had three straight sellouts.

**Modifier this week** · Sticky
- **sticky glass of choccy milk** | B1
  cost: 1
  stock: 4
  reason: Applied Sticky because someone spilled it.

**Keeping**
- **hotdog** | A2
  cost: 1
  stock: 4
  reason: Lowered the price from 2 to 1 because only 1 of 4 sold last week.

- **student loans** | A3
  cost: 1
  stock: 4
  reason: Raised stock from 2 to 4 because it sold out two weeks in a row.

- **ducks** | B3
  cost: 1
  stock: 4
  reason: No change. We sold 3 of 4 at this price.

**Total stock: 23**`, st.Next), card.Description)
	editor, err := dispatch(m, vendingCommand("propose", discordgo.PermissionAdministrator))
	require.NoError(t, err)
	require.Equal(t, card.Title, editor.Embeds[0].Title)
	require.Equal(t, card.Description, editor.Embeds[0].Description)

	edited, err := m.submitShelf(component("9", "", true), saved, "save-draft", saved.ReviewKey+":A1", answers{
		"name": {"rain boots"}, "price": {"1"}, "stock": {"3"}, "colour": {"Gold"},
	})
	require.NoError(t, err)
	require.NotContains(t, edited.Embeds[0].Description, "New from chat")
	require.NotContains(t, edited.Embeds[0].Description, "umbrella")
	require.NotContains(t, edited.Embeds[0].Description, "chat mentioned")
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Nil(t, after.Proposal.Additions[0])
	require.NoError(t, approve(&after, "9", m.now(), true))
	next := starter(after)
	require.Equal(t, "rain boots", next.Items[0].Name, "an ordinary edit must not revert under a different shelf's modifier")
	require.Equal(t, "glass of choccy milk", next.Items[3].Name, "the actual weekly variant must revert")
}

func TestReviewWithLongEscapedNamesFitsDiscord(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	p := starter(st)
	for j, code := range codes {
		st.Items[j].Name = strings.Repeat("_", 98) + code
		p.Items[j].Name = strings.Repeat("*", 98) + code
		p.Reasons[j] = "Edited by an admin."
	}
	st.Proposal = &p
	st.ChangeReview("ready")
	card := reviewMessage(st).Embeds[0]
	require.LessOrEqual(t, len(utf16.Encode([]rune(card.Description))), 4096)
	for j := range codes {
		require.Contains(t, card.Description, clean(st.Items[j].Name))
		require.Contains(t, card.Description, clean(p.Items[j].Name))
	}

	p.Manual = false
	p.Modifier = &database.VendingEffect{Name: strings.Repeat("_", maxModifierName), Base: st.Items}
	p.Modifier.Base[0].Name = "replacement"
	p.Additions[0] = &database.VendingAddition{RotationReason: strings.Repeat("_", 100)}
	for j := range p.Reasons {
		p.Reasons[j] = strings.Repeat("*", 100)
	}
	st.ChangeReview("invalid-order")
	card = reviewMessage(st).Embeds[0]
	require.LessOrEqual(t, len(utf16.Encode([]rune(card.Description))), 4096)
	require.Contains(t, card.Description, "**Total stock: 24**")
}

func TestForceRestockDeliversTheEditedPreviewWithoutAWeeklyPayout(t *testing.T) {
	m := testMachine(t)
	get := func() database.VendingMachine {
		st, err := m.db.Vending("1")
		require.NoError(t, err)
		return st
	}
	click := func(action string) *data {
		out, err := dispatch(m, component("9", action, true))
		require.NoError(t, err)
		return out
	}
	initial := get()
	wallet := database.Wallet{Bonus: 2}
	require.NoError(t, m.db.AdjustWallet(database.WalletEntry{ID: "adjust", Guild: "1", User: "7", Actor: "9",
		Reason: "Bonus balance", Created: friday.Unix()}, database.Wallet{Regular: 1}, wallet, false, initial.Next))
	quote, err := dispatch(m, component("7", "pick:"+initial.SaleKey, false, "A2"))
	require.NoError(t, err)
	choice, err := dispatch(m, component("9", "queue:"+initial.ReviewKey, true, "use:Factory Seconds"))
	require.NoError(t, err)
	menu := click(firstButton(choice))
	manual := menu.Components[1].(discordgo.ActionsRow).Components[1].(discordgo.Button)
	require.Equal(t, "Build manually", manual.Label)
	click(strings.TrimPrefix(manual.CustomID, prefix))
	draft := get()
	_, err = m.submitShelf(component("9", "", true), draft, "save-draft", draft.ReviewKey+":A2", answers{
		"stock": {"3"}, "name": {"inside-out hotdog"}, "price": {"2"}, "colour": {"Gold"},
	})
	require.NoError(t, err)
	edited := get()
	view := click("next")
	force := view.Components[len(view.Components)-1].(discordgo.ActionsRow).Components[0].(discordgo.Button)
	require.Equal(t, "Force restock", force.Label)
	action := strings.TrimPrefix(force.CustomID, prefix)
	denied, err := dispatch(m, component("7", action, false))
	require.NoError(t, err)
	require.Contains(t, denied.Content, "Administrator")
	confirm := click(action)
	require.Contains(t, confirm.Content, "Factory Seconds")
	require.Equal(t, edited, get(), "asking for confirmation must not change the machine")
	commit := firstButton(confirm)
	mockDelivery(t, m, func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"):
			return jsonResponse(`{"id":"4","channel_id":"2"}`), nil
		case strings.HasSuffix(r.URL.Path, "/channels/3/messages"):
			return jsonResponse(`{"id":"5","channel_id":"3"}`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	require.Contains(t, click(commit).Content, "Sales are open")

	after := get()
	require.Equal(t, fill(*edited.Proposal), after.Items)
	require.Equal(t, edited.Proposal.Modifier, after.Modifier)
	require.Nil(t, after.Proposal)
	require.Nil(t, after.NextModifier)
	require.Equal(t, "9", after.ReviewedBy)
	require.True(t, after.ExcludeSales, "a partial week isn't a normal sales sample")
	require.Equal(t, initial.Next, after.Next)
	require.Equal(t, initial.LastPay, after.LastPay)
	require.Equal(t, initial.Unspent, after.Unspent)
	current, err := m.db.VendingWallet("1", "7")
	require.NoError(t, err)
	require.Equal(t, wallet, current)
	_, err = dispatch(m, component("7", firstButton(quote), false))
	require.ErrorIs(t, err, database.ErrVendingStale)
	_, err = dispatch(m, component("9", commit, true))
	require.ErrorIs(t, err, database.ErrVendingStale)
}

func TestEarlyRestockConfirmationCannotOutliveThePreview(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	_, err = dispatch(m, component("9", "manual:"+st.ReviewKey, true))
	require.NoError(t, err)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.NotNil(t, st.Proposal)
	require.False(t, st.Closed(m.now()))
	require.NotContains(t, fmt.Sprint(shelfForm(st, 0, false).Components), "price")
	reply, err := dispatch(m, component("9", "approve:"+st.ReviewKey, true))
	require.NoError(t, err)
	require.Contains(t, reply.Content, "preview")
	confirm, err := dispatch(m, component("9", "force:"+st.ReviewKey, true))
	require.NoError(t, err)
	admin := component("9", "", true)
	response, err := m.submitShelf(admin, st, "save-draft", st.ReviewKey+":A2", answers{
		"stock": {"3"}, "name": {"hotdog"}, "price": {"2"}, "colour": {"Pink"},
	})
	require.NoError(t, err)
	require.Contains(t, response.Embeds[0].Description, "cost: 2\n  stock: 3\n  reason: Changed the price from 1 to 2 and stock from 4 to 3.")
	stale, err := dispatch(m, component("9", firstButton(confirm), true))
	require.NoError(t, err)
	require.Contains(t, stale.Content, "proposal changed")
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, 1, st.Items[1].Price)
	require.Equal(t, 2, st.Proposal.Items[1].Price)

	m.now = func() time.Time { return time.Unix(st.Next-60, 0) }
	confirm, err = dispatch(m, component("9", "force:"+st.ReviewKey, true))
	require.NoError(t, err)
	m.now = func() time.Time { return time.Unix(st.Next, 0) }
	stale, err = dispatch(m, component("9", firstButton(confirm), true))
	require.NoError(t, err)
	require.Contains(t, stale.Content, "proposal changed")
}

func TestForcedRestockPreservesMaintenance(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Maintenance = true
	p := starter(st)
	st.Proposal = &p
	require.NoError(t, approve(&st, "9", friday, true))
	require.True(t, st.Maintenance)
	require.True(t, st.Closed(friday))
}
