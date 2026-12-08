package config_test

import (
	"strings"
	"testing"
)

// TestValidate_MCPUnclassifiedErrorClass — the deployment fallback for an
// unclassified MCP isError result accepts only "transient" / "tool_domain"
// (or empty), and a refusal names the field.
func TestValidate_MCPUnclassifiedErrorClass(t *testing.T) {
	for _, tc := range []struct {
		value   string
		wantErr bool
	}{
		{"", false}, {"transient", false}, {"tool_domain", false},
		{"not_found", true}, {"permanent", true}, {"Tool_Domain", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			c := mustLoadValid(t)
			c.Tools.MCPUnclassifiedErrorClass = tc.value
			err := c.Validate()
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "tools.mcp_unclassified_error_class") {
				t.Fatalf("err = %v, want a tools.mcp_unclassified_error_class refusal", err)
			}
		})
	}
}
