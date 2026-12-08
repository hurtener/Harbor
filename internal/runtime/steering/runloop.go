package steering

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/hurtener/Harbor/internal/events"
	"github.com/hurtener/Harbor/internal/identity"
	"github.com/hurtener/Harbor/internal/llm"
	"github.com/hurtener/Harbor/internal/planner"
	"github.com/hurtener/Harbor/internal/runtime/pauseresume"
	"github.com/hurtener/Harbor/internal/tasks"
	"github.com/hurtener/Harbor/internal/telemetry"
	"github.com/hurtener/Harbor/internal/tools"
	"github.com/hurtener/Harbor/internal/tools/approval"
)

// RunLoop is Harbor's per-run planner-step loop — the runtime component
// that drives a planner.Planner to a terminal planner.Finish decision,
// draining the per-run steering Inbox between steps and routing pause
// decisions through the unified pauseresume.Coordinator.
//
// # Why this is the steering wiring
//
// An earlier phase shipped the steering primitive (the inbox, the nine-type
// taxonomy, ValidatePayload, CheckScope, the Registry); another shipped
// the pause/resume primitive (the Coordinator). Neither did anything by
// itself — there was no run loop to drain the inbox or to route a
// RequestPause decision through the Coordinator. RunLoop IS that loop.
// It is the §13 first consumer of BOTH primitives, landing in the same
// wave per CLAUDE.md §13.
//
// # The loop
//
// Per run, RunLoop owns a tight loop:
//
//	Open the run's Inbox on the Registry
//	for step := 0; step < MaxSteps; step++ {
//	    drain the Inbox            -- once, at the step boundary
//	    apply each control event   -- CANCEL / PAUSE / REDIRECT / ... side effects
//	    project onto RunContext.Control  -- the planner sees ONLY this
//	    if a RESUME/APPROVE advanced a pause: clear the pause, continue
//	    if a REJECT advanced a pause: terminate Finish{ConstraintsConflict}
//	    decision := Planner.Next(ctx, runContext)
//	    switch decision {
//	        RequestPause -> Coordinator.Request; block; re-enter on RESUME/APPROVE
//	        Finish       -> Retire the Inbox; return
//	        other        -> (decision execution is a later-phase concern;
//	                         the loop records the step and re-enters)
//	    }
//	}
//	Retire the Inbox  -- always, even on error
//
// Hard CANCEL interrupts the execution context at verified inbox admission;
// its terminal cleanup is recorded once when execution joins. Other controls
// receive the full applyEvent treatment exactly ONCE per step boundary.
// While a decision execution is in flight the loop ALSO drains the
// inbox, but consumes ONLY approval-bridge-eligible APPROVE /
// REJECT controls there (the gate bridge — without the mid-step
// drain an approval-gated tool deadlocks the run: RunGuarded parks
// until ResolveApproval, whose only production caller is this loop's
// drain). Every other control drained mid-step is deferred verbatim to
// the next boundary, preserving the step-boundary semantics.
// The planner observes the result via RunContext.Control; it never
// touches the Inbox.
//
// # Concurrent reuse
//
// RunLoop is a compiled artifact: every field is set once at construction
// (the Registry, the Coordinator, the applier's dependencies, the
// control-history ring, the clock — all immutable after NewRunLoop
// returns). There is NO per-run state on the struct: Run reads its
// run-specific data from ctx + the RunSpec argument, and the per-step
// accumulator (stepControl) lives on the run's own goroutine stack. One
// RunLoop is safe to share across N concurrent goroutines;
// concurrent_test.go pins N≥100 under -race.
type RunLoop struct {
	registry *Registry
	coord    pauseresume.Coordinator
	applier  *applier
	history  *controlHistory
	bus      events.EventBus // optional; nil ⇒ no lifecycle events emitted
	clock    Clock
	logger   *slog.Logger
	// pauseRecheckInterval is the parked run's Status re-check cadence
	// (the delivery-independent timeout backstop). Defaults to
	// pauseStatusRecheckInterval; injectable via
	// WithPauseStatusRecheckInterval. Set once at construction.
	pauseRecheckInterval time.Duration
}

// runLoopConfig is the option-applied construction config for a RunLoop.
type runLoopConfig struct {
	taskRegistry         tasks.TaskRegistry
	bus                  events.EventBus
	hardCancelHook       func(ctx context.Context, runID string) error
	clock                Clock
	logger               *slog.Logger
	maxControlHistory    int
	gates                map[string]*approval.ApprovalGate
	pauseRecheckInterval time.Duration
}

// RunLoopOption configures a RunLoop at construction. Options are applied
// in order; later options override earlier ones for the same field.
type RunLoopOption func(*runLoopConfig)

// WithTaskRegistry hands the RunLoop a tasks.TaskRegistry. Required for
// the PRIORITIZE control event — a PRIORITIZE with no TaskRegistry fails
// loud (it cannot reach a task). Optional otherwise: the other eight
// control events do not touch the task registry.
func WithTaskRegistry(tr tasks.TaskRegistry) RunLoopOption {
	return func(c *runLoopConfig) {
		if tr != nil {
			c.taskRegistry = tr
		}
	}
}

// WithRunLoopBus hands the RunLoop an events.EventBus. When set, the
// RunLoop emits control.received (a control event was drained) and
// control.applied (its side effect was applied or failed). When NOT set,
// no lifecycle events are emitted — event emission is observability, not
// correctness.
func WithRunLoopBus(b events.EventBus) RunLoopOption {
	return func(c *runLoopConfig) {
		if b != nil {
			c.bus = b
		}
	}
}

// WithHardCancelHook wires the cancellation propagator a hard CANCEL
// fires. The hook is typically engine.Cancel(runID) — it propagates a
// cancellation context into an in-flight decision execution (the
// §6). The RunLoop holds ONLY a func(ctx, runID) error, never a hard
// import of internal/runtime/engine — this keeps the step-loop family
// decoupled from the graph engine. RunLoop's own execution context is cancelled
// immediately at inbox admission even without this hook. The optional hook
// performs additional cancellation bookkeeping at the terminal boundary.
func WithHardCancelHook(fn func(ctx context.Context, runID string) error) RunLoopOption {
	return func(c *runLoopConfig) {
		if fn != nil {
			c.hardCancelHook = fn
		}
	}
}

// WithRunLoopClock overrides the RunLoop's time source — the Clock the
// applied-control history stamps AppliedAt from. Tests inject a
// controllable clock so no test sleeps for synchronisation (CLAUDE.md
// §11). The default is the real-time system clock.
func WithRunLoopClock(c Clock) RunLoopOption {
	return func(cfg *runLoopConfig) {
		if c != nil {
			cfg.clock = c
		}
	}
}

// WithRunLoopLogger hands the RunLoop a logger for degradation /
// recovery lines (CLAUDE.md §5 — "Warn: unexpected but recovered",
// e.g. a parked run's bus subscription failing and falling back to
// the Status re-check). Defaults to slog.Default(); the production
// assembly threads the telemetry-backed logger.
func WithRunLoopLogger(l *slog.Logger) RunLoopOption {
	return func(cfg *runLoopConfig) {
		if l != nil {
			cfg.logger = l
		}
	}
}

// WithPauseStatusRecheckInterval overrides the parked run's
// Coordinator.Status re-check cadence — the delivery-independent
// backstop that makes the timeout-terminal guarantee hold even when
// the `pause.resumed` bus wake is dropped (and the ONLY wake channel
// on a bus-less RunLoop). The default
// (pauseStatusRecheckInterval, 30s) is deliberately coarse; tests
// inject a small interval so the backstop branch is exercisable
// without a 30s wall-clock wait. A
// non-positive d keeps the default.
func WithPauseStatusRecheckInterval(d time.Duration) RunLoopOption {
	return func(cfg *runLoopConfig) {
		if d > 0 {
			cfg.pauseRecheckInterval = d
		}
	}
}

// WithMaxControlHistory overrides the per-session applied-control history
// cap. A non-positive value falls back to MaxControlHistory.
func WithMaxControlHistory(n int) RunLoopOption {
	return func(c *runLoopConfig) { c.maxControlHistory = n }
}

// WithApprovalGates hands the RunLoop the catalog-applied approval gates
// keyed by tool name (the assembly's catalog band — `assemble.Assemble`
// → `Stack.Gates` — produces this map via the catalog Builder's
// `Deps.AppliedGates` out-channel). When a
// drained CONTROL_APPROVE / CONTROL_REJECT event references a `token`
// the bridge tries each gate's `ResolveApproval` in turn; the gate that
// owns the token resumes its `pending` waiter so the wrapped tool's
// `Invoke` unblocks. When no gate owns the token (a plain RESUME or an
// OAuth-pause APPROVE), the apply path falls back to the direct
// `Coordinator.Resume`. A nil / empty map disables the bridge — the
// loop behaves exactly as before the gate bridge landed (direct Resume only). See
// `applier.advancePause` for the step-boundary routing and
// `applier.routeApprovalControl` + `RunLoop.dispatchDecision` for the
// mid-step routing that fires while a decision execution is in flight
// (the path a planner-dispatched approval-gated tool resumes
// through).
//
// Coupling note (acceptable): `internal/runtime/steering`
// imports `internal/tools/approval` for the gate type. Both packages
// are runtime mechanism — the boundary is acceptable because the
// bridge IS the runtime-side wiring the gate needs to receive
// wire-side decisions.
func WithApprovalGates(gates map[string]*approval.ApprovalGate) RunLoopOption {
	return func(c *runLoopConfig) {
		// Nil/empty is tolerated: the bridge is inert when no gates
		// are wired. A boot that registers zero approval-gated tools
		// stays correct.
		c.gates = gates
	}
}

