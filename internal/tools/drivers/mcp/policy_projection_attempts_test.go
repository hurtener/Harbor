package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/hurtener/Harbor/internal/config"
	"github.com/hurtener/Harbor/internal/tools"
)

// TestProjectToolPolicies_MaxAttemptsOneAlone_OneAttempt pins the operator
// path end to end through the config projection: `max_attempts: 1` with no
// other policy field set makes exactly one attempt, on a per-server policy
// and on a per-tool override alike.
func TestProjectToolPolicies_MaxAttemptsOneAlone_OneAttempt(t *testing.T) {
	serverDefault, perTool, err := ProjectToolPolicies(config.MCPServerConfig{
		Name:         "workbooks",
		Policy:       &config.ToolPolicyConfig{MaxAttempts: 1},
		ToolPolicies: map[string]config.ToolPolicyConfig{"get_range": {MaxAttempts: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, policy := range map[string]tools.ToolPolicy{"server": serverDefault, "tool": perTool["get_range"]} {
		var calls atomic.Int64
		_, err := tools.RunWithPolicy(context.Background(), json.RawMessage(`{}`),
			func(context.Context, json.RawMessage) (tools.ToolResult, error) {
				calls.Add(1)
				return tools.ToolResult{}, tools.NewUnclassifiedMCPToolResultError(tools.MCPToolErrorTransient, "not_found")
			}, nil, nil, policy)
		if !errors.Is(err, tools.ErrMCPToolError) {
			t.Fatalf("%s policy: error = %v", name, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("%s policy max_attempts:1 made %d attempts, want 1", name, got)
		}
	}
}
