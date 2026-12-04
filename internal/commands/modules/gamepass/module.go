// Package gamepass fetches Xbox and PC Game Pass catalog changes from
// Microsoft's storefront APIs and posts scheduled or on-demand digests.
package gamepass

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"
	"gamerpal/internal/database"
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
	"github.com/robfig/cron/v3"
)

const (
	tickInterval   = time.Minute
	errorBackoff   = 15 * time.Minute
	fetchTimeout   = 25 * time.Second
	maxManualItems = 50
)

type store interface {
	GetGamePassState(guildID string) (database.GamePassState, error)
	SetGamePassSeeded(guildID string, at time.Time) error
	SetGamePassLastRun(guildID string, at time.Time) error
	GamePassSeenIDs(guildID, listKind string) (map[string]bool, error)
	MarkGamePassSeen(guildID, listKind string, items []database.GamePassSeenItem, now time.Time) error
	CountGamePassSeen(guildID string) (map[string]int, error)
	ClearGamePassState(guildID string) error
}

type discordOps struct {
	Respond      func(s *discordgo.Session, i *discordgo.Interaction, resp *discordgo.InteractionResponse) error
	EditResponse func(s *discordgo.Session, i *discordgo.Interaction, edit *discordgo.WebhookEdit) error
	SendMessage  func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) error
}

func defaultDiscordOps() discordOps {
	return discordOps{
		Respond: func(s *discordgo.Session, i *discordgo.Interaction, resp *discordgo.InteractionResponse) error {
			return s.InteractionRespond(i, resp)
		},
		EditResponse: func(s *discordgo.Session, i *discordgo.Interaction, edit *discordgo.WebhookEdit) error {
			_, err := s.InteractionResponseEdit(i, edit)
			return err
		},
		SendMessage: func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) error {
			_, err := s.ChannelMessageSendComplex(channelID, msg)
			return err
		},
	}
}

// Module owns the Game Pass digest scheduler, per-guild settings, and /gamepass command.
type Module struct {
	config  *config.Config
	store   store
	client  CatalogFetcher
	ops     discordOps
	session *discordgo.Session
	service *Service
	now     func() time.Time

	runMu     sync.Mutex
	lastErrAt time.Time
}

// New creates the Game Pass module.
func New(deps *types.Dependencies) *Module {
	m := &Module{
		config:  deps.Config,
		client:  NewClient(),
		ops:     defaultDiscordOps(),
		session: deps.Session,
		now:     time.Now,
	}
	if deps.DB != nil {
		m.store = deps.DB
	}
	m.service = &Service{m: m}
	return m
}

// Service returns the module's scheduler-backed service.
func (m *Module) Service() types.ModuleService { return m.service }

