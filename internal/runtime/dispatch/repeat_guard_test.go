package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hurtener/Harbor/internal/planner"
	"github.com/hurtener/Harbor/internal/tools"
)

// failedStepPayload is the classified failure payload the run loop stamps on
// a failed dispatch (buildExecutorErrorPayload), for the guard's unit tests.
// The end-to-end shape is pinned by test/integration/mcp_repeat_guard_test.go.
func failedStepPayload(mcpClass, policyClass string, attempts int) map[string]any {
	return map[string]any{
		"error":                              `tool "wb_get_range" invoke: mcp: server returned tool error (` + mcpClass + `): not_found: gone`,
		planner.ObservationMCPClassKey:       mcpClass,
		planner.ObservationPolicyClassKey:    policyClass,
		planner.ObservationPolicyAttemptsKey: attempts,
		planner.ObservationPolicyBudgetKey:   4,
	}
}

func callStep(tool, args string, payload map[string]any) planner.Step {
	step := planner.Step{Action: planner.CallTool{Tool: tool, Args: json.RawMessage(args)}}
	if payload != nil {
		step.LLMObservation = payload
	}
	return step
}

// guardFixture registers a counting failing tool, a read-only lookup and a
// stateful writer in a real catalog, and returns the executor, the counter
// and a run context whose trajectory the test fills.
func guardFixture(t *testing.T) (*toolExecutor, *atomic.Int64, planner.RunContext, context.Context) {
	t.Helper()
	cat := tools.NewCatalog()
	calls := new(atomic.Int64)
	for _, d := range []tools.ToolDescriptor{
		{Tool: tools.Tool{Name: "wb_get_range", SideEffects: tools.SideEffectRead},
			Invoke: func(context.Context, json.RawMessage) (tools.ToolResult, error) {
				calls.Add(1)
				return tools.ToolResult{Value: "ok"}, nil
			}},
		{Tool: tools.Tool{Name: "wb_lookup", SideEffects: tools.SideEffectRead},
			Invoke: func(context.Context, json.RawMessage) (tools.ToolResult, error) {
				return tools.ToolResult{Value: "ok"}, nil
			}},
		{Tool: tools.Tool{Name: "wb_write", SideEffects: tools.SideEffectWrite},
			Invoke: func(context.Context, json.RawMessage) (tools.ToolResult, error) {
				return tools.ToolResult{Value: "ok"}, nil
			}},
	} {
		if err := cat.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	exec, ok := NewToolExecutor(cat, nil, nil).(*toolExecutor)
	if !ok {
		t.Fatal("executor type")
	}
	q := dispatchTestQuad("run-guard")
	rc := dispatchRunContext(cat, q)
	rc.Trajectory = &planner.Trajectory{}
	return exec, calls, rc, dispatchTestCtx(t, q)
}

func TestRepeatGuard_Decisions(t *testing.T) {
	const args = `{"driveId":"b!d","itemId":"42"}`
	permanent := failedStepPayload("not_found", "permanent", 1)
	for _, tc := range []struct {
		name    string
		steps   []planner.Step
		args    string
		guarded bool
	}{
		{"identical permanent failure", []planner.Step{callStep("wb_get_range", args, permanent)}, args, true},
		{"key order and spacing ignored", []planner.Step{callStep("wb_get_range", args, permanent)},
			`{ "itemId": "42", "driveId": "b!d" }`, true},
		{"unclassified tool_domain", []planner.Step{callStep("wb_get_range", args, failedStepPayload("tool_domain", "unclassified", 1))}, args, true},
		{"conflict", []planner.Step{callStep("wb_get_range", args, failedStepPayload("conflict", "permanent", 1))}, args, true},
		{"read-only step in between", []planner.Step{
			callStep("wb_get_range", args, permanent), callStep("wb_lookup", `{}`, nil)}, args, true},
		{"read-only parallel in between", []planner.Step{
			callStep("wb_get_range", args, permanent),
			{Action: planner.CallParallel{Branches: []planner.CallTool{{Tool: "wb_lookup"}, {Tool: "wb_lookup"}}}}}, args, true},
		{"invalid decision in between", []planner.Step{
			callStep("wb_get_range", args, permanent), {Error: "invalid decision"}}, args, true},
		{"after a JSON round trip", []planner.Step{callStep("wb_get_range", args, roundTrip(t, permanent))}, args, true},

		{"different args", []planner.Step{callStep("wb_get_range", args, permanent)}, `{"driveId":"b!d","itemId":"43"}`, false},
		{"authorization is never guarded", []planner.Step{callStep("wb_get_range", args, failedStepPayload("authorization", "permanent", 1))}, args, false},
		{"transient is never guarded", []planner.Step{callStep("wb_get_range", args, failedStepPayload("transient", "unclassified", 4))}, args, false},
		{"never dispatched", []planner.Step{callStep("wb_get_range", args, failedStepPayload("invalid_argument", "permanent", 0))}, args, false},
		{"stateful step in between", []planner.Step{
			callStep("wb_get_range", args, permanent), callStep("wb_write", `{}`, nil)}, args, false},
		{"stateful parallel branch in between", []planner.Step{
			callStep("wb_get_range", args, permanent),
			{Action: planner.CallParallel{Branches: []planner.CallTool{{Tool: "wb_lookup"}, {Tool: "wb_write"}}}}}, args, false},
		{"unknown tool in between", []planner.Step{
			callStep("wb_get_range", args, permanent), callStep("gone_tool", `{}`, nil)}, args, false},
		{"applied steering in between", []planner.Step{
			callStep("wb_get_range", args, permanent), {LLMObservation: json.RawMessage(`{"applied_steering":"inject"}`)}}, args, false},
		{"task decision in between", []planner.Step{
			callStep("wb_get_range", args, permanent), {Action: planner.SpawnTask{}}}, args, false},
		{"earlier run", []planner.Step{func() planner.Step {
			s := callStep("wb_get_range", args, permanent)
			s.Historical = &planner.HistoricalStep{}
			return s
		}()}, args, false},
		{"later success wins", []planner.Step{
			callStep("wb_get_range", args, permanent), callStep("wb_get_range", args, nil)}, args, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, calls, rc, ctx := guardFixture(t)
			rc.Trajectory.Steps = tc.steps
			_, llmObs, err := exec.ExecuteDecision(ctx, rc, planner.CallTool{Tool: "wb_get_range", Args: json.RawMessage(tc.args)})
			if !tc.guarded {
				if err != nil || calls.Load() != 1 {
					t.Fatalf("call was not sent: err=%v calls=%d", err, calls.Load())
				}
				return
			}
			if calls.Load() != 0 {
				t.Fatalf("guarded call reached the tool %d times", calls.Load())
			}
			if !errors.Is(err, ErrRepeatedToolFailure) || llmObs != nil {
				t.Fatalf("err = %v (obs %v), want ErrRepeatedToolFailure", err, llmObs)
			}
			var policyErr *tools.PolicyError
			var mcpErr *tools.MCPToolResultError
			if !errors.As(err, &policyErr) || policyErr.Attempts != 0 || !errors.As(err, &mcpErr) {
				t.Fatalf("typed chain lost: %#v", err)
			}
		})
	}
}

