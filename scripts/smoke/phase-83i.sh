#!/usr/bin/env bash
# PREFLIGHT_REQUIRES: static-only
#
# Phase 83i — RunContext wiring closure (D-152). Wave 17 / v1.1
# operator-validation blockers. The runloop's default case now
# dispatches CallTool decisions via a new ToolExecutor seam, appends
# trajectory.Step{Action, Observation, LLMObservation} so the planner
# sees its prior actions, populates Catalog/Trajectory/Emit on
# RunContext, and writes back to memory on FinishGoal. End-to-end
# coverage is the operator validation against mcp-youtube.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "${ROOT}"

# shellcheck source=scripts/smoke/common.sh
source "scripts/smoke/common.sh"

# ----------------------------------------------------------------------------
# Runloop seam.
# ----------------------------------------------------------------------------
assert_grep_present 'type ToolExecutor interface' "internal/runtime/steering/runloop.go" \
    "steering.ToolExecutor interface declared (D-152)"
assert_grep_present 'ErrDecisionShapeUnsupported' "internal/runtime/steering/runloop.go" \
    "steering.ErrDecisionShapeUnsupported sentinel declared"
assert_grep_present 'ToolExecutor ToolExecutor' "internal/runtime/steering/runloop.go" \
    "RunSpec.ToolExecutor field declared"
assert_grep_present 'spec\.Base\.Trajectory\.Steps = append' "internal/runtime/steering/runloop.go" \
    "runloop appends trajectory.Step after each non-Finish step"

# ----------------------------------------------------------------------------
# The production executor + catalog view. Phase 110a (D-194) promoted
# both out of cmd/harbor: the executor lives in internal/runtime/dispatch
# and the view is tools.PlannerView — the 83i guarantees (typed executor,
# D-026 projectForLLM heavy promotion, identity-filtered view) hold at
# the promoted homes.
# ----------------------------------------------------------------------------
assert_file "internal/runtime/dispatch/dispatch.go" \
    "production executor lives at the promoted path (110a / D-194)"
assert_grep_present 'type toolExecutor struct' "internal/runtime/dispatch/dispatch.go" \
    "promoted executor type declared"
assert_grep_present 'func.*projectForLLM' "internal/runtime/dispatch/dispatch.go" \
    "promoted executor projects heavy results via the artifact store"
assert_file "internal/tools/planner_view.go" \
    "catalog view lives at the promoted path (110a / D-194)"
assert_grep_present 'type PlannerView struct' "internal/tools/planner_view.go" \
    "promoted PlannerView type declared"

# ----------------------------------------------------------------------------
# runOne wiring.
# ----------------------------------------------------------------------------
assert_grep_present 'Catalog:\s*catalogView' "internal/runtime/serve/runloop.go" \
    "runOne populates RunContext.Catalog"
assert_grep_present 'Trajectory:\s*traj' "internal/runtime/serve/runloop.go" \
    "runOne populates RunContext.Trajectory"
assert_grep_present 'Emit:\s*emit' "internal/runtime/serve/runloop.go" \
    "runOne populates RunContext.Emit closure"
assert_grep_present 'ToolExecutor:\s*d\.executor' "internal/runtime/serve/runloop.go" \
    "runOne sets RunSpec.ToolExecutor"
assert_grep_present 'retained\.Finish\(context\.WithoutCancel\(ctx\),' "internal/runtime/serve/retained_context.go" \
    "the shared retained owner persists the terminal execution outcome"
assert_grep_present 'context\.WithTimeout\(ctx, retainedWriteTimeout\)' "internal/memory/session/retained_context.go" \
    "the terminal retained write is bounded"
assert_grep_present 'status, answer = "complete", envelope.Answer' "internal/runtime/serve/retained_context.go" \
    "only a validated goal finish becomes a successful retained turn"

# ----------------------------------------------------------------------------
# Devstack parity (D-094 → 110a / D-194: the hand-maintained executor +
# view mirrors are DELETED; devstack wires the promoted constructors).
# ----------------------------------------------------------------------------
# Phase 110d (D-197): the executor is constructed by the ONE assembly
# fan-out; devstack consumes `core.Executor` (assemble wires
# dispatch.NewToolExecutor — the same instance production reads).
assert_grep_present 'dispatch\.NewToolExecutor' "internal/runtime/assemble/assemble.go" \
    "the assembly wires the promoted executor (110a / D-194 via D-197)"
assert_grep_present 'Executor:\s*core\.Executor' "harbortest/devstack/devstack.go" \
    "devstack consumes the assembly's executor (110a / D-194 via D-197)"
# The driver resolves the run's catalog view (built on tools.NewPlannerView)
# through the shared projection, together with the completion hook.
assert_grep_present 'projection\.ActiveRunToolViews' "internal/runtime/serve/runloop.go" \
    "devstack wires the promoted catalog view (110a / D-194)"
assert_grep_present 'tools\.NewPlannerView' "internal/runtime/agentcfg/projection/projection.go" \
    "the shared projection builds the run's view on the promoted planner view"
assert_grep_present 'd\.runWithRetainedContext\(runCtx, spec,' "internal/runtime/serve/runloop.go" \
    "devstack and served runs share the retained terminal writeback"

smoke_summary
