package agentengine

import (
	"context"
	"errors"
	"testing"

	"gamerpal/internal/config"

	copilot "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/require"
)

func TestPromptLimitFollowsTheConfiguredModel(t *testing.T) {
	model := func(id string, limit *int) copilot.ModelInfo {
		return copilot.ModelInfo{ID: id, Capabilities: copilot.ModelCapabilities{Limits: copilot.ModelLimits{MaxPromptTokens: limit}}}
	}
	models := []copilot.ModelInfo{model("auto", nil), model("small", new(64_000)), model("large", new(900_000))}
	for _, tc := range []struct {
		model string
		err   error
		want  int
	}{
		{model: "small", want: 64_000},
		{model: "large", want: 900_000},
		{model: "auto"},
		{model: "retired"},
		{model: "small", err: errors.New("offline")},
	} {
		a := &Agent{
			cfg: config.NewMockConfig(map[string]any{"copilot_agent_model": tc.model}),
			client: copilot.NewClient(&copilot.ClientOptions{OnListModels: func(context.Context) ([]copilot.ModelInfo, error) {
				return models, tc.err
			}}),
		}
		require.Equal(t, tc.want, a.PromptLimit(t.Context()), "%+v", tc)
	}
	require.Zero(t, (&Agent{}).PromptLimit(t.Context()), "the runtime may not have started")
}
