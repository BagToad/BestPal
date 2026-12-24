package commands

import (
	"fmt"
	"strings"

	"gamerpal/guard"
	"gamerpal/internal/commands/modules/advent"
	"gamerpal/internal/commands/modules/agentadapter"
	"gamerpal/internal/commands/modules/ban"
	"gamerpal/internal/commands/modules/config"
	"gamerpal/internal/commands/modules/eventfeed"
	"gamerpal/internal/commands/modules/fun"
	guardmodule "gamerpal/internal/commands/modules/guard"
	"gamerpal/internal/commands/modules/health"
	"gamerpal/internal/commands/modules/help"
	"gamerpal/internal/commands/modules/intro"
	"gamerpal/internal/commands/modules/lfg"
	"gamerpal/internal/commands/modules/msgsearch"
	nineteeneightyfour "gamerpal/internal/commands/modules/nineteeneightyfour"
	"gamerpal/internal/commands/modules/ping"
	"gamerpal/internal/commands/modules/poll"
	"gamerpal/internal/commands/modules/prune"
	"gamerpal/internal/commands/modules/refreshigdb"
	"gamerpal/internal/commands/modules/say"
	"gamerpal/internal/commands/modules/scamguard"
	"gamerpal/internal/commands/modules/score"
	"gamerpal/internal/commands/modules/squads"
	"gamerpal/internal/commands/modules/status"
	"gamerpal/internal/commands/modules/trickortreat"
	"gamerpal/internal/commands/modules/trivia"
	"gamerpal/internal/commands/modules/userstats"
	"gamerpal/internal/commands/modules/vending"
	"gamerpal/internal/commands/modules/welcome"
	"gamerpal/internal/commands/types"
	internalConfig "gamerpal/internal/config"
	"gamerpal/internal/database"
	"gamerpal/internal/forumcache"
	"gamerpal/internal/igdbclient"

	"github.com/bwmarrin/discordgo"
)

// ModuleHandler manages command modules, routing interactions and exposing select modules externally.
type ModuleHandler struct {
	commands   map[string]*types.Command
	modules    map[string]types.CommandModule
	config     *internalConfig.Config
	db         *database.DB
	deps       *types.Dependencies
	igdbClient *igdbclient.Client
}

// NewModuleHandler creates a new module-based command handler
func NewModuleHandler(cfg *internalConfig.Config, session *discordgo.Session) *ModuleHandler {
	return NewModuleHandlerWithGuard(cfg, session, guard.Noop{})
}

// NewModuleHandlerWithGuard creates a handler with an optional Discord provider.
func NewModuleHandlerWithGuard(cfg *internalConfig.Config, session *discordgo.Session, engine guard.Engine) *ModuleHandler {
	igdbClient := igdbclient.NewClient(cfg.GetIGDBClientID(), cfg.GetIGDBClientSecret())

	db, err := database.NewDB(cfg.GetDatabasePath())
	if err != nil {
		// A nil database silently breaks every persistence-backed module
		// (scamguard, intros, welcome). Fail loudly instead of
		// degrading silently.
		cfg.Logger.Fatalf("Failed to initialize database at %q: %v", cfg.GetDatabasePath(), err)
	}

	// Back per-guild config overrides with the database. Wired here, as soon
	// as the DB exists, so every per-guild read resolves overrides.
	cfg.SetGuildStore(db)

	fc := forumcache.NewForumCacheService(cfg)
	if session != nil {
		fc.HydrateSession(session)
	}

	h := &ModuleHandler{
		commands:   make(map[string]*types.Command),
		modules:    make(map[string]types.CommandModule),
		config:     cfg,
		db:         db,
		igdbClient: igdbClient,
		deps: &types.Dependencies{
			Config:     cfg,
			DB:         db,
			IGDBClient: igdbClient,
			Session:    session,
			ForumCache: fc,
			Guard:      engine,
		},
	}

	h.registerModules()

	return h
}

