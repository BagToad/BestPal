package score

import (
	"testing"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestGiveRoutesPlayerTransfersSeparatelyFromGrants(t *testing.T) {
	m, c := newTestModule(t, nil)
	cmds := map[string]*types.Command{}
	m.Register(cmds, nil)
	require.Nil(t, cmds["give"].ApplicationCommand.DefaultMemberPermissions)
	cmds["managethings"].HandlerFunc(nil, thingsCmd("grant", userOpt("a"), thingOpt("horses")))
	denied := thingsCmd("grant", userOpt("a"), thingOpt("unicorns"))
	denied.Member.Permissions = 0
	cmds["managethings"].HandlerFunc(nil, denied)
	cmds["managethings"].HandlerFunc(nil, thingsCmd("grant", userOpt("b"), thingOpt("ducks")))
	auto := autocomplete("give", userOpt("b"), focusedThing(""))
	auto.Member.User.ID = "a"
	m.HandleAutocomplete(nil, auto)
	require.Equal(t, []string{"horses"}, choiceNames(t, c))
	offer := interaction("give", "a", userOpt("b"), thingOpt("horses"))
	offer.ID = "gift"
	data := offer.ApplicationCommandData()
	data.Resolved = &discordgo.ApplicationCommandInteractionDataResolved{Users: map[string]*discordgo.User{"b": {ID: "b"}}, Members: map[string]*discordgo.Member{"b": {}}}
	offer.Data = data
	cmds["give"].HandlerFunc(nil, offer)
	last := c.responses[len(c.responses)-1]
	require.Equal(t, discordgo.MessageFlagsEphemeral, last.Data.Flags)
	require.Contains(t, last.Data.Content, "10 minutes")
	var posted, closed bool
	m.ops.PostGift = func(_ *discordgo.Session, ch string, msg *discordgo.MessageSend) (*discordgo.Message, error) {
		posted = true
		require.Equal(t, "chan1", ch)
		require.Equal(t, []string{"b"}, msg.AllowedMentions.Users)
		return &discordgo.Message{ID: "post"}, nil
	}
	m.ops.EditGift = func(_ *discordgo.Session, edit *discordgo.MessageEdit) error {
		closed = true
		require.Empty(t, *edit.Components)
		require.Contains(t, *edit.Content, "gave")
		return nil
	}
	click := func(action, user string) {
		i := interaction("give", user)
		i.Type = discordgo.InteractionMessageComponent
		i.Message = &discordgo.Message{ID: "post"}
		i.Data = discordgo.MessageComponentInteractionData{CustomID: "gift:" + action + ":gift"}
		m.HandleComponent(nil, i)
	}
	click("post", "a")
	require.True(t, posted)
	click("accept", "stranger")
	require.False(t, closed)
	click("accept", "b")
	require.True(t, closed)
	held, err := m.store.GetScoreItems("guild1", "b")
	require.NoError(t, err)
	require.Equal(t, []database.ScoreItem{{Name: "ducks", Count: 1}, {Name: "horses", Count: 1}}, held)
}

func TestDeletedOfferFreesSenderWithoutTransferring(t *testing.T) {
	m, _ := newTestModule(t, nil)
	_, err := m.store.GiveScoreItem("guild1", "a", "ducks", 1)
	require.NoError(t, err)
	now := m.now()
	post := func(id string) {
		t.Helper()
		_, err := m.store.DraftGift(database.Gift{ID: id, GuildID: "guild1", ChannelID: "shop", Sender: "a", Recipient: "b", Name: "ducks", Count: 1}, now)
		require.NoError(t, err)
		_, err = m.store.ActOnGift("guild1", id, "a", "shop", "", "post", now)
		require.NoError(t, err)
		require.NoError(t, m.store.BindGift(id, "msg"+id))
	}
	post("1")
	deleted := &discordgo.MessageDelete{Message: &discordgo.Message{GuildID: "guild1", ChannelID: "other", ID: "msg1"}}
	m.OnMessageDelete(nil, deleted)
	_, err = m.store.Gift("guild1", "1")
	require.NoError(t, err)
	deleted.ChannelID = "shop"
	m.OnMessageDelete(nil, deleted)
	_, err = m.store.ActOnGift("guild1", "1", "b", "shop", "msg1", "accept", now)
	require.ErrorIs(t, err, database.ErrGiftClosed)
	post("2")
	m.OnMessageDeleteBulk(nil, &discordgo.MessageDeleteBulk{GuildID: "guild1", ChannelID: "shop", Messages: []string{"other", "msg2"}})
	post("3")
	held, err := m.store.GetScoreItems("guild1", "a")
	require.NoError(t, err)
	require.Equal(t, []database.ScoreItem{{Name: "ducks", Count: 1}}, held)
}