// NewRunLoop builds a RunLoop. The Registry (owns the per-run
// inboxes the loop drains) and the Coordinator (the ONE
// pause/resume primitive PAUSE / RESUME / APPROVE / REJECT converge on)
// are mandatory; a nil either fails loud with ErrRunLoopMisconfigured.
// Everything else is optional (see the WithXxx options).
//
// The returned RunLoop is immutable after construction and safe
// for concurrent use by N goroutines.
func NewRunLoop(reg *Registry, coord pauseresume.Coordinator, opts ...RunLoopOption) (*RunLoop, error) {
	if reg == nil {
		return nil, fmt.Errorf("%w: Registry is nil", ErrRunLoopMisconfigured)
	}
	if coord == nil {
		return nil, fmt.Errorf("%w: Coordinator is nil", ErrRunLoopMisconfigured)
	}
	cfg := runLoopConfig{
		clock:                systemClock{},
		logger:               slog.Default(),
		maxControlHistory:    MaxControlHistory,
		pauseRecheckInterval: pauseStatusRecheckInterval,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &RunLoop{
		registry: reg,
		coord:    coord,
		applier: &applier{
			coord:          coord,
			taskRegistry:   cfg.taskRegistry,
			hardCancelHook: cfg.hardCancelHook,
			gates:          cfg.gates,
		},
		history:              newControlHistory(cfg.maxControlHistory),
		bus:                  cfg.bus,
		clock:                cfg.clock,
		logger:               cfg.logger,
		pauseRecheckInterval: cfg.pauseRecheckInterval,
	}, nil
}

// DefaultMaxSteps is the planner-step cap RunLoop.Run applies when
// RunSpec.MaxSteps is ≤ 0. A run that has not reached a terminal Finish
// after this many steps terminates loud with ErrMaxStepsExceeded — an
// unbounded planner loop is a misconfiguration, never a silent spin.
const DefaultMaxSteps = 64

// DefaultTrancheSteps is the configured planner default used when the
// operator leaves planner.max_steps at zero. Zero selects a continuable
// tranche; it never selects the legacy terminal-only loop.
const DefaultTrancheSteps = 12

// EffectiveTrancheSteps resolves the shared planner.max_steps setting into
// the runtime tranche authority.
func EffectiveTrancheSteps(configured int) int {
	if configured > 0 {
		return configured
	}
	return DefaultTrancheSteps
}

// DefaultMaxConsecutiveInvalidDecisions bounds native-path structural
// repair: how many CONSECUTIVE planner steps may return a repairable
// invalid-decision error (a [planner.ErrInvalidDecision] — the planner
// consumed the LLM response but could not project it into an actionable
// Decision: malformed tool-call args JSON, a retain-turn spawn riding a
// multi-call batch, a terminal/blocking control co-occurring with other
// calls) before the run terminates loud. Each such rejection is fed back
// to the planner as a step observation so the next step re-plans; a
// persistently-malformed model that never recovers is stopped after this
// many consecutive rejections rather than looping to the MaxSteps cap
// (fail-loudly per §13). Any valid decision resets the counter. The
// value mirrors the schema-repair loop's consecutive-arg-failure
// storm-guard so the two failure classes bound identically.
const DefaultMaxConsecutiveInvalidDecisions = 2

// ToolExecutor is the runtime-side dispatch surface the RunLoop calls
// when the planner returns a non-Finish, non-RequestPause decision
// (CallTool, CallParallel, SpawnTask, AwaitTask). The executor:
//
//   - Looks up the tool descriptor by name.
//   - Invokes it under the run's identity-scoped ctx.
//   - Returns a planner-readable observation (the runtime appends it
//     onto trajectory.Step.Observation for the planner's next step).
//
// Harbor introduces this seam so the dev binary can wire
// a real `tools.ToolCatalog`-backed executor; previously the runloop's
// `default:` case dropped every CallTool on the floor (the
// punted scope), which made multi-step ReAct structurally broken
// against real LLMs because the planner saw the same trajectory on
// every step.
//
// An executor that does not support a given decision shape returns
// ErrDecisionShapeUnsupported with a message naming the unsupported
// shape — the runloop surfaces this as the step's observation so the
// planner can choose a different path (repair, finish, alternative tool).
type ToolExecutor interface {
	// ExecuteDecision dispatches `decision` and returns BOTH the raw
	// observation (preserved for inspect-runs / audit) AND the
	// projection the next prompt sees (`llmObservation`, the
	// heavy-content-discipline projection: a small summary +
	// ArtifactRef when the raw result is over the heavy threshold,
	// or just == raw when the result is small enough to inline).
	//
	// The runloop appends a trajectory.Step{Action: decision,
	// Observation: raw, LLMObservation: projection} so the planner's
	// renderer sees only the projection.
	//
	// `rc` is the per-step RunContext (identity, ToolContext, etc.).
	// ctx is the per-step ctx; the executor MUST honour cancellation.
	ExecuteDecision(ctx context.Context, rc planner.RunContext, decision planner.Decision) (observation, llmObservation any, err error)
}

// ErrDecisionShapeUnsupported — returned by ToolExecutor implementations
// for decision shapes the executor does not yet dispatch (e.g. the
// dev binary's V1.1 executor handles CallTool only; CallParallel /
// SpawnTask / AwaitTask need their own dispatcher layers). The runloop
// records the error as the step's observation so the planner sees
// "this didn't run" and can re-plan.
var ErrDecisionShapeUnsupported = errors.New("steering: ToolExecutor does not support this decision shape")

// RunSpec is the per-run input to RunLoop.Run. ALL run-specific state
// lives here + ctx — never on the RunLoop struct.
type RunSpec struct {
	// Planner is the swappable reasoning policy the loop drives. Nil
	// fails loud with ErrNoPlanner.
	Planner planner.Planner
	// Base is the run's RunContext template. RunLoop refreshes the
	// per-step fields (Control, Goal) on a copy each step; the planner
	// receives a fresh RunContext per Next call (contract).
	// Base.Quadruple is the run's identity — its triple is validated
	// identity-mandatory before the loop starts.
	Base planner.RunContext
	// TaskID is the run's task. Optional — when set, a PRIORITIZE
	// control event targets it; when empty, a PRIORITIZE fails loud.
	TaskID tasks.TaskID
	// MaxSteps caps the planner-step count. ≤ 0 ⇒ DefaultMaxSteps.
	MaxSteps int

	// TrancheSteps grants the run a continuable step tranche: when
	// > 0, the loop parks the run (a typed constraints_conflict pause
	// carrying the TrancheExceededPayload) once a tranche of planner
	// steps is consumed without a terminal Finish, instead of
	// terminating. An authorised RESUME grants a fresh configured
	// tranche — the tranche counter resets, the CUMULATIVE trajectory
	// is untouched — so long-running work continues across repeated
	// cycles as ONE run. ≤ 0 (the default) disables tranche pausing
	// and the loop is byte-identical to the legacy terminal behaviour
	// (ErrMaxStepsExceeded at MaxSteps is the absolute breaker). In
	// tranche mode MaxSteps is NOT applied: the tranche is the sole
	// continuation bound, so a run has no total step cap unless its
	// run limits (duration or tokens) bound it.
	//
	// The park is a first-class pause through the ONE Coordinator: the
	// same REJECT / timeout / CANCEL terminal behaviours apply
	// unchanged, wrong / stale / duplicate resumes fail closed, and a
	// checkpoint-store-backed Coordinator persists the cumulative
	// trajectory for inspection. A trajectory checkpoint is not an exact
	// planner/run-loop redrive, so a fresh process rejects resume with the
	// typed pauseresume.ErrRestartUnavailable rather than creating a new task.
	//
	// Parked iterations count as loop iterations exactly like a
	// planner-emitted RequestPause (one iteration per park boundary).
	// MaxSteps does not bound the cycles; each further tranche needs an
	// authorised resume, and the run's limits still apply when set.
	TrancheSteps int

	// MaxConsecutiveInvalidDecisions bounds native-path structural
	// repair: the number of CONSECUTIVE planner steps that may return a
	// repairable [planner.ErrInvalidDecision] (fed back as a step
	// observation for the planner to re-plan) before the run terminates
	// loud. ≤ 0 ⇒ DefaultMaxConsecutiveInvalidDecisions. Any valid
	// decision resets the counter.
	MaxConsecutiveInvalidDecisions int

	// ToolExecutor dispatches the planner's non-Finish, non-RequestPause
	// decisions (CallTool, CallParallel, SpawnTask, AwaitTask).
	// When nil, the runloop's default case logs and
	// appends an empty-observation step (the behaviour) so
	// existing pause/steering tests still drive deterministic finishes.
	// In production the dev binary wires a real executor backed by the
	// tool catalog so the planner's CallTool decisions actually run.
	ToolExecutor ToolExecutor

	// DispatchCheckpoint is required in retained-context mode and nil otherwise.
	// It persists intent before a dispatch and settlement before dependent work.
	DispatchCheckpoint DispatchCheckpoint

	// Compression maintains a summary of older exchanges plus a recent tail.
	// Request-aware planners derive a zero TokenBudget from model capacity;
	// standalone planners use a positive step-boundary target. Checkpoint
	// publication shares TrajectoryMu with inspection, but generation does not
	// hold that mutex. A maintenance failure keeps the previous checkpoint and
	// the run continues; cancellation and missing identity stay terminal.
	Compression *planner.CompressionRunner

	// Limits bounds this run's active duration and cumulative model tokens.
	// The zero value means no limit. On reaching a limit the run asks the
	// planner for one bounded final answer without tools and completes with
	// FinishLimitReached; it never fails because of a limit.
	Limits planner.RunLimits

	// CompactBeforeFirstDecision applies the same compactor to an admitted
	// session whose detailed-history storage window is full, even when its
	// assembled request is below the ordinary token target. It does not alter
	// the model's output allowance or any subsequent decision's input target.
	CompactBeforeFirstDecision bool

	// OnToolDispatched is the optional per-run hook the runloop invokes
	// after the ToolExecutor returns WITHOUT ERROR. The dev binary
	// wires it to loop `count` calls of
	// `taskReg.IncrementToolCount(ctx, taskID)` so the Console Tasks
	// page's tool_count reflects the per-task count of SUCCESSFUL tool
	// dispatches, using the same per-decision counting rule as
	// `planner.DecisionInvocationCount`. Note the deliberate failure-axis
	// difference from `planner.AnswerEnvelope.ToolCallsSeen`: tool_count
	// counts successful dispatches only (this hook is skipped on an
	// executor error), while ToolCallsSeen counts ATTEMPTED invocations
	// recorded on the trajectory — a failed dispatch still appends its
	// step, so the envelope counts it. A nil hook is the legacy / test
	// path (no counter wired); a hook that errors fails the run loud —
	// silent degradation of an observability counter is forbidden per
	// §13 (the counter is an integrity surface, not a best-effort log
	// line).
	//
	// count is the decision's tool-invocation count
	// (planner.DecisionInvocationCount): 1 for a successfully-dispatched
	// CallTool, len(Branches) for a CallParallel. The runloop only calls
	// the hook when count > 0 — a SpawnTask / AwaitTask dispatch never
	// invokes it, because spawning or joining a task is not a tool
	// invocation. A dispatch the executor reports as failed (the
	// executor's own error path) also does NOT invoke the hook; the
	// planner's repair / re-plan flow records the failure on the
	// trajectory and the counter stays put.
	OnToolDispatched func(ctx context.Context, count int) error

	// CompletionHook, when set, is the operator-configured run-completion
	// hook: at Run's terminal boundary the runloop fires it exactly once —
	// for every terminal outcome except accepted hard Stop, never
	// mid-run and never on pause —
	// dispatching the run's RunCompletionPayload transcript to the named
	// catalog tool through ToolExecutor. The outcome rides in the payload.
	// The hook runs AFTER the run's (fin, err) are settled and can NEVER
	// alter them: a dispatch failure emits run.hook_failed + a Warn log and
	// nothing else. A nil CompletionHook is byte-identical to the pre-hook
	// behaviour. See completion.go for the payload contract + the detached
	// cancellation bridge.
	CompletionHook *CompletionHookSpec

	// Naming, when set, is the per-run session auto-naming configuration: at
	// Run's terminal boundary the runloop fires the auto-naming trigger once
	// (a sibling of the completion hook) — records the completed turn and,
	// when a title is due, makes ONE bounded Complete call over a transcript
	// digest and writes the result through the registry's manual-safe auto
	// path. The trigger runs AFTER (fin, err) settle and can NEVER alter them;
	// a failure emits session.naming_failed + a Warn and nothing else. A nil
	// Naming is byte-identical to the naming-off behaviour (no counters, no
	// LLM calls, no events). See naming.go.
	Naming *NamingSpec

	// TrajectoryMu, when set, guards the per-step `Trajectory.Steps` append
	// so an OUT-OF-BAND Protocol reader — the serve Enricher projecting the
	// reasoning trace on a `tasks.get` of an IN-FLIGHT run — can snapshot the
	// steps without racing this loop's append. The Trajectory type delegates
	// concurrency to the Runtime by contract (it is otherwise appended
	// lock-free on the single run goroutine); this is that serialization
	// primitive. Nil = no external reader wired, and the append stays
	// lock-free (unchanged behaviour). The serve RunLoopDriver sets it and
	// shares the SAME `*sync.RWMutex` with its trajectory-snapshot path.
	TrajectoryMu *sync.RWMutex
}

// Run drives the planner to a terminal planner.Finish decision. It Opens
// the run's Inbox on the Registry, drives the drain-apply-project-Next
// loop, and Retires the Inbox on exit — ALWAYS, even on error (a leaked
// inbox would orphan a run's steering surface).
//
// Run fails closed:
//
//   - ErrNoPlanner — spec.Planner is nil.
//   - ErrIdentityRequired — spec.Base.Quadruple is an incomplete
//     quadruple (the per-run isolation gate, CLAUDE.md §6).
//   - ErrInboxExists — an Inbox is already open for this run quadruple.
//   - ErrMaxStepsExceeded — the planner did not reach a terminal Finish
//     within spec.MaxSteps steps.
//   - any wrapped planner / Coordinator / TaskRegistry error from a
//     step's Next call or a control event's side effect.
//
// On success Run returns the terminal planner.Finish the planner emitted.
//
// Named returns (fin, err) are load-bearing: the deferred run-completion
// hook fire reads them AFTER they are settled at any terminal exit, so the
// hook covers terminal outcomes uniformly without a fire at each return site.
// Accepted hard Stop skips external hook/naming dispatch.
func (rl *RunLoop) Run(ctx context.Context, spec RunSpec) (fin planner.Finish, err error) {
	ctx = telemetry.EnsureTurnTiming(ctx, rl.logger, time.Now())
	if spec.Planner == nil {
		return planner.Finish{}, ErrNoPlanner
	}
	q := spec.Base.Quadruple
	if err := validateQuadruple(q); err != nil {
		return planner.Finish{}, err
	}
	if spec.DispatchCheckpoint != nil && spec.Base.Trajectory == nil {
		return planner.Finish{}, fmt.Errorf("%w: dispatch checkpoints require a trajectory", ErrRunLoopMisconfigured)
	}
	if spec.TrancheSteps > 0 {
		if _, ok := rl.coord.(pauseresume.TrancheCanceller); !ok {
			return planner.Finish{}, fmt.Errorf("%w: step-tranche pauses require a live cancellation capability", pauseresume.ErrTrancheCancellerRequired)
		}
	}

	if err := spec.Limits.Validate(); err != nil {
		return planner.Finish{}, fmt.Errorf("%w: %w", ErrRunLoopMisconfigured, err)
	}
	spec.Base.Budget.RunLimits = spec.Limits
	// Every model call made under this run, including context maintenance,
	// accumulates into one per-run usage total for the token limit.
	ctx, runUsage := llm.WithRunUsage(ctx)
	ctx, cancelExecution := context.WithCancel(ctx)
	defer cancelExecution()
	inbox, err := rl.registry.open(q, cancelExecution)
	if err != nil {
		return planner.Finish{}, fmt.Errorf("steering: opening run inbox: %w", err)
	}
	// Retire ALWAYS — a leaked inbox orphans the run's steering surface.
	// The per-session control-history ring is intentionally NOT forgotten
	// here: run-end is the wrong signal (a session hosts multiple runs).
	// Wiring controlHistory.forget to a real session-end signal is
	// tracked in issue #79; each ring is capped so the per-session entry
	// is bounded, only the session-keyed map grows. Accepted V1 limit.
	defer func() {
		_ = rl.registry.Retire(q) //nolint:errcheck // best-effort cleanup on run-end; a Retire error must not mask the run result
	}()

	maxSteps := spec.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}

	maxConsecutiveInvalid := spec.MaxConsecutiveInvalidDecisions
	if maxConsecutiveInvalid <= 0 {
		maxConsecutiveInvalid = DefaultMaxConsecutiveInvalidDecisions
	}
	_, requestAware := spec.Planner.(planner.RequestContextPlanner)
	compactionEnabled := spec.Compression != nil && (spec.Base.Budget.TokenBudget > 0 || requestAware || spec.CompactBeforeFirstDecision)
	if compactionEnabled && spec.Base.Trajectory != nil {
		if spec.TrajectoryMu != nil {
			spec.TrajectoryMu.Lock()
		}
		if spec.Base.Trajectory.UnseenFrom == nil {
			unseen := 0
			spec.Base.Trajectory.UnseenFrom = &unseen
		}
		if spec.TrajectoryMu != nil {
			spec.TrajectoryMu.Unlock()
		}
	}
	if spec.TrancheSteps > 0 && spec.Base.Trajectory != nil {
		if spec.TrajectoryMu != nil {
			spec.TrajectoryMu.Lock()
		}
		spec.Base.Trajectory.TrancheBaseline = len(spec.Base.Trajectory.Steps)
		if spec.TrajectoryMu != nil {
			spec.TrajectoryMu.Unlock()
		}
	}
	// consecutiveInvalid tracks native-path structural repair across steps:
	// it climbs on each repairable planner rejection fed back as an
	// observation and resets on any valid decision. Stack-local per-run
	// state (the concurrent-reuse contract — never on the RunLoop artifact).
	consecutiveInvalid := 0

	// runCtx carries the run's identity quadruple so Coordinator.Resume
	// (called from applyEvent) and Coordinator.Request (called below)
	// see the run's triple + run on their identity.From(ctx) pathway.
	runBaseCtx := ctxWithIdentity(ctx, q)
	runCtx := runBaseCtx

	// Per-run run-completion-hook state — all stack-local (the
	// concurrent-reuse contract: per-run state on the run goroutine, never on
	// the compiled artifact): the ordered steering-entry
	// accumulator, the run's start instant, and the initial goal captured
	// BEFORE the loop mutates spec.Base. The deferred fire below reads the
	// settled (fin, err) named returns at every terminal exit — the single
	// seam covering all terminal outcomes. Registered AFTER runCtx/identity
	// are established so a hook never fires for a pre-run misconfiguration
	// (nil planner, incomplete identity, inbox-open failure) — those are
	// not terminal outcomes of an actual run.
	var steeringEntries []steeringEntry
	initialGoal := spec.Base.Goal
	runStartedAt := rl.clock.Now()
	limitState := &runLimitState{limits: spec.Limits, startedAt: runStartedAt}
	var maintenance maintenanceState

	// outstandingToken is the run's current pause Token, "" when the run
	// is not paused. It is per-run loop state — it lives on this
	// goroutine's stack, never on the RunLoop struct.
	var outstandingToken pauseresume.Token

	// trancheUsed counts planner steps consumed in the CURRENT step
	// tranche (RunSpec.TrancheSteps > 0 only). It is per-run loop state
	// on this goroutine's stack: the step-tranche counter is
	// authoritative per run, never a compiled-artifact field. An
	// authorised RESUME of a tranche pause resets it (a fresh tranche);
	// a planner-emitted RequestPause resume does NOT — the tranche
	// continues where it was interrupted.
	trancheUsed := 0
	// outstandingTranche is true while the outstanding pause is a
	// step-tranche park (as opposed to a planner-emitted RequestPause).
	// It lets the resume path reset ONLY the tranche counter — the
	// "resets only tranche counter" contract — and leave a
	// mid-tranche planner pause's budget intact.
	outstandingTranche := false
	// One terminal boundary arbitrates cancellation versus completion, then
	// seals accepted chunks before external completion hooks and naming. The
	// hook still precedes naming (TestRun_TerminalOrdering_HookFiresBeforeNaming).
	// Hard Stop skips both sources of new external work, but uses a separate
	// bounded context for its own bookkeeping. Cleanup owns and cancels that
	// context within this closure; execution cancellation cannot cancel it.
	defer func() {
		ev := inbox.finishExecution()
		terminalCtx := runCtx
		if ev != nil {
			var cancelCleanup context.CancelFunc
			terminalCtx, cancelCleanup = context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
			defer cancelCleanup()
			fin = planner.Finish{Reason: planner.FinishCancelled}
			err = errors.Join(err, context.Canceled)
			cleanupErr := rl.applier.hardCancel(terminalCtx, q.RunID)
			if outstandingTranche && outstandingToken != "" {
				cleanupErr = errors.Join(cleanupErr, pauseresume.CancelTranche(terminalCtx, rl.coord, outstandingToken))
			}
			rl.emitLifecycle(terminalCtx, q, ev.Type, EventTypeControlReceived, "")
			rl.history.record(q.SessionID, AppliedControl{Type: ev.Type, RunID: q.RunID, AppliedAt: rl.clock.Now(), Err: cleanupErr})
			rl.emitLifecycle(terminalCtx, q, ev.Type, EventTypeControlApplied, classifyApplyErr(cleanupErr))
			err = errors.Join(err, cleanupErr)
		}
		// Seal failures cannot turn accepted, non-durable chunks into success.
		if spec.Base.SealCompletionChunks != nil {
			if sealErr := spec.Base.SealCompletionChunks(terminalCtx); sealErr != nil {
				if ev == nil {
					fin = planner.Finish{}
				}
				err = errors.Join(err, fmt.Errorf("steering: seal completion chunks at terminal boundary: %w", sealErr))
			}
		}
		if ev != nil {
			return
		}
		if spec.CompletionHook != nil && spec.CompletionHook.Tool != "" {
			rl.fireCompletionHook(terminalCtx, spec, q, fin, err, steeringEntries, initialGoal, runStartedAt)
		}
		if spec.Naming != nil && spec.Naming.Titler != nil {
			rl.fireNaming(terminalCtx, spec, q, steeringEntries, initialGoal, fin)
		}
	}()

	// carryEvents holds control events drained mid-step (while a
	// decision execution was in flight) that were NOT
	// approval-bridge-eligible. They keep their step-boundary
	// semantics: the next boundary merges them ahead of the fresh
	// drain (FIFO preserved — they arrived first) and applies them
	// exactly once. Per-run loop state on this goroutine's stack,
	// never on the RunLoop struct.
	var carryEvents []ControlEvent

	// A configured tranche is the sole authority for bounded continuation.
	// Do not retain a second outer cap: it would terminalize a run at N
	// before the tranche pause can be observed and resumed.
	step := 0
	for {
		step++
		if err := ctx.Err(); err != nil {
			return planner.Finish{}, fmt.Errorf("steering: run cancelled at step boundary: %w", err)
		}
		if spec.TrancheSteps <= 0 && step > maxSteps {
			return planner.Finish{}, fmt.Errorf("%w: %d steps", ErrMaxStepsExceeded, maxSteps)
		}

		// While a pause is outstanding the planner must NOT be
		// re-entered (it would just re-emit RequestPause). Block —
		// without busy-spinning — until a steering control event
		// arrives (a RESUME / APPROVE / REJECT, or any other control)
		// OR the pause is reaped out-of-band by the max-park sweeper
		// (— a `pause.resumed` with the typed
		// `timeout` Decision). The next drain applies a control;
		// a timeout is TERMINAL: the run finishes with
		// Finish{ConstraintsConflict} (a deadline the human missed is
		// a constraint the planner cannot resolve — the REJECT
		// posture), never a silent unpark-and-continue. The wait
		// honours ctx so a cancelled run unblocks loud.
		if outstandingToken != "" {
			pausedAt := rl.clock.Now()
			timedOut, werr := rl.awaitResumeSignal(ctx, runCtx, inbox, q, outstandingToken)
			// Time spent waiting on a pause is not active run time.
			limitState.paused += max(rl.clock.Now().Sub(pausedAt), 0)
			if werr != nil {
				return planner.Finish{}, fmt.Errorf("steering: waiting for resume control on a paused run: %w", werr)
			}
			if timedOut {
				return timeoutFinish(q, outstandingToken), nil
			}
		}

		// --- DRAIN: the step boundary. The full applyEvent treatment
		// happens here for every control type. (carve-out: while
		// a decision execution is in flight, dispatchDecision keeps
		// draining and consumes approval-bridge-eligible APPROVE /
		// REJECT controls mid-step; everything else it drained rides
		// in carryEvents and is applied at THIS boundary, exactly
		// once.) ---
		drained, generation, derr := inbox.drainWithGeneration()
		if derr != nil {
			return planner.Finish{}, fmt.Errorf("steering: draining run inbox: %w", derr)
		}
		if len(carryEvents) > 0 {
			drained = append(carryEvents, drained...)
			carryEvents = nil
		}

		// --- APPLY: each drained control event's side effect. ---
		sc := &stepControl{}
		var controlTurnStartedAt time.Time
		for _, ev := range drained {
			if ev.Type == ControlCancel {
				sc.cancellationBatch = true
				break
			}
		}
		for _, ev := range drained {
			if ev.Type == ControlCancel && boolFromPayload(ev.Payload, "hard") {
				// Already interrupted at admission; the terminal arbiter records
				// this control once, after joining execution and before sealing.
				continue
			}
			rl.emitLifecycle(runCtx, q, ev.Type, EventTypeControlReceived, "")
			applyErr := rl.applier.applyEvent(runCtx, sc, ev, outstandingToken)
			if applyErr == nil && ev.Type == ControlUserMessage {
				if message, ok := stringFromPayload(ev.Payload, "message"); ok && message != "" {
					spec.Base.PendingToolCalls = nil
				}
			}
			if applyErr == nil && (spec.DispatchCheckpoint != nil || ev.Type == ControlUserMessage) {
				// Even with cross-run memory disabled, an accepted correction
				// belongs to this run's trajectory and must survive later steps.
				if spec.Base.Trajectory == nil {
					spec.Base.Trajectory = &planner.Trajectory{}
				}
				applyErr = checkpointSteeringContext(runCtx, spec, ev)
			}
			rl.history.record(q.SessionID, AppliedControl{
				Type:      ev.Type,
				RunID:     q.RunID,
				AppliedAt: rl.clock.Now(),
				Err:       applyErr,
			})
			rl.emitLifecycle(runCtx, q, ev.Type, EventTypeControlApplied, classifyApplyErr(applyErr))
			// Capture an applied steering USER_MESSAGE / REDIRECT for the
			// run-completion transcript (only when a hook is configured —
			// otherwise this is dead work). The steering text is not durably
			// recorded anywhere else: apply.go consumes it per step and the
			// applied-control history drops payloads. The captured trajectory
			// index is the position the entry PRECEDES (drain happens before
			// the step's Planner.Next appends), so the transcript assembler
			// interleaves it just ahead of that step. Captured exactly once
			// per drained event (drained events apply exactly once, even on
			// the paused-accumulation path). Stack-local — concurrent-reuse clean.
			if applyErr == nil && (steeringCaptureWanted(spec)) {
				if se, ok := captureSteeringEntry(ev, trajStepLen(spec.Base.Trajectory)); ok {
					steeringEntries = append(steeringEntries, se)
				}
			}
			if applyErr != nil {
				var cancelledCleanup *pauseresume.TrancheCancellationError
				if errors.As(applyErr, &cancelledCleanup) {
					rl.logger.WarnContext(runCtx, "steering: tranche cancellation cleanup pending after terminal cancellation",
						slog.String("tenant_id", q.TenantID),
						slog.String("user_id", q.UserID),
						slog.String("session_id", q.SessionID),
						slog.String("run_id", q.RunID),
						slog.String("pause_token", string(outstandingToken)),
						slog.Any("error", applyErr))
					return planner.Finish{Reason: planner.FinishCancelled, Metadata: map[string]any{
						"run_id": q.RunID, "steering_reason": "cancel_while_paused",
					}}, nil
				}
				// Race carve-out: a legitimate
				// RESUME / APPROVE / REJECT control can lose the race
				// against the max-park sweeper — the sweeper's
				// DecisionTimeout Resume lands first and the control's
				// own Coordinator.Resume surfaces ErrAlreadyResumed.
				// The pause resolved exactly once (the documented
				// loser contract); the run's honest outcome is the
				// timeout-terminal Finish, not an error.
				if errors.Is(applyErr, pauseresume.ErrAlreadyResumed) &&
					outstandingToken != "" && rl.pauseTimedOut(runCtx, outstandingToken) {
					return timeoutFinish(q, outstandingToken), nil
				}
				// A failed side effect is surfaced loud — never swallowed
				// (CLAUDE.md §5). The history + control.applied event
				// already recorded it; Run returns the wrapped error.
				return planner.Finish{}, applyErr
			}
			switch ev.Type {
			case ControlUserMessage, ControlRedirect, ControlInjectContext, ControlResume, ControlApprove:
				if controlTurnStartedAt.IsZero() || ev.EnqueuedAt.Before(controlTurnStartedAt) {
					controlTurnStartedAt = ev.EnqueuedAt
				}
			}
		}
		if !controlTurnStartedAt.IsZero() {
			// Reuse the stable run context so successive controls do not retain
			// all prior turn observations in a growing context parent chain.
			runCtx = telemetry.BeginTurnTiming(runBaseCtx, rl.logger, controlTurnStartedAt)
		}

		if err := ctx.Err(); err != nil {
			return planner.Finish{}, err
		}

		// A PRIORITIZE reaches the TaskRegistry once the run's TaskID is
		// in scope (the RunSpec carries it).
		if sc.prioritizeSet {
			if err := rl.applier.prioritize(runCtx, spec.TaskID, sc.prioritizeVal); err != nil {
				return planner.Finish{}, err
			}
		}

		// Cancellation wins the whole drained batch, including when RESUME,
		// APPROVE, or REJECT appeared first. Keep an outstanding tranche
		// token live until the cancellation cleanup below consumes it.
		if sc.cancellationBatch && sc.signals.Cancelled && outstandingToken == "" {
			return planner.Finish{
				Reason: planner.FinishCancelled,
				Metadata: map[string]any{
					"run_id":          q.RunID,
					"steering_reason": "cancel_in_control_batch",
				},
			}, nil
		}
		// A REJECT that advanced a pause terminates the run: a rejected
		// HITL gate is a constraint conflict the planner cannot resolve.
		// The Coordinator.Resume already happened in applyEvent.
		if sc.resumeRequested && sc.resumeKind == ControlReject && !sc.cancellationBatch {
			return planner.Finish{
				Reason: planner.FinishConstraintsConflict,
				Metadata: map[string]any{
					"run_id":          q.RunID,
					"rejected_by":     "steering",
					"steering_reason": "control_reject",
				},
			}, nil
		}
		// A RESUME / APPROVE that advanced a pause clears the outstanding
		// Token; the loop falls through to Planner.Next and the planner
		// re-enters. When the advanced pause was a step-tranche park,
		// the authorised resume grants a FRESH configured tranche: the
		// tranche counter resets and the cumulative trajectory is
		// untouched ("resets only tranche counter").
		if sc.resumeRequested && (sc.resumeKind == ControlResume || sc.resumeKind == ControlApprove) && !sc.cancellationBatch {
			if outstandingTranche {
				trancheUsed = 0
				if spec.Base.Trajectory != nil {
					if spec.TrajectoryMu != nil {
						spec.TrajectoryMu.Lock()
					}
					spec.Base.Trajectory.TrancheBaseline = len(spec.Base.Trajectory.Steps)
					if spec.TrajectoryMu != nil {
						spec.TrajectoryMu.Unlock()
					}
				}
			}
			outstandingTranche = false
			outstandingToken = ""
		}

		// If a pause is STILL outstanding after the drain (the drained
		// events were INJECT_CONTEXT / REDIRECT / USER_MESSAGE / etc. —
		// no RESUME / APPROVE / REJECT), the planner must NOT be
		// re-entered: it would just re-emit RequestPause. Loop back to
		// WaitForEvent. The non-resume controls were still applied —
		// their side effects (an injected context, a redirected goal)
		// accumulate onto the run's base RunContext and the next step
		// after the eventual resume sees them.
		//
		// EXCEPT a CANCEL: a CANCEL that arrives while a run is paused
		// terminates the run — there is no point waiting for a resume
		// that will never come. The pause record is left for the
		// Coordinator's own GC / restart logic; the run loop exits with
		// Finish{Cancelled}.
		if outstandingToken != "" {
			if sc.signals.Cancelled {
				if outstandingTranche {
					if cancelErr := pauseresume.CancelTranche(runCtx, rl.coord, outstandingToken); cancelErr != nil {
						var cleanupErr *pauseresume.TrancheCancellationError
						if !errors.As(cancelErr, &cleanupErr) {
							return planner.Finish{}, cancelErr
						}
						rl.logger.WarnContext(runCtx, "steering: tranche cancellation cleanup failed after terminal cancellation",
							slog.String("tenant_id", q.TenantID),
							slog.String("user_id", q.UserID),
							slog.String("session_id", q.SessionID),
							slog.String("run_id", q.RunID),
							slog.String("pause_token", string(outstandingToken)),
							slog.Any("error", cancelErr))
					}
				}
				return planner.Finish{
					Reason: planner.FinishCancelled,
					Metadata: map[string]any{
						"run_id":          q.RunID,
						"steering_reason": "cancel_while_paused",
					},
				}, nil
			}
			mergeAccumulatedSignals(&spec.Base, sc)
			continue
		}

		// --- PROJECT: the planner sees ONLY RunContext.Control. ---
		rc := spec.Base // value copy — the planner gets a fresh RunContext per step
		// Fold any carry-over signals (accumulated while a pause was
		// outstanding — see mergeAccumulatedSignals) into this step's
		// freshly-drained signals so nothing is lost across a pause.
		rc.Control = mergeSignals(spec.Base.Control, sc.signals)
		// The carry-over has now been handed to the planner — clear it
		// from the base so the NEXT step does not re-deliver it.
		spec.Base.Control = planner.ControlSignals{}
		// input artifacts attach to the FIRST
		// planner turn only. The current step's rc copy carries them
		// (set at run-loop wire-up time from `task.InputArtifactIDs`);
		// clear them from the base so subsequent steps see an empty
		// slice. Without this, every step's prompt would re-inline the
		// uploaded image bytes — pure waste plus a context blow-up.
		spec.Base.InputArtifacts = nil
		if sc.goal != "" {
			rc.Goal = sc.goal
			// Persist the redirected goal into the run's base so a later
			// step (after a non-REDIRECT drain) still sees it.
			spec.Base.Goal = sc.goal
		}

		// --- TRANCHÉ: the authoritative step-tranche counter. ---
		// When a configured tranche is consumed without a terminal
		// Finish, park the run — a continuable pause — instead of
		// re-entering the planner (no further activity, no terminal
		// failure). The pause is routed through the ONE Coordinator
		// with Reason=constraints_conflict and the typed
		// TrancheExceededPayload {cause, max_steps, steps_observed},
		// checkpointing the run's CUMULATIVE trajectory alongside.
		// The planner is NOT re-entered while parked (the loop blocks
		// in awaitResumeSignal on the next iteration), so the counter
		// never double-fires.
		//
		// Honoured-first controls: a CANCEL or an operator PAUSE
		// drained at this same boundary takes precedence — the run
		// terminates / the planner emits RequestPause — never a park
		// that defers an operator's explicit control.
		if spec.TrancheSteps > 0 && !sc.signals.Cancelled && !sc.pauseRequested && trancheUsed >= spec.TrancheSteps {
			// Preserve any accumulating controls drained at this
			// boundary (REDIRECT / INJECT_CONTEXT / USER_MESSAGE) onto
			// the run's base so they reach the planner after the
			// eventual resume — the same carry-over the paused path
			// uses (mergeAccumulatedSignals).
			mergeAccumulatedSignals(&spec.Base, sc)
			tok, terr := rl.requestTranchePause(runCtx, q, spec.TrancheSteps, trancheUsed, spec.Base.Trajectory)
			if terr != nil {
				return planner.Finish{}, terr
			}
			outstandingToken = tok
			outstandingTranche = true
			continue
		}

		// --- RUN LIMITS: checked at every step boundary. Once a limit is
		// reached the run asks for one bounded final answer without tools
		// (the planner sees Control.Finalize) and then completes. A pending
		// tool-call queue is abandoned rather than dispatched.
		if limitState.reached == "" && !sc.signals.Cancelled {
			if limit := limitState.limits.Reached(limitState.active(rl.clock.Now()), runUsage.Total()); limit != "" {
				limitState.reached = limit
				limitState.reachedAt = limitState.active(rl.clock.Now())
				limitState.tokensAtHit = runUsage.Total()
				rl.emitRunLimitReached(runCtx, q, limitState, trajStepLen(spec.Base.Trajectory))
			}
		}
		if limitState.reached != "" {
			spec.Base.PendingToolCalls = nil
			rc.PendingToolCalls = nil
			rc.Control.Finalize = &planner.FinalizeRequest{
				Limit:           limitState.reached,
				Instructions:    fmt.Sprintf(limitFinalInstructions, limitName(limitState.reached), describeLimit(limitState.reached, limitState.limits)),
				MaxOutputTokens: limitFinalOutputTokens,
			}
		}

		// item 8: per-step closure that captures the planner's
		// reasoning trace via the RunContext.OnReasoning side-channel.
		// The runloop reads stepReasoning after Planner.Next returns and
		// copies it into the appended trajectory.Step. The closure is
		// scoped to THIS step (one captured variable per iteration); a
		// new closure is installed each step so a stale read from a
		// prior step never reaches the next append. The capture lives
		// on this goroutine's stack — the concurrent-reuse contract holds (no planner-side
		// mutable state).
		var stepReasoning string
		rc.OnReasoning = func(s string) { stepReasoning = s }

		// Capture the assistant's preamble prose (the model's
		// natural-language `content` field on the response, emitted
		// alongside any `tool_calls`) so the prompt builder can replay
		// it on the next turn's assistant message and the model
		// retains its narrative thread. Same closure shape as
		// OnReasoning: per-run stack-local, nil-safe.
		var stepAssistantContent string
		rc.OnAssistantContent = func(s string) { stepAssistantContent = s }

		// (AC-19 + AC-19a) — wire the per-run
		// native-tool-calling queue callback. The planner receives rc
		// by VALUE, so any mutations the projector makes to
		// `rc.PendingToolCalls` inside Next die with the planner's
		// stack frame. The callback bridges the boundary the same way
		// `rc.OnReasoning` does: a function pointer set on the
		// runloop's local rc, captured by the planner's closure when
		// Next returns. The runloop reads `stepPending` after Next
		// returns and writes it into `spec.Base` so the next
		// iteration's value-copy carries the queue forward.
		//
		// `rc.DiscoveredTools` does NOT need this bridge — the
		// projector re-derives it from the trajectory pointer each
		// step (mergeDiscovered walks `*Trajectory` which the runloop
		// appends to). Keeping this callback narrow to
		// PendingToolCalls preserves rc-as-read-only for every field
		// that has another persistence channel.
		var stepPending []planner.ToolCallDeferred
		rc.OnPendingToolCalls = func(pending []planner.ToolCallDeferred) {
			stepPending = pending
		}

		// Request-aware planners compact only after their complete request is
		// assembled and its route/profile is resolved. Non-LLM planners keep
		// the standalone compaction contract at the step boundary.
		preparation := llm.ContextPreparation{
			InputTarget: rc.Budget.TokenBudget,
			History:     func() *llm.ContextHistory { return contextHistory(spec, rc) },
		}
		storagePressure := spec.CompactBeforeFirstDecision
		if storagePressure {
			if spec.Compression == nil {
				return planner.Finish{}, fmt.Errorf("steering: session history capacity requires a compactor")
			}
			preparation.InputTarget = 1
		}
		attemptCtx, cancelAttempt := context.WithCancel(runCtx)
		if !inbox.beginAttempt(generation, cancelAttempt) {
			cancelAttempt()
			carryInterruptedAttempt(&spec.Base, rc)
			continue
		}
		if onChunk := rc.OnChunk; onChunk != nil {
			rc.OnChunk = func(delta string, done bool, kind planner.ChunkKind) {
				if runCtx.Err() == nil && inbox.acceptsOutput(generation) {
					onChunk(delta, done, kind)
				}
			}
		}
		plannerCtx := llm.WithAttemptStep(attemptCtx, step)
		if compactionEnabled {
			if requestAware {
				preparation.Compact = func(ctx context.Context, inputTokens, target int) (bool, error) {
					return compressRequest(ctx, spec, rc, &maintenance, inputTokens, target)
				}
			} else if maintenance.failures < maxMaintenanceFailures {
				compactionRC := rc
				compactionRC.Budget.TokenBudget = preparation.InputTarget
				cerr := compressTrajectory(plannerCtx, spec, compactionRC)
				switch {
				case cerr == nil:
					maintenance.failures = 0
				case recoverableCompaction(plannerCtx, cerr):
					// The previous checkpoint is retained; the request edge
					// still enforces the hard input limit on the decision.
					// Repeated failures stop maintenance for this run.
					maintenance.failures++
					rl.logger.WarnContext(runCtx, "steering: trajectory maintenance failed; continuing with the previous checkpoint",
						slog.String("run_id", q.RunID), slog.Int("step", step))
				default:
					current := inbox.endAttempt(generation)
					cancelAttempt()
					if !current && runCtx.Err() == nil && onlyAttemptCancellation(cerr) {
						carryInterruptedAttempt(&spec.Base, rc)
						continue
					}
					return planner.Finish{}, fmt.Errorf("steering: trajectory compression at step %d: %w", step, cerr)
				}
			}
		}

		plannerCtx = llm.WithContextPreparation(plannerCtx, preparation)

		decision, nerr := spec.Planner.Next(plannerCtx, rc)
		currentAttempt := inbox.endAttempt(generation)
		cancelAttempt()
		if err := ctx.Err(); err != nil {
			return planner.Finish{}, err
		}
		if flush := rc.AfterPlannerStep; flush != nil {
			// Preserve already-accepted chunks with the live run context, not
			// the cancelled attempt. A required write failure remains terminal.
			if ferr := flush(runCtx); ferr != nil {
				return planner.Finish{}, fmt.Errorf("steering: persist completion chunks after planner step %d: %w", step, ferr)
			}
		}
		if !currentAttempt || !inbox.admitDecision(generation, false) {
			if nerr != nil && !onlyAttemptCancellation(nerr) {
				return planner.Finish{}, fmt.Errorf("steering: interrupted planner step %d: %w", step, nerr)
			}
			carryInterruptedAttempt(&spec.Base, rc)
			continue
		}
		spec.CompactBeforeFirstDecision = false
		if limitState.reached != "" {
			// The final answer at a limit is never a further action: any
			// non-answer or planner error becomes a deterministic partial
			// answer, and cancellation stays cancellation.
			if nerr != nil && !errors.Is(nerr, planner.ErrInvalidDecision) && runCtx.Err() != nil {
				return planner.Finish{}, fmt.Errorf("steering: planner step %d: %w", step, nerr)
			}
			if nerr != nil {
				rl.logger.WarnContext(runCtx, "steering: final answer at run limit failed; using a deterministic partial answer",
					slog.String("run_id", q.RunID))
				decision = nil
			}
			if !inbox.admitDecision(generation, true) {
				carryInterruptedAttempt(&spec.Base, rc)
				continue
			}
			return limitFinish(q, limitState, decision, spec.Base.Trajectory), nil
		}
		// A pending-call drain does not ask for another decision. Its results
		// remain protected until the complete pending group has been presented.
		if compactionEnabled && rc.Trajectory != nil && len(rc.PendingToolCalls) == 0 && (nerr == nil || errors.Is(nerr, planner.ErrInvalidDecision)) {
			if spec.TrajectoryMu != nil {
				spec.TrajectoryMu.Lock()
			}
			presented := len(rc.Trajectory.Steps)
			rc.Trajectory.UnseenFrom = &presented
			if spec.TrajectoryMu != nil {
				spec.TrajectoryMu.Unlock()
			}
		}
		if nerr != nil {
			// A native-path projector structural rejection — the planner
			// consumed the LLM response but could not project it into an
			// actionable Decision (malformed tool-call args JSON, a
			// retain-turn spawn riding a multi-call batch, a
			// terminal/blocking control co-occurring with other calls, an
			// out-of-enum spawn arg) — surfaces as a wrapped
			// planner.ErrInvalidDecision. This is the SAME semantic class as
			// a dispatch error (the default case below feeds a tool-execution
			// failure back as the step observation and re-plans): the model
			// produced something that cannot be actioned, so re-planning with
			// the failure visible is the right recovery, not aborting the run.
			// Feed it back as a repairable step observation and let the next
			// step re-plan, bounded by the consecutive-failure budget so a
			// persistently-malformed model still terminates loud (§13).
			//
			// Genuinely-fatal Next errors — ctx cancellation, missing
			// identity, an unserializable memory block, an LLM transport
			// error — do NOT wrap ErrInvalidDecision and stay fatal.
			if errors.Is(nerr, planner.ErrInvalidDecision) {
				consecutiveInvalid++
				if consecutiveInvalid >= maxConsecutiveInvalid {
					// Budget exhausted: a persistently-malformed model
					// terminates the run loudly (never an infinite re-plan
					// loop). Emit the fail-loudly observability surface, then
					// return the wrapped rejection.
					rl.emitNativeRepairExhausted(runCtx, q, consecutiveInvalid)
					return planner.Finish{}, fmt.Errorf(
						"steering: planner step %d: native tool-call repair budget exhausted after %d consecutive invalid decisions: %w",
						step, consecutiveInvalid, nerr)
				}
				// Record the rejection as a step observation so the planner's
				// next prompt build surfaces the exact violation (the react
				// prompt builder renders Step.Error as an "Observation
				// (error)" turn) and re-plans. Same trajectory-feedback
				// posture the dispatch-error path uses below.
				trancheUsed++
				rl.appendInvalidDecisionStep(spec, nerr)
				// Log the recovery WITHOUT the error text: a projector
				// malformed-args rejection embeds the raw tool-call args in
				// its message, and §5/§7 forbid logging raw tool arguments.
				// The full (redacted) violation reaches operators via the
				// trajectory observation and, on exhaustion, the returned
				// run error.
				slog.WarnContext(runCtx, "steering: repairable planner rejection fed back as observation",
					"step", step,
					"consecutive_invalid", consecutiveInvalid,
					"max_consecutive_invalid", maxConsecutiveInvalid,
				)
				continue
			}
			return planner.Finish{}, fmt.Errorf("steering: planner step %d: %w", step, nerr)
		}
		// A valid decision resets the native-path structural-repair budget.
		consecutiveInvalid = 0
		if decision == nil {
			// (nil, nil) is the silent-degradation shape §13 forbids.
			return planner.Finish{}, fmt.Errorf("steering: planner step %d returned a nil Decision (silent degradation forbidden — CLAUDE.md §13)", step)
		}
		// Write the post-step pending queue into spec.Base so the
		// next iteration's `rc := spec.Base` value-copy sees it.
		// stepPending is nil when the planner did not invoke the
		// callback (drain-only step, no projector run).
		if stepPending != nil {
			spec.Base.PendingToolCalls = stepPending
		}

		// --- EXECUTE the decision. ---
		switch d := decision.(type) {
		case planner.Finish:
			if !inbox.admitDecision(generation, true) {
				carryInterruptedAttempt(&spec.Base, rc)
				continue
			}
			return d, nil

		case planner.RequestPause:
			if !inbox.admitDecision(generation, false) {
				carryInterruptedAttempt(&spec.Base, rc)
				continue
			}
			// Every completed nonterminal decision consumes one tranche unit,
			// including control decisions. Tool invocation accounting is
			// separate and never drives this counter.
			trancheUsed++
			// Route the planner's RequestPause through the ONE
			// Coordinator (CLAUDE.md §7 rule 4). This is the §13
			// end-to-end consumer path: RequestPause -> Coordinator.Request
			// -> Token (+ durable checkpoint when a store is configured)
			// -> the loop blocks at this boundary -> an APPROVE / RESUME
			// control event arrives via the inbox -> the next
			// step's drain applies it -> Coordinator.Resume -> the
			// planner re-enters.
			tok, perr := rl.requestPause(runCtx, q, d, spec.Base.Trajectory)
			if perr != nil {
				return planner.Finish{}, perr
			}
			outstandingToken = tok
			// A planner-emitted RequestPause is NOT a step-tranche park:
			// its resume must not reset the tranche counter (the tranche
			// continues where it was interrupted).
			outstandingTranche = false
			// The loop continues: the next iteration drains the inbox
			// and, when a RESUME / APPROVE has arrived, applyEvent calls
			// Coordinator.Resume and outstandingToken is cleared. Until
			// then the loop simply re-drains — the planner is NOT
			// re-entered while a pause is outstanding (the planner would
			// just re-emit RequestPause).
			//
			// Re-emit guard: if the planner re-emits RequestPause while a
			// pause is already outstanding, do not Request a second
			// Token — the existing pause stands.

		default:
			// Every completed nonterminal decision consumes one tranche unit,
			// including task decisions and executor failures. Tool invocation
			// accounting is separate and never drives this counter.
			trancheUsed++
			// CallTool / CallParallel / SpawnTask / AwaitTask. Note:
			// dispatch via spec.ToolExecutor when present, then
			// append a trajectory.Step the planner sees on its next step.
			// Without the trajectory append the planner repeats the same
			// prompt forever (the failure mode the audit pinned in
			// production). Without the dispatch the operator gets a
			// "planner-only" loop that never actually does work. Both
			// are V1.1 blockers.
			//
			// When spec.ToolExecutor is nil (the dev / legacy
			// test path), the step still gets appended with a nil
			// Observation so the planner sees its decision did NOT
			// silently disappear (audit lesson: silent execution gaps
			// are §13-forbidden silent degradation).
			if spec.DispatchCheckpoint != nil && spec.ToolExecutor == nil {
				return planner.Finish{}, fmt.Errorf("%w: retained dispatch requires an executor", ErrRunLoopMisconfigured)
			}
			var observation, llmObservation any
			var execErr, dispatchBridgeErr error
			// failureStructured records whether the failed dispatch
			// carried a structured classified projection (bounded result,
			// planner class, typed MCP class, or terminal policy
			// projection) — the signal that the generic Step.Error stamp
			// must be suppressed so it cannot mask the richer
			// LLMObservation. Stack-local per-run state.
			failureStructured := false
			if spec.ToolExecutor != nil {
				if spec.DispatchCheckpoint != nil {
					intent := planner.Step{Action: decision, AssistantPreamble: stepAssistantContent}
					if persistErr := spec.DispatchCheckpoint.BeforeDispatch(runCtx, rc, intent); persistErr != nil {
						return planner.Finish{}, fmt.Errorf("steering: persist dispatch intent: %w", persistErr)
					}
				}
				// dispatch on a per-step goroutine and keep
				// draining the inbox while the execution is in flight,
				// routing ONLY approval-bridge-eligible APPROVE /
				// REJECT controls (the gate bridge) mid-step. A
				// synchronous dispatch here deadlocked approval-gated
				// tools: the gate's RunGuarded parked until
				// ResolveApproval, whose only production caller is
				// this loop's own drain. Every other control type
				// keeps its step-boundary semantics — dispatchDecision
				// returns them as `deferred` and the next boundary
				// applies them exactly once. The per-step goroutine is
				// joined before dispatchDecision returns; run-ctx
				// cancellation still aborts an in-flight gated
				// decision (the step ctx is a child of runCtx).
				out, deferred, bridgeErr := rl.dispatchDecision(runCtx, q, inbox, generation, spec.ToolExecutor, rc, decision)
				carryEvents = deferred
				// The joined executor may have returned a real receipt while the
				// control bridge failed. Preserve it before surfacing that failure;
				// the error still stops the run before another decision or action.
				dispatchBridgeErr = bridgeErr
				obs, llmObs := out.observation, out.llmObservation
				execErr = out.err
				if execErr != nil {
					// Fail-loud per CLAUDE.md §5 / §13: the executor's
					// own error path (catalog lookup failed, tool Invoke
					// returned an error, decision shape unsupported) is
					// surfaced as the step's observation so the planner
					// can re-plan. The runloop does NOT abort the run
					// on a single tool error — that's the planner's
					// call (it may repair, try another tool, or finish).
					//
					// The payload carries EVERY machine-readable fact
					// the error chain holds — the bounded "error" text,
					// the bounded "result" when the error carried one
					// (an MCP `IsError` lowers into exactly that), the
					// planner observation class, the typed MCP provider
					// class, and the terminal ToolPolicy projection
					// (class / attempts / budget) — so the next prompt
					// renders the classification as FIELDS instead of
					// burying them in an opaque message. This is the
					// preservation leg for classified MCP failures: a
					// failure's typed class + bounded actionable message
					// + retry outcome + bounded result must survive
					// dispatch → runloop → trajectory → next ReAct
					// prompt.
					failureStructured = failureIsClassified(obs, llmObs, execErr)
					observation = buildExecutorErrorPayload(execErr, obs)
					if llmObs != nil {
						llmObservation = buildExecutorErrorPayload(execErr, llmObs)
					} else {
						llmObservation = observation
					}
				} else {
					observation = obs
					llmObservation = llmObs
					// Notify the per-run dispatch hook on a successful
					// executor return, with the decision's true
					// tool-invocation count — 1 for CallTool,
					// len(Branches) for CallParallel. SpawnTask /
					// AwaitTask carry count == 0 and do NOT invoke the
					// hook: spawning or joining a task is not a tool
					// invocation. The dev binary wires this to
					// `taskReg.IncrementToolCount` so the Console Tasks
					// page's tool_count reflects the true per-task
					// tool-invocation count. Hook errors are surfaced
					// loud — silent degradation of an observability
					// counter is §13-forbidden.
					// The counter hook runs after settlement below. A counter
					// failure must not lose an already returned tool receipt.
				}
			}
			// Append the step to the run's Trajectory so the planner
			// sees the prior action + observation on its next step.
			// `rc` is a value-copy of `spec.Base`, but `Trajectory` is a
			// pointer — mutations are visible to the next step's rc.
			//
			// item 8: copy the captured reasoning trace
			// (delivered by the planner via the rc.OnReasoning
			// side-channel) onto Step.ReasoningTrace. Without this
			// copy, `ReasoningReplay=text` mode
			// is structurally ineffective in production because the
			// prompt builder reads from Step.ReasoningTrace and finds
			// an empty string on every prior step.
			if spec.Base.Trajectory != nil {
				// Guard the append against an out-of-band Protocol reader
				// (the serve Enricher) snapshotting mid-append. Lock-free
				// when no external reader is wired (TrajectoryMu nil).
				if spec.TrajectoryMu != nil {
					spec.TrajectoryMu.Lock()
				}
				stepRecord := planner.Step{
					Action:            decision,
					Observation:       observation,
					LLMObservation:    llmObservation,
					ReasoningTrace:    stepReasoning,
					AssistantPreamble: stepAssistantContent,
				}
				if execErr != nil && !failureStructured {
					// The generic fallback is stamped ONLY when the
					// failure carries no structured classified
					// projection — a legacy unstructured tool error.
					// For a failure whose LLMObservation already names
					// the bounded class / message / retry outcome /
					// result as fields, stamping the generic string here
					// would MASK that richer payload: every ReAct render
					// path (native, legacy, parallel fallback, batch
					// fallback) prefers Step.Error over
					// Step.LLMObservation. The classified observation is
					// the honest failure surface; the generic string
					// stays the legacy safe fallback.
					stepRecord.Error = "tool execution failed"
					if errors.Is(execErr, errDecisionSuperseded) {
						stepRecord.Error = errDecisionSuperseded.Error()
					}
				}
				spec.Base.Trajectory.Steps = append(spec.Base.Trajectory.Steps, stepRecord)
				if spec.TrajectoryMu != nil {
					spec.TrajectoryMu.Unlock()
				}
				if spec.ToolExecutor != nil && spec.DispatchCheckpoint != nil {
					// The executor has returned and its goroutine is joined.
					// Preserve a known outcome even if the run was cancelled;
					// this bounded write cannot start another external action.
					persistCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
					persistErr := spec.DispatchCheckpoint.AfterDispatch(persistCtx, rc, stepRecord)
					cancel()
					if persistErr != nil {
						return planner.Finish{}, errors.Join(dispatchBridgeErr, fmt.Errorf("steering: persist dispatch settlement: %w", persistErr))
					}
				}
			}
			if dispatchBridgeErr != nil {
				return planner.Finish{}, dispatchBridgeErr
			}
			if errors.Is(execErr, tools.ErrInvocationCleanupFailed) {
				return planner.Finish{}, execErr
			}
			if spec.ToolExecutor != nil && execErr == nil && spec.OnToolDispatched != nil {
				if n := planner.DecisionInvocationCount(decision); n > 0 {
					if hookErr := spec.OnToolDispatched(runCtx, n); hookErr != nil {
						return planner.Finish{}, fmt.Errorf("steering: tool-dispatched hook: %w", hookErr)
					}
				}
			}
		}
	}

}