// ConfigSettings declares per-guild settings rendered in /config under Game Pass.
func (m *Module) ConfigSettings() []config.Setting {
	gp := config.CategoryGamePass
	return []config.Setting{
		{
			Key:         config.KeyGamePassEnabled,
			Category:    gp,
			Label:       "Game Pass feed",
			Description: "Post scheduled updates when new games are added, coming soon, or leaving Game Pass.",
			Kind:        config.KindBool,
			Default:     false,
		},
		{
			Key:             config.KeyGamePassChannelID,
			Category:        gp,
			Label:           "Digest channel",
			Description:     "Channel where scheduled Game Pass digests are posted.",
			Kind:            config.KindChannel,
			TextChannelOnly: true,
		},
		{
			Key:         config.KeyGamePassSchedule,
			Category:    gp,
			Label:       "Schedule (cron)",
			Description: "5-field cron expression in the configured timezone, e.g. '0 17 * * 2' (Tue 17:00) or '0 14 * * *' (daily 14:00).",
			Kind:        config.KindString,
			Default:     config.GamePassDefaultSchedule,
			Validate:    config.ValidateCron,
		},
		{
			Key:         config.KeyGamePassTimezone,
			Category:    gp,
			Label:       "Schedule timezone",
			Description: "IANA timezone used to evaluate the cron schedule, e.g. UTC or America/Chicago.",
			Kind:        config.KindString,
			Default:     config.GamePassDefaultTimezone,
			Validate:    config.ValidateTimezone,
		},
		{
			Key:         config.KeyGamePassPlatforms,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Platforms",
			Description: "Which Game Pass platform catalogs to include.",
			Kind:        config.KindEnum,
			Default:     config.GamePassPlatformsBoth,
			EnumOptions: []config.Option{
				{Value: config.GamePassPlatformsBoth, Label: "PC & Xbox"},
				{Value: config.GamePassPlatformsPC, Label: "PC only"},
				{Value: config.GamePassPlatformsConsole, Label: "Xbox Console only"},
			},
		},
		{
			Key:         config.KeyGamePassIncludeComingSoon,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Include Coming Soon",
			Description: "Show newly announced Coming Soon titles in scheduled digests.",
			Kind:        config.KindBool,
			Default:     true,
		},
		{
			Key:         config.KeyGamePassIncludeLeavingSoon,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Include Leaving Soon",
			Description: "Show newly flagged Leaving Soon titles with exit dates in scheduled digests.",
			Kind:        config.KindBool,
			Default:     true,
		},
		{
			Key:         config.KeyGamePassMultiplayerOnly,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Multiplayer / co-op only",
			Description: "Only include games with co-op or multiplayer support in scheduled digests.",
			Kind:        config.KindBool,
			Default:     false,
		},
		{
			Key:         config.KeyGamePassMarket,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Store market",
			Description: "2-letter Xbox Store market code, e.g. US, GB, CA, AU.",
			Kind:        config.KindString,
			Default:     config.GamePassDefaultMarket,
			Validate:    config.ValidateMarket,
		},
		{
			Key:         config.KeyGamePassLanguage,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Store language",
			Description: "Xbox Store locale for titles and genres, e.g. en-us or en-gb.",
			Kind:        config.KindString,
			Default:     config.GamePassDefaultLanguage,
			Validate:    config.ValidateLocale,
		},
		{
			Key:         config.KeyGamePassMaxItems,
			Category:    gp,
			Section:     "Content & filtering",
			Label:       "Max games per section",
			Description: fmt.Sprintf("Cap per section in scheduled digests (%d to %d).", config.GamePassMinMaxItems, config.GamePassMaxMaxItems),
			Kind:        config.KindInt,
			Default:     config.GamePassDefaultMaxItems,
			Validate:    config.ValidateIntRange(config.GamePassMinMaxItems, config.GamePassMaxMaxItems),
		},
	}
}

