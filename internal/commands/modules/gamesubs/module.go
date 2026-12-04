// Package gamesubs fetches Xbox Game Pass and PlayStation Plus catalog
// updates from Microsoft and Sony's storefront APIs and posts scheduled or
// on-demand digests with subscription tier breakdowns.
package gamesubs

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
	fetchTimeout   = 30 * time.Second
	maxManualItems = 50
)

type store interface {
	GetGameSubsState(guildID string) (database.GameSubsState, error)
	SetGameSubsServiceSeeded(guildID, service string, at time.Time) error
	SetGameSubsLastRun(guildID string, at time.Time) error
	GameSubsSeenIDs(guildID, listKind string) (map[string]bool, error)
	MarkGameSubsSeen(guildID, listKind string, items []database.GameSubsSeenItem, now time.Time) error
	CountGameSubsSeen(guildID string) (map[string]int, error)
	ClearGameSubsState(guildID, service string) error
}

type discordOps struct {
	Respond        func(s *discordgo.Session, i *discordgo.Interaction, resp *discordgo.InteractionResponse) error
	EditResponse   func(s *discordgo.Session, i *discordgo.Interaction, edit *discordgo.WebhookEdit) error
	FollowupCreate func(s *discordgo.Session, i *discordgo.Interaction, params *discordgo.WebhookParams) error
	SendMessage    func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) error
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
		FollowupCreate: func(s *discordgo.Session, i *discordgo.Interaction, params *discordgo.WebhookParams) error {
			_, err := s.FollowupMessageCreate(i, false, params)
			return err
		},
		SendMessage: func(s *discordgo.Session, channelID string, msg *discordgo.MessageSend) error {
			_, err := s.ChannelMessageSendComplex(channelID, msg)
			return err
		},
	}
}

// Module owns the unified Xbox Game Pass & PlayStation Plus digest scheduler,
// per-guild settings, and /gamesubs command.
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

// New creates the Game Subscriptions module.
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

