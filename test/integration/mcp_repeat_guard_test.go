// test/integration/mcp_repeat_guard_test.go — the end-to-end gate for the
// same-run repeat guard: a CallTool whose exact tool + arguments already
// failed permanently earlier in the run is answered from the run's own
// trajectory instead of being sent to the server again, unless a step in
// between could have changed the outcome.
//
// Real drivers on every seam (CLAUDE.md §17): devstack with the real
// bifrost LLM against a scripted server, real event bus / state / tasks,
// a real mcpdrv.Provider against the `cmd/harbor-mcptest-stdio`
// subprocess, real dispatch + run loop. Server invocations are counted
// through the terminal tool events the policy shell publishes — one per
// dispatched call — so a call answered from history is visible as a
// missing event, not as a test-side counter.
package integration

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hurtener/Harbor/harbortest/devstack"
	"github.com/hurtener/Harbor/internal/config"
	"github.com/hurtener/Harbor/internal/events"
	"github.com/hurtener/Harbor/internal/planner"
	"github.com/hurtener/Harbor/internal/tools"
)

// toolStepsFromTraj returns every trajectory step whose action names
// toolName, oldest first.
func toolStepsFromTraj(t *testing.T, traj *planner.Trajectory, toolName string) []planner.Step {
	t.Helper()
	if traj == nil {
		t.Fatal("trajectory is nil")
	}
	var out []planner.Step
	for i := range traj.Steps {
		if jsonContains(t, traj.Steps[i].Action, toolName) {
			out = append(out, traj.Steps[i])
		}
	}
	return out
}

// terminalToolEvents drains every terminal tool event (tool.failed and
// tool.policy_exhausted — one per dispatched call) already on ch, waiting
// a bounded time for late deliveries.
func terminalToolEvents(t *testing.T, ch <-chan events.Event) []events.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	var out []events.Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			if ev.Type == tools.EventTypeToolFailed || ev.Type == tools.EventTypeToolPolicyExhausted {
				out = append(out, ev)
			}
		case <-deadline:
			return out
		}
	}
}

// countToolEvents counts the terminal tool events for the tool whose
// catalog name ends in toolName — the number of calls actually dispatched.
func countToolEvents(evs []events.Event, toolName string) int {
	n := 0
	for _, ev := range evs {
		var name string
		switch p := ev.Payload.(type) {
		case tools.ToolFailedPayload:
			name = p.ToolName
		case tools.ToolPolicyExhaustedPayload:
			name = p.ToolName
		}
		if strings.HasSuffix(name, toolName) {
			n++
		}
	}
	return n
}