// Register adds the /gamepass moderator command.
func (m *Module) Register(cmds map[string]*types.Command, _ *types.Dependencies) {
	guildOnly := &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild}
	var modPerms int64 = discordgo.PermissionBanMembers
	minDays := 1.0
	minItems := float64(config.GamePassMinMaxItems)

	cmds["gamepass"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:                     "gamepass",
			Description:              "Fetch, preview, or post Xbox & PC Game Pass updates",
			DefaultMemberPermissions: &modPerms,
			Contexts:                 guildOnly,
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "run",
					Description: "Manually run a Game Pass query with custom filters (ephemeral preview unless post:true)",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "list",
							Description: "Which Game Pass list(s) to fetch (default: all digest sections)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "All (Added + Coming + Leaving)", Value: ListAll},
								{Name: "Recently Added", Value: ListAdded},
								{Name: "Coming Soon", Value: ListComing},
								{Name: "Leaving Soon", Value: ListLeaving},
								{Name: "EA Play", Value: ListEAPlay},
								{Name: "Ubisoft", Value: ListUbisoft},
								{Name: "Riot Games (PC)", Value: ListRiot},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "platforms",
							Description: "Platform catalog to query (default: guild config)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "PC & Xbox", Value: config.GamePassPlatformsBoth},
								{Name: "PC only", Value: config.GamePassPlatformsPC},
								{Name: "Xbox Console only", Value: config.GamePassPlatformsConsole},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "since",
							Description: "Start date filter: YYYY-MM-DD, today, month, 7d, or 2w",
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "until",
							Description: "End date filter: YYYY-MM-DD, today, month, 7d, or 2w",
						},
						{
							Type:        discordgo.ApplicationCommandOptionInteger,
							Name:        "days",
							Description: "Relative window in days (last N days added / next N days coming & leaving)",
							MinValue:    &minDays,
							MaxValue:    365,
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "multiplayer",
							Description: "Filter by co-op or multiplayer support",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Any", Value: MultiplayerAny},
								{Name: "Co-op (Online or Local)", Value: MultiplayerCoop},
								{Name: "Any Multiplayer / Co-op", Value: MultiplayerAnyMP},
								{Name: "Cross-play", Value: MultiplayerCrossPlay},
								{Name: "Single-player", Value: MultiplayerSinglePlayer},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "tier",
							Description: "Filter by Game Pass subscription tier",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Any", Value: "any"},
								{Name: "Ultimate", Value: TierUltimate},
								{Name: "PC Game Pass", Value: TierPC},
								{Name: "Premium", Value: TierPremium},
								{Name: "Essential", Value: TierEssential},
								{Name: "EA Play", Value: TierEAPlay},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "category",
							Description: "Filter by genre substring (e.g. Shooter, Role playing, Sports)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "play_anywhere",
							Description: "Filter by Xbox Play Anywhere support",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "cloud",
							Description: "Filter by Xbox Cloud Gaming availability",
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "market",
							Description: "Xbox Store market region (2-letter code, e.g. US, GB, CA)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "language",
							Description: "Xbox Store language locale (e.g. en-us, en-gb)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "only_unseen",
							Description: "Only show titles not yet seen by the scheduled tracker",
						},
						{
							Type:        discordgo.ApplicationCommandOptionInteger,
							Name:        "max_items",
							Description: "Maximum games per section (1-50)",
							MinValue:    &minItems,
							MaxValue:    maxManualItems,
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "post",
							Description: "Post publicly to the target channel instead of an ephemeral preview",
						},
						{
							Type:         discordgo.ApplicationCommandOptionChannel,
							Name:         "channel",
							Description:  "Channel to post to when post:true (defaults to configured digest channel)",
							ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews},
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "mark_seen",
							Description: "Record returned games as seen in the database (default: true when post & only_unseen)",
						},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "status",
					Description: "Show the Game Pass schedule, next run time, and seen catalog counts",
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "seed",
					Description: "Seed or clear the tracked Game Pass baseline without posting",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "clear",
							Description: "Clear all seen history instead of seeding current catalog",
						},
					},
				},
			},
		},
		HandlerFunc: m.handleCommand,
	}
}

func (m *Module) handleCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !utils.HasBanPermissions(i) {
		m.respondEphemeral(s, i, "❌ You need moderator permissions to use `/gamepass`.")
		return
	}
	opts := i.ApplicationCommandData().Options
	if len(opts) == 0 {
		m.respondEphemeral(s, i, "❌ Choose a subcommand: `run`, `status`, or `seed`.")
		return
	}
	switch opts[0].Name {
	case "run":
		m.handleRun(s, i, opts[0].Options)
	case "status":
		m.handleStatus(s, i)
	case "seed":
		m.handleSeed(s, i, opts[0].Options)
	default:
		m.respondEphemeral(s, i, "❌ Unknown subcommand.")
	}
}