// ConfigSettings declares per-guild settings rendered in /config under Game Subscriptions.
func (m *Module) ConfigSettings() []config.Setting {
	gs := config.CategoryGameSubs
	return []config.Setting{
		{
			Key:         config.KeyGameSubsEnabled,
			Category:    gs,
			Label:       "Subscriptions feed",
			Description: "Post scheduled updates when new games arrive on Xbox Game Pass and/or PlayStation Plus.",
			Kind:        config.KindBool,
			Default:     false,
		},
		{
			Key:             config.KeyGameSubsChannelID,
			Category:        gs,
			Label:           "Digest channel",
			Description:     "Channel where scheduled subscription digests are posted.",
			Kind:            config.KindChannel,
			TextChannelOnly: true,
		},
		{
			Key:         config.KeyGameSubsSchedule,
			Category:    gs,
			Label:       "Schedule (cron)",
			Description: "5-field cron expression in the configured timezone, e.g. '0 17 * * 2' (Tue 17:00) or '0 14 * * *' (daily 14:00).",
			Kind:        config.KindString,
			Default:     config.GameSubsDefaultSchedule,
			Validate:    config.ValidateCron,
		},
		{
			Key:         config.KeyGameSubsTimezone,
			Category:    gs,
			Label:       "Schedule timezone",
			Description: "IANA timezone used to evaluate the cron schedule, e.g. UTC or America/Chicago.",
			Kind:        config.KindString,
			Default:     config.GameSubsDefaultTimezone,
			Validate:    config.ValidateTimezone,
		},
		{
			Key:         config.KeyGameSubsServices,
			Category:    gs,
			Section:     "Services & tiers",
			Label:       "Services",
			Description: "Which subscription services to include in scheduled digests.",
			Kind:        config.KindEnum,
			Default:     config.GameSubsServiceBoth,
			EnumOptions: []config.Option{
				{Value: config.GameSubsServiceBoth, Label: "Xbox Game Pass & PlayStation Plus"},
				{Value: config.GameSubsServiceXbox, Label: "Xbox Game Pass only"},
				{Value: config.GameSubsServicePlayStation, Label: "PlayStation Plus only"},
			},
		},
		{
			Key:         config.KeyGameSubsXboxPlatforms,
			Category:    gs,
			Section:     "Services & tiers",
			Label:       "Xbox platforms",
			Description: "Which Xbox Game Pass platform catalogs to include.",
			Kind:        config.KindEnum,
			Default:     config.GameSubsXboxPlatformsBoth,
			EnumOptions: []config.Option{
				{Value: config.GameSubsXboxPlatformsBoth, Label: "PC & Xbox"},
				{Value: config.GameSubsXboxPlatformsPC, Label: "PC only"},
				{Value: config.GameSubsXboxPlatformsConsole, Label: "Xbox Console only"},
			},
		},
		{
			Key:         config.KeyGameSubsXboxTier,
			Category:    gs,
			Section:     "Services & tiers",
			Label:       "Xbox tier filter",
			Description: "Optional tier filter for Xbox Game Pass titles in scheduled digests.",
			Kind:        config.KindEnum,
			Default:     config.GameSubsTierAny,
			EnumOptions: []config.Option{
				{Value: config.GameSubsTierAny, Label: "All Xbox tiers"},
				{Value: config.GameSubsXboxTierEssential, Label: "Essential"},
				{Value: config.GameSubsXboxTierPremium, Label: "Premium (includes Essential)"},
				{Value: config.GameSubsXboxTierUltimate, Label: "Ultimate (all)"},
				{Value: config.GameSubsXboxTierUltimateOnly, Label: "Ultimate / Day-One only"},
				{Value: config.GameSubsXboxTierPC, Label: "PC Game Pass"},
				{Value: config.GameSubsXboxTierEAPlay, Label: "EA Play"},
			},
		},
		{
			Key:         config.KeyGameSubsPSTier,
			Category:    gs,
			Section:     "Services & tiers",
			Label:       "PS Plus tier filter",
			Description: "Optional tier filter for PlayStation Plus titles in scheduled digests.",
			Kind:        config.KindEnum,
			Default:     config.GameSubsTierAny,
			EnumOptions: []config.Option{
				{Value: config.GameSubsTierAny, Label: "All PS Plus tiers"},
				{Value: config.GameSubsPSTierEssential, Label: "Essential (Monthly Games)"},
				{Value: config.GameSubsPSTierExtra, Label: "Extra (includes Essential)"},
				{Value: config.GameSubsPSTierExtraOnly, Label: "Extra Game Catalog only"},
				{Value: config.GameSubsPSTierPremium, Label: "Premium (all)"},
				{Value: config.GameSubsPSTierPremiumOnly, Label: "Premium Classics / Trials only"},
			},
		},
		{
			Key:         config.KeyGameSubsIncludeComingSoon,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Include Xbox Coming Soon",
			Description: "Show newly announced Xbox Game Pass Coming Soon titles.",
			Kind:        config.KindBool,
			Default:     true,
		},
		{
			Key:         config.KeyGameSubsIncludeLeavingSoon,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Include Xbox Leaving Soon",
			Description: "Show newly flagged Xbox Game Pass Leaving Soon titles with exit dates.",
			Kind:        config.KindBool,
			Default:     true,
		},
		{
			Key:         config.KeyGameSubsIncludePSTrials,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Include PS Plus Trials",
			Description: "Include PlayStation Plus Premium Game Trials in scheduled digests.",
			Kind:        config.KindBool,
			Default:     false,
		},
		{
			Key:         config.KeyGameSubsMultiplayerOnly,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Multiplayer / co-op only",
			Description: "Only include games with co-op or multiplayer support in scheduled digests.",
			Kind:        config.KindBool,
			Default:     false,
		},
		{
			Key:         config.KeyGameSubsMarket,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Store market",
			Description: "2-letter storefront market code, e.g. US, GB, CA, AU.",
			Kind:        config.KindString,
			Default:     config.GameSubsDefaultMarket,
			Validate:    config.ValidateMarket,
		},
		{
			Key:         config.KeyGameSubsLanguage,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Store language",
			Description: "Storefront language locale, e.g. en-us or en-gb.",
			Kind:        config.KindString,
			Default:     config.GameSubsDefaultLanguage,
			Validate:    config.ValidateLocale,
		},
		{
			Key:         config.KeyGameSubsMaxItems,
			Category:    gs,
			Section:     "Content & filtering",
			Label:       "Max games per section",
			Description: fmt.Sprintf("Cap per section in scheduled digests (%d to %d).", config.GameSubsMinMaxItems, config.GameSubsMaxMaxItems),
			Kind:        config.KindInt,
			Default:     config.GameSubsDefaultMaxItems,
			Validate:    config.ValidateIntRange(config.GameSubsMinMaxItems, config.GameSubsMaxMaxItems),
		},
	}
}

