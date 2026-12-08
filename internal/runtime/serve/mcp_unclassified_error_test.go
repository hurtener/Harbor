package serve

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hurtener/Harbor/internal/agentcfg"
	auditpatterns "github.com/hurtener/Harbor/internal/audit/drivers/patterns"
	"github.com/hurtener/Harbor/internal/identity"
	agentcfgprotocol "github.com/hurtener/Harbor/internal/runtime/agentcfg/protocol"
	"github.com/hurtener/Harbor/internal/tools"
	toolauth "github.com/hurtener/Harbor/internal/tools/auth"
	mcpdrv "github.com/hurtener/Harbor/internal/tools/drivers/mcp"
)

// textOnlyErrorServer is a real MCP SDK server over streamable HTTP whose one
// tool always answers an isError result carrying only text — the shape a
// server emits when it flattens its handler error to a string.
func textOnlyErrorServer(t *testing.T, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "flattening-errors", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "get_range", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest, any) (*mcpsdk.CallToolResult, any, error) {
			calls.Add(1)
			return &mcpsdk.CallToolResult{
				IsError: true,
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "not_found: The resource could not be found."}},
			}, nil, nil
		})
	hs := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil))
	t.Cleanup(hs.Close)
	return hs
}

// TestMCPConnectionAttacher_UnclassifiedErrorClass_AddPath drives the
// runtime add-connection door against a real HTTP MCP server and proves the
// deployment's `tools.mcp_unclassified_error_class` reaches the attached
// connection: "tool_domain" makes one call, the legacy default retries.
func TestMCPConnectionAttacher_UnclassifiedErrorClass_AddPath(t *testing.T) {
	for _, tc := range []struct {
		setting   string
		wantCalls int64
		wantClass tools.MCPToolErrorClass
	}{
		{"tool_domain", 1, tools.MCPToolErrorToolDomain},
		{"", 4, tools.MCPToolErrorTransient},
	} {
		t.Run("setting="+tc.setting, func(t *testing.T) {
			const name, agentID = "workbooks", "agent-1"
			var calls atomic.Int64
			fixture := textOnlyErrorServer(t, &calls)
			cat := tools.NewCatalog()
			bus := mkDriverTestBus(t, auditpatterns.New())
			a := NewMCPConnectionAttacher(cat, mcpdrv.NewRegistry(), bus,
				slog.New(slog.NewTextHandler(io.Discard, nil)),
				identity.Identity{TenantID: "sys", UserID: "sys", SessionID: "sys"}, nil, nil, nil,
				WithUnclassifiedErrorClass(tc.setting))
			t.Cleanup(func() { _ = a.Close(context.Background()) })

			id := identity.Identity{TenantID: "t", UserID: "u", SessionID: "s"}
			idCtx, err := identity.With(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(idCtx, 30*time.Second)
			defer cancel()
			prepared, err := a.PrepareConnection(ctx, agentcfgprotocol.AttachRequest{
				Identity: id, AgentID: agentID, Name: name, Transport: agentcfg.MCPTransportHTTP, URL: fixture.URL,
			})
			if err != nil {
				t.Fatalf("PrepareConnection: %v", err)
			}
			if err := prepared.Activate(ctx); err != nil {
				t.Fatalf("Activate: %v", err)
			}
			physical := mcpdrv.PhysicalServerName(name, toolauth.Owner{Tenant: "t", Agent: agentID}) + "_get_range"
			d, ok := cat.Resolve(physical)
			if !ok {
				t.Fatalf("catalog missing %s", physical)
			}
			callCtx, callCancel := context.WithTimeout(runScopedCtx(t, "run-1"), 30*time.Second)
			defer callCancel()
			_, err = d.Invoke(callCtx, []byte(`{}`))
			var typed *tools.MCPToolResultError
			if !errors.As(err, &typed) || typed.Class != tc.wantClass || typed.Recognized {
				t.Fatalf("invoke error = %#v, want unrecognized %s", err, tc.wantClass)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("server calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

// TestReattach_ThreadsTheDeploymentUnclassifiedErrorClass — the fallback is
// attacher state; the run-start re-attach must carry it, or a restart
// silently reverts every runtime-attached server to the transient default.
func TestReattach_ThreadsTheDeploymentUnclassifiedErrorClass(t *testing.T) {
	t.Parallel()
	a := NewMCPConnectionAttacher(nil, nil, nil, nil, identity.Identity{}, nil, nil, nil,
		WithUnclassifiedErrorClass("tool_domain"))
	var closers []func(context.Context) error
	if got := a.reattachAttachDeps(reOwner(), &closers).UnclassifiedErrorClass; got != "tool_domain" {
		t.Fatalf("the run-start re-attach passes UnclassifiedErrorClass=%q, want tool_domain", got)
	}
}
