package vending

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestRejectClosesReadyAndFailedReviews(t *testing.T) {
	for _, status := range []string{"ready", "failed", "invalid-order"} {
		t.Run(status, func(t *testing.T) {
			m := testMachine(t)
			require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
				if status == "ready" {
					p := starter(*st)
					st.Proposal = &p
				}
				st.Waiting = true
				st.ChangeReview(status)
				st.Review = database.VendingMessage{Channel: "3", ID: "5"}
				return nil
			}))
			st, err := m.db.Vending("1")
			require.NoError(t, err)
			actions := reviewMessage(st).Components[0].(discordgo.ActionsRow).Components
			reject := actions[len(actions)-1].(discordgo.Button)
			require.Equal(t, "Reject", reject.Label)
			confirm, err := dispatch(m, component("9", strings.TrimPrefix(reject.CustomID, prefix), true))
			require.NoError(t, err)
			_, err = dispatch(m, component("9", firstButton(confirm), true))
			require.NoError(t, err)
			after, err := m.db.Vending("1")
			require.NoError(t, err)
			require.Nil(t, after.Proposal)
			require.True(t, after.Waiting)
			require.Equal(t, st.Items, after.Items)
			card := reviewMessage(after)
			require.Empty(t, card.Components)
			require.Equal(t, "Proposal rejected.", card.Embeds[0].Description)
			m.OnMessageDelete(nil, &discordgo.MessageDelete{Message: &discordgo.Message{ID: "5", GuildID: "1"}})
			after, err = m.db.Vending("1")
			require.NoError(t, err)
			require.False(t, after.Review.Dirty, "deleting the receipt must not repost it")
		})
	}
}

func TestOldRejectCannotDiscardTheCurrentDraft(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		p := starter(*st)
		st.Proposal = &p
		st.ChangeReview("ready")
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	saved, err := m.db.Vending("1")
	require.NoError(t, err)
	click := component("9", "reject:old", false)
	click.ChannelID, click.AppID = "3", "77"
	require.NoError(t, json.Unmarshal([]byte(`{"id":"6","channel_id":"3","author":{"id":"77"},"components":[{"type":1,"components":[{"type":2,"custom_id":"vend:reject:old"}]}]}`), &click.Message))
	_, err = dispatch(m, click)
	require.NoError(t, err)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Empty(t, st.Retired)
	click.Member.Permissions = discordgo.PermissionAdministrator
	_, err = dispatch(m, click)
	require.NoError(t, err)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, "rejected", st.Retired["6"].Status)
	require.Equal(t, saved.Review, st.Review)
	require.Equal(t, saved.ReviewKey, st.ReviewKey)
	require.Equal(t, saved.Proposal, st.Proposal)

	click.Message.ID = "5"
	notice, err := dispatch(m, click)
	require.NoError(t, err)
	require.Empty(t, notice.Components)
	st, err = m.db.Vending("1")
	require.NoError(t, err)
	require.NotContains(t, st.Retired, "5")
	require.Equal(t, saved.Proposal, st.Proposal)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "PATCH", r.Method)
		require.True(t, strings.HasSuffix(r.URL.Path, "/channels/3/messages/6"))
		var edit discordgo.MessageEdit
		require.NoError(t, json.NewDecoder(r.Body).Decode(&edit))
		require.Empty(t, *edit.Components)
		require.Equal(t, "Proposal rejected.", (*edit.Embeds)[0].Description)
		return jsonResponse("{}"), nil
	})
	require.NoError(t, m.retirePosts("1"))
}

func TestQueuedModifierClosesFailedRecoveryCard(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.ChangeReview("failed")
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	confirm, err := dispatch(m, component("9", "queue:"+st.ReviewKey, true, "none"))
	require.NoError(t, err)
	_, err = dispatch(m, component("9", firstButton(confirm), true))
	require.NoError(t, err)
	cur, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, "5", cur.Review.ID)
	require.True(t, cur.Review.Dirty)
	require.Empty(t, reviewMessage(cur).Components)
}

func TestSupersededReviewCleanupRetriesAfterFailure(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Panel.Dirty = false
		st.ChangeReview("ready")
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		st.ChangeReview("building")
		return nil
	}))
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	attempts := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "PATCH", r.Method)
		require.True(t, strings.HasSuffix(r.URL.Path, "/channels/3/messages/5"))
		var edit discordgo.MessageEdit
		require.NoError(t, json.NewDecoder(r.Body).Decode(&edit))
		require.NotNil(t, edit.Components)
		require.Empty(t, *edit.Components)
		require.Nil(t, edit.Embeds)
		attempts++
		if attempts == 1 {
			return nil, errors.New("offline")
		}
		return jsonResponse("{}"), nil
	})
	require.ErrorContains(t, m.publish(false), "offline")
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Contains(t, st.Retired, "5")
	require.NoError(t, m.publish(false))
	require.NoError(t, m.publish(false))
	require.Equal(t, 2, attempts)
}

func TestControlAuditOnlyRetiresOldVendingPosts(t *testing.T) {
	m := testMachine(t)
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Review = database.VendingMessage{Channel: "3", ID: "5"}
		return nil
	}))
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	s.State.User = &discordgo.User{ID: "77"}
	var edits []string
	searches := 0
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "PATCH" {
			edits = append(edits, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			return jsonResponse("{}"), nil
		}
		searches++
		q := r.URL.Query()
		require.Equal(t, "77", q.Get("author_id"))
		ch := q.Get("channel_id")
		require.Contains(t, []string{"2", "3"}, ch)
		post := func(id, author, action string) string {
			return fmt.Sprintf(`{"id":%q,"channel_id":%q,"author":{"id":%q},"components":[{"type":1,"components":[{"type":2,"custom_id":%q}]}]}`, id, ch, author, action)
		}
		if ch == "2" {
			return jsonResponse(`{"total_results":2,"messages":[[
				{"id":"4","channel_id":"2","author":{"id":"77"},"components":[{"type":1,"components":[{"type":3,"custom_id":"vend:pick:current"}]}]},
				{"id":"old-2","channel_id":"2","author":{"id":"77"},"components":[{"type":1,"components":[{"type":3,"custom_id":"vend:pick:retired"}]}]}
			]]}`), nil
		}
		return jsonResponse(`{"total_results":4,"messages":[[` + strings.Join([]string{
			post("5", "77", "vend:review:current"), post("old-3", "77", "vend:retry:old"),
			post("other", "77", "gift:accept"), post("foreign", "88", "vend:review:old"),
		}, ",") + `]]}`), nil
	})
	require.NoError(t, m.auditControls())
	require.NoError(t, m.auditControls())
	require.Equal(t, 2, searches)
	require.ElementsMatch(t, []string{"old-2", "old-3"}, edits)
}