// requestPause routes a planner's RequestPause decision through the
// unified Coordinator. It maps the planner-side PauseReason onto the
// pauseresume.Reason (the typedef bridge keeps them byte-identical) and
// hands the run's LIVE trajectory through so a
// checkpoint-store-backed Coordinator persists the planner state with
// the pause record — the premise ("the planner can pause …
// get serialised to a state store, and be resumed in a different
// process") made true on the production path. A pauseresume error
// (trajectory.ErrUnserializable from a non-serialisable payload /
// trajectory leaf, ErrInvalidReason) propagates verbatim — no silent
// degradation, no half-persisted checkpoint.
func (rl *RunLoop) requestPause(ctx context.Context, q identity.Quadruple, d planner.RequestPause, tr *planner.Trajectory) (pauseresume.Token, error) {
	req := pauseresume.PauseRequest{
		Identity:   q.Identity,
		Reason:     d.Reason, // Reason is `= planner.PauseReason` — same type
		Payload:    d.Payload,
		Trajectory: tr, // planner.Trajectory is `= trajectory.Trajectory` — same type
	}
	pause, err := rl.coord.Request(ctx, req)
	if err != nil {
		return "", fmt.Errorf("steering: routing RequestPause through Coordinator.Request: %w", err)
	}
	return pause.Token, nil
}