// Register adds the /gamesubs moderator command.
func (m *Module) Register(cmds map[string]*types.Command, _ *types.Dependencies) {
	guildOnly := &[]discordgo.InteractionContextType{discordgo.InteractionContextGuild}
	var modPerms int64 = discordgo.PermissionBanMembers
	minDays := 1.0
	minItems := float64(config.GameSubsMinMaxItems)

	cmds["gamesubs"] = &types.Command{
		ApplicationCommand: &discordgo.ApplicationCommand{
			Name:                     "gamesubs",
			Description:              "Fetch, preview, or post Xbox Game Pass & PlayStation Plus updates",
			DefaultMemberPermissions: &modPerms,
			Contexts:                 guildOnly,
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "run",
					Description: "Manually run a Game Pass / PS Plus query with custom filters (ephemeral unless post:true)",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "service",
							Description: "Which service(s) to query (default: guild config)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Both (Xbox Game Pass & PS Plus)", Value: ServiceBoth},
								{Name: "Xbox Game Pass", Value: ServiceXbox},
								{Name: "PlayStation Plus", Value: ServicePlayStation},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "list",
							Description: "Specific catalog list to query (default: digest sections)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Digest (all enabled sections)", Value: ListDigest},
								{Name: "Xbox: Recently Added", Value: ListXboxAdded},
								{Name: "Xbox: Coming Soon", Value: ListXboxComing},
								{Name: "Xbox: Leaving Soon", Value: ListXboxLeaving},
								{Name: "Xbox: EA Play", Value: ListXboxEAPlay},
								{Name: "Xbox: Ubisoft", Value: ListXboxUbisoft},
								{Name: "Xbox: Riot Games (PC)", Value: ListXboxRiot},
								{Name: "PS Plus: Monthly Games (Essential)", Value: ListPSMonthly},
								{Name: "PS Plus: Game Catalog (Extra)", Value: ListPSCatalog},
								{Name: "PS Plus: Classics Catalog (Premium)", Value: ListPSClassics},
								{Name: "PS Plus: Ubisoft+ Classics (Extra)", Value: ListPSUbisoft},
								{Name: "PS Plus: Game Trials (Premium)", Value: ListPSTrials},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "tier",
							Description: "Filter by subscription tier (cross-service or service-specific)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Any tier", Value: TierFilterAny},
								{Name: "Entry tier (Xbox Essential / PS Essential)", Value: TierFilterEssential},
								{Name: "Mid tier (Xbox Premium / PS Extra)", Value: TierFilterMid},
								{Name: "Top tier (Xbox Ultimate / PS Premium)", Value: TierFilterTop},
								{Name: "Xbox: Essential", Value: TierFilterXboxEssential},
								{Name: "Xbox: Premium (includes Essential)", Value: TierFilterXboxPremium},
								{Name: "Xbox: Ultimate (all)", Value: TierFilterXboxUltimate},
								{Name: "Xbox: Ultimate / Day-One only", Value: TierFilterXboxUltOnly},
								{Name: "Xbox: PC Game Pass", Value: TierFilterXboxPC},
								{Name: "Xbox: EA Play", Value: TierFilterXboxEAPlay},
								{Name: "PS Plus: Essential (Monthly Games)", Value: TierFilterPSEssential},
								{Name: "PS Plus: Extra (includes Essential)", Value: TierFilterPSExtra},
								{Name: "PS Plus: Extra Catalog only", Value: TierFilterPSExtraOnly},
								{Name: "PS Plus: Premium (all)", Value: TierFilterPSPremium},
								{Name: "PS Plus: Premium Classics / Trials only", Value: TierFilterPSPremiumOnly},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "platforms",
							Description: "Platform filter (PC, Xbox Console, PS5, PS4)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Any platform", Value: PlatformFilterAny},
								{Name: "PC", Value: PlatformFilterPC},
								{Name: "Xbox Console", Value: PlatformFilterXbox},
								{Name: "PS5", Value: PlatformFilterPS5},
								{Name: "PS4", Value: PlatformFilterPS4},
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
							Name:        "category",
							Description: "Filter by genre substring (e.g. Shooter, RPG, Sports)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "play_anywhere",
							Description: "Filter by Xbox Play Anywhere support",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "cloud",
							Description: "Filter by Cloud Streaming support",
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "market",
							Description: "Storefront market region (2-letter code, e.g. US, GB, CA)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "language",
							Description: "Storefront language locale (e.g. en-us, en-gb)",
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "only_unseen",
							Description: "Only show titles not yet seen by the tracker",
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
							Description: "Record rendered games as seen in the database (default: true when post & only_unseen)",
						},
					},
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "status",
					Description: "Show the Game Subscriptions schedule, next run time, and tracked baseline counts",
				},
				{
					Type:        discordgo.ApplicationCommandOptionSubCommand,
					Name:        "seed",
					Description: "Seed or clear tracked Game Pass / PS Plus baselines without posting",
					Options: []*discordgo.ApplicationCommandOption{
						{
							Type:        discordgo.ApplicationCommandOptionString,
							Name:        "service",
							Description: "Which service baseline to seed or clear (default: both)",
							Choices: []*discordgo.ApplicationCommandOptionChoice{
								{Name: "Both (Xbox & PS Plus)", Value: ServiceBoth},
								{Name: "Xbox Game Pass", Value: ServiceXbox},
								{Name: "PlayStation Plus", Value: ServicePlayStation},
							},
						},
						{
							Type:        discordgo.ApplicationCommandOptionBoolean,
							Name:        "clear",
							Description: "Clear seen history instead of seeding current catalogs",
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
		m.respondEphemeral(s, i, "❌ You need moderator permissions to use `/gamesubs`.")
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
	loc := gc.GetGameSubsLocation()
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
		m.config.Logger.Errorf("gamesubs: defer response: %v", err)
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

	wantXbox, wantPS := requestedServices(criteria.Services, criteria.List)
	requireXboxTiers := wantXbox && ((criteria.Tier != "" && criteria.Tier != TierFilterAny) || (criteria.XboxTier != "" && criteria.XboxTier != TierFilterAny))
	requirePSMP := wantPS && criteria.Multiplayer != "" && criteria.Multiplayer != MultiplayerAny

	fetchReq := FetchRequest{
		Services:           criteria.Services,
		List:               criteria.List,
		XboxPlatforms:      criteria.XboxPlatforms,
		IncludeComingSoon:  criteria.IncludeComingSoon,
		IncludeLeavingSoon: criteria.IncludeLeavingSoon,
		IncludePSTrials:    criteria.IncludePSTrials,
		Market:             criteria.Market,
		Language:           criteria.Language,
		RequireCloud:       criteria.Cloud != nil,
		RequireXboxTiers:   requireXboxTiers,
		RequirePSMP:        requirePSMP,
	}

	snap, err := m.client.FetchSnapshot(ctx, fetchReq)
	if err != nil {
		m.config.Logger.Errorf("gamesubs: manual fetch failed: %v", err)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to fetch subscription catalogs: %v", err), nil)
		return
	}

	var seenByKind map[string]map[string]bool
	if criteria.OnlyUnseen {
		seenByKind, err = m.loadSeenForSections(i.GuildID, orderedSectionsForCriteria(criteria))
		if err != nil {
			m.config.Logger.Errorf("gamesubs: load seen failed: %v", err)
			m.editEphemeral(s, i, "❌ Failed to read seen subscription history.", nil)
			return
		}
	}

	digest := ApplyFilters(snap, criteria, seenByKind, now, loc)
	rendered := RenderDigestMessages(digest, false)

	markSeen := false
	if markSeenOverride != nil {
		markSeen = *markSeenOverride
	} else if postPublic && criteria.OnlyUnseen {
		markSeen = true
	}

	if !postPublic {
		// Send message 1 via EditResponse and continuation messages as ephemeral follow-ups.
		first := rendered[0]
		m.editEphemeral(s, i, "", first.Message.Embeds)
		if markSeen && m.store != nil {
			if err := m.markRenderedItemsSeen(i.GuildID, first.ShownItems, now); err != nil {
				m.config.Logger.Errorf("gamesubs: mark seen failed: %v", err)
			}
		}
		for _, extra := range rendered[1:] {
			if err := m.ops.FollowupCreate(s, i.Interaction, &discordgo.WebhookParams{
				Embeds:          extra.Message.Embeds,
				Flags:           discordgo.MessageFlagsEphemeral,
				AllowedMentions: &discordgo.MessageAllowedMentions{},
			}); err != nil {
				m.config.Logger.Errorf("gamesubs: followup preview failed: %v", err)
				break
			}
			if markSeen && m.store != nil {
				if err := m.markRenderedItemsSeen(i.GuildID, extra.ShownItems, now); err != nil {
					m.config.Logger.Errorf("gamesubs: mark seen failed: %v", err)
				}
			}
		}
		return
	}

	if digest.TotalShown() == 0 {
		m.editEphemeral(s, i, "No subscription titles matched your criteria, so nothing was posted.", nil)
		return
	}

	channelID := targetChannel
	if channelID == "" {
		channelID = gc.GetGameSubsChannelID()
	}
	if channelID == "" {
		channelID = i.ChannelID
	}

	postedMsgs := 0
	postedItems := 0
	for _, rm := range rendered {
		if err := m.ops.SendMessage(s, channelID, rm.Message); err != nil {
			m.config.Logger.Errorf("gamesubs: manual post to %s failed on part %d/%d: %v", channelID, postedMsgs+1, len(rendered), err)
			if postedMsgs == 0 {
				m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to post to <#%s>: %v", channelID, err), nil)
			} else {
				m.editEphemeral(s, i, fmt.Sprintf("⚠️ Posted %d of %d messages to <#%s> before an error occurred: %v", postedMsgs, len(rendered), channelID, err), nil)
			}
			return
		}
		postedMsgs++
		postedItems += len(rm.ShownItems)
		// Mark only items from messages that actually succeeded.
		if markSeen && m.store != nil {
			if err := m.markRenderedItemsSeen(i.GuildID, rm.ShownItems, now); err != nil {
				m.config.Logger.Errorf("gamesubs: mark seen after post failed: %v", err)
			}
		}
	}

	msgWord := "message"
	if postedMsgs != 1 {
		msgWord = "messages"
	}
	m.editEphemeral(s, i, fmt.Sprintf("✅ Posted digest to <#%s> (%d %s, %d titles rendered, %d matched).", channelID, postedMsgs, msgWord, postedItems, digest.TotalMatched()), nil)
}

func parseRunOptions(
	opts []*discordgo.ApplicationCommandInteractionDataOption,
	gc *config.GuildConfig,
	now time.Time,
	loc *time.Location,
) (criteria FilterCriteria, postPublic bool, channelID string, markSeen *bool, err error) {
	criteria = FilterCriteria{
		Services:           gc.GetGameSubsServices(),
		List:               ListDigest,
		XboxPlatforms:      gc.GetGameSubsXboxPlatforms(),
		PlatformFilter:     PlatformFilterAny,
		Market:             gc.GetGameSubsMarket(),
		Language:           gc.GetGameSubsLanguage(),
		IncludeComingSoon:  gc.GetGameSubsIncludeComingSoon(),
		IncludeLeavingSoon: gc.GetGameSubsIncludeLeavingSoon(),
		IncludePSTrials:    gc.GetGameSubsIncludePSTrials(),
		Multiplayer:        MultiplayerAny,
		Tier:               TierFilterAny,
		XboxTier:           TierFilterAny,
		PSTier:             TierFilterAny,
		MaxItems:           gc.GetGameSubsMaxItems(),
	}

	var sinceRaw, untilRaw string
	serviceExplicit := false
	for _, o := range opts {
		switch o.Name {
		case "service":
			criteria.Services = o.StringValue()
			serviceExplicit = true
		case "list":
			criteria.List = o.StringValue()
			if criteria.List == ListDigest {
				criteria.IncludeComingSoon = true
				criteria.IncludeLeavingSoon = true
			}
		case "tier":
			criteria.Tier = o.StringValue()
		case "platforms":
			p := o.StringValue()
			criteria.PlatformFilter = p
			switch p {
			case PlatformFilterPC:
				criteria.XboxPlatforms = config.GameSubsXboxPlatformsPC
			case PlatformFilterXbox:
				criteria.XboxPlatforms = config.GameSubsXboxPlatformsConsole
			}
		case "since":
			sinceRaw = strings.TrimSpace(o.StringValue())
		case "until":
			untilRaw = strings.TrimSpace(o.StringValue())
		case "days":
			criteria.Days = int(o.IntValue())
		case "multiplayer":
			criteria.Multiplayer = o.StringValue()
		case "category":
			criteria.Category = strings.TrimSpace(o.StringValue())
		case "play_anywhere":
			v := o.BoolValue()
			criteria.PlayAnywhere = &v
		case "cloud":
			v := o.BoolValue()
			criteria.Cloud = &v
		case "market":
			mkt := strings.TrimSpace(o.StringValue())
			if err := config.ValidateMarket(mkt); err != nil {
				return criteria, false, "", nil, fmt.Errorf("market %w", err)
			}
			criteria.Market = strings.ToUpper(mkt)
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

	// Narrow service automatically when a service-specific list or tier is chosen
	// without an explicit conflicting service option.
	if implied := ListService(criteria.List); implied != "" {
		if serviceExplicit && criteria.Services != ServiceBoth && criteria.Services != implied {
			return criteria, false, "", nil, fmt.Errorf("list `%s` belongs to `%s`, which conflicts with `service:%s`", criteria.List, implied, criteria.Services)
		}
		criteria.Services = implied
	} else if !serviceExplicit {
		if strings.HasPrefix(criteria.Tier, "xbox_") {
			criteria.Services = ServiceXbox
		} else if strings.HasPrefix(criteria.Tier, "ps_") {
			criteria.Services = ServicePlayStation
		}
	}

	// Include PS Trials automatically if filtering specifically for PS Premium-only
	// when querying digest? Keep IncludePSTrials controlled by config or list:ps_trials
	// so Classics aren't drowned out by 270 trials.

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
	loc := gc.GetGameSubsLocation()
	expr := gc.GetGameSubsSchedule()
	now := m.now()

	channelVal := "Not set"
	if ch := gc.GetGameSubsChannelID(); ch != "" {
		channelVal = fmt.Sprintf("<#%s>", ch)
	}
	enabledVal := "Off"
	if gc.GetGameSubsEnabled() {
		enabledVal = "On"
	}

	var state database.GameSubsState
	var counts map[string]int
	if m.store != nil {
		if st, err := m.store.GetGameSubsState(i.GuildID); err == nil {
			state = st
		}
		if c, err := m.store.CountGameSubsSeen(i.GuildID); err == nil {
			counts = c
		}
	}

	nextVal := "Disabled"
	if gc.GetGameSubsEnabled() && gc.GetGameSubsChannelID() != "" {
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

	xboxSeed := "Not seeded"
	if t := state.ServiceSeededAt[ServiceXbox]; !t.IsZero() {
		xboxSeed = fmt.Sprintf("Seeded <t:%d:R> (added: %d, coming: %d, leaving: %d)",
			t.Unix(), counts[SectionXboxAdded], counts[SectionXboxComing], counts[SectionXboxLeaving])
	}
	psSeed := "Not seeded"
	if t := state.ServiceSeededAt[ServicePlayStation]; !t.IsZero() {
		psSeed = fmt.Sprintf("Seeded <t:%d:R> (monthly: %d, catalog: %d, classics: %d, trials: %d)",
			t.Unix(), counts[SectionPSMonthly], counts[SectionPSCatalog], counts[SectionPSClassics], counts[SectionPSTrials])
	}

	embed := &discordgo.MessageEmbed{
		Title: "🎮 Game Subscriptions Feed Status",
		Color: neutralColor,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Enabled", Value: enabledVal, Inline: true},
			{Name: "Channel", Value: channelVal, Inline: true},
			{Name: "Services", Value: gc.GetGameSubsServices(), Inline: true},
			{Name: "Schedule", Value: fmt.Sprintf("`%s` (%s)", expr, gc.GetGameSubsTimezone()), Inline: true},
			{Name: "Market / Locale", Value: fmt.Sprintf("%s / %s", gc.GetGameSubsMarket(), gc.GetGameSubsLanguage()), Inline: true},
			{Name: "Multiplayer Only", Value: fmt.Sprintf("%v (max %d/section)", gc.GetGameSubsMultiplayerOnly(), gc.GetGameSubsMaxItems()), Inline: true},
			{Name: "Tier Filters", Value: fmt.Sprintf("Xbox: `%s` (%s) · PS Plus: `%s`", gc.GetGameSubsXboxTier(), gc.GetGameSubsXboxPlatforms(), gc.GetGameSubsPSTier()), Inline: false},
			{Name: "Last Run", Value: lastVal, Inline: false},
			{Name: "Next Run", Value: nextVal, Inline: false},
			{Name: "Xbox Baseline", Value: xboxSeed, Inline: false},
			{Name: "PS Plus Baseline", Value: psSeed, Inline: false},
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
		m.config.Logger.Errorf("gamesubs: status respond: %v", err)
	}
}

func (m *Module) handleSeed(s *discordgo.Session, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	if m.store == nil {
		m.respondEphemeral(s, i, "❌ Database is unavailable.")
		return
	}
	service := ServiceBoth
	clearFlag := false
	for _, o := range opts {
		switch o.Name {
		case "service":
			service = o.StringValue()
		case "clear":
			clearFlag = o.BoolValue()
		}
	}

	// Defer before waiting on runMu so an in-flight fetch cannot cause a 3s timeout.
	if err := m.ops.Respond(s, i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		m.config.Logger.Errorf("gamesubs: seed defer: %v", err)
		return
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	if clearFlag {
		if err := m.store.ClearGameSubsState(i.GuildID, service); err != nil {
			m.config.Logger.Errorf("gamesubs: clear state: %v", err)
			m.editEphemeral(s, i, "❌ Failed to clear Game Subscriptions history.", nil)
			return
		}
		m.editEphemeral(s, i, fmt.Sprintf("✅ Cleared tracked history (%s).", service), nil)
		return
	}

	gc := m.config.ForGuild(i.GuildID)
	counts, err := m.seedServices(i.GuildID, service, gc, m.now())
	if err != nil {
		m.config.Logger.Errorf("gamesubs: manual seed failed: %v", err)
		m.editEphemeral(s, i, fmt.Sprintf("❌ Failed to seed baseline: %v", err), nil)
		return
	}

	var parts []string
	wantXbox, wantPS := requestedServices(service, ListDigest)
	if wantXbox {
		parts = append(parts, fmt.Sprintf("Xbox (added: %d, coming: %d, leaving: %d)",
			counts[SectionXboxAdded], counts[SectionXboxComing], counts[SectionXboxLeaving]))
	}
	if wantPS {
		parts = append(parts, fmt.Sprintf("PS Plus (monthly: %d, catalog: %d, classics: %d, trials: %d)",
			counts[SectionPSMonthly], counts[SectionPSCatalog], counts[SectionPSClassics], counts[SectionPSTrials]))
	}
	m.editEphemeral(s, i, "✅ Seeded baseline without posting: "+strings.Join(parts, " · "), nil)
}

// Scheduled tick
// -----

func (m *Module) tick() error {
	if m.session == nil || m.store == nil || m.client == nil {
		return nil
	}
	guildID := m.config.GetGamerPalsServerID()
	if guildID == "" {
		return nil
	}
	gc := m.config.ForGuild(guildID)
	if !gc.GetGameSubsEnabled() {
		return nil
	}
	channelID := gc.GetGameSubsChannelID()
	if channelID == "" {
		return nil
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	now := m.now()
	if !m.lastErrAt.IsZero() && now.Sub(m.lastErrAt) < errorBackoff {
		return nil
	}

	state, err := m.store.GetGameSubsState(guildID)
	if err != nil {
		m.lastErrAt = now
		return fmt.Errorf("gamesubs: load state: %w", err)
	}

	wantXbox, wantPS := requestedServices(gc.GetGameSubsServices(), ListDigest)

	// Seed any enabled service that hasn't been seeded yet, without flooding the channel.
	var unseeded []string
	if wantXbox && state.ServiceSeededAt[ServiceXbox].IsZero() {
		unseeded = append(unseeded, ServiceXbox)
	}
	if wantPS && state.ServiceSeededAt[ServicePlayStation].IsZero() {
		unseeded = append(unseeded, ServicePlayStation)
	}
	if len(unseeded) > 0 {
		seedTarget := unseeded[0]
		if len(unseeded) == 2 {
			seedTarget = ServiceBoth
		}
		counts, err := m.seedServices(guildID, seedTarget, gc, now)
		if err != nil {
			m.lastErrAt = now
			return fmt.Errorf("gamesubs: initial seed (%s): %w", seedTarget, err)
		}
		m.lastErrAt = time.Time{}
		m.config.Logger.Infof("gamesubs: seeded initial baseline for guild %s (%s): %v", guildID, seedTarget, counts)
		// If every enabled service just seeded for the first time, wait for the
		// next scheduled cron window before posting diffs.
		if (wantXbox && state.ServiceSeededAt[ServiceXbox].IsZero()) && (!wantPS || state.ServiceSeededAt[ServicePlayStation].IsZero()) {
			return nil
		}
		if (wantPS && state.ServiceSeededAt[ServicePlayStation].IsZero()) && (!wantXbox || state.ServiceSeededAt[ServiceXbox].IsZero()) {
			return nil
		}
		// Reload state so we know which services are already seeded.
		state, err = m.store.GetGameSubsState(guildID)
		if err != nil {
			m.lastErrAt = now
			return fmt.Errorf("gamesubs: reload state: %w", err)
		}
	}

	loc := gc.GetGameSubsLocation()
	sched, err := cron.ParseStandard(gc.GetGameSubsSchedule())
	if err != nil {
		return fmt.Errorf("gamesubs: parse schedule %q: %w", gc.GetGameSubsSchedule(), err)
	}

	lastRun := state.LastRunAt
	if lastRun.IsZero() {
		// Fall back to earliest seeded timestamp.
		for _, t := range state.ServiceSeededAt {
			if !t.IsZero() && (lastRun.IsZero() || t.Before(lastRun)) {
				lastRun = t
			}
		}
	}
	if lastRun.IsZero() {
		lastRun = now
	}
	nextRun := sched.Next(lastRun.In(loc))
	if nextRun.IsZero() {
		return fmt.Errorf("gamesubs: schedule %q has no upcoming run", gc.GetGameSubsSchedule())
	}
	// Runtime guard against sub-15m firing even if a cron override bypassed validation.
	if minNext := lastRun.Add(config.GameSubsMinScheduleGap); nextRun.Before(minNext) {
		nextRun = minNext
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

func (m *Module) seedServices(guildID, service string, gc *config.GuildConfig, now time.Time) (map[string]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	// Seed every digestable list for the requested service(s) so toggling
	// Coming Soon, Leaving Soon, or PS Trials later won't flood old items.
	snap, err := m.client.FetchSnapshot(ctx, FetchRequest{
		Services:           service,
		List:               ListDigest,
		XboxPlatforms:      gc.GetGameSubsXboxPlatforms(),
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		IncludePSTrials:    true,
		Market:             gc.GetGameSubsMarket(),
		Language:           gc.GetGameSubsLanguage(),
	})
	if err != nil {
		return nil, err
	}
	if len(snap.Warnings) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(snap.Warnings, "; "))
	}

	wantXbox, wantPS := requestedServices(service, ListDigest)
	counts := map[string]int{}

	if wantXbox {
		for _, kind := range []string{SectionXboxAdded, SectionXboxComing, SectionXboxLeaving} {
			if err := m.store.MarkGameSubsSeen(guildID, kind, snapshotSeenItems(snap.Sections[kind]), now); err != nil {
				return nil, err
			}
			counts[kind] = len(snap.Sections[kind])
		}
		if err := m.store.SetGameSubsServiceSeeded(guildID, ServiceXbox, now); err != nil {
			return nil, err
		}
	}

	if wantPS {
		for _, kind := range []string{SectionPSMonthly, SectionPSCatalog, SectionPSClassics, SectionPSTrials} {
			if err := m.store.MarkGameSubsSeen(guildID, kind, snapshotSeenItems(snap.Sections[kind]), now); err != nil {
				return nil, err
			}
			counts[kind] = len(snap.Sections[kind])
		}
		if err := m.store.SetGameSubsServiceSeeded(guildID, ServicePlayStation, now); err != nil {
			return nil, err
		}
	}

	return counts, nil
}

func (m *Module) runScheduledDigest(guildID, channelID string, gc *config.GuildConfig, now time.Time, loc *time.Location) error {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	services := gc.GetGameSubsServices()
	mpMode := MultiplayerAny
	if gc.GetGameSubsMultiplayerOnly() {
		mpMode = MultiplayerAnyMP
	}
	xboxTier := gc.GetGameSubsXboxTier()
	psTier := gc.GetGameSubsPSTier()
	wantXbox, wantPS := requestedServices(services, ListDigest)

	snap, err := m.client.FetchSnapshot(ctx, FetchRequest{
		Services:           services,
		List:               ListDigest,
		XboxPlatforms:      gc.GetGameSubsXboxPlatforms(),
		IncludeComingSoon:  true,
		IncludeLeavingSoon: true,
		IncludePSTrials:    true,
		Market:             gc.GetGameSubsMarket(),
		Language:           gc.GetGameSubsLanguage(),
		RequireXboxTiers:   wantXbox && xboxTier != TierFilterAny,
		RequirePSMP:        wantPS && mpMode != MultiplayerAny,
	})
	if err != nil {
		return fmt.Errorf("gamesubs: fetch catalog: %w", err)
	}

	allTracked := []string{
		SectionXboxAdded, SectionXboxComing, SectionXboxLeaving,
		SectionPSMonthly, SectionPSCatalog, SectionPSClassics, SectionPSTrials,
	}
	seenByKind, err := m.loadSeenForSections(guildID, allTracked)
	if err != nil {
		return fmt.Errorf("gamesubs: load seen ids: %w", err)
	}

	criteria := FilterCriteria{
		Services:           services,
		List:               ListDigest,
		XboxPlatforms:      gc.GetGameSubsXboxPlatforms(),
		Market:             gc.GetGameSubsMarket(),
		Language:           gc.GetGameSubsLanguage(),
		IncludeComingSoon:  gc.GetGameSubsIncludeComingSoon(),
		IncludeLeavingSoon: gc.GetGameSubsIncludeLeavingSoon(),
		IncludePSTrials:    gc.GetGameSubsIncludePSTrials(),
		Multiplayer:        mpMode,
		XboxTier:           xboxTier,
		PSTier:             psTier,
		OnlyUnseen:         true,
		MaxItems:           gc.GetGameSubsMaxItems(),
	}

	digest := ApplyFilters(snap, criteria, seenByKind, now, loc)
	// Track which unseen matched titles were actually rendered & delivered so
	// titles omitted by rendering/cap stay unseen for the next scheduled run.
	unrenderedMatchedIDs := map[string]map[string]bool{}
	for _, sec := range digest.Sections {
		if unrenderedMatchedIDs[sec.Kind] == nil {
			unrenderedMatchedIDs[sec.Kind] = map[string]bool{}
		}
		for _, g := range sec.AllMatched {
			for _, id := range g.ItemIDs {
				unrenderedMatchedIDs[sec.Kind][id] = true
			}
		}
	}

	if digest.TotalShown() > 0 {
		rendered := RenderDigestMessages(digest, true)
		totalDelivered := 0
		for _, rm := range rendered {
			if err := m.ops.SendMessage(m.session, channelID, rm.Message); err != nil {
				return fmt.Errorf("gamesubs: post digest: %w", err)
			}
			if err := m.markRenderedItemsSeen(guildID, rm.ShownItems, now); err != nil {
				return fmt.Errorf("gamesubs: mark delivered seen: %w", err)
			}
			for _, it := range rm.ShownItems {
				for _, id := range it.ItemIDs {
					delete(unrenderedMatchedIDs[it.ListKind], id)
				}
			}
			totalDelivered += len(rm.ShownItems)
		}
		m.config.Logger.Infof("gamesubs: posted scheduled digest to %s (%d messages, %d titles)", channelID, len(rendered), totalDelivered)
	}

	// Mark filtered-out catalog items as seen so they don't pile up, while
	// preserving unseen status for any matched titles omitted by rendering/caps.
	for kind, games := range snap.Sections {
		omitted := unrenderedMatchedIDs[kind]
		var toMark []database.GameSubsSeenItem
		for _, g := range games {
			skip := false
			for _, id := range g.ItemIDs {
				if omitted[id] {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
			for _, id := range g.ItemIDs {
				toMark = append(toMark, database.GameSubsSeenItem{ItemID: id, Title: g.Title})
			}
		}
		if err := m.store.MarkGameSubsSeen(guildID, kind, toMark, now); err != nil {
			return fmt.Errorf("gamesubs: mark %s seen: %w", kind, err)
		}
	}

	if err := m.store.SetGameSubsLastRun(guildID, now); err != nil {
		return fmt.Errorf("gamesubs: set last run: %w", err)
	}
	return nil
}

func (m *Module) loadSeenForSections(guildID string, kinds []string) (map[string]map[string]bool, error) {
	out := make(map[string]map[string]bool, len(kinds))
	for _, kind := range kinds {
		seen, err := m.store.GameSubsSeenIDs(guildID, kind)
		if err != nil {
			return nil, err
		}
		out[kind] = seen
	}
	return out, nil
}

func (m *Module) markRenderedItemsSeen(guildID string, items []RenderedItem, now time.Time) error {
	byKind := map[string][]database.GameSubsSeenItem{}
	for _, it := range items {
		for _, id := range it.ItemIDs {
			byKind[it.ListKind] = append(byKind[it.ListKind], database.GameSubsSeenItem{
				ItemID: id,
				Title:  it.Title,
			})
		}
	}
	for kind, dbItems := range byKind {
		if err := m.store.MarkGameSubsSeen(guildID, kind, dbItems, now); err != nil {
			return err
		}
	}
	return nil
}

func snapshotSeenItems(games []Game) []database.GameSubsSeenItem {
	var items []database.GameSubsSeenItem
	for _, g := range games {
		for _, id := range g.ItemIDs {
			items = append(items, database.GameSubsSeenItem{ItemID: id, Title: g.Title})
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
		m.config.Logger.Errorf("gamesubs: respond: %v", err)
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
		m.config.Logger.Errorf("gamesubs: edit response: %v", err)
	}
}

// Service runs the Game Subscriptions scheduler tick.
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
