package commands

import (
	"sort"

	"gamerpal/internal/config"
)

// CollectConfigSettings returns a Registry built from the union of settings
// declared by every module that implements config.ConfigProvider, plus a
// built-in core provider for shared server channels.
//
// Public modules are visited alphabetically for stable ordering, then the
// optional guard provider runs last. Duplicate keys are skipped with a warning
// so providers cannot silently replace existing settings.
func (h *ModuleHandler) CollectConfigSettings() *config.Registry {
	// Core provider first so shared server channels lead their categories,
	// then public modules alphabetically, then the optional provider.
	providers := []namedProvider{{name: "core", provider: coreConfigProvider{}}}

	names := make([]string, 0, len(h.modules))
	for name := range h.modules {
		if name != "guard" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if _, exists := h.modules["guard"]; exists {
		names = append(names, "guard")
	}
	for _, name := range names {
		if cp, ok := h.modules[name].(config.ConfigProvider); ok {
			providers = append(providers, namedProvider{name: name, provider: cp})
		}
	}

	var out []config.Setting
	seen := make(map[string]string)
	for _, np := range providers {
		for _, s := range np.provider.ConfigSettings() {
			if prev, exists := seen[s.Key]; exists {
				if np.name == "guard" || prev == "guard" {
					h.config.Logger.Warn("config settings: duplicate key involving guard provider; skipping")
				} else {
					h.config.Logger.Warnf(
						"config settings: provider %q declares duplicate key %q (already provided by %q); skipping",
						np.name, s.Key, prev,
					)
				}
				continue
			}
			seen[s.Key] = np.name
			out = append(out, s)
		}
	}
	var actions []config.Action
	for _, name := range names {
		if ap, ok := h.modules[name].(config.ActionProvider); ok {
			actions = append(actions, ap.ConfigActions()...)
		}
	}
	return config.NewRegistry(out).WithOwners(seen).WithActions(actions)
}

type namedProvider struct {
	name     string
	provider config.ConfigProvider
}

// coreConfigProvider owns the server-wide channels and categories that several
// modules consume, so they have a single declared home rather than being
// scattered across feature modules.
type coreConfigProvider struct{}

func (coreConfigProvider) ConfigSettings() []config.Setting {
	return []config.Setting{
		{
			Key:         config.KeyModActionLogChannelID,
			Category:    config.CategoryChannels,
			Label:       "Mod action log",
			Description: "Channel where moderation actions (bans, scamguard) are logged.",
			Kind:        config.KindChannel,
		},
		{
			Key:         config.KeyLogChannelID,
			Category:    config.CategoryChannels,
			Label:       "General log",
			Description: "Channel for general bot logging.",
			Kind:        config.KindChannel,
		},
		{
			Key:         config.KeyVoiceSyncCategoryID,
			Category:    config.CategoryChannels,
			Label:       "Voice sync category",
			Description: "Category whose voice channels get permission-synced text chats.",
			Kind:        config.KindCategory,
		},
		{
			Key:         config.KeyHelpDeskChannelID,
			Category:    config.CategoryMisc,
			Label:       "Help desk channel",
			Description: "Channel used by the help desk / say workflows.",
			Kind:        config.KindChannel,
		},
	}
}