// requestTranchePause parks the run for step-tranche exhaustion through
// the ONE Coordinator. It records Reason = constraints_conflict with the
// typed TrancheExceededPayload {cause: max_steps_exceeded, max_steps,
// steps_observed} — the typed emission of the authoritative step-tranche
// counter — and hands the run's LIVE CUMULATIVE trajectory through so a
// checkpoint-store-backed Coordinator persists the planner state for
// inspection with the pause record. A fresh process cannot exactly redrive
// this in-process planner/run-loop state and rejects resume with the typed
// ErrRestartUnavailable. `steps_observed` in the payload mirrors the
// authoritative tranche counter at firing.
//
// A pauseresume error (trajectory.ErrUnserializable from a
// non-serialisable trajectory leaf, ErrInvalidReason) propagates
// verbatim — no silent degradation, no half-persisted checkpoint, no
// park issued for a run whose trajectory cannot be checkpointed.
func (rl *RunLoop) requestTranchePause(ctx context.Context, q identity.Quadruple, trancheSteps, stepsObserved int, tr *planner.Trajectory) (pauseresume.Token, error) {
	if _, ok := rl.coord.(pauseresume.TrancheCanceller); !ok {
		return "", fmt.Errorf("%w: step-tranche pauses require a live cancellation capability", pauseresume.ErrTrancheCancellerRequired)
	}
	req := pauseresume.PauseRequest{
		Identity: q.Identity,
		Reason:   pauseresume.ReasonConstraintsConflict,
		Payload:  pauseresume.NewTrancheExceededPayload(trancheSteps, stepsObserved).Map(),
		// planner.Trajectory is `= trajectory.Trajectory` — same type.
		Trajectory: tr,
	}
	pause, err := rl.coord.Request(ctx, req)
	if err != nil {
		return "", fmt.Errorf("steering: routing step-tranche exhaustion through Coordinator.Request: %w", err)
	}
	return pause.Token, nil
}