// registerModules registers all command modules
func (h *ModuleHandler) registerModules() {
	agent := agentadapter.New(h.deps)
	// Define modules with their constructors and names
	modules := []struct {
		name   string
		module types.CommandModule
	}{
		{"ping", ping.New(h.deps)},
		{"ban", ban.New(h.deps)},
		{"say", say.New(h.deps)},
		{"help", help.New(h.deps)},
		{"intro", intro.New(h.deps)},
		{"config", config.New(h.deps)},
		{"refreshigdb", refreshigdb.New(h.deps)},
		{"userstats", userstats.New(h.deps)},
		{"prune", prune.New(h.deps)},
		{"lfg", lfg.New(h.deps)},
		{"welcome", welcome.New(h.deps)},
		{"poll", poll.New(h.deps)},
		{"status", status.New(h.deps)},
		{"fun", fun.New(h.deps)},
		{"1984", nineteeneightyfour.New(h.deps)},
		{"scamguard", scamguard.New(h.deps)},
		{"score", score.New(h.deps)},
		{"agentadapter", agent},
		{"trickortreat", trickortreat.New(h.deps)},
		{"msgsearch", msgsearch.New(h.deps)},
		{"eventfeed", eventfeed.New(h.deps)},
		{"vending", vending.New(h.deps, agent.Agent())},
		{"squads", squads.New(h.deps)},
		{"advent", advent.New(h.deps)},
		{"trivia", trivia.New(h.deps)},
		{"health", health.New(h.deps)},
		// Provider commands register last so they cannot replace existing commands.
		{"guard", guardmodule.New(h.deps)},
	}

	for _, m := range modules {
		m.module.Register(h.commands, h.deps)
		h.modules[m.name] = m.module
	}
}

// GetModule returns a module by name with type assertion.
// This is used for external access (scheduler, bot event handlers).
//
// Example usage:
//
//	sayMod, ok := handler.GetModule("say").(*say.Module)
func (h *ModuleHandler) GetModule(name string) types.CommandModule {
	return h.modules[name]
}

// GetDB returns the database instance
func (h *ModuleHandler) GetDB() *database.DB {
	return h.db
}

// GetForumCache exposes the forum cache service for event handlers.
func (h *ModuleHandler) GetForumCache() *forumcache.Service { return h.deps.ForumCache }

// Validate reports provider registration errors before Discord is contacted.
func (h *ModuleHandler) Validate() error {
	if mod := h.guardModule(); mod != nil {
		return mod.Err()
	}
	return nil
}

func (h *ModuleHandler) guardModule() *guardmodule.Module {
	mod, _ := h.GetModule("guard").(*guardmodule.Module)
	return mod
}

func (h *ModuleHandler) hasGuardCommands() bool {
	mod := h.guardModule()
	return mod != nil && mod.HasCommands()
}

// RegisterCommands registers all slash commands with Discord using a single bulk overwrite call.
// BulkOverwrite replaces the full command set atomically — any commands not in the list
// (including development-only commands) are automatically removed by Discord.
func (h *ModuleHandler) RegisterCommands(s *discordgo.Session) error {
	if err := h.Validate(); err != nil {
		return err
	}
	// Collect all production commands for a single bulk overwrite.
	var cmds []*discordgo.ApplicationCommand
	for _, c := range h.commands {
		if !c.Development {
			cmds = append(cmds, c.ApplicationCommand)
		}
	}

	registered, err := s.ApplicationCommandBulkOverwrite(s.State.User.ID, "", cmds)
	if err != nil {
		if h.hasGuardCommands() {
			return guard.SafeError("bulk command registration failed", err)
		}
		return fmt.Errorf("bulk command registration failed: %w", err)
	}

	// Map returned IDs back to the internal command map.
	for _, rc := range registered {
		if c, ok := h.commands[rc.Name]; ok {
			c.ApplicationCommand.ID = rc.ID
		}
	}
	if h.hasGuardCommands() {
		h.config.Logger.Info("Registered commands (bulk overwrite)")
	} else {
		h.config.Logger.Infof("Registered %d commands (bulk overwrite)", len(registered))
	}

	return nil
}

// HandleInteraction routes slash command interactions to appropriate handlers
func (h *ModuleHandler) HandleInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil || i.ApplicationCommandData().Name == "" {
		return
	}

	commandName := i.ApplicationCommandData().Name
	if cmd, exists := h.commands[commandName]; exists {
		cmd.HandlerFunc(s, i)
	}
}

