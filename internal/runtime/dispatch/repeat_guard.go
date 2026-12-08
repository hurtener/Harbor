package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hurtener/Harbor/internal/planner"
	"github.com/hurtener/Harbor/internal/tools"
)

// ErrRepeatedToolFailure marks a CallTool the dispatcher answered from the
// run's own trajectory instead of invoking: the exact same tool and
// arguments already failed permanently earlier in this run, and nothing
// since could have changed the outcome. The original typed MCP error
// class and policy projection ride the same error chain, so the planner
// observation carries the same classified fields as the first failure.
var ErrRepeatedToolFailure = errors.New("this exact call already failed in this run and was not sent again")

// repeatGuardMCPClasses are the MCP result classes that are permanent for
// an unchanged invocation AND cannot be repaired from outside the call's
// own arguments within the run. Authorization is deliberately absent: a
// re-consent or grant can make the identical call succeed. Transient and
// provider-unavailable failures are retryable by definition.
var repeatGuardMCPClasses = map[string]bool{
	string(tools.MCPToolErrorInvalidArgument): true,
	string(tools.MCPToolErrorValidation):      true,
	string(tools.MCPToolErrorNotFound):        true,
	string(tools.MCPToolErrorConflict):        true,
	string(tools.MCPToolErrorToolDomain):      true,
}

// repeatedPermanentFailure reports the error a repeated CallTool should
// fail with, without invoking the tool, when the run's trajectory shows the
// identical call (same tool, canonically equal arguments) failed with a
// permanent MCP result class and no step since could have changed the
// outcome.
//
// Every fact comes from the run's own trajectory — the executor holds no
// per-run memory (the compiled-artifact contract), so the guard is per-run
// by construction and forgets as the trajectory does (compaction, a new
// run). It scans backwards from the newest step and stops at the first
// step that could have changed what the call would see:
//
//   - a step that invoked any tool that is not declared pure / read-only,
//     whatever its outcome (a failed write may still have written);
//   - a step that ran anything other than a tool call (task, pause, ...);
//   - applied steering or any step without an action (new user input may
//     be exactly the repair, e.g. "the file is in the other library").
//
// A step from an earlier run (`Historical`) also ends the scan. Only an
// invalid-decision step (no action, no observation) is passed over.
// CallParallel and Batch are not guarded and their steps end the scan
// unless every branch is read-only.
func (e *toolExecutor) repeatedPermanentFailure(ctx context.Context, rc planner.RunContext, d planner.CallTool) error {
	if rc.Trajectory == nil || len(rc.Trajectory.Steps) == 0 {
		return nil
	}
	want, ok := canonicalArgs(d.Args)
	if !ok {
		return nil
	}
	steps := rc.Trajectory.Steps
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.Historical != nil {
			return nil
		}
		switch action := step.Action.(type) {
		case nil:
			if step.Error != "" && step.LLMObservation == nil && step.Observation == nil {
				continue // invalid decision: nothing ran
			}
			return nil
		case planner.CallTool:
			if action.Tool == d.Tool {
				if got, ok := canonicalArgs(action.Args); ok && bytes.Equal(got, want) {
					if failure := permanentFailureOf(step); failure != nil {
						return repeatedFailureError(d.Tool, failure)
					}
					// The same call previously succeeded or failed in a way
					// that may not recur: never answer it from history.
					return nil
				}
			}
			if !e.readOnlyForRun(ctx, rc, action.Tool) {
				return nil
			}
		case planner.CallParallel:
			for _, branch := range action.Branches {
				if !e.readOnlyForRun(ctx, rc, branch.Tool) {
					return nil
				}
			}
		default:
			return nil
		}
	}
	return nil
}

// readOnlyForRun reports whether the named tool resolves, in this run's
// sealed view, to a descriptor declared pure or read-only. An unresolvable
// tool is treated as state-changing (the conservative answer).
func (e *toolExecutor) readOnlyForRun(ctx context.Context, rc planner.RunContext, name string) bool {
	desc, ok, err := e.resolveForRun(ctx, rc, name)
	if err != nil || !ok {
		return false
	}
	switch desc.Tool.SideEffects {
	case tools.SideEffectPure, tools.SideEffectRead:
		return true
	default:
		return false
	}
}

// recordedFailure is the classified failure a prior step's observation
// carries (the run loop's executor-error payload).
type recordedFailure struct {
	message     string
	mcpClass    tools.MCPToolErrorClass
	policyClass string
	budget      int
}

// permanentFailureOf reads the classified failure fields the run loop
// stamps on a failed step. It answers nil unless the step was actually
// dispatched (attempts ≥ 1) and failed with a guarded permanent MCP class.
func permanentFailureOf(step planner.Step) *recordedFailure {
	payload, ok := step.LLMObservation.(map[string]any)
	if !ok {
		if payload, ok = step.Observation.(map[string]any); !ok {
			return nil
		}
	}
	mcpClass, ok := payload[planner.ObservationMCPClassKey].(string)
	if !ok || !repeatGuardMCPClasses[mcpClass] {
		return nil
	}
	policyClass, ok := payload[planner.ObservationPolicyClassKey].(string)
	if !ok || (policyClass != string(tools.ErrClassPermanent) && policyClass != "unclassified") {
		return nil
	}
	if attempts, ok := payloadInt(payload[planner.ObservationPolicyAttemptsKey]); !ok || attempts < 1 {
		return nil
	}
	message, ok := payload["error"].(string)
	if !ok {
		return nil
	}
	budget, _ := payloadInt(payload[planner.ObservationPolicyBudgetKey]) // absent budget renders as 0
	return &recordedFailure{
		message:     message,
		mcpClass:    tools.MCPToolErrorClass(mcpClass),
		policyClass: policyClass,
		budget:      budget,
	}
}

// repeatedFailureError rebuilds the typed chain for a call answered from
// history: the same MCP class and recognition, a terminal policy
// projection of zero attempts (nothing was sent), and the sentinel.
func repeatedFailureError(tool string, f *recordedFailure) error {
	var mcpErr error
	if f.policyClass == "unclassified" {
		mcpErr = tools.NewUnclassifiedMCPToolResultError(f.mcpClass, f.message)
	} else {
		mcpErr = tools.NewMCPToolResultError(f.mcpClass, f.message)
	}
	return &tools.PolicyError{
		Err:      fmt.Errorf("tool %q invoke: %w: %w", tool, ErrRepeatedToolFailure, mcpErr),
		Attempts: 0,
		Budget:   f.budget,
		Class:    tools.ErrorClass(f.policyClass),
	}
}

// canonicalArgs normalizes tool arguments so key order, whitespace and
// number spelling do not hide an identical call. Invalid JSON reports
// false (never guarded).
func canonicalArgs(raw json.RawMessage) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return out, true
}

// payloadInt reads an integer field that is an int in a live payload and a
// float64 / json.Number after a JSON round trip.
func payloadInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}