// pauseStatusRecheckInterval is the coarse fallback cadence at which a
// parked run re-checks Coordinator.Status for an out-of-band
// DecisionTimeout resume. The primary timeout signal is the
// `pause.resumed` bus event (delivered within milliseconds); the
// re-check makes the timeout-terminal guarantee independent of
// best-effort event delivery (a dropped event must not park a run
// forever) and is the ONLY signal on a bus-less RunLoop. The Status
// lookup is an in-memory map read — the cadence is deliberately
// coarse.
const pauseStatusRecheckInterval = 30 * time.Second

// awaitResumeSignal blocks while a pause is outstanding
// It returns:
//
//   - (false, nil) — a steering control event arrived; the caller
//     drains and applies it (the pre-111c WaitForEvent contract).
//   - (true, nil)  — the pause was resumed out-of-band with the typed
//     `timeout` Decision (the max-park sweeper reaped it); the run is
//     TERMINAL — the caller finishes with Finish{ConstraintsConflict}.
//   - (false, err) — ctx was cancelled or the inbox was retired. A
//     FAILED bus subscription does NOT error: the park degrades to
//     the Status re-check ticker (logged at Warn — §5: unexpected but
//     recovered), exactly as a bus-less RunLoop behaves.
//
// The timeout signal has two channels: the canonical `pause.resumed`
// bus event (primary, when the RunLoop carries a bus) and a coarse
// Coordinator.Status re-check (the delivery-independent backstop, and
// the only channel on a bus-less RunLoop). A non-timeout out-of-band
// resume (e.g. a tool-side OAuth completion) deliberately does NOT
// wake the run here — those flows re-enter via a steering control
// event, exactly as before this phase.
func (rl *RunLoop) awaitResumeSignal(ctx, runCtx context.Context, inbox *Inbox, q identity.Quadruple, token pauseresume.Token) (bool, error) {
	// Race-close fast path: the sweeper may have reaped the pause
	// before this wait began (tiny max-park windows). Checked BEFORE
	// subscribing / blocking so the terminal outcome is never missed.
	if rl.pauseTimedOut(runCtx, token) {
		return true, nil
	}

	// Subscribe to the run's own event stream (identity-scoped — the
	// run's triple + RunID; CLAUDE.md §6 rule 5) so a sweeper-emitted
	// pause.resumed wakes the park promptly. Best-effort: a RunLoop
	// without a bus, or a bus already shutting down, falls back to the
	// Status re-check ticker below.
	var busEvents <-chan events.Event
	if rl.bus != nil {
		sub, serr := rl.bus.Subscribe(ctx, events.Filter{
			Tenant:  q.TenantID,
			User:    q.UserID,
			Session: q.SessionID,
			Run:     q.RunID,
		})
		if serr == nil {
			defer sub.Cancel()
			busEvents = sub.Events()
		} else {
			// Surfaced loud, then recovered (§5): the park degrades
			// from the millisecond bus wake to the coarse Status
			// re-check ticker below — same behaviour as a bus-less
			// RunLoop, never a silent contract change.
			rl.logger.WarnContext(ctx, "steering: parked run could not subscribe to the bus — timeout wake degrades to the Status re-check ticker",
				slog.String("tenant_id", q.TenantID),
				slog.String("user_id", q.UserID),
				slog.String("session_id", q.SessionID),
				slog.String("run_id", q.RunID),
				slog.String("pause_token", string(token)),
				slog.Any("error", serr))
		}
	}

	// Park the inbox wait on its own goroutine so this select can also
	// observe the bus / the re-check ticker. The goroutine is joined on
	// every return path (waitCancel unblocks WaitForEvent via ctx) — no
	// leak (CLAUDE.md §5).
	waitCtx, waitCancel := context.WithCancel(ctx)
	waitDone := make(chan error, 1)
	go func() { waitDone <- inbox.WaitForEvent(waitCtx) }()
	join := func() {
		waitCancel()
		<-waitDone
	}

	recheck := time.NewTicker(rl.pauseRecheckInterval)
	defer recheck.Stop()

	// Close the subscribe-after-publish window: the sweeper may have
	// reaped the pause between the pause request and the subscription
	// established above — a bus wake published before the subscription
	// landed is never delivered, leaving only the coarse ticker. One
	// immediate Status check at park entry makes the timeout wake
	// delivery-independent (found as a CI-only flake in the
	// combination: TestRun_PauseTimeout_BusWake missed the wake and hit
	// the 30s backstop past the test's 5s bound).
	if rl.pauseTimedOut(runCtx, token) {
		join()
		return true, nil
	}

	for {
		select {
		case werr := <-waitDone:
			waitCancel()
			if werr != nil {
				return false, werr
			}
			return false, nil

		case ev, ok := <-busEvents:
			if !ok {
				// Bus shut down mid-park — drop to the inbox wait +
				// Status re-check only.
				busEvents = nil
				continue
			}
			if ev.Type != pauseresume.EventTypePauseResumed {
				continue
			}
			payload, isResumed := ev.Payload.(pauseresume.PauseResumedPayload)
			if !isResumed || payload.Token != string(token) || payload.Decision != pauseresume.DecisionTimeout {
				continue
			}
			join()
			return true, nil

		case <-recheck.C:
			if rl.pauseTimedOut(runCtx, token) {
				join()
				return true, nil
			}
		}
	}
}