// The guarded error rebuilds the same typed classification the first
// failure carried, so the observation fields match it.
func TestRepeatGuard_PreservesClassification(t *testing.T) {
	for _, tc := range []struct{ mcpClass, policyClass string }{
		{"not_found", "permanent"},
		{"tool_domain", "unclassified"},
	} {
		exec, _, rc, ctx := guardFixture(t)
		rc.Trajectory.Steps = []planner.Step{callStep("wb_get_range", `{}`, failedStepPayload(tc.mcpClass, tc.policyClass, 1))}
		_, _, err := exec.ExecuteDecision(ctx, rc, planner.CallTool{Tool: "wb_get_range", Args: json.RawMessage(`{}`)})
		var policyErr *tools.PolicyError
		var mcpErr *tools.MCPToolResultError
		if !errors.As(err, &policyErr) || !errors.As(err, &mcpErr) {
			t.Fatalf("typed chain lost: %#v", err)
		}
		if string(mcpErr.Class) != tc.mcpClass || string(policyErr.Class) != tc.policyClass || policyErr.Budget != 4 {
			t.Fatalf("class = %s/%s budget %d, want %s/%s budget 4", mcpErr.Class, policyErr.Class, policyErr.Budget, tc.mcpClass, tc.policyClass)
		}
		if mcpErr.Recognized != (tc.policyClass != "unclassified") {
			t.Fatalf("recognized = %v for policy class %s", mcpErr.Recognized, tc.policyClass)
		}
	}
}

// D-025: one shared executor, N concurrent runs with their own
// trajectories. Runs whose own history holds the failure are guarded; runs
// without it reach the tool. No run sees another's history.
func TestRepeatGuard_ConcurrentReuse_NoCrossRunBleed(t *testing.T) {
	exec, calls, base, ctx := guardFixture(t)
	const n = 100
	var wg sync.WaitGroup
	var guarded atomic.Int64
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rc := base
			rc.Trajectory = &planner.Trajectory{}
			args := fmt.Sprintf(`{"itemId":"%d"}`, i)
			if i%2 == 0 {
				rc.Trajectory.Steps = []planner.Step{callStep("wb_get_range", args, failedStepPayload("not_found", "permanent", 1))}
			}
			_, _, err := exec.ExecuteDecision(ctx, rc, planner.CallTool{Tool: "wb_get_range", Args: json.RawMessage(args)})
			switch {
			case i%2 == 0 && errors.Is(err, ErrRepeatedToolFailure):
				guarded.Add(1)
			case i%2 == 1 && err == nil:
			default:
				errs <- fmt.Errorf("run %d: unexpected err: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if guarded.Load() != n/2 || calls.Load() != n/2 {
		t.Fatalf("guarded=%d calls=%d, want %d each", guarded.Load(), calls.Load(), n/2)
	}
}

func roundTrip(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
