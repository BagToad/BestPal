package health

import (
	"context"

	"gamerpal/internal/commands/types"
	"gamerpal/internal/config"

	"github.com/bwmarrin/discordgo"
)

// Module monitors Discord gateway health via an HTTP /healthz endpoint and a
// scheduled watchdog fallback. It registers no slash commands.
type Module struct {
	config  *config.Config
	service *Service
}

// New constructs the health module and its underlying service.
func New(deps *types.Dependencies) *Module {
	var cfg *config.Config
	if deps != nil {
		cfg = deps.Config
	}
	return &Module{
		config:  cfg,
		service: NewService(cfg),
	}
}

// Register adds no slash commands.
func (m *Module) Register(_ map[string]*types.Command, _ *types.Dependencies) {}

// Service returns the health service for session hydration and scheduling.
func (m *Module) Service() types.ModuleService {
	return m.service
}

// Stop shuts down the health HTTP server if running.
func (m *Module) Stop(ctx context.Context) error {
	if m == nil || m.service == nil {
		return nil
	}
	return m.service.Stop(ctx)
}

// OnConnect logs when the Discord gateway websocket connects.
func (m *Module) OnConnect(_ *discordgo.Session, _ *discordgo.Connect) {
	if m != nil && m.config != nil && m.config.Logger != nil {
		m.config.Logger.Info("health: discord gateway connected")
	}
}

// OnDisconnect logs when the Discord gateway websocket disconnects.
func (m *Module) OnDisconnect(_ *discordgo.Session, _ *discordgo.Disconnect) {
	if m != nil && m.config != nil && m.config.Logger != nil {
		m.config.Logger.Warn("health: discord gateway disconnected")
	}
}

// OnResumed logs when the Discord gateway session resumes after a reconnect.
func (m *Module) OnResumed(_ *discordgo.Session, _ *discordgo.Resumed) {
	if m != nil && m.config != nil && m.config.Logger != nil {
		m.config.Logger.Info("health: discord gateway session resumed")
	}
}