// pauseTimedOut reports whether the run's outstanding pause has been
// resumed out-of-band with the typed `timeout` Decision (the max-park
// sweeper's reap —). A Status error is treated as
// "no timeout observed": the bus event remains the primary signal and
// the next re-check retries; the check never converts a Status read
// failure into a run failure.
func (rl *RunLoop) pauseTimedOut(ctx context.Context, token pauseresume.Token) bool {
	st, err := rl.coord.Status(ctx, token)
	if err != nil {
		return false
	}
	return st.State == pauseresume.StatusResumed && st.Decision == pauseresume.DecisionTimeout
}

// timeoutFinish is the terminal outcome of a max-park timeout: the
// pause's deadline elapsed with no human decision, which is a
// constraint the planner cannot resolve (the REJECT posture
// applied to deadlines — plan §"Risks", settled). The metadata names
// the timeout so observers distinguish it from a steering REJECT.
func timeoutFinish(q identity.Quadruple, token pauseresume.Token) planner.Finish {
	return planner.Finish{
		Reason: planner.FinishConstraintsConflict,
		Metadata: map[string]any{
			"run_id":          q.RunID,
			"steering_reason": "pause_timeout",
			"pause_token":     string(token),
			"pause_decision":  string(pauseresume.DecisionTimeout),
		},
	}
}

