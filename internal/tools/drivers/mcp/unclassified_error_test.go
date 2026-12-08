package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hurtener/Harbor/internal/tools"
)

// workbridgeStructuredError mirrors the JSON shape a real Graph-backed MCP
// server serializes for its typed errors: the code travels under "error",
// not "code", with an optional "retryable" flag. The field tags are the
// provider's own; the fixture marshals through them so the test exercises
// the wire shape the provider emits rather than a hand-written map.
type workbridgeStructuredError struct {
	Code      string `json:"error"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
	Details   any    `json:"details,omitempty"`
}

func structuredFromProvider(t *testing.T, e workbridgeStructuredError) map[string]any {
	t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// newUnclassifiedTestProvider builds a connected Provider whose deployment
// fallback for unclassified isError results is `unclassified`.
func newUnclassifiedTestProvider(t *testing.T, unclassified string) (*Provider, *mockServer, func()) {
	t.Helper()
	m := newMockServer()
	p, err := New(Config{
		Name:                   "mock",
		URL:                    "http://example.invalid",
		TransportMode:          TransportAuto,
		Bus:                    newTestBus(t),
		DefaultIdentity:        defaultIdentity(),
		DefaultPolicy:          fastPolicy(3),
		UnclassifiedErrorClass: unclassified,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cleanup := pairProvider(t, m, p)
	return p, m, func() {
		_ = p.Close(context.Background())
		cleanup()
	}
}

// TestProvider_UnclassifiedErrorClass_GovernsRetries pins the deployment
// fallback end to end over the real SDK transport: an isError result with
// only text (the shape a server that flattens its handler errors emits)
// retries under the legacy default and stops after one attempt under
// "tool_domain"; a provider's explicit retry signal and an unknown Harbor
// contract keep the transient class whatever the setting says; the
// lifecycle projection stays honestly "unclassified".
func TestProvider_UnclassifiedErrorClass_GovernsRetries(t *testing.T) {
	const notFoundText = "not_found: The resource could not be found."
	textOnly := func(*testing.T) *mcpsdk.CallToolResult {
		return &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: notFoundText}}}
	}
	for _, tc := range []struct {
		name      string
		setting   string
		result    func(*testing.T) *mcpsdk.CallToolResult
		wantClass tools.MCPToolErrorClass
		wantCalls int64
	}{
		{"text only, default", "", textOnly, tools.MCPToolErrorTransient, 4},
		{"text only, transient", "transient", textOnly, tools.MCPToolErrorTransient, 4},
		{"text only, tool_domain", "tool_domain", textOnly, tools.MCPToolErrorToolDomain, 1},
		{"explicit retryable keeps retrying", "tool_domain", func(t *testing.T) *mcpsdk.CallToolResult {
			return &mcpsdk.CallToolResult{
				IsError: true,
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "rate_limited: slow down"}},
				StructuredContent: structuredFromProvider(t, workbridgeStructuredError{
					Code: "rate_limited", Message: "slow down", Retryable: true,
				}),
			}
		}, tools.MCPToolErrorTransient, 4},
		{"unknown harbor contract keeps retrying", "tool_domain", func(*testing.T) *mcpsdk.CallToolResult {
			return &mcpsdk.CallToolResult{
				IsError: true,
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "future"}},
				Meta: mcpsdk.Meta{tools.MCPResultErrorNamespace: map[string]any{
					"error": map[string]any{"class": "a_future_class", "message": "future"},
				}},
			}
		}, tools.MCPToolErrorTransient, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, server, cleanup := newUnclassifiedTestProvider(t, tc.setting)
			defer cleanup()
			var calls atomic.Int64
			mcpsdk.AddTool(server.server, &mcpsdk.Tool{Name: "get_range", InputSchema: map[string]any{"type": "object"}},
				func(_ context.Context, _ *mcpsdk.CallToolRequest, _ any) (*mcpsdk.CallToolResult, any, error) {
					calls.Add(1)
					return tc.result(t), nil, nil
				})
			ctx := mustIdentity(t)
			descriptors, err := p.Discover(ctx)
			if err != nil {
				t.Fatal(err)
			}
			descriptor := findByName(descriptors, "mock_get_range")
			if descriptor == nil {
				t.Fatal("get_range was not discovered")
			}
			_, err = descriptor.Invoke(ctx, []byte(`{}`))
			var typed *tools.MCPToolResultError
			if !errors.As(err, &typed) || typed.Class != tc.wantClass || typed.Recognized {
				t.Fatalf("result error = %#v, want unrecognized %s", err, tc.wantClass)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("provider calls = %d, want %d", got, tc.wantCalls)
			}
			var policyErr *tools.PolicyError
			if !errors.As(err, &policyErr) || policyErr.Class != "unclassified" || policyErr.Attempts != int(tc.wantCalls) {
				t.Fatalf("policy projection = %#v, want unclassified after %d attempts", policyErr, tc.wantCalls)
			}
			if _, ok := typed.Result.Value.(MCPToolValue); !ok {
				t.Fatalf("lowered result not retained for the planner: %#v", typed.Result.Value)
			}
		})
	}
}

// TestProvider_ErrorKeyStructuredCodeReachesRetryPolicy proves a provider
// that serializes its code under "error" (no "code" key) is classified by
// the same closed code set, over the real SDK transport, while a code
// outside the set keeps the legacy fallback.
func TestProvider_ErrorKeyStructuredCodeReachesRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		code       string
		retryable  bool
		wantClass  tools.MCPToolErrorClass
		recognized bool
		wantCalls  int64
	}{
		{"not_found", false, tools.MCPToolErrorNotFound, true, 1},
		{"invalid_argument", false, tools.MCPToolErrorInvalidArgument, true, 1},
		{"not_found", true, tools.MCPToolErrorTransient, false, 4},
		{"permission_denied", false, tools.MCPToolErrorTransient, false, 4},
	} {
		t.Run(tc.code, func(t *testing.T) {
			p, server, cleanup := newUnclassifiedTestProvider(t, "")
			defer cleanup()
			var calls atomic.Int64
			structured := structuredFromProvider(t, workbridgeStructuredError{
				Code: tc.code, Message: "The resource could not be found.", Retryable: tc.retryable,
				Details: map[string]any{"graphCode": "itemNotFound"},
			})
			mcpsdk.AddTool(server.server, &mcpsdk.Tool{Name: "list_worksheets", InputSchema: map[string]any{"type": "object"}},
				func(_ context.Context, _ *mcpsdk.CallToolRequest, _ any) (*mcpsdk.CallToolResult, any, error) {
					calls.Add(1)
					return &mcpsdk.CallToolResult{
						IsError:           true,
						Content:           []mcpsdk.Content{&mcpsdk.TextContent{Text: tc.code + ": The resource could not be found."}},
						StructuredContent: structured,
					}, nil, nil
				})
			ctx := mustIdentity(t)
			descriptors, err := p.Discover(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = findByName(descriptors, "mock_list_worksheets").Invoke(ctx, []byte(`{}`))
			var typed *tools.MCPToolResultError
			if !errors.As(err, &typed) || typed.Class != tc.wantClass || typed.Recognized != tc.recognized {
				t.Fatalf("result error = %#v, want %s (recognized %v)", err, tc.wantClass, tc.recognized)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("provider calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestNew_RejectsUnknownUnclassifiedErrorClass(t *testing.T) {
	_, err := New(Config{
		Name:                   "mock",
		URL:                    "http://example.invalid",
		Bus:                    newTestBus(t),
		DefaultIdentity:        defaultIdentity(),
		UnclassifiedErrorClass: "not_found",
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("New error = %v, want ErrInvalidConfig", err)
	}
}
