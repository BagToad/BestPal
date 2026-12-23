package guard

// Kind and Category are string aliases so descriptor fields also accept ordinary
// string values while exposing the shared configuration vocabulary.
type Kind = string
type Category = string

const (
	KindChannel     Kind = "channel"
	KindCategory    Kind = "category"
	KindRole        Kind = "role"
	KindRoleList    Kind = "role_list"
	KindChannelList Kind = "channel_list"
	KindBool        Kind = "bool"
	KindEnum        Kind = "enum"
	KindEnumList    Kind = "enum_list"
	KindInt         Kind = "int"
	KindDuration    Kind = "duration"
	KindString      Kind = "string"
)

const (
	CategoryChannels     Category = "Server Channels"
	CategoryIntro        Category = "Introductions"
	CategoryLFG          Category = "Looking for Game"
	CategoryNewPals      Category = "New Pals"
	CategoryScamGuard    Category = "ScamGuard"
	CategoryAgent        Category = "Agent"
	CategoryTrickOrTreat Category = "Trick or Treat"
	CategoryEvents       Category = "Events"
	CategoryAdvent       Category = "Advent Calendar"
	CategorySlidePuzzle  Category = "Slide Puzzle"
	CategorySquads       Category = "Squads"
	CategoryMisc         Category = "Moderation & Misc"
)

// Option is a single choice for an enum setting.
type Option struct {
	Value string
	Label string
	// Aliases are accepted legacy values; edits save Value.
	Aliases []string
}

// Setting describes one per-guild configuration value.
type Setting struct {
	Key              string
	Category         string
	Label            string
	Description      string
	Kind             string
	Default          any
	EnumOptions      []Option
	Topic            string
	TopicDescription string
	Section          string
	TextChannelOnly  bool
	VoiceChannelOnly bool
	// Validate checks input without depending on a guild.
	Validate func(string) error
	// ValidateForGuild checks the proposed value for the editing guild after
	// input validation. Resets pass the resolved env/default value.
	ValidateForGuild func(guildID, value string) error
}

// ConfigProvider is optional. It registers settings with the bot's config panel.
type ConfigProvider interface {
	ConfigSettings() []Setting
}

// ConfigBinder is optional. The supplied getter returns a stored per-guild
// override only; when found is false, the provider uses its own env/default.
type ConfigBinder interface {
	BindConfig(get func(guildID, key string) (string, bool))
}