// emitLifecycle publishes a control.received / control.applied event
// when a bus is configured. A publish failure is swallowed deliberately:
// lifecycle event emission is observability, not correctness — a failed
// control.received emit must not unwind an otherwise-correct drain. (This
// is NOT silent degradation of a correctness path: the control event was
// drained and applied; only the best-effort notification was lost. The
// applied-control history — the durable audit trail — still recorded it.)
func (rl *RunLoop) emitLifecycle(ctx context.Context, q identity.Quadruple, t ControlType, evType events.EventType, errStr string) {
	if rl.bus == nil {
		return
	}
	outcome := outcomeReceived
	if evType == EventTypeControlApplied {
		if errStr == "" {
			outcome = outcomeApplied
		} else {
			outcome = outcomeFailed
		}
	}
	_ = rl.bus.Publish(ctx, events.Event{ //nolint:errcheck // best-effort control-lifecycle emit; observability only
		Type:     evType,
		Identity: q,
		Payload: ControlLifecyclePayload{
			Type:    string(t),
			Outcome: outcome,
			Err:     errStr,
		},
	})
}

// appendInvalidDecisionStep records a repairable planner rejection as a
// trajectory step so the next planner step re-plans with the exact
// violation visible. The step carries only Error (the wrapped
// planner.ErrInvalidDecision message) and a nil Action — the react
// prompt builder renders Step.Error as an "Observation (error)" turn, the
// same feedback channel the dispatch-error observation uses. The append
// is guarded by TrajectoryMu when an out-of-band Protocol reader is
// wired, matching the decision-execution append path.
func (rl *RunLoop) appendInvalidDecisionStep(spec RunSpec, nerr error) {
	if spec.Base.Trajectory == nil {
		return
	}
	// Trajectory is a pointer on spec.Base; the append mutates the shared
	// pointee, visible to the next iteration's `rc := spec.Base` copy.
	if spec.TrajectoryMu != nil {
		spec.TrajectoryMu.Lock()
		defer spec.TrajectoryMu.Unlock()
	}
	spec.Base.Trajectory.Steps = append(spec.Base.Trajectory.Steps, planner.Step{
		Error: nerr.Error(),
	})
}