func (m *Module) handleRun(s *discordgo.Session, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	gc := m.config.ForGuild(i.GuildID)
	loc := gc.GetGamePassLocation()
	now := m.now()

	criteria, postPublic, targetChannel, markSeenOverride, err := parseRunOptions(opts, gc, now, loc)
	if err != nil {
		m.respondEphemeral(s, i, "❌ "+err.Error())
		return
	}

	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		m.config.Logger.Errorf("gamepass: defer response: %v", err)
		return
	}

	if criteria.OnlyUnseen && m.store == nil {
		m.editEphemeral(s, i, "❌ Database is unavailable, so `only_unseen` cannot be checked.", nil)
		return
	}

	// Serialize manual unseen-diff posts with scheduled ticks so neither can double-post.
	if criteria.OnlyUnseen && postPublic {
		m.runMu.Lock()
		defer m.runMu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	fetchReq := FetchRequest{
		List:               criteria.List,
		Platforms:          criteria.Platforms,
		IncludeComingSoon:  criteria.IncludeComingSoon,
		IncludeLeavingSoon: criteria.IncludeLeavingSoon,
		Market:             criteria.Market,
		Language:           criteria.Language,
		RequireCloud:       criteria.Cloud != nil,
		RequireTiers:       criteria.Tier != "" && criteria.Tier != "any",
	}

	snap, err := m.client.FetchSnapshot(ctx, fetchReq)
	if err != nil {
		m.config.Logger.Errorf("gamepass: manual fetch failed: %v", err)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to fetch Game Pass catalog: %v", err), nil)
		return
	}

	var seenByKind map[string]map[string]bool
	if criteria.OnlyUnseen {
		seenByKind, err = m.loadSeenByKind(i.GuildID)
		if err != nil {
			m.config.Logger.Errorf("gamepass: load seen failed: %v", err)
			m.editEphemeral(s, i, "❌ Failed to read seen Game Pass history.", nil)
			return
		}
	}

	digest := ApplyFilters(snap, criteria, seenByKind, now, loc)

	markSeen := false
	if markSeenOverride != nil {
		markSeen = *markSeenOverride
	} else if postPublic && criteria.OnlyUnseen {
		markSeen = true
	}

	if !postPublic {
		if markSeen && m.store != nil {
			if err := m.markDigestSeen(i.GuildID, digest, now); err != nil {
				m.config.Logger.Errorf("gamepass: mark seen failed: %v", err)
			}
		}
		embed := RenderDigestEmbed(digest, false)
		m.editEphemeral(s, i, "", []*discordgo.MessageEmbed{embed})
		return
	}

	if digest.TotalShown() == 0 {
		m.editEphemeral(s, i, "No Game Pass titles matched your criteria, so nothing was posted.", nil)
		return
	}

	channelID := targetChannel
	if channelID == "" {
		channelID = gc.GetGamePassChannelID()
	}
	if channelID == "" {
		channelID = i.ChannelID
	}

	msg := RenderDigestMessage(digest, false)
	if err := m.ops.SendMessage(s, channelID, msg); err != nil {
		m.config.Logger.Errorf("gamepass: manual post to %s failed: %v", channelID, err)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to post to <#%s>: %v", channelID, err), nil)
		return
	}

	if markSeen && m.store != nil {
		if err := m.markDigestSeen(i.GuildID, digest, now); err != nil {
			m.config.Logger.Errorf("gamepass: mark seen after post failed: %v", err)
		}
	}

	m.editEphemeral(s, i, fmt.Sprintf("✅ Posted Game Pass digest to <#%s> (%d titles shown, %d matched).", channelID, digest.TotalShown(), digest.TotalMatched()), nil)
}

