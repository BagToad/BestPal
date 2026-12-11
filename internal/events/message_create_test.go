package events

import (
	"testing"

	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestOnMessageCreate_NilSafe(t *testing.T) {
	cfg := config.NewMockConfig(nil)
	s := &discordgo.Session{}

	// discordgo dispatches a partially populated MessageCreate (with nil
	// Message or nil Author) when JSON unmarshalling fails on unknown
	// component types. Ensure OnMessageCreate ignores them without panicking.
	cases := []*discordgo.MessageCreate{
		nil,
		{},
		{Message: &discordgo.Message{}},
		{Message: &discordgo.Message{Author: &discordgo.User{ID: "u1"}, Mentions: []*discordgo.User{nil}}},
	}

	for _, mc := range cases {
		require.NotPanics(t, func() {
			OnMessageCreate(s, mc, cfg, nil)
		})
	}
}
