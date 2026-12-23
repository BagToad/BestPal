package guard

import (
	"database/sql"
	"errors"
	"testing"

	"gamerpal/guard"
	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"

	"github.com/stretchr/testify/require"
)

type configEngine struct {
	guard.Noop
	settings []guard.Setting
	get      func(string, string) (string, bool)
	binds    int
}

type databaseEngine struct {
	guard.Noop
	bind func(*sql.DB) error
}

func (e *databaseEngine) BindDatabase(db *sql.DB) error { return e.bind(db) }

func TestDatabaseBindingUsesExistingConnection(t *testing.T) {
	db, err := database.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	binds := 0
	engine := &databaseEngine{bind: func(conn *sql.DB) error {
		binds++
		require.Same(t, db.SQLDB(), conn)
		return nil
	}}
	deps := &types.Dependencies{DB: db, Guard: engine}
	mod := New(deps)
	mod.Register(nil, deps)
	require.Equal(t, 1, binds)
	require.NoError(t, mod.Err())
	require.NoError(t, db.SQLDB().Ping())
	require.Equal(t, 1, db.SQLDB().Stats().MaxOpenConnections)
}

func TestDatabaseBindingIsOptionalWithoutDatabase(t *testing.T) {
	engine := &databaseEngine{bind: func(*sql.DB) error {
		t.Fatal("binding must not run without a database")
		return nil
	}}
	mod := New(&types.Dependencies{Guard: engine})
	mod.Register(nil, nil)
	mod.Register(nil, &types.Dependencies{})
	require.NoError(t, mod.Err())

	db, err := database.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	deps := &types.Dependencies{DB: db}
	noop := New(deps)
	noop.Register(nil, deps)
	require.NoError(t, noop.Err())
	require.NoError(t, db.SQLDB().Ping())
}

func (e *configEngine) ConfigSettings() []guard.Setting { return e.settings }

func (e *configEngine) BindConfig(get func(string, string) (string, bool)) {
	e.get = get
	e.binds++
}

func TestConfigDescriptorConversion(t *testing.T) {
	cause := errors.New("invalid value")
	contextCause := errors.New("invalid for guild")
	var seenGuild, seenValue string
	engine := &configEngine{settings: []guard.Setting{
		{
			Key: "example", Category: guard.CategoryMisc, Label: "Example", Description: "A setting",
			Kind: guard.KindEnum, Default: "first", EnumOptions: []guard.Option{
				{Value: "first", Label: "First", Aliases: []string{"old-first"}}, {Value: "second", Label: "Second"},
			},
			Topic: "Example topic", TopicDescription: "Example topic help",
			Section: "Example section", TextChannelOnly: true, VoiceChannelOnly: true,
			Validate: func(raw string) error {
				if raw == "invalid" {
					return cause
				}
				return nil
			},
			ValidateForGuild: func(guildID, value string) error {
				seenGuild, seenValue = guildID, value
				return contextCause
			},
		},
		{Key: "empty", Category: "Custom category", Kind: "custom_kind", EnumOptions: []guard.Option{}},
		{Key: "nil", Kind: guard.KindString},
	}}
	mod := New(&types.Dependencies{Guard: engine})
	settings := mod.ConfigSettings()
	require.Len(t, settings, 3)
	require.Equal(t, "example", settings[0].Key)
	require.Equal(t, config.CategoryMisc, settings[0].Category)
	require.Equal(t, "Example", settings[0].Label)
	require.Equal(t, "A setting", settings[0].Description)
	require.Equal(t, config.KindEnum, settings[0].Kind)
	require.Equal(t, "first", settings[0].Default)
	require.Equal(t, []config.Option{{Value: "first", Label: "First", Aliases: []string{"old-first"}}, {Value: "second", Label: "Second"}}, settings[0].EnumOptions)
	require.Equal(t, "Example topic", settings[0].Topic)
	require.Equal(t, "Example topic help", settings[0].TopicDescription)
	require.Equal(t, "Example section", settings[0].Section)
	require.True(t, settings[0].TextChannelOnly)
	require.True(t, settings[0].VoiceChannelOnly)
	require.ErrorIs(t, settings[0].Validate("invalid"), cause)
	require.NoError(t, settings[0].Validate("first"))
	require.ErrorIs(t, config.ValidateValueForGuild(settings[0], "guild-b", "second"), contextCause)
	require.Equal(t, "guild-b", seenGuild)
	require.Equal(t, "second", seenValue)
	require.Equal(t, config.Category("Custom category"), settings[1].Category)
	require.Equal(t, config.Kind("custom_kind"), settings[1].Kind)
	require.NotNil(t, settings[1].EnumOptions)
	require.Nil(t, settings[2].EnumOptions)
	require.Nil(t, settings[2].ValidateForGuild)
	require.Nil(t, New(nil).ConfigSettings())
	require.Nil(t, New(&types.Dependencies{Guard: &configEngine{}}).ConfigSettings())
	settings[0].EnumOptions[0].Aliases[0] = "changed"
	require.Equal(t, "old-first", engine.settings[0].EnumOptions[0].Aliases[0])
}