// HandleComponentInteraction routes component interactions to appropriate module handlers
func (h *ModuleHandler) HandleComponentInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil {
		return
	}
	cid := i.MessageComponentData().CustomID

	switch {
	case strings.HasPrefix(cid, "c4:"):
		if funMod, ok := h.GetModule("fun").(*fun.Module); ok {
			funMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Connect 4 interaction received but fun module not available")
		}
	case strings.HasPrefix(cid, "config:"):
		if cfgMod, ok := h.GetModule("config").(*config.Module); ok {
			cfgMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Config interaction received but config module not available")
		}
	case strings.HasPrefix(cid, "tot:"):
		if totMod, ok := h.GetModule("trickortreat").(*trickortreat.Module); ok {
			totMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Trick-or-treat interaction received but trickortreat module not available")
		}
	case strings.HasPrefix(cid, "vend:"):
		if mod, ok := h.GetModule("vending").(*vending.Module); ok {
			mod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Vending interaction received but module not available")
		}
	case strings.HasPrefix(cid, "gift:"):
		if mod, ok := h.GetModule("score").(*score.Module); ok {
			mod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Gift interaction received but score module not available")
		}
	case strings.HasPrefix(cid, "sq:"):
		if sqMod, ok := h.GetModule("squads").(*squads.Module); ok {
			sqMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Squad interaction received but squads module not available")
		}
	case strings.HasPrefix(cid, "advent:"):
		if advMod, ok := h.GetModule("advent").(*advent.Module); ok {
			advMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Advent interaction received but advent module not available")
		}
	case strings.HasPrefix(cid, "scamguard:"):
		if scamMod, ok := h.GetModule("scamguard").(*scamguard.Module); ok {
			scamMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Scamguard interaction received but scamguard module not available")
		}
	case strings.HasPrefix(cid, "trivia:"):
		if trivMod, ok := h.GetModule("trivia").(*trivia.Module); ok {
			trivMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Trivia interaction received but trivia module not available")
		}
	default:
		// LFG owns its existing IDs. Everything else may belong to a provider.
		if !strings.HasPrefix(cid, "lfg_") && h.handleGuardInteraction(s, i) {
			return
		}
		if lfgMod, ok := h.GetModule("lfg").(*lfg.Module); ok {
			lfgMod.HandleComponent(s, i)
		} else {
			h.config.Logger.Warn("Component interaction received but LFG module not available")
		}
	}
}

// HandleModalSubmit routes modal submissions to appropriate module handlers
func (h *ModuleHandler) HandleModalSubmit(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil {
		return
	}
	cid := i.ModalSubmitData().CustomID
	if strings.HasPrefix(cid, "config:") {
		if cfgMod, ok := h.GetModule("config").(*config.Module); ok {
			cfgMod.HandleModalSubmit(s, i)
		} else {
			h.config.Logger.Warn("Config modal submit received but config module not available")
		}
		return
	}
	if strings.HasPrefix(cid, "vend:") {
		if mod, ok := h.GetModule("vending").(*vending.Module); ok {
			mod.HandleModalSubmit(s, i)
		} else {
			h.config.Logger.Warn("Vending form received but module not available")
		}
		return
	}
	if strings.HasPrefix(cid, "sq:") {
		if sqMod, ok := h.GetModule("squads").(*squads.Module); ok {
			sqMod.HandleModalSubmit(s, i)
		} else {
			h.config.Logger.Warn("Squad modal submit received but squads module not available")
		}
		return
	}
	if strings.HasPrefix(cid, "trivia:") {
		if trivMod, ok := h.GetModule("trivia").(*trivia.Module); ok {
			trivMod.HandleModalSubmit(s, i)
		} else {
			h.config.Logger.Warn("Trivia modal submit received but trivia module not available")
		}
		return
	}
	// The LFG modal keeps precedence; a provider may own other modal IDs.
	if !strings.HasPrefix(cid, "lfg_") && h.handleGuardInteraction(s, i) {
		return
	}
	if lfgMod, ok := h.GetModule("lfg").(*lfg.Module); ok {
		lfgMod.HandleModalSubmit(s, i)
	} else {
		h.config.Logger.Warn("Modal submit received but LFG module not available")
	}
}