func parseRunOptions(
	opts []*discordgo.ApplicationCommandInteractionDataOption,
	gc *config.GuildConfig,
	now time.Time,
	loc *time.Location,
) (criteria FilterCriteria, postPublic bool, channelID string, markSeen *bool, err error) {
	criteria = FilterCriteria{
		List:               ListAll,
		Platforms:          gc.GetGamePassPlatforms(),
		Market:             gc.GetGamePassMarket(),
		Language:           gc.GetGamePassLanguage(),
		IncludeComingSoon:  gc.GetGamePassIncludeComingSoon(),
		IncludeLeavingSoon: gc.GetGamePassIncludeLeavingSoon(),
		Multiplayer:        MultiplayerAny,
		Tier:               "any",
		MaxItems:           gc.GetGamePassMaxItems(),
	}

	var sinceRaw, untilRaw string
	for _, o := range opts {
		switch o.Name {
		case "list":
			criteria.List = o.StringValue()
			if criteria.List == ListAll {
				criteria.IncludeComingSoon = true
				criteria.IncludeLeavingSoon = true
			}
		case "platforms":
			criteria.Platforms = o.StringValue()
		case "since":
			sinceRaw = strings.TrimSpace(o.StringValue())
		case "until":
			untilRaw = strings.TrimSpace(o.StringValue())
		case "days":
			criteria.Days = int(o.IntValue())
		case "multiplayer":
			criteria.Multiplayer = o.StringValue()
		case "tier":
			criteria.Tier = o.StringValue()
		case "category":
			criteria.Category = strings.TrimSpace(o.StringValue())
		case "play_anywhere":
			v := o.BoolValue()
			criteria.PlayAnywhere = &v
		case "cloud":
			v := o.BoolValue()
			criteria.Cloud = &v
		case "market":
			m := strings.TrimSpace(o.StringValue())
			if err := config.ValidateMarket(m); err != nil {
				return criteria, false, "", nil, fmt.Errorf("market %w", err)
			}
			criteria.Market = strings.ToUpper(m)
		case "language":
			l := strings.TrimSpace(o.StringValue())
			if err := config.ValidateLocale(l); err != nil {
				return criteria, false, "", nil, fmt.Errorf("language %w", err)
			}
			criteria.Language = strings.ToLower(l)
		case "only_unseen":
			criteria.OnlyUnseen = o.BoolValue()
		case "max_items":
			criteria.MaxItems = int(o.IntValue())
		case "post":
			postPublic = o.BoolValue()
		case "channel":
			if v, ok := o.Value.(string); ok {
				channelID = v
			}
		case "mark_seen":
			v := o.BoolValue()
			markSeen = &v
		}
	}

	if criteria.Days > 0 && (sinceRaw != "" || untilRaw != "") {
		return criteria, false, "", nil, fmt.Errorf("use either `days` or `since`/`until`, not both")
	}
	if sinceRaw != "" {
		t, parseErr := ParseDateBound(sinceRaw, now, loc, false)
		if parseErr != nil {
			return criteria, false, "", nil, fmt.Errorf("since: %w", parseErr)
		}
		criteria.Since = t
	}
	if untilRaw != "" {
		t, parseErr := ParseDateBound(untilRaw, now, loc, true)
		if parseErr != nil {
			return criteria, false, "", nil, fmt.Errorf("until: %w", parseErr)
		}
		criteria.Until = t
	}
	if !criteria.Since.IsZero() && !criteria.Until.IsZero() && criteria.Since.After(criteria.Until) {
		return criteria, false, "", nil, fmt.Errorf("`since` date must be on or before `until` date")
	}

	return criteria, postPublic, channelID, markSeen, nil
}

