package bot

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gamerpal/guard"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

type testGuard struct {
	guard.Noop
	intents    discordgo.Intent
	registered bool
}

func (g *testGuard) Intents() discordgo.Intent { return g.intents }

func (g *testGuard) RegisterHandlers(add func(any) func()) {
	g.registered = true
	add(func(*discordgo.Session, *discordgo.TypingStart) {})
}

func TestCallWithTimeout(t *testing.T) {
	require.NoError(t, callWithTimeout(time.Second, func() error {
		return nil
	}))

	sentinel := errors.New("boom")
	require.ErrorIs(t, callWithTimeout(time.Second, func() error {
		return sentinel
	}), sentinel)

	release := make(chan struct{})
	defer close(release)
	err := callWithTimeout(20*time.Millisecond, func() error {
		<-release
		return nil
	})
	require.ErrorIs(t, err, errSessionOpTimeout)
}

func TestGuardGatewayWiring(t *testing.T) {
	cfg := config.NewMockConfig(map[string]any{
		"bot_token":     "test",
		"database_path": filepath.Join(t.TempDir(), "bot.db"),
	})
	session, err := discordgo.New("Bot test")
	require.NoError(t, err)
	b, err := newWithEngine(cfg, session, guard.Noop{})
	require.NoError(t, err)
	defaultDB := b.commandModuleHandler.GetDB()
	t.Cleanup(func() { require.NoError(t, defaultDB.Close()) })
	base := discordgo.IntentsGuilds | discordgo.IntentsGuildMembers | discordgo.IntentsGuildMessages |
		discordgo.IntentMessageContent | discordgo.IntentDirectMessages | discordgo.IntentsGuildMessageReactions |
		discordgo.IntentsGuildScheduledEvents
	require.Equal(t, base, b.session.Identify.Intents)

	cfg = config.NewMockConfig(map[string]any{"database_path": filepath.Join(t.TempDir(), "provider.db")})
	session, err = discordgo.New("Bot test")
	require.NoError(t, err)
	engine := &testGuard{intents: discordgo.IntentGuildVoiceStates | discordgo.IntentGuildMessageTyping | discordgo.IntentAutoModerationExecution}
	b, err = newWithEngine(cfg, session, engine)
	require.NoError(t, err)
	providerDB := b.commandModuleHandler.GetDB()
	t.Cleanup(func() { require.NoError(t, providerDB.Close()) })
	require.True(t, engine.registered)
	require.Equal(t, base|engine.intents, b.session.Identify.Intents)
}