func TestPublicConfigVocabularyMatchesInternalConfig(t *testing.T) {
	require.Equal(t, string(config.KindChannel), guard.KindChannel)
	require.Equal(t, string(config.KindCategory), guard.KindCategory)
	require.Equal(t, string(config.KindRole), guard.KindRole)
	require.Equal(t, string(config.KindRoleList), guard.KindRoleList)
	require.Equal(t, string(config.KindChannelList), guard.KindChannelList)
	require.Equal(t, string(config.KindBool), guard.KindBool)
	require.Equal(t, string(config.KindEnum), guard.KindEnum)
	require.Equal(t, string(config.KindEnumList), guard.KindEnumList)
	require.Equal(t, string(config.KindInt), guard.KindInt)
	require.Equal(t, string(config.KindDuration), guard.KindDuration)
	require.Equal(t, string(config.KindString), guard.KindString)

	require.Equal(t, string(config.CategoryChannels), guard.CategoryChannels)
	require.Equal(t, string(config.CategoryIntro), guard.CategoryIntro)
	require.Equal(t, string(config.CategoryLFG), guard.CategoryLFG)
	require.Equal(t, string(config.CategoryNewPals), guard.CategoryNewPals)
	require.Equal(t, string(config.CategoryScamGuard), guard.CategoryScamGuard)
	require.Equal(t, string(config.CategoryAgent), guard.CategoryAgent)
	require.Equal(t, string(config.CategoryTrickOrTreat), guard.CategoryTrickOrTreat)
	require.Equal(t, string(config.CategoryEvents), guard.CategoryEvents)
	require.Equal(t, string(config.CategoryAdvent), guard.CategoryAdvent)
	require.Equal(t, string(config.CategorySlidePuzzle), guard.CategorySlidePuzzle)
	require.Equal(t, string(config.CategorySquads), guard.CategorySquads)
	require.Equal(t, string(config.CategoryMisc), guard.CategoryMisc)
}

func TestConfigBindingReadsOnlyLiveGuildOverrides(t *testing.T) {
	cfg := config.NewMockConfig(map[string]any{"example": "environment"})
	db, err := database.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cfg.SetGuildStore(db)
	engine := &configEngine{}
	mod := New(&types.Dependencies{Config: cfg, Guard: engine})
	mod.Register(nil, nil)
	require.Equal(t, 1, engine.binds)

	value, found := engine.get("guild-a", "example")
	require.Empty(t, value)
	require.False(t, found, "an environment value is not an override")
	require.NoError(t, cfg.ForGuild("guild-a").SetOverride("example", "first", "editor"))
	value, found = engine.get("guild-a", "example")
	require.True(t, found)
	require.Equal(t, "first", value)
	require.NoError(t, cfg.ForGuild("guild-a").SetOverride("example", "second", "editor"))
	value, found = engine.get("guild-a", "example")
	require.True(t, found)
	require.Equal(t, "second", value)

	value, found = engine.get("guild-b", "example")
	require.Empty(t, value)
	require.False(t, found)
	require.NoError(t, cfg.ForGuild("guild-b").SetOverride("example", "", "editor"))
	value, found = engine.get("guild-b", "example")
	require.True(t, found, "an explicitly stored empty override is distinct from no override")
	require.Empty(t, value)
	value, found = engine.get("", "example")
	require.Empty(t, value)
	require.False(t, found)

	require.NoError(t, cfg.ForGuild("guild-a").ClearOverride("example"))
	value, found = engine.get("guild-a", "example")
	require.Empty(t, value)
	require.False(t, found)
}

func TestConfigBindingWithoutConfigAndDefaultEngine(t *testing.T) {
	engine := &configEngine{}
	mod := New(&types.Dependencies{Guard: engine})
	mod.Register(nil, nil)
	require.Zero(t, engine.binds)
	require.Nil(t, engine.get)

	cfg := config.NewMockConfig(nil)
	mod.Register(nil, &types.Dependencies{Config: cfg})
	require.Equal(t, 1, engine.binds)
	value, found := engine.get("guild", "example")
	require.Empty(t, value)
	require.False(t, found)
	noop := New(nil)
	noop.Register(nil, &types.Dependencies{Config: cfg})
	require.Nil(t, noop.ConfigSettings())
}