func (m *Module) handleStatus(s *discordgo.Session, i *discordgo.InteractionCreate) {
	gc := m.config.ForGuild(i.GuildID)
	loc := gc.GetGamePassLocation()
	expr := gc.GetGamePassSchedule()
	now := m.now()

	channelVal := "Not set"
	if ch := gc.GetGamePassChannelID(); ch != "" {
		channelVal = fmt.Sprintf("<#%s>", ch)
	}
	enabledVal := "Off"
	if gc.GetGamePassEnabled() {
		enabledVal = "On"
	}

	var state database.GamePassState
	var counts map[string]int
	if m.store != nil {
		if st, err := m.store.GetGamePassState(i.GuildID); err == nil {
			state = st
		}
		if c, err := m.store.CountGamePassSeen(i.GuildID); err == nil {
			counts = c
		}
	}

	nextVal := "Disabled"
	if gc.GetGamePassEnabled() && gc.GetGamePassChannelID() != "" {
		if sched, err := cron.ParseStandard(expr); err == nil {
			base := state.LastRunAt
			if base.IsZero() {
				base = now
			}
			next := sched.Next(base.In(loc))
			if next.IsZero() {
				nextVal = "Invalid schedule (no upcoming run)"
			} else {
				nextVal = fmt.Sprintf("<t:%d:F> (<t:%d:R>)", next.Unix(), next.Unix())
			}
		}
	}
	lastVal := "Never"
	if !state.LastRunAt.IsZero() {
		lastVal = fmt.Sprintf("<t:%d:F> (<t:%d:R>)", state.LastRunAt.Unix(), state.LastRunAt.Unix())
	}
	seedVal := "Not seeded yet (will seed silently on first scheduled tick)"
	if !state.SeededAt.IsZero() {
		seedVal = fmt.Sprintf("Seeded <t:%d:R> (added: %d, coming: %d, leaving: %d)",
			state.SeededAt.Unix(), counts[ListAdded], counts[ListComing], counts[ListLeaving])
	}

	var sections []string
	sections = append(sections, "Added")
	if gc.GetGamePassIncludeComingSoon() {
		sections = append(sections, "Coming Soon")
	}
	if gc.GetGamePassIncludeLeavingSoon() {
		sections = append(sections, "Leaving Soon")
	}

	embed := &discordgo.MessageEmbed{
		Title: "🎮 Game Pass Feed Status",
		Color: xboxGreenColor,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Enabled", Value: enabledVal, Inline: true},
			{Name: "Channel", Value: channelVal, Inline: true},
			{Name: "Platforms", Value: gc.GetGamePassPlatforms(), Inline: true},
			{Name: "Schedule", Value: fmt.Sprintf("`%s` (%s)", expr, gc.GetGamePassTimezone()), Inline: true},
			{Name: "Market / Locale", Value: fmt.Sprintf("%s / %s", gc.GetGamePassMarket(), gc.GetGamePassLanguage()), Inline: true},
			{Name: "Multiplayer Only", Value: fmt.Sprintf("%v (max %d/section)", gc.GetGamePassMultiplayerOnly(), gc.GetGamePassMaxItems()), Inline: true},
			{Name: "Sections", Value: strings.Join(sections, ", "), Inline: false},
			{Name: "Last Run", Value: lastVal, Inline: false},
			{Name: "Next Run", Value: nextVal, Inline: false},
			{Name: "Tracked Baseline", Value: seedVal, Inline: false},
		},
	}

	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds:          []*discordgo.MessageEmbed{embed},
			Flags:           discordgo.MessageFlagsEphemeral,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("gamepass: status respond: %v", err)
	}
}

func (m *Module) handleSeed(s *discordgo.Session, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	clearFlag := false
	for _, o := range opts {
		if o.Name == "clear" {
			clearFlag = o.BoolValue()
		}
	}

	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		m.config.Logger.Errorf("gamepass: seed defer: %v", err)
		return
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	if clearFlag {
		if err := m.store.ClearGamePassState(i.GuildID); err != nil {
			m.config.Logger.Errorf("gamepass: clear state: %v", err)
			m.editEphemeral(s, i, "❌ Failed to clear Game Pass history.", nil)
			return
		}
		m.editEphemeral(s, i, "✅ Cleared tracked Game Pass history for this server.", nil)
		return
	}

	gc := m.config.ForGuild(i.GuildID)
	counts, err := m.seedGuild(i.GuildID, gc, m.now())
	if err != nil {
		m.config.Logger.Errorf("gamepass: manual seed failed: %v", err)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to seed Game Pass baseline: %v", err), nil)
		return
	}
	m.editEphemeral(s, i, fmt.Sprintf("✅ Seeded Game Pass baseline without posting (added: %d, coming: %d, leaving: %d).",
		counts[ListAdded], counts[ListComing], counts[ListLeaving]), nil)
}

// Scheduled tick
// -----