// buildExecutorErrorPayload assembles the step's error-observation map
// for a failed executor dispatch. It carries every machine-readable
// fact the error chain holds:
//
//   - "error" — the wrapped executor error text. Bounded by
//     construction: the MCP driver bounds the provider message to
//     MCPToolErrorMessageLimit and the error chain only wraps it with
//     the tool name + the "mcp:" sentinel prefix. The payload never
//     echoes raw tool arguments, credentials, or provider bytes.
//   - "result" — the bounded lowered/projected result, when the error
//     carried one (an MCP `IsError` lowers into exactly that shape).
//     Ordinary errors have no fabricated result.
//   - [planner.ObservationClassKey] — when the executor named a KIND
//     (an unresolvable artifact reference vs the tool's own error).
//   - [planner.ObservationMCPClassKey] — the typed MCP provider class,
//     when the failure was lowered from an MCP `IsError` result.
//   - [planner.ObservationPolicyClassKey] /
//     [planner.ObservationPolicyAttemptsKey] /
//     [planner.ObservationPolicyBudgetKey] — the terminal ToolPolicy
//     projection (retryability class, attempts taken, configured
//     budget), when the failure went through the reliability shell.
//
// The same fact set the canonical terminal tool event
// (tool.failed / tool.policy_exhausted) carries — the planner
// observation and the event describe the SAME final class / message /
// attempt outcome, with no new event type and no retry-policy change.
func buildExecutorErrorPayload(execErr error, result any) map[string]any {
	payload := map[string]any{"error": execErr.Error()}
	if result != nil {
		payload["result"] = result
	}
	if class := planner.ObservationClassOf(execErr); class != "" {
		payload[planner.ObservationClassKey] = string(class)
	}
	if mcpClass, policyClass, attempts, budget := executorFailureProjection(execErr); policyClass != "" {
		// The MCP class and the policy projection come from the same
		// error chain; stamp the MCP class whenever present, and the
		// policy fields whenever the shell produced a terminal
		// projection. attempts is the terminal attempt count — ≥ 1 for
		// a dispatched-then-failed call, 0 for a validation rejection
		// that never reached an invocation (both are honest).
		if mcpClass != "" {
			payload[planner.ObservationMCPClassKey] = mcpClass
		}
		payload[planner.ObservationPolicyClassKey] = policyClass
		payload[planner.ObservationPolicyAttemptsKey] = attempts
		payload[planner.ObservationPolicyBudgetKey] = budget
	}
	return payload
}

// executorFailureProjection extracts the typed MCP provider class and
// the terminal ToolPolicy projection (class / attempts / budget) from
// an executor error chain, reading through the %w hops that separate
// the tool driver's error from the run loop's observation assembly
// (driver → policy shell → dispatch → here). Returns empty values for
// facts the chain does not carry.
func executorFailureProjection(err error) (mcpClass string, policyClass string, attempts, budget int) {
	var mcpErr *tools.MCPToolResultError
	if errors.As(err, &mcpErr) {
		// The typed class is always a valid class: an unrecognized
		// provider classification takes the deployment's unclassified
		// fallback (transient by default, or tool_domain), never a raw
		// provider string.
		mcpClass = string(mcpErr.Class)
	}
	var policyErr *tools.PolicyError
	if errors.As(err, &policyErr) {
		policyClass = string(policyErr.Class)
		attempts = policyErr.Attempts
		budget = policyErr.Budget
	}
	return mcpClass, policyClass, attempts, budget
}

// failureIsClassified reports whether a failed executor dispatch
// carries a structured classified projection on its observation —
// a bounded result, a planner observation class, a typed MCP class, or
// a terminal policy projection. For those the runloop SUPPRESSES the
// generic Step.Error stamp: the classified LLMObservation is the honest
// failure surface and a generic "tool execution failed" string would
// mask it on every ReAct render path. A legacy unstructured failure
// (a plain tool error with none of these) keeps the generic safe
// fallback.
func failureIsClassified(obs, llmObs any, execErr error) bool {
	if obs != nil || llmObs != nil {
		return true
	}
	if planner.ObservationClassOf(execErr) != "" {
		return true
	}
	mcpClass, policyClass, _, _ := executorFailureProjection(execErr)
	return mcpClass != "" || policyClass != ""
}

// emitNativeRepairExhausted publishes the fail-loudly observability
// surface when native-path structural repair exhausts its
// consecutive-failure budget. It reuses
// [planner.EventTypePlannerRepairExhausted] — the same event the
// schema-repair loop emits on its graceful-failure path — so operators
// see both repair-budget terminations through one signal.
//
// The Reasons slice carries an arg-free category label, NOT the raw
// rejection error: a projector malformed-args rejection embeds the raw
// tool-call args in its message, and this payload is SafeSealed (it
// bypasses the audit redactor), so §7 forbids putting untyped tool args
// in it. The specific (redacted) violation reaches operators via the
// trajectory observation and the returned run error.
//
// Best-effort: a nil bus is a no-op and a publish failure is swallowed
// (observability, not correctness — the run already terminates loud via
// the returned error).
func (rl *RunLoop) emitNativeRepairExhausted(ctx context.Context, q identity.Quadruple, consecutive int) {
	if rl.bus == nil {
		return
	}
	now := time.Now()
	_ = rl.bus.Publish(ctx, events.Event{ //nolint:errcheck // best-effort fail-loudly emit; the run still terminates via the returned error
		Type:       planner.EventTypePlannerRepairExhausted,
		Identity:   q,
		OccurredAt: now,
		Payload: planner.RepairExhaustedPayload{
			Identity:               q,
			Attempts:               consecutive,
			ConsecutiveArgFailures: consecutive,
			Reasons:                []string{"native tool-call structural rejection: repair budget exhausted"},
			OccurredAt:             now,
		},
	})
}

// ControlHistory returns a copy of a session's applied-control history,
// oldest-to-newest. Primarily for observability + tests; the Protocol
// edge projects this as the session's steering audit trail.
func (rl *RunLoop) ControlHistory(sessionID string) []AppliedControl {
	return rl.history.snapshot(sessionID)
}

// compile-time assertion: the RunLoop's pause-routing relies on the
// pauseresume.Reason typedef bridge being byte-identical to
// planner.PauseReason. If that bridge is ever re-typed, this fails to
// compile and the requestPause mapping must be revisited.
var _ pauseresume.Reason = planner.PauseReason("")

// mergeSignals folds carry-over signals (accumulated while a pause was
// outstanding) into this step's freshly-drained signals. The boolean
// signals OR; the slices concatenate (carry-over first, preserving FIFO
// order); RedirectGoal prefers the fresher value when both are set.
func mergeSignals(carry, fresh planner.ControlSignals) planner.ControlSignals {
	out := fresh
	out.Cancelled = carry.Cancelled || fresh.Cancelled
	out.PauseRequested = carry.PauseRequested || fresh.PauseRequested
	if len(carry.InjectedContext) > 0 {
		out.InjectedContext = append(append([]map[string]any{}, carry.InjectedContext...), fresh.InjectedContext...)
	}
	if len(carry.UserMessages) > 0 {
		out.UserMessages = append(append([]string{}, carry.UserMessages...), fresh.UserMessages...)
	}
	if out.RedirectGoal == "" {
		out.RedirectGoal = carry.RedirectGoal
	}
	return out
}

// mergeAccumulatedSignals persists the side effects of non-resume
// control events (INJECT_CONTEXT / REDIRECT / USER_MESSAGE / CANCEL /
// PAUSE) applied while a pause is outstanding onto the run's base
// RunContext, so they survive the WaitForEvent block and reach the
// planner on the step after the eventual RESUME / APPROVE. Without this,
// a context injected during a pause would be silently dropped.
func mergeAccumulatedSignals(base *planner.RunContext, sc *stepControl) {
	base.Control = mergeSignals(base.Control, sc.signals)
	if sc.goal != "" {
		base.Goal = sc.goal
	}
}