// HandleAutocomplete routes autocomplete requests to appropriate module handlers
func (h *ModuleHandler) HandleAutocomplete(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil {
		return
	}
	// Check which command is being autocompleted
	commandName := i.ApplicationCommandData().Name

	switch commandName {
	case "game-thread":
		if lfgMod, ok := h.GetModule("lfg").(*lfg.Module); ok {
			lfgMod.HandleAutocomplete(s, i)
		} else {
			h.config.Logger.Warn("Autocomplete received for game-thread but LFG module not available")
		}
	case "squad-admin":
		if sqMod, ok := h.GetModule("squads").(*squads.Module); ok {
			sqMod.HandleAutocomplete(s, i)
		}
	case "trade", "advent-admin":
		if advMod, ok := h.GetModule("advent").(*advent.Module); ok {
			advMod.HandleAutocomplete(s, i)
		} else {
			h.config.Logger.Warn("Autocomplete received for " + commandName + " but advent module not available")
		}
	case "give", "take", "managethings", "leaderboard", "score", "things":
		if scoreMod, ok := h.GetModule("score").(*score.Module); ok {
			scoreMod.HandleAutocomplete(s, i)
		} else {
			h.config.Logger.Warn("Autocomplete received for " + commandName + " but score module not available")
		}
	default:
		if mod := h.guardModule(); mod != nil && mod.HandlesCommand(commandName) {
			mod.HandleAutocomplete(s, i)
		}
	}
}

func (h *ModuleHandler) handleGuardInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) bool {
	if mod := h.guardModule(); mod != nil {
		return mod.HandleInteraction(s, i)
	}
	return false
}

// HandleReactionAdd routes message reaction events to modules that use them.
func (h *ModuleHandler) HandleReactionAdd(s *discordgo.Session, r *discordgo.MessageReactionAdd) {
	if fun.IsConnect4Message(r.MessageID) {
		fun.HandleReactionAdd(s, r)
	}
}

// HandleReactionRemove routes message reaction removal events to modules that
// use them. Connect 4 treats a removed reaction as input too, so a tap that
// toggles a lingering reaction off still registers as a move.
func (h *ModuleHandler) HandleReactionRemove(s *discordgo.Session, r *discordgo.MessageReactionRemove) {
	if fun.IsConnect4Message(r.MessageID) {
		fun.HandleReactionRemove(s, r)
	}
}

// UnregisterCommands removes all registered commands
func (h *ModuleHandler) UnregisterCommands(s *discordgo.Session) {
	existingCommands, err := s.ApplicationCommands(s.State.User.ID, "")
	if err != nil {
		if h.hasGuardCommands() {
			h.config.Logger.Warn("guard: error fetching existing commands")
		} else {
			h.config.Logger.Warn("Error fetching existing commands: %v", err)
		}
		return
	}

	for _, existingCmd := range existingCommands {
		if _, exists := h.commands[existingCmd.Name]; exists {
			err := s.ApplicationCommandDelete(s.State.User.ID, "", existingCmd.ID)
			h.logCommandUnregister(existingCmd.Name, err)
		}
	}
}

func (h *ModuleHandler) logCommandUnregister(name string, err error) {
	if mod := h.guardModule(); mod != nil && mod.HandlesCommand(name) {
		if err != nil {
			h.config.Logger.Warn("guard: error deleting provider command")
		} else {
			h.config.Logger.Info("guard: unregistered provider command")
		}
		return
	}
	if err != nil {
		h.config.Logger.Warn("Error deleting command %s: %v", name, err)
	} else {
		h.config.Logger.Infof("Unregistered command: %s", name)
	}
}

// InitializeModuleServices hydrates services with the Discord session.
// Called after the Discord session is established.
func (h *ModuleHandler) InitializeModuleServices(s *discordgo.Session) error {
	h.deps.Session = s
	if h.deps.ForumCache != nil {
		h.deps.ForumCache.HydrateSession(s)
	}

	// Hydrate services for all modules with the Discord session
	for _, module := range h.modules {
		if service := module.Service(); service != nil {
			if err := service.HydrateServiceDiscordSession(s); err != nil {
				return fmt.Errorf("failed to hydrate service with Discord session: %w", err)
			}
		}
	}

	return nil
}

// RegisterModuleSchedulers registers the recurring tasks declared by every
// module's service with the scheduler. Called after services are initialized.
func (h *ModuleHandler) RegisterModuleSchedulers(scheduler interface {
	RegisterFunc(schedule, name string, fn func() error) error
}) {
	for _, module := range h.modules {
		service := module.Service()
		if service == nil {
			continue
		}
		// Name is used for logging only; %T matches how modules are named.
		name := fmt.Sprintf("%T", service)
		for schedule, fn := range service.ScheduledFuncs() {
			if err := scheduler.RegisterFunc(schedule, name, fn); err != nil {
				h.config.Logger.Errorf("Failed to register scheduled function: %v", err)
			}
		}
	}
}