// tick runs every minute via the scheduler, checking whether the guild's
// configured cron schedule is due.
func (m *Module) tick() error {
	if m.session == nil || m.store == nil || m.client == nil {
		return nil
	}
	guildID := m.config.GetGamerPalsServerID()
	if guildID == "" {
		return nil
	}
	gc := m.config.ForGuild(guildID)
	if !gc.GetGamePassEnabled() {
		return nil
	}
	channelID := gc.GetGamePassChannelID()
	if channelID == "" {
		return nil
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	now := m.now()
	if !m.lastErrAt.IsZero() && now.Sub(m.lastErrAt) < errorBackoff {
		return nil
	}

	state, err := m.store.GetGamePassState(guildID)
	if err != nil {
		m.lastErrAt = now
		return fmt.Errorf("gamepass: load state: %w", err)
	}

	// First time enabled: seed current lists silently so we don't flood the
	// channel with the entire existing catalog.
	if state.SeededAt.IsZero() {
		counts, err := m.seedGuild(guildID, gc, now)
		if err != nil {
			m.lastErrAt = now
			return fmt.Errorf("gamepass: initial seed: %w", err)
		}
		m.lastErrAt = time.Time{}
		m.config.Logger.Infof("gamepass: seeded initial baseline for guild %s (added=%d, coming=%d, leaving=%d)",
			guildID, counts[ListAdded], counts[ListComing], counts[ListLeaving])
		return nil
	}

	loc := gc.GetGamePassLocation()
	sched, err := cron.ParseStandard(gc.GetGamePassSchedule())
	if err != nil {
		return fmt.Errorf("gamepass: parse schedule %q: %w", gc.GetGamePassSchedule(), err)
	}

	lastRun := state.LastRunAt
	if lastRun.IsZero() {
		lastRun = state.SeededAt
	}
	nextRun := sched.Next(lastRun.In(loc))
	if nextRun.IsZero() {
		return fmt.Errorf("gamepass: schedule %q has no upcoming run", gc.GetGamePassSchedule())
	}
	if now.Before(nextRun) {
		return nil
	}

	if err := m.runScheduledDigest(guildID, channelID, gc, now, loc); err != nil {
		m.lastErrAt = now
		return err
	}
	m.lastErrAt = time.Time{}
	return nil
}

func (m *Module) seedGuild(guildID string, gc *config.GuildConfig, now time.Time) (map[string]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	// Seed all three digest lists so enabling Coming/Leaving later won't burst old items.
	snap, err := m.client.FetchSnapshot(ctx, FetchRequest{
		List:               ListAll,
		Platforms:          gc.GetGamePassPlatforms(),
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		Market:             gc.GetGamePassMarket(),
		Language:           gc.GetGamePassLanguage(),
	})
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, kind := range []string{ListAdded, ListComing, ListLeaving} {
		items := snapshotSeenItems(snap.Sections[kind])
		if err := m.store.MarkGamePassSeen(guildID, kind, items, now); err != nil {
			return nil, err
		}
		counts[kind] = len(snap.Sections[kind])
	}
	if err := m.store.SetGamePassSeeded(guildID, now); err != nil {
		return nil, err
	}
	return counts, nil
}

func (m *Module) runScheduledDigest(guildID, channelID string, gc *config.GuildConfig, now time.Time, loc *time.Location) error {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	snap, err := m.client.FetchSnapshot(ctx, FetchRequest{
		List:               ListAll,
		Platforms:          gc.GetGamePassPlatforms(),
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		Market:             gc.GetGamePassMarket(),
		Language:           gc.GetGamePassLanguage(),
	})
	if err != nil {
		return fmt.Errorf("gamepass: fetch catalog: %w", err)
	}

	seenByKind, err := m.loadSeenByKind(guildID)
	if err != nil {
		return fmt.Errorf("gamepass: load seen ids: %w", err)
	}

	mpMode := MultiplayerAny
	if gc.GetGamePassMultiplayerOnly() {
		mpMode = MultiplayerAnyMP
	}
	criteria := FilterCriteria{
		List:               ListAll,
		Platforms:          gc.GetGamePassPlatforms(),
		Market:             gc.GetGamePassMarket(),
		Language:           gc.GetGamePassLanguage(),
		IncludeComingSoon:  gc.GetGamePassIncludeComingSoon(),
		IncludeLeavingSoon: gc.GetGamePassIncludeLeavingSoon(),
		Multiplayer:        mpMode,
		OnlyUnseen:         true,
		MaxItems:           gc.GetGamePassMaxItems(),
	}

	digest := ApplyFilters(snap, criteria, seenByKind, now, loc)
	if digest.TotalShown() > 0 {
		msg := RenderDigestMessage(digest, true)
		if err := m.ops.SendMessage(m.session, channelID, msg); err != nil {
			return fmt.Errorf("gamepass: post digest: %w", err)
		}
		m.config.Logger.Infof("gamepass: posted scheduled digest to %s (%d titles)", channelID, digest.TotalShown())
	}

	// Record all fetched titles as seen so filtered-out items don't accumulate as unseen.
	for _, kind := range []string{ListAdded, ListComing, ListLeaving} {
		items := snapshotSeenItems(snap.Sections[kind])
		if err := m.store.MarkGamePassSeen(guildID, kind, items, now); err != nil {
			return fmt.Errorf("gamepass: mark %s seen: %w", kind, err)
		}
	}
	if err := m.store.SetGamePassLastRun(guildID, now); err != nil {
		return fmt.Errorf("gamepass: set last run: %w", err)
	}
	return nil
}

func (m *Module) loadSeenByKind(guildID string) (map[string]map[string]bool, error) {
	out := make(map[string]map[string]bool, 3)
	for _, kind := range []string{ListAdded, ListComing, ListLeaving} {
		seen, err := m.store.GamePassSeenIDs(guildID, kind)
		if err != nil {
			return nil, err
		}
		out[kind] = seen
	}
	return out, nil
}

func (m *Module) markDigestSeen(guildID string, digest FilteredDigest, now time.Time) error {
	for _, sec := range digest.Sections {
		if sec.Kind != ListAdded && sec.Kind != ListComing && sec.Kind != ListLeaving {
			continue
		}
		if err := m.store.MarkGamePassSeen(guildID, sec.Kind, snapshotSeenItems(sec.Games), now); err != nil {
			return err
		}
	}
	return nil
}

func snapshotSeenItems(games []Game) []database.GamePassSeenItem {
	var items []database.GamePassSeenItem
	for _, g := range games {
		for _, id := range g.StoreIDs {
			items = append(items, database.GamePassSeenItem{StoreID: id, Title: g.Title})
		}
	}
	return items
}

func (m *Module) respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:         content,
			Flags:           discordgo.MessageFlagsEphemeral,
			AllowedMentions: &discordgo.MessageAllowedMentions{},
		},
	}); err != nil {
		m.config.Logger.Errorf("gamepass: respond: %v", err)
	}
}

func (m *Module) editEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string, embeds []*discordgo.MessageEmbed) {
	edit := &discordgo.WebhookEdit{
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}
	if content != "" {
		edit.Content = &content
	}
	if embeds != nil {
		edit.Embeds = &embeds
	}
	if err := m.ops.EditResponse(s, i.Interaction, edit); err != nil {
		m.config.Logger.Errorf("gamepass: edit response: %v", err)
	}
}

// Service runs the Game Pass scheduler tick.
type Service struct {
	m *Module
}

// HydrateServiceDiscordSession stores the session once connected.
func (s *Service) HydrateServiceDiscordSession(session *discordgo.Session) error {
	s.m.session = session
	return nil
}

// ScheduledFuncs polls every minute so guild cron schedules fire promptly.
func (s *Service) ScheduledFuncs() map[string]func() error {
	return map[string]func() error{
		"@every " + tickInterval.String(): s.m.tick,
	}
}