func TestE2E_MCPRepeatGuard(t *testing.T) {
	binPath := buildMCPEchoServer(t)

	// The incident: a server that flattens its 404 to text, a deployment
	// that opted unclassified errors into tool_domain, and a model that
	// reissues the identical call after a read-only lookup. The server is
	// reached exactly once; the repeat is answered from the trajectory with
	// the same classified fields and zero attempts.
	t.Run("UnclassifiedNotFound_RepeatAfterReadOnlyLookup_NotSentAgain", func(t *testing.T) {
		const args = `{"driveId":"b!drive","itemId":"42"}`
		server := newScriptedLLMServer(t,
			scriptedToolCallResponse("call_1", "mcptest_fail_unclassified", args),
			scriptedToolCallResponse("call_2", "mcptest_lookup", `{"message":"re-resolve the file"}`),
			// Same arguments, different key order: still the identical call.
			scriptedToolCallResponse("call_3", "mcptest_fail_unclassified", `{"itemId":"42","driveId":"b!drive"}`),
			scriptedFinishResponse("the workbook could not be found"),
		)
		cfg := mcpFailureConfig(t, server.URL(), binPath, nil)
		cfg.Tools.MCPUnclassifiedErrorClass = "tool_domain"
		stack := devstack.Assemble(t, cfg, devstack.AssembleOpts{})
		defer stack.Close()
		toolEvents, cancel := subscribeTerminalToolEvents(t, stack, tools.EventTypeToolFailed, tools.EventTypeToolPolicyExhausted)
		defer cancel()

		taskID := mcpSpawnAndRun(t, stack, "read the gross margin workbook")

		evs := terminalToolEvents(t, toolEvents)
		if got := countToolEvents(evs, "fail_unclassified"); got != 1 {
			t.Fatalf("server reached %d times for the failing call, want exactly 1 (the repeat must not be sent): %+v", got, evs)
		}
		steps := toolStepsFromTraj(t, stack.RunLoopDriver.TrajectoryByTaskID(taskID), "mcptest_fail_unclassified")
		if len(steps) != 2 {
			t.Fatalf("trajectory has %d fail_unclassified steps, want 2", len(steps))
		}
		encoded, err := json.Marshal(steps[1].LLMObservation)
		if err != nil {
			t.Fatal(err)
		}
		repeat := string(encoded)
		for _, want := range []string{
			"already failed in this run",
			`"` + planner.ObservationMCPClassKey + `":"tool_domain"`,
			`"` + planner.ObservationPolicyClassKey + `":"unclassified"`,
			`"` + planner.ObservationPolicyAttemptsKey + `":0`,
			"The resource could not be found",
		} {
			if !strings.Contains(repeat, want) {
				t.Errorf("repeat observation missing %q:\n%s", want, repeat)
			}
		}
		if steps[1].Error != "" {
			t.Errorf("Step.Error = %q, want the classified observation unmasked", steps[1].Error)
		}
		reqs := server.Requests()
		if len(reqs) < 4 {
			t.Fatalf("scripted LLM saw %d requests, want >= 4", len(reqs))
		}
		if prompt := flattenMessages(reqs[3].Messages); !strings.Contains(prompt, "already failed in this run") {
			t.Errorf("the planner never saw that the repeat was not sent:\n%s", prompt)
		}
	})

	// A state-changing step in between (echo carries no read-only
	// annotation, so it is external) means the identical call may now
	// behave differently: it is sent again.
	t.Run("StatefulStepInBetween_SentAgain", func(t *testing.T) {
		server := newScriptedLLMServer(t,
			scriptedToolCallResponse("call_1", "mcptest_fail_permanent", `{"document_id":"doc-1"}`),
			scriptedToolCallResponse("call_2", "mcptest_echo", `{"message":"saved a new revision"}`),
			scriptedToolCallResponse("call_3", "mcptest_fail_permanent", `{"document_id":"doc-1"}`),
			scriptedFinishResponse("still conflicting"),
		)
		stack := devstack.Assemble(t, mcpFailureConfig(t, server.URL(), binPath, nil), devstack.AssembleOpts{})
		defer stack.Close()
		toolEvents, cancel := subscribeTerminalToolEvents(t, stack, tools.EventTypeToolFailed, tools.EventTypeToolPolicyExhausted)
		defer cancel()

		mcpSpawnAndRun(t, stack, "update the document")

		evs := terminalToolEvents(t, toolEvents)
		if got := countToolEvents(evs, "fail_permanent"); got != 2 {
			t.Fatalf("server reached %d times, want 2 (a stateful step clears the guard)", got)
		}
	})

	// Changed arguments are a different call: sent again. (The shared test
	// config parks a run after four planner steps, so each subtest stays
	// within that tranche.)
	t.Run("ChangedArgs_SentAgain", func(t *testing.T) {
		server := newScriptedLLMServer(t,
			scriptedToolCallResponse("call_1", "mcptest_fail_permanent", `{"document_id":"doc-1"}`),
			scriptedToolCallResponse("call_2", "mcptest_fail_permanent", `{"document_id":"doc-2"}`),
			scriptedFinishResponse("done"),
		)
		stack := devstack.Assemble(t, mcpFailureConfig(t, server.URL(), binPath, nil), devstack.AssembleOpts{})
		defer stack.Close()
		toolEvents, cancel := subscribeTerminalToolEvents(t, stack, tools.EventTypeToolFailed, tools.EventTypeToolPolicyExhausted)
		defer cancel()

		mcpSpawnAndRun(t, stack, "try both documents")

		if got := countToolEvents(terminalToolEvents(t, toolEvents), "fail_permanent"); got != 2 {
			t.Fatalf("fail_permanent reached %d times, want 2 (different arguments)", got)
		}
	})

	// The legacy transient default never qualifies for the guard: a
	// transient failure may recover. A one-attempt policy (`max_attempts:
	// 1`, nothing else set) keeps each call to exactly one server hit.
	t.Run("TransientDefault_SentAgain", func(t *testing.T) {
		server := newScriptedLLMServer(t,
			scriptedToolCallResponse("call_1", "mcptest_fail_unclassified", `{}`),
			scriptedToolCallResponse("call_2", "mcptest_fail_unclassified", `{}`),
			scriptedFinishResponse("done"),
		)
		cfg := mcpFailureConfig(t, server.URL(), binPath, map[string]config.ToolPolicyConfig{
			"fail_unclassified": {MaxAttempts: 1},
		})
		stack := devstack.Assemble(t, cfg, devstack.AssembleOpts{})
		defer stack.Close()
		toolEvents, cancel := subscribeTerminalToolEvents(t, stack, tools.EventTypeToolFailed, tools.EventTypeToolPolicyExhausted)
		defer cancel()

		taskID := mcpSpawnAndRun(t, stack, "read the workbook twice")

		if got := countToolEvents(terminalToolEvents(t, toolEvents), "fail_unclassified"); got != 2 {
			t.Fatalf("fail_unclassified reached %d times, want 2 (transient is never guarded)", got)
		}
		for _, step := range toolStepsFromTraj(t, stack.RunLoopDriver.TrajectoryByTaskID(taskID), "mcptest_fail_unclassified") {
			encoded, err := json.Marshal(step.LLMObservation)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), `"`+planner.ObservationPolicyAttemptsKey+`":1`) {
				t.Errorf("max_attempts:1 step made more than one attempt:\n%s", encoded)
			}
		}
	})
}
