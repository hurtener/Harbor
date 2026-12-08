// Package dispatch is the runtime's production tool-dispatch concrete —
// the one full `steering.ToolExecutor` implementation (
// originally, as the dev binary's executor).
//
// Previously the runloop's default case dropped every planner CallTool
// decision on the floor (the deliberately-punted scope), which
// made multi-step ReAct structurally broken against real LLMs because
// the planner never saw tool observations. The audit pinned this as
// the root cause of the "64 steps, 0 tools called" failure mode that
// surfaced in the v1.1 operator validation. An earlier phase promoted the
// executor out of `package main` (the SDK friction audit's Pattern 1 /
// P1 finding) so every assembly — `cmd/harbor`, `harbortest/devstack`,
// a headless embedder's own run loop — wires the SAME dispatch
// semantics via [NewToolExecutor].
//
// The executor closes the planner→runtime seam against the production
// `tools.ToolCatalog`:
//
//   - CallTool: look up the descriptor by name, call Invoke under
//     the per-step ctx, return the typed ToolResult.Value (plus Meta)
//     as the observation. The planner's next step sees this on
//     `RunContext.Trajectory.Steps[N].Observation`.
//
//   - CallParallel: fan the branches out concurrently via
//     `internal/runtime/parallel` in non-atomic mode.
//
//   - SpawnTask / AwaitTask: drive the background-task registry with
//     spawn-depth caps and terminal-status polling.
//
// The executor is constructed once per stack and shared across every
// run; it holds only the catalog + artifact store + task registry
// (immutable after construction) + a logger, so the reuse
// contract is satisfied.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"time"

	"github.com/hurtener/Harbor/internal/artifacts"
	"github.com/hurtener/Harbor/internal/config"
	"github.com/hurtener/Harbor/internal/identity"
	"github.com/hurtener/Harbor/internal/planner"
	"github.com/hurtener/Harbor/internal/planner/react"
	"github.com/hurtener/Harbor/internal/planner/trajectory"
	"github.com/hurtener/Harbor/internal/runtime/parallel"
	"github.com/hurtener/Harbor/internal/runtime/steering"
	"github.com/hurtener/Harbor/internal/tasks"
	"github.com/hurtener/Harbor/internal/tools"
	"github.com/hurtener/Harbor/internal/tools/appoperation"
	"github.com/hurtener/Harbor/internal/tools/artifactcontent"
	"github.com/hurtener/Harbor/internal/tools/artifactref"
	"github.com/hurtener/Harbor/internal/virtualagent"
)

// ErrArtifactRefNotFound is returned to a tool whose artifact-reference
// argument names an id that does not resolve under the dispatching run's
// isolation triple. It is deliberately indistinguishable from an id that
// exists under another triple: the store answers found-false for both,
// and revealing which case applied would make existence readable across
// a boundary the read key closes.
var ErrArtifactRefNotFound = errors.New("dispatch: artifact reference does not resolve under this run's scope")

// ErrArtifactStoreUnavailable is returned to a tool whose
// artifact-reference argument cannot be resolved because the stack wired
// no artifact store. The reference fails loud rather than arriving as an
// empty value the tool would read as an empty artifact.
var ErrArtifactStoreUnavailable = errors.New("dispatch: artifact reference cannot be resolved (no artifact store wired)")

// observationClassOf maps an invoke error onto the machine-readable
// class the step's observation is rendered under, or the empty class
// when the failure is the tool's own.
//
// The classification is computed with errors.Is over the sentinels that
// ALREADY exist rather than by declaring a new one: a second sentinel
// for a fact one sentinel already carries is two implementations of one
// concept, and the message strings stay untouched so no shipped
// transcript or log grep is invalidated.
//
// It reads through the whole wrap chain, which is %w at every hop from
// the seated resolver, through the reference binder and the in-process
// driver's argument-resolution wrap, to here.
func observationClassOf(err error) planner.ObservationClass {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrArtifactRefNotFound):
		return planner.ObservationClassArtifactRefNotFound
	case errors.Is(err, ErrArtifactStoreUnavailable), errors.Is(err, artifactref.ErrNoResolver):
		return planner.ObservationClassArtifactResolverUnavailable
	default:
		return ""
	}
}

// classifiedError carries an [planner.ObservationClass] alongside an
// error without changing its message or its wrap chain. The run loop
// reads it back with planner.ObservationClassOf.
type classifiedError struct {
	err   error
	class planner.ObservationClass
}

func (e classifiedError) Error() string { return e.err.Error() }

func (e classifiedError) Unwrap() error { return e.err }

// ObservationClass satisfies [planner.ClassifiedError].
func (e classifiedError) ObservationClass() planner.ObservationClass { return e.class }

// classify wraps err so the run loop can read its class back, and
// returns err untouched when the failure is the tool's own. Returning
// the original error on the default leg is what keeps an ordinary tool
// failure's observation byte-identical to what it was before classes
// existed — a widened payload on every tool error would be an
// unannounced prompt change on the runtime's hottest path.
func classify(err error) error {
	class := observationClassOf(err)
	if class == "" {
		return err
	}
	return classifiedError{err: err, class: class}
}

// ErrTaskNotOwnDescendant is returned when a task observation/cancel
// meta-tool (_task_status / _cancel_task) names a target the calling run
// did not spawn — a task whose ParentTaskID chain does not reach the
// run's own task. It is a SCOPE (authorization) violation, distinct from
// a not-found or identity-secrecy boundary: the caller's own session may
// already know the sibling task exists (it is Console-visible), so the
// message says "not your descendant" so the model can self-correct rather
// than retry a typo. This is IN ADDITION to the registry's own
// (tenant, user, session) identity-visibility check, never instead of it.
var ErrTaskNotOwnDescendant = errors.New("dispatch: task is not a descendant this run spawned")

// toolExecutor is the production `steering.ToolExecutor`
// implementation. Concurrent-safe — the catalog + artifact store are
// immutable after the stack's boot wiring runs.
//
// heavy-content discipline: tool results whose JSON encoding
// exceeds `heavyThreshold` get stored in the artifact store; the
// runloop's trajectory append uses the small llmObservation summary
// so the next LLM prompt never carries raw heavy content. Before
// this discipline the v1.1 operator validation hit `ErrContextLeak`
// after the first tool call (the youtube_get_metadata tool returns
// ~1.5 MB which would otherwise reach the LLM verbatim).
type toolExecutor struct {
	cat            tools.ToolCatalog
	artifacts      artifacts.ArtifactStore
	heavyThreshold int
	logger         *slog.Logger

	// parallel dispatches CallParallel decisions.
	// Constructed once over the same catalog (which satisfies
	// parallel.Resolver via Resolve); immutable after construction.
	// The native React path drives it in non-atomic mode so a
	// single bad-args branch becomes that branch's error result rather
	// than aborting the whole call (every provider tool_call_id must be
	// answered).
	parallel *parallel.Executor

	// tasks is the background-task registry SpawnTask / AwaitTask dispatch
	// drives. SpawnTask creates a KindBackground
	// task the per-task RunLoop driver picks up and runs; AwaitTask and a
	// retain-turn SpawnTask poll Get until the task reaches a terminal
	// status. Immutable after construction; the registry is itself
	// concurrent-safe. Nil only in degraded / legacy wiring — Spawn / Await
	// then fail loud with ErrDecisionShapeUnsupported rather than panic.
	tasks tasks.TaskRegistry

	// maxSpawnDepth caps the ParentTaskID-chain depth of planner-spawned
	// background tasks (planner.absolute_max_spawn_depth).
	// A SpawnTask whose child would exceed it is rejected loudly so a
	// background sub-agent that itself emits SpawnTask cannot recurse
	// without bound. The cap bounds depth, not breadth.
	maxSpawnDepth int

	// steer is the process-wide steering inbox registry the planner-facing
	// steer/pause/resume verbs route through. It resolves a descendant
	// sub-run's own per-run steering inbox (keyed by the descendant's run
	// quadruple, where the descendant task id doubles as its run id) so an
	// agent-issued directive / pause / resume rides the SAME inbox the
	// operator's steering targets — the unified pause/resume primitive, no
	// second coordination path. Immutable after construction; the registry
	// is itself concurrent-safe. Nil only in degraded / legacy wiring —
	// SteerTask / PauseTask / ResumeTask then fail loud with
	// ErrDecisionShapeUnsupported rather than panic.
	steer *steering.Registry

	// maxBatchSpawns caps the number of spawn branches ONE Batch decision
	// may carry (planner.max_batch_spawns) — the BREADTH ceiling that
	// maxSpawnDepth's chain-depth bound leaves open (sibling spawns in one
	// response share the parent's depth and are otherwise unlimited). A
	// Batch whose Spawns length exceeds it is rejected in FULL before any
	// tool branch dispatches or any spawn registers — never truncated.
	// Immutable after construction.
	maxBatchSpawns int
}

// defaultHeavyThreshold is the heavy-output safety floor applied when
// the operator-configured threshold is unset / non-positive. Single-
// sourced on `config.DefaultHeavyOutputThresholdBytes` — the
// LLM-CONTEXT arm of the heavy-content matrix, which is exactly the
// question a promote-to-stub decision on a planner observation answers.
// No literal copy allowed.
const defaultHeavyThreshold = config.DefaultHeavyOutputThresholdBytes

// spawnAwaitPollInterval is the cadence at which AwaitTask + a retain-turn
// SpawnTask poll the registry for a terminal status. The registry's
// documented poll wake mode (internal/tasks/groups.go) is a cheap
// in-memory Get on the dev path; the wait is bounded by the caller's ctx.
const spawnAwaitPollInterval = 100 * time.Millisecond

// Option configures the executor [NewToolExecutor] constructs.
type Option func(*toolExecutor)

// WithHeavyThreshold sets the heavy-output threshold in bytes:
// tool results whose JSON encoding meets or exceeds it get promoted to
// artifact-backed truncation summaries before reaching the planner /
// LLM edge. Non-positive values fall back to the canonical
// heavy-output safety floor (defaultHeavyThreshold), so passing an
// unset config value through is safe.
func WithHeavyThreshold(bytes int) Option {
	return func(e *toolExecutor) { e.heavyThreshold = bytes }
}

// WithMaxSpawnDepth caps the ParentTaskID-chain depth of
// planner-spawned background tasks (planner.absolute_max_spawn_depth).
// Non-positive values fall back to `config.DefaultSpawnDepthCap` (the
// one source of the spawn-depth default).
func WithMaxSpawnDepth(n int) Option {
	return func(e *toolExecutor) { e.maxSpawnDepth = n }
}

// WithMaxBatchSpawns caps a Batch decision's Spawns length
// (planner.max_batch_spawns). Non-positive values fall back to
// `config.DefaultMaxBatchSpawns` (the one source of the batch-spawn
// breadth default). Exceeding the cap rejects the WHOLE batch before any
// tool branch dispatches or any spawn registers — never a silent
// truncation to the first N spawns.
func WithMaxBatchSpawns(n int) Option {
	return func(e *toolExecutor) { e.maxBatchSpawns = n }
}

// WithLogger sets the executor's logger. Nil falls back to
// slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(e *toolExecutor) { e.logger = l }
}

// WithSteeringRegistry binds the process-wide steering inbox registry the
// planner-facing steer/pause/resume verbs route through. It is the SAME
// registry the operator's steering control surface uses — the agent's
// verbs and the operator's verbs converge on one per-sub-run inbox and
// the one unified pause/resume primitive, never a second path. Nil (the
// default) leaves SteerTask / PauseTask / ResumeTask failing loud with
// steering.ErrDecisionShapeUnsupported.
func WithSteeringRegistry(reg *steering.Registry) Option {
	return func(e *toolExecutor) { e.steer = reg }
}

// NewToolExecutor binds the catalog + artifact store + task registry
// the run loop dispatches against — the SAME instances the stack's
// boot wiring constructs. The returned executor covers every
// non-Finish Decision shape (CallTool, CallParallel, SpawnTask,
// AwaitTask, and the heterogeneous Batch) with the heavy-result→artifact promotion applied
// to every observation that reaches the planner / LLM edge.
//
// `taskReg` MAY be nil in degraded wiring — SpawnTask / AwaitTask then
// fail loud with `steering.ErrDecisionShapeUnsupported` rather than
// panic. `store` MAY be nil — heavy results then degrade to a loudly
// logged truncated preview instead of an artifact promotion.
//
// Concurrent reuse: the executor is a compiled artifact —
// construct once per stack, share across N concurrent runs. Per-run
// state lives in ctx + RunContext, never on the executor.
func NewToolExecutor(cat tools.ToolCatalog, store artifacts.ArtifactStore, taskReg tasks.TaskRegistry, opts ...Option) steering.ToolExecutor {
	e := &toolExecutor{
		cat:       cat,
		artifacts: store,
		// AC-1 (107d): the catalog already satisfies parallel.Resolver via
		// Resolve(name); reuse it as the dispatcher's resolver. No second
		// fanout engine (§13).
		parallel: parallel.New(cat),
		tasks:    taskReg,
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	if e.heavyThreshold <= 0 {
		e.heavyThreshold = defaultHeavyThreshold
	}
	if e.maxSpawnDepth <= 0 {
		// The spawn-depth default is single-sourced on
		// `config.DefaultSpawnDepthCap` (the
		// cross-region reference wired by per the
		// handoff). No other literal copy of the value is allowed.
		e.maxSpawnDepth = config.DefaultSpawnDepthCap
	}
	if e.maxBatchSpawns <= 0 {
		// The batch-spawn breadth default is single-sourced on
		// `config.DefaultMaxBatchSpawns`; no other literal copy is allowed.
		e.maxBatchSpawns = config.DefaultMaxBatchSpawns
	}
	return e
}

// ExecuteDecision implements `steering.ToolExecutor`. Dispatches the
// decision per its shape:
//
//   - CallTool: catalog.Resolve(name) → descriptor.Invoke(ctx, args)
//     under the run's identity-scoped ctx. The raw `observation` is
//     the typed ToolResult.Value; the `llmObservation` is the same
//     value unless the encoded result exceeds `heavyThreshold`, in
//     which case it gets promoted to an artifact-backed summary.
//   - CallParallel: dispatch the branches concurrently via the shared
//     parallel.Executor in non-atomic mode, then
//     assemble a per-branch aggregate observation (raw +
//     projected) so the prompt builder can round-trip N RoleTool
//     messages.
//   - SpawnTask: spawn a KindBackground task via the TaskRegistry under
//     the run's identity triple, bounded by the spawn-depth cap (
//     ). A non-retain-turn spawn returns {task_id, kind,
//     status} immediately; a retain-turn spawn blocks (ctx-bounded) until
//     the spawned task reaches a terminal status and returns its outcome.
//   - AwaitTask: poll the named task (Get) until it reaches a terminal
//     status, then return its answer-envelope / error as the observation.
//   - TaskStatusQuery: report the state of the tasks THIS run spawned
//     (descendant-scoped), one {task_id, status, description, group_id}
//     row per task.
//   - CancelTask: cancel one task THIS run spawned (descendant-scoped),
//     returning {task_id, cancelled}.
//   - SteerTask / PauseTask / ResumeTask: steer / pause / resume one task
//     THIS run spawned (descendant-scoped), routed through that
//     descendant's own steering inbox — the SAME inbox + unified
//     pause/resume primitive the operator's steering targets — returning
//     {task_id, steered|paused|resumed}.
//
// Both spawn/await observations go through the same projectForLLM
// discipline so a heavy result never trips ErrContextLeak. The task
// observation/cancel observations are compact (status rows / a cancel
// bool) and carry no heavy content.
func (e *toolExecutor) ExecuteDecision(ctx context.Context, rc planner.RunContext, decision planner.Decision) (any, any, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if steering.IsTrustedCompletionHook(ctx) {
		// Terminal egress runs after the inbox stops accepting controls.
		ctx = tools.WithUnattendedToolInvocation(ctx)
	}
	// Seat the run-scoped artifact resolver ONCE, at the single dispatch
	// entry point, so every tool-invoking shape below (and every shape a
	// later decision adds) inherits it rather than re-deriving it. The
	// resolver is closed over THIS run's isolation triple, so a tool
	// reaches the artifacts its own run's identity reaches and no
	// others; there is no identity logic in any tool driver. Seating it
	// for the task-control shapes too is inert — they invoke no tool —
	// and a descendant that inherits the ctx runs under the same triple
	// by construction, so the reach cannot widen sideways.
	// Every planner tool shape inherits this trusted invocation marker. Only
	// the run's reach-admitted effective selection can identify the agent.
	agent, _ := tools.EffectiveAgentConfigFrom(ctx)
	ctx = appoperation.WithAgentInvocation(ctx, agent)
	ctx = e.withArtifactResolver(ctx, rc)
	// Seat the run's sealed tool view, once, for every shape below. Tools
	// that surface or dispatch catalog tools on the run's behalf
	// (`tool_search`, `tool_get`, `declarative_action`) answer from this
	// exact view — the one the planner declared and resolveForRun admits —
	// never from the process-wide catalog.
	//
	// Always seated, even when nil: a nil seat masks any view an outer ctx
	// carried, so a run without a view can never inherit another's.
	var runView tools.PlannerCatalogView
	if rc.Catalog != nil {
		runView = rc.Catalog
	}
	ctx = tools.WithRunToolView(ctx, runView)
	switch d := decision.(type) {
	case planner.CallTool:
		return e.callTool(ctx, rc, d)
	case planner.CallParallel:
		return e.callParallel(ctx, rc, d)
	case planner.SpawnTask:
		return e.spawnTask(ctx, rc, d)
	case planner.AwaitTask:
		return e.awaitTask(ctx, rc, d)
	case planner.TaskStatusQuery:
		return e.taskStatus(ctx, rc, d)
	case planner.CancelTask:
		return e.cancelTask(ctx, rc, d)
	case planner.SteerTask:
		return e.steerTask(ctx, rc, d)
	case planner.PauseTask:
		return e.pauseTask(ctx, rc, d)
	case planner.ResumeTask:
		return e.resumeTask(ctx, rc, d)
	case planner.TaskProgress:
		return e.taskProgress(ctx, rc, d)
	case planner.Batch:
		return e.batch(ctx, rc, d)
	default:
		return nil, nil, fmt.Errorf("%w: %T", steering.ErrDecisionShapeUnsupported, decision)
	}
}

func (e *toolExecutor) taskProgress(ctx context.Context, rc planner.RunContext, d planner.TaskProgress) (any, any, error) {
	rr, ok := e.tasks.(tasks.ProgressReporterRegistry)
	if !ok {
		return nil, nil, fmt.Errorf("%w: TaskProgress reporter unavailable", steering.ErrDecisionShapeUnsupported)
	}
	reporter, err := rr.ProgressReporter(ctx, tasks.TaskID(rc.Quadruple.RunID))
	if err != nil {
		return nil, nil, fmt.Errorf("TaskProgress: bind reporter: %w", err)
	}
	res, err := reporter.ReportProgress(ctx, tasks.ReportProgressRequest{
		Fraction: d.Fraction, Phase: d.Phase, Message: d.Message, Tags: d.Tags,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("TaskProgress: report: %w", err)
	}
	obs := map[string]any{"recorded": res.Recorded, "emitted": res.Emitted}
	return obs, obs, nil
}

// withArtifactResolver seats the resolver an artifact-reference tool
// parameter is bound through, closed over the dispatching run's
// isolation triple.
//
// The direction of travel is the whole point: bytes flow store →
// consumer. The model authored an id, the runtime resolves it here, and
// the resolved value goes only into the tool's own decoded argument
// value — never back into the argument JSON, the observation, the
// trajectory, an event payload or a log.
//
// A stack with no artifact store seats a resolver that fails loud rather
// than seating none, so a tool that declares a reference gets a named
// cause instead of the generic "nothing is seated" one.
func (e *toolExecutor) withArtifactResolver(ctx context.Context, rc planner.RunContext) context.Context {
	if e.artifacts == nil {
		return artifactref.WithResolver(ctx, artifactref.ResolverFunc(
			func(_ context.Context, id string) ([]byte, error) {
				return nil, fmt.Errorf("%w: %q", ErrArtifactStoreUnavailable, id)
			}))
	}
	// The read key is the isolation triple; the task is a provenance
	// annotation on the ref, not part of what a read resolves on, so it
	// is deliberately absent here.
	scope := artifacts.ArtifactScope{
		TenantID:  rc.Quadruple.TenantID,
		UserID:    rc.Quadruple.UserID,
		SessionID: rc.Quadruple.SessionID,
	}
	store := e.artifacts
	return artifactref.WithResolver(ctx, artifactref.ResolverFunc(
		func(ctx context.Context, id string) ([]byte, error) {
			data, found, err := store.Get(ctx, scope, id)
			if err != nil {
				return nil, fmt.Errorf("artifact store read %q: %w", id, err)
			}
			if !found {
				return nil, fmt.Errorf("%w: %q", ErrArtifactRefNotFound, id)
			}
			return data, nil
		}))
}

// callTool dispatches a single CallTool. Errors:
//   - tool name does not resolve → wrapped tools.ErrToolNotFound.
//   - descriptor.Invoke returns an error → wrapped + surfaced.
//   - the result's Value is the observation the planner sees on its
//     next step (after heavy-content projection).
func (e *toolExecutor) callTool(ctx context.Context, rc planner.RunContext, d planner.CallTool) (any, any, error) {
	if d.Tool == "" {
		return nil, nil, errors.New("CallTool.Tool is empty")
	}
	desc, ok, err := e.resolveForRun(ctx, rc, d.Tool)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q", tools.ErrToolNotFound, d.Tool)
	}
	if desc.Invoke == nil {
		return nil, nil, fmt.Errorf("tool %q is registered without an Invoke function", d.Tool)
	}
	if err := tools.CheckInvocationFence(ctx); err != nil {
		return nil, nil, err
	}
	// The identical call already failed permanently in this run and nothing
	// since could change that: answer from the run's own trajectory rather
	// than spending another provider call on a known outcome.
	if repeated := e.repeatedPermanentFailure(ctx, rc, d); repeated != nil {
		e.logger.Info("dispatch: repeated failed tool call not sent again",
			slog.String("tool", d.Tool))
		return nil, nil, repeated
	}
	result, err := desc.Invoke(ctx, d.Args)
	if err != nil {
		e.logger.Warn("dispatch: tool invoke failed",
			slog.String("tool", d.Tool),
			slog.String("err", err.Error()))
		// Classified so the run loop's error observation names the KIND
		// of failure. The message is unchanged either way — classify
		// returns the error untouched when the failure is the tool's own.
		classified := classify(fmt.Errorf("tool %q invoke: %w", d.Tool, err))
		if mcpResult, ok := mcpResultFromError(err); ok {
			if mcpResult.Value == nil {
				mcpResult = result
			}
			raw := mcpResult.Value
			if raw == nil && len(result.Meta) > 0 {
				raw = map[string]any{"meta": result.Meta}
			}
			var materializeErr error
			raw, materializeErr = e.materializeContent(ctx, rc, raw, d.Tool)
			if materializeErr != nil {
				return nil, nil, fmt.Errorf("tool %q error result materialization: %w", d.Tool, materializeErr)
			}
			setMCPResultValue(err, raw)
			return raw, e.projectForLLM(ctx, rc, d.Tool, raw), classified
		}
		return nil, nil, classified
	}
	raw := result.Value
	if raw == nil && len(result.Meta) > 0 {
		raw = map[string]any{"meta": result.Meta}
	}
	raw, err = e.materializeContent(ctx, rc, raw, d.Tool)
	if err != nil {
		return nil, nil, fmt.Errorf("tool %q result materialization: %w", d.Tool, err)
	}
	llmObs := e.projectForLLM(ctx, rc, d.Tool, raw)
	return raw, llmObs, nil
}

func mcpResultFromError(err error) (tools.ToolResult, bool) {
	var mcpErr *tools.MCPToolResultError
	if !errors.As(err, &mcpErr) {
		return tools.ToolResult{}, false
	}
	return mcpErr.Result, true
}

// setMCPResultValue keeps the typed error envelope in lockstep with the safe
// value returned to the trajectory. MCP drivers normally materialize before
// returning; this second assignment protects generic descriptor wrappers that
// carry an MCPToolResultError without using the driver path.
func setMCPResultValue(err error, value any) {
	var mcpErr *tools.MCPToolResultError
	if errors.As(err, &mcpErr) {
		mcpErr.Result.Value = value
	}
}

// materializeContent is the transport-neutral dispatch safety belt. Any tool
// driver that implements tools.ArtifactContentResult gets the same identity
// scope and fail-closed ArtifactStore treatment; dispatch never switches on a
// concrete MCP/server type.
func (e *toolExecutor) materializeContent(ctx context.Context, rc planner.RunContext, value any, producer string) (any, error) {
	scope := artifacts.ArtifactScope{
		TenantID:  rc.Quadruple.TenantID,
		UserID:    rc.Quadruple.UserID,
		SessionID: rc.Quadruple.SessionID,
		TaskID:    rc.Quadruple.RunID,
	}
	return artifactcontent.Materialize(ctx, e.artifacts, scope, value, producer)
}

func (e *toolExecutor) resolveForRun(ctx context.Context, rc planner.RunContext, name string) (tools.ToolDescriptor, bool, error) {
	if !steering.IsTrustedCompletionHook(ctx) && rc.Catalog == nil {
		return tools.ToolDescriptor{}, false, fmt.Errorf("dispatch: sealed planner catalog is required")
	}
	if rc.Catalog != nil {
		visible, ok := rc.Catalog.Resolve(name)
		if !ok {
			return tools.ToolDescriptor{}, false, nil
		}
		// The sealed view may resolve a durable legacy alias to the current
		// owner-scoped physical descriptor; never resolve the old name again.
		name = visible.Name
	}
	desc, ok := tools.ResolveToolInvocation(ctx, e.cat, name)
	return desc, ok, nil
}

type invocationResolver func(string) (tools.ToolDescriptor, bool)

func (r invocationResolver) Resolve(name string) (tools.ToolDescriptor, bool) {
	return r(name)
}

func (e *toolExecutor) resolverForRun(ctx context.Context, rc planner.RunContext) parallel.Resolver {
	trusted := steering.IsTrustedCompletionHook(ctx)
	view := rc.Catalog
	return invocationResolver(func(name string) (tools.ToolDescriptor, bool) {
		if !trusted {
			if view == nil {
				return tools.ToolDescriptor{}, false
			}
			visible, ok := view.Resolve(name)
			if !ok {
				return tools.ToolDescriptor{}, false
			}
			name = visible.Name
		}
		return tools.ResolveToolInvocation(ctx, e.cat, name)
	})
}

// callParallel dispatches a CallParallel decision (/
// AC-1..AC-4). The branches fan out concurrently through the shared
// parallel.Executor in NON-ATOMIC mode (AC-2): a branch whose tool fails
// to resolve or whose args fail Validate surfaces as that branch's error
// result, NOT a whole-call abort — so every provider tool_call_id can be
// answered. dispatchAll returns one Result per branch in branch-index
// order; this method assembles two aggregates:
//
//   - raw observation: the untruncated per-branch tool values, what the
//     trajectory persists as Step.Observation.
//   - llmObservation: each branch's value run through the same
//     projectForLLM discipline as the single-CallTool path (AC-3), so a
//     parallel observation with several heavy branches never trips the
//     LLM-edge ErrContextLeak guard. The prompt builder decomposes this
//     into N RoleTool messages (AC-9).
//
// Whole-call aborts that survive non-atomic mode — branch-count cap
// exceeded, missing identity, empty branch set, malformed join — come
// back as the Execute error and are surfaced verbatim (fail-loud per
// §13); the runloop wraps them as the step's error observation and the
// planner re-plans.
func (e *toolExecutor) callParallel(ctx context.Context, rc planner.RunContext, d planner.CallParallel) (any, any, error) {
	results, err := e.parallel.Execute(ctx, d, parallel.WithNonAtomicSetup(), parallel.WithResolver(e.resolverForRun(ctx, rc)))
	if err != nil && !errors.Is(err, tools.ErrInvocationCleanupFailed) {
		return nil, nil, fmt.Errorf("parallel dispatch: %w", err)
	}
	rawBranches, llmBranches, materializeErr := e.branchObservations(ctx, rc, d.Branches, results)
	if materializeErr != nil {
		return nil, nil, fmt.Errorf("parallel result materialization: %w", materializeErr)
	}
	return planner.ParallelObservation{Branches: rawBranches},
		planner.ParallelObservation{Branches: llmBranches}, errors.Join(err, invocationCleanupError(results))
}

func invocationCleanupError(results []parallel.Result) error {
	var required error
	for _, result := range results {
		if errors.Is(result.Err, tools.ErrInvocationCleanupFailed) {
			required = errors.Join(required, result.Err)
		}
	}
	return required
}

// branchObservations assembles the raw + LLM-projected per-branch
// observation slices from a set of parallel.Executor results. Each
// result carries its originating branch Index; the returned slices stay
// in the executor's returned order (branch-index order under JoinAll),
// and each entry's CallID is stamped from `branches[Index].CallID` so a
// downstream renderer can pair every provider tool_call_id with its
// answer. A branch error surfaces as that entry's Error (identical raw +
// LLM entry); a success gets its Value projected through the same
// heavy-content discipline the single-CallTool path applies, so a heavy
// branch never trips the LLM-edge context-leak guard. Shared by the
// CallParallel path and the Batch decision's tool half so both preserve
// the identical non-atomic, JoinAll-only native posture.
func (e *toolExecutor) branchObservations(ctx context.Context, rc planner.RunContext, branches []planner.CallTool, results []parallel.Result) (raw, llm []planner.ParallelBranchObservation, materializeErr error) {
	raw = make([]planner.ParallelBranchObservation, 0, len(results))
	llm = make([]planner.ParallelBranchObservation, 0, len(results))
	for _, r := range results {
		callID := ""
		if r.Index >= 0 && r.Index < len(branches) {
			callID = branches[r.Index].CallID
		}
		if r.Err != nil {
			// The same classification the single-call path stamps, so a
			// planner reading a parallel branch and a planner reading a
			// lone CallTool learn the same fact about the same failure.
			branchErr := planner.ParallelBranchObservation{
				CallID:     callID,
				Tool:       r.Tool,
				Index:      r.Index,
				Error:      r.Err.Error(),
				ErrorClass: observationClassOf(r.Err),
			}
			if mcpResult, ok := mcpResultFromError(r.Err); ok {
				if mcpResult.Value == nil && r.Result != nil {
					mcpResult = *r.Result
				}
				branchErr.Value = mcpResult.Value
				branchErr.Value, materializeErr = e.materializeContent(ctx, rc, branchErr.Value, r.Tool)
				if materializeErr != nil {
					return nil, nil, fmt.Errorf("branch %d error result: %w", r.Index, materializeErr)
				}
				setMCPResultValue(r.Err, branchErr.Value)
			}
			raw = append(raw, branchErr)
			llmBranch := branchErr
			llmBranch.Value = e.projectForLLM(ctx, rc, r.Tool, branchErr.Value)
			llm = append(llm, llmBranch)
			continue
		}
		var rawVal any
		if r.Result != nil {
			rawVal = r.Result.Value
			if rawVal == nil && len(r.Result.Meta) > 0 {
				rawVal = map[string]any{"meta": r.Result.Meta}
			}
		}
		rawVal, materializeErr = e.materializeContent(ctx, rc, rawVal, r.Tool)
		if materializeErr != nil {
			return nil, nil, fmt.Errorf("branch %d result: %w", r.Index, materializeErr)
		}
		raw = append(raw, planner.ParallelBranchObservation{
			CallID: callID,
			Tool:   r.Tool,
			Index:  r.Index,
			Value:  rawVal,
		})
		// Per-branch projection — heavy branch values get promoted to an
		// artifact-stub summary independently.
		llm = append(llm, planner.ParallelBranchObservation{
			CallID: callID,
			Tool:   r.Tool,
			Index:  r.Index,
			Value:  e.projectForLLM(ctx, rc, r.Tool, rawVal),
		})
	}
	return raw, llm, nil
}

// spawnTask dispatches a planner.SpawnTask.
//
// It maps the decision into a tasks.SpawnRequest under the run's
// identity triple (NEVER a global — CLAUDE.md §6) and calls Spawn. The
// spawned task's Kind defaults to KindBackground (the projector already
// defaults it); its ParentTaskID is the current run's task so the
// spawn-depth cap (AC-8) and the registry's cancel-cascade both see the
// lineage. A Spawn error (including ErrIdentityRequired) is surfaced as
// the step's error — never swallowed (§13).
//
//   - Non-retain-turn (Spec.RetainTurn == false): returns immediately
//     with {task_id, kind, status:"spawned"}. The per-task RunLoop driver
//     picks up the task.spawned event and drives the background sub-run;
//     the planner joins later by emitting AwaitTask.
//   - Retain-turn (Spec.RetainTurn == true): blocks (ctx-bounded) until
//     the spawned task reaches a terminal status, returning its outcome —
//     a synchronous spawn-and-join in one decision.
func (e *toolExecutor) spawnTask(ctx context.Context, rc planner.RunContext, d planner.SpawnTask) (any, any, error) {
	if e.tasks == nil {
		return nil, nil, fmt.Errorf("%w: SpawnTask (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported)
	}
	taskCtx, idErr := identity.With(ctx, rc.Quadruple.Identity)
	if idErr != nil {
		return nil, nil, fmt.Errorf("SpawnTask: attach identity: %w", idErr)
	}

	handle, kind, err := e.spawnOne(taskCtx, rc, d)
	if err != nil {
		return nil, nil, err
	}

	if d.Spec.RetainTurn {
		task, awaitErr := e.awaitTerminal(taskCtx, handle.ID)
		if awaitErr != nil {
			return nil, nil, fmt.Errorf("SpawnTask(retain-turn, %q): await: %w", handle.ID, awaitErr)
		}
		raw := taskOutcomeObservation(task)
		return raw, e.projectForLLM(ctx, rc, react.SpawnTaskToolName, raw), nil
	}

	raw := map[string]any{
		"task_id": string(handle.ID),
		"kind":    string(kind),
		"status":  "spawned",
	}
	return raw, raw, nil
}

// spawnOne performs the shared spawn-registration core both the plain
// SpawnTask path and the Batch decision's spawn half use: the
// recursion-guard depth check, the SpawnRequest build under the run's
// identity triple (NEVER a global — CLAUDE.md §6), and the registry
// Spawn call. `taskCtx` MUST already carry the run's identity (the
// caller attaches it once). The returned kind is the resolved task kind
// (defaulted to KindBackground) so the caller can surface it verbatim.
//
// Errors are returned as VALUES for the caller to dispose of per its
// atomicity posture: the plain SpawnTask path surfaces them as the
// step's fail-loud error; the Batch path records a registry reject
// (depth-cap exceeded, sealed group, malformed request) as THAT spawn's
// error observation while the rest of the batch proceeds (non-atomic
// per-branch — every call_id is answered).
func (e *toolExecutor) spawnOne(taskCtx context.Context, rc planner.RunContext, d planner.SpawnTask) (tasks.TaskHandle, tasks.TaskKind, error) {
	if rc.ToolAllowlist != nil && len(*rc.ToolAllowlist) == 0 {
		return tasks.TaskHandle{}, "", fmt.Errorf("%w: SpawnTask unavailable for a zero-tool run", steering.ErrDecisionShapeUnsupported)
	}
	// Recursion guard: the new task's depth is the parent chain depth + 1.
	// The parent is the current run's task (RunID doubles as the TaskID at
	// the dev layer). Reject loudly above the cap — never a silent drop.
	parentID := tasks.TaskID(rc.Quadruple.RunID)
	if depth := e.spawnChainDepth(taskCtx, parentID); depth+1 > e.maxSpawnDepth {
		return tasks.TaskHandle{}, "", fmt.Errorf(
			"SpawnTask: spawn would reach depth %d, exceeding planner.absolute_max_spawn_depth=%d (parent task %q)",
			depth+1, e.maxSpawnDepth, parentID)
	}

	kind := d.Kind
	if kind == "" {
		kind = tasks.KindBackground
	}
	req := tasks.SpawnRequest{
		Identity:          identity.Quadruple{Identity: rc.Quadruple.Identity},
		AgentID:           rc.ChildConfigAgentID,
		Kind:              kind,
		Description:       d.Spec.Description,
		Query:             d.Spec.Query,
		Priority:          d.Spec.Priority,
		GroupID:           d.GroupID,
		PropagateOnCancel: d.Spec.PropagateOnCancel,
		NotifyOnComplete:  true,
	}
	if rc.ToolAllowlist != nil {
		allowed := append([]string{}, (*rc.ToolAllowlist)...)
		req.ToolAllowlist = &allowed
	}
	// A child inherits its caller's effective run limits as a stricter-only
	// request: it may be bounded further by its own agent, never loosened.
	if limits := rc.Budget.RunLimits; !limits.IsZero() {
		req.RunLimits = &tasks.RunLimitsRequest{
			MaxDurationSeconds: int64((limits.MaxDuration + time.Second - 1) / time.Second),
			MaxTokens:          limits.MaxTokens,
		}
	}
	seen := make(map[string]struct{}, len(d.Spec.InputArtifactIDs))
	for _, id := range d.Spec.InputArtifactIDs {
		if _, ok := seen[id]; ok {
			return tasks.TaskHandle{}, "", fmt.Errorf("SpawnTask: duplicate artifact reference %q", id)
		}
		seen[id] = struct{}{}
	}
	if d.Spec.VirtualAgent == "" {
		if err := validateArtifactHints(d.Spec.InputArtifactIDs, d.Spec.InputArtifactDispositions); err != nil {
			return tasks.TaskHandle{}, "", err
		}
	}
	var refs map[string]*artifacts.ArtifactRef
	if len(d.Spec.InputArtifactIDs) > 0 {
		if e.artifacts == nil {
			return tasks.TaskHandle{}, "", ErrArtifactStoreUnavailable
		}
		scoped := artifacts.NewScoped(e.artifacts, artifacts.ArtifactScope{
			TenantID: rc.Quadruple.TenantID, UserID: rc.Quadruple.UserID, SessionID: rc.Quadruple.SessionID,
		})
		refs = make(map[string]*artifacts.ArtifactRef, len(d.Spec.InputArtifactIDs))
		for _, id := range d.Spec.InputArtifactIDs {
			ref, found, getErr := scoped.GetRef(taskCtx, id)
			if getErr != nil || !found || ref == nil {
				// Do not distinguish a missing id from a foreign id. The
				// scoped read key intentionally makes both not-found.
				return tasks.TaskHandle{}, "", fmt.Errorf("%w: %q", ErrArtifactRefNotFound, id)
			}
			refs[id] = ref
		}
		req.InputArtifactIDs = append([]string(nil), d.Spec.InputArtifactIDs...)
		// Ordinary children inherit references, while the runtime computes the
		// persisted disposition from the verified reference MIME and the
		// immutable per-run policy. Virtual children replace this map below.
		if d.Spec.VirtualAgent == "" {
			resolved, err := resolveChildDispositions(rc, d.Spec.InputArtifactIDs, d.Spec.InputArtifactDispositions, refs)
			if err != nil {
				return tasks.TaskHandle{}, "", err
			}
			req.InputArtifactDispositions = resolved
		}
	}
	if key := d.Spec.VirtualAgent; key != "" {
		if virtualagent.RunBindingFrom(taskCtx) != nil {
			return tasks.TaskHandle{}, "", virtualagent.ErrRecursion
		}
		frozen := virtualagent.FrozenMapFrom(taskCtx)
		if frozen == nil {
			return tasks.TaskHandle{}, "", virtualagent.ErrNoMap
		}
		if err := frozen.VerifyCurrent(taskCtx); err != nil {
			return tasks.TaskHandle{}, "", err
		}
		profile, ok := frozen.Profile(virtualagent.Key(key))
		if !ok {
			return tasks.TaskHandle{}, "", fmt.Errorf("%w: %q", virtualagent.ErrUnknown, key)
		}
		if err := virtualagent.ValidateProfile(profile); err != nil {
			return tasks.TaskHandle{}, "", fmt.Errorf("%w: %w", virtualagent.ErrInvalid, err)
		}
		binding, err := frozen.Bind(profile)
		if err != nil {
			return tasks.TaskHandle{}, "", err
		}
		req.AgentID = frozen.Owner
		req.VirtualAgent = &binding
		if len(req.InputArtifactIDs) > profile.InputCount {
			return tasks.TaskHandle{}, "", fmt.Errorf("%w: profile input_count=%d", ErrArtifactRefNotFound, profile.InputCount)
		}
		if len(profile.InputPatterns) > 0 {
			for _, id := range req.InputArtifactIDs {
				ref := refs[id]
				if ref == nil || !profileInputMatches(profile.InputPatterns, ref.Filename, ref.MimeType) {
					return tasks.TaskHandle{}, "", fmt.Errorf("%w: %q", ErrArtifactRefNotFound, id)
				}
			}
		}
		// Virtual-agent profiles own child input disposition. Never carry
		// planner/model hints into a virtual child; an empty profile value
		// deliberately leaves resolution to the validated runtime default.
		req.InputArtifactDispositions = nil
		if profile.InputDisposition != "" {
			req.InputArtifactDispositions = make(map[string]string, len(req.InputArtifactIDs))
			for _, id := range req.InputArtifactIDs {
				req.InputArtifactDispositions[id] = profile.InputDisposition
			}
		}
		if len(profile.OutputSchema) > 0 {
			req.OutputSchema = append(json.RawMessage(nil), profile.OutputSchema...)
		}
	}
	if parentID != "" {
		req.ParentTaskID = &parentID
	}
	handle, err := e.tasks.Spawn(taskCtx, req)
	if err != nil {
		return tasks.TaskHandle{}, "", fmt.Errorf("SpawnTask: registry spawn: %w", err)
	}
	return handle, kind, nil
}

func validateArtifactHints(ids []string, hints map[string]string) error {
	allowed := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		allowed[id] = struct{}{}
	}
	for id, raw := range hints {
		if _, ok := allowed[id]; !ok {
			return fmt.Errorf("SpawnTask: artifact disposition hint names an unforwarded artifact %q", id)
		}
		if _, err := planner.ParseDisposition(raw); err != nil {
			return fmt.Errorf("SpawnTask: artifact disposition hint %q: %w", id, err)
		}
	}
	return nil
}

func resolveChildDispositions(rc planner.RunContext, ids []string, hints map[string]string, refs map[string]*artifacts.ArtifactRef) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		ref := refs[id]
		if ref == nil {
			return nil, fmt.Errorf("%w: %q", ErrArtifactRefNotFound, id)
		}
		hint, err := planner.ParseDisposition(hints[id])
		if hints[id] == "" {
			hint = ""
		} else if err != nil {
			return nil, fmt.Errorf("SpawnTask: artifact disposition hint %q: %w", id, err)
		}
		resolved, _ := planner.ResolveDisposition(hint, rc.DispositionPolicy, ref.MimeType)
		effective, degradation := planner.EffectiveDisposition(resolved, ref.MimeType, rc.Catalog)
		if degradation != nil {
			return nil, fmt.Errorf("SpawnTask: artifact disposition %q degraded from %q to %q: %s", id, degradation.From, degradation.To, degradation.Reason)
		}
		out[id] = string(effective)
	}
	return out, nil
}

func profileInputMatches(patterns []string, filename, mime string) bool {
	for _, pattern := range patterns {
		if ok, err := path.Match(pattern, filename); err == nil && ok {
			return true
		}
		if ok, err := path.Match(pattern, mime); err == nil && ok {
			return true
		}
	}
	return false
}

// batch dispatches a heterogeneous Batch decision — a native
// multi-call response mixing catalog-tool branches with task spawns.
// Both halves inherit the native-path posture verbatim: the tool half
// fans out through the SAME parallel.Executor call callParallel uses
// (Join passed straight through — nil collapses to JoinAll; non-atomic
// per-branch dispatch, so a branch's resolve/validate failure becomes
// that branch's error result), and the spawn half registers through the
// SAME TaskRegistry.Spawn path SpawnTask uses (RetainTurn=false), with a
// spawn's registry reject becoming that spawn's error result. Every
// branch and every spawn is always answered — provider wire contracts
// require exactly one reply per call_id.
//
// Whole-batch loud rejection (a zero-side-effect structural pre-check —
// no tool branch dispatches, no group is created, no spawn registers) is
// reserved for STRUCTURAL invariants, each wrapped in ErrInvalidDecision:
// the combined-branch-count minimum, the tool-branch parallel cap, the
// operator-configurable spawn breadth cap (planner.max_batch_spawns),
// FailFast disagreement across the spawns that would auto-group, and a
// defensive re-check that no spawn carries RetainTurn=true. The
// auto-group's resolve-or-create is the ONLY registry side effect that
// precedes the spawn loop, and it runs AFTER a successful tool-half
// dispatch so a tool-half failure never orphans a memberless group; its
// own failure degrades to a per-spawn error, not a whole-batch abort.
// Auto-grouping: when two or more spawns share no explicit GroupID, ONE
// resolve-or-create group is assigned to each; an explicit GroupID is
// never overwritten, and a single ungrouped spawn keeps the registry's
// ad-hoc single-member-group path.
//
// The observation is a BatchObservation keyed by call_id / index and
// index-aligned to the declaration order of Tools and Spawns regardless
// of dispatch completion order, so reply reconstruction never depends on
// Go map iteration order. A spawn's observation is its REGISTRATION
// outcome ({task_id, group_id} or a registry-reject error), never a
// "not done yet" — the eventual result arrives later via the group-watch
// path.
func (e *toolExecutor) batch(ctx context.Context, rc planner.RunContext, d planner.Batch) (any, any, error) {
	// === Structural pre-checks: pure inspection of the decision, ZERO
	// side effects. A structural rejection dispatches no tool branch,
	// creates no group, and registers no spawn. All are wrapped in
	// ErrInvalidDecision for uniform classification.

	// Combined-branch-count invariant (the same one NewBatch enforces at
	// construction). Re-checked here because Decision is a sealed interface
	// any concrete planner can build against, and this executor is the one
	// shared dispatch boundary for all of them — a degenerate empty/one-
	// branch Batch reaching dispatch must fail loud, never a silent no-op.
	if len(d.Tools)+len(d.Spawns)+len(d.Progress) < 2 {
		return nil, nil, fmt.Errorf(
			"%w: Batch requires at least 2 combined branches, got %d tools + %d spawns",
			planner.ErrInvalidDecision, len(d.Tools), len(d.Spawns)+len(d.Progress))
	}
	// Tool-count breadth vs the shared parallel cap. A structural pre-check
	// here keeps an over-cap tool set a decision-level reject rather than a
	// mid-dispatch parallel abort surfaced from Execute — the whole-batch
	// loud-reject set stays exactly the structural invariants.
	if len(d.Tools) > planner.AbsoluteMaxParallel {
		return nil, nil, fmt.Errorf(
			"%w: Batch has %d tool branches, exceeding the parallel cap of %d",
			planner.ErrInvalidDecision, len(d.Tools), planner.AbsoluteMaxParallel)
	}

	// Spawn breadth cap: reject the WHOLE batch, never truncate to the
	// first N.
	if len(d.Spawns) > e.maxBatchSpawns {
		return nil, nil, fmt.Errorf(
			"%w: Batch has %d spawns, exceeding planner.max_batch_spawns=%d (the whole batch is rejected — no branch dispatches, no spawn registers)",
			planner.ErrInvalidDecision, len(d.Spawns), e.maxBatchSpawns)
	}

	// Defensive non-retain-turn re-check.
	for i, sp := range d.Spawns {
		if sp.Spec.RetainTurn {
			return nil, nil, fmt.Errorf(
				"%w: Batch spawn %d has RetainTurn=true (a turn-retaining spawn cannot ride a non-blocking batch dispatch)",
				planner.ErrInvalidDecision, i)
		}
	}

	// FailFast agreement across the spawns that would auto-group (no
	// explicit GroupID). The one auto-created group carries a SINGLE
	// FailFast value, so a disagreement among its would-be members is
	// ambiguous — reject the whole batch loud (still a zero-side-effect
	// structural reject: this runs BEFORE the tool half dispatches or the
	// group is created) rather than silently pick one.
	var autoIdx []int
	for i, sp := range d.Spawns {
		if sp.GroupID == "" {
			autoIdx = append(autoIdx, i)
		}
	}
	autoGroup := len(autoIdx) >= 2
	if autoGroup {
		want := d.Spawns[autoIdx[0]].Spec.FailFast
		for _, i := range autoIdx[1:] {
			if d.Spawns[i].Spec.FailFast != want {
				return nil, nil, fmt.Errorf(
					"%w: Batch FailFast disagreement across auto-grouped spawns (spawn %d=%t vs spawn %d=%t); the one auto-created group cannot honour both",
					planner.ErrInvalidDecision, autoIdx[0], want, i, d.Spawns[i].Spec.FailFast)
			}
		}
	}

	// Attach identity once for every spawn-side registry call (the tool
	// half reads the run's quadruple from the caller's ctx, exactly as
	// callParallel does).
	var taskCtx context.Context
	if len(d.Spawns) > 0 {
		if e.tasks == nil {
			return nil, nil, fmt.Errorf("%w: Batch spawns (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported)
		}
		var idErr error
		taskCtx, idErr = identity.With(ctx, rc.Quadruple.Identity)
		if idErr != nil {
			return nil, nil, fmt.Errorf("batch: attach identity: %w", idErr)
		}
	}
	var progressReporter tasks.ProgressReporter
	if len(d.Progress) > 0 {
		rr, ok := e.tasks.(tasks.ProgressReporterRegistry)
		if !ok {
			return nil, nil, fmt.Errorf("%w: task progress reporter unavailable", planner.ErrInvalidDecision)
		}
		var err error
		progressReporter, err = rr.ProgressReporter(ctx, tasks.TaskID(rc.Quadruple.RunID))
		if err != nil {
			return nil, nil, fmt.Errorf("dispatch task progress: %w", err)
		}
	}

	var raw, llm planner.BatchObservation

	// === Tools half — dispatched BEFORE any spawn-side registry side
	// effect. A tool-half whole-call error (a malformed Join, a pause
	// mid-dispatch, a missing-identity ctx — the over-cap case is
	// pre-checked above) surfaces here BEFORE the auto-group is created or
	// any spawn registers, so a tool-half failure can never orphan a
	// memberless auto-group. In non-atomic mode these setup errors abort
	// before any branch goroutine fires, so a rejected tool half runs no
	// branch either.
	if len(d.Tools) > 0 {
		results, err := e.parallel.Execute(ctx,
			planner.CallParallel{Branches: d.Tools, Join: d.Join},
			parallel.WithNonAtomicSetup(),
			parallel.WithResolver(e.resolverForRun(ctx, rc)))
		if err != nil && !errors.Is(err, tools.ErrInvocationCleanupFailed) {
			return nil, nil, fmt.Errorf("batch tool dispatch: %w", err)
		}
		var materializeErr error
		raw.Tools, llm.Tools, materializeErr = e.branchObservations(ctx, rc, d.Tools, results)
		if materializeErr != nil {
			return nil, nil, fmt.Errorf("batch tool result materialization: %w", materializeErr)
		}
		if requiredErr := errors.Join(err, invocationCleanupError(results)); requiredErr != nil {
			return raw, llm, requiredErr
		}
	}
	if err := tools.CheckInvocationFence(ctx); err != nil {
		return raw, llm, err
	}

	// Persist progress only after every structural validation has passed and
	// the tool half's setup/dispatch has succeeded. An invalid batch must not
	// leave durable progress behind, while observations retain the native
	// call-ID/index pairing for replay.
	if len(d.Progress) > 0 {
		progressObs := make([]planner.BatchProgressObservation, 0, len(d.Progress))
		for i, p := range d.Progress {
			o := planner.BatchProgressObservation{CallID: p.CallID, Index: i}
			res, err := progressReporter.ReportProgress(ctx, tasks.ReportProgressRequest{Fraction: p.Fraction, Phase: p.Phase, Message: p.Message, Tags: p.Tags})
			if err != nil {
				o.Error = err.Error()
			} else {
				o.Recorded, o.Emitted = res.Recorded, res.Emitted
			}
			progressObs = append(progressObs, o)
		}
		raw.Progress, llm.Progress = progressObs, progressObs
	}

	// === Auto-group creation: ONE ResolveOrCreateGroup for the ungrouped
	// set, created AFTER a successful tool-half dispatch so a tool-half
	// failure above never leaves an orphaned group. Group creation failing
	// here degrades to a per-spawn error on every auto-grouped spawn (via
	// spawnOne's own reject path below) rather than a whole-batch abort —
	// whole-batch rejection stays reserved for the structural invariants.
	var autoGroupID tasks.TaskGroupID
	var autoGroupErr error
	if autoGroup {
		grp, gErr := e.tasks.ResolveOrCreateGroup(taskCtx, tasks.GroupRequest{
			SessionID:   rc.Quadruple.Identity,
			OwnerTaskID: tasks.TaskID(rc.Quadruple.RunID),
			FailFast:    d.Spawns[autoIdx[0]].Spec.FailFast,
			Description: "batch auto-group",
		})
		if gErr != nil {
			autoGroupErr = fmt.Errorf("batch: auto-group ResolveOrCreateGroup: %w", gErr)
		} else {
			autoGroupID = grp.ID
		}
	}

	// --- Spawns half (non-atomic per-branch) ---
	if len(d.Spawns) > 0 {
		spawnObs := make([]planner.BatchSpawnObservation, len(d.Spawns))
		for i, sp := range d.Spawns {
			obs := planner.BatchSpawnObservation{CallID: sp.CallID, Index: i}
			toReg := sp
			isAutoMember := autoGroup && sp.GroupID == ""
			switch {
			case isAutoMember && autoGroupErr != nil:
				// The auto-group could not be created — every auto-grouped
				// spawn's registration fails as a value (per-branch, never a
				// whole-batch abort); explicit-GroupID spawns still register.
				obs.Error = autoGroupErr.Error()
			default:
				if isAutoMember {
					toReg.GroupID = autoGroupID
				}
				handle, _, err := e.spawnOne(taskCtx, rc, toReg)
				if err != nil {
					// Per-branch error-as-value: this spawn's registry reject
					// is recorded; the rest of the batch proceeds.
					obs.Error = err.Error()
				} else {
					obs.TaskID = string(handle.ID)
					obs.GroupID = string(toReg.GroupID)
				}
			}
			spawnObs[i] = obs
		}
		// Registration outcomes are compact ({task_id, group_id} or an
		// error) — no heavy content to project — so both observations
		// carry the same spawn slice.
		raw.Spawns = spawnObs
		llm.Spawns = spawnObs
	}

	return raw, llm, nil
}

// awaitTask dispatches a planner.AwaitTask: it
// blocks (ctx-bounded) until the named task reaches a terminal status,
// then returns its answer-envelope / error as the observation. Get
// enforces identity scope, so a cross-session / cross-tenant task id
// surfaces as a not-found error observation (AC-11) rather than leaking.
func (e *toolExecutor) awaitTask(ctx context.Context, rc planner.RunContext, d planner.AwaitTask) (any, any, error) {
	if e.tasks == nil {
		return nil, nil, fmt.Errorf("%w: AwaitTask (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported)
	}
	if d.TaskID == "" {
		return nil, nil, errors.New("AwaitTask: TaskID is empty")
	}
	taskCtx, idErr := identity.With(ctx, rc.Quadruple.Identity)
	if idErr != nil {
		return nil, nil, fmt.Errorf("AwaitTask: attach identity: %w", idErr)
	}
	task, err := e.awaitTerminal(taskCtx, d.TaskID)
	if err != nil {
		return nil, nil, fmt.Errorf("AwaitTask(%q): %w", d.TaskID, err)
	}
	raw := taskOutcomeObservation(task)
	return raw, e.projectForLLM(ctx, rc, react.AwaitTaskToolName, raw), nil
}

// awaitTerminal polls the registry for `id` until it reaches a terminal
// status (Complete / Failed / Cancelled) or `ctx` is done. The ctx-done
// path returns the ctx error so a never-terminating child surfaces as a
// deadline error observation rather than a hang (the runloop wraps it;
// the planner re-plans). The poll cadence is spawnAwaitPollInterval.
func (e *toolExecutor) awaitTerminal(ctx context.Context, id tasks.TaskID) (*tasks.Task, error) {
	ticker := time.NewTicker(spawnAwaitPollInterval)
	defer ticker.Stop()
	for {
		task, err := e.tasks.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		switch task.Status {
		case tasks.StatusComplete, tasks.StatusFailed, tasks.StatusCancelled:
			return task, nil
		default:
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// spawnChainDepth returns the number of ParentTaskID hops from `id` up to
// the root: a top-level (foreground) task has depth 0, a task spawned
// from it has depth 1, and so on. The walk is bounded to maxSpawnDepth+1
// iterations so a corrupt or cyclic parent chain cannot loop unbounded; a
// Get error mid-walk stops the walk and returns the count so far
// (best-effort — the cap still bounds creation at the spawn site).
func (e *toolExecutor) spawnChainDepth(ctx context.Context, id tasks.TaskID) int {
	depth := 0
	cur := id
	for cur != "" && depth <= e.maxSpawnDepth {
		task, err := e.tasks.Get(ctx, cur)
		if err != nil || task == nil || task.ParentTaskID == nil {
			break
		}
		depth++
		cur = *task.ParentTaskID
	}
	return depth
}

// isOwnDescendant reports whether targetID is a task the calling run
// spawned, directly or transitively: it walks targetID's ParentTaskID
// chain upward and returns true iff callerID appears in that chain. The
// walk is bounded to maxSpawnDepth+1 hops (the same bound spawnChainDepth
// uses) so a corrupt or cyclic parent chain cannot loop unbounded.
// targetID == callerID returns FALSE — a run's own task is not a
// descendant, and neither task meta-tool is a self-control surface. A Get
// error mid-walk stops the walk and returns false: an unresolvable
// lineage is treated as out-of-scope (fail closed), never permitted. ctx
// MUST already carry the run's identity so the Get calls are
// identity-scoped (the registry's own visibility check is thus additive,
// not replaced — CLAUDE.md §6).
func (e *toolExecutor) isOwnDescendant(ctx context.Context, targetID, callerID tasks.TaskID) bool {
	if targetID == "" || callerID == "" || targetID == callerID {
		return false
	}
	cur := targetID
	for hops := 0; cur != "" && hops <= e.maxSpawnDepth; hops++ {
		task, err := e.tasks.Get(ctx, cur)
		if err != nil || task == nil || task.ParentTaskID == nil {
			return false
		}
		parent := *task.ParentTaskID
		if parent == callerID {
			return true
		}
		cur = parent
	}
	return false
}

// taskStatus dispatches a planner.TaskStatusQuery — the model observing
// the background tasks its own run spawned. Identity is attached exactly
// like spawnTask / awaitTask (never a global — CLAUDE.md §6).
//
// With TaskIDs == nil it walks the caller's own descendant subtree (BFS
// over TaskRegistry.List filtered by ParentID, bounded by maxSpawnDepth
// levels) — those ids are own descendants by construction, so no
// per-id scope check is needed. With TaskIDs non-empty, EVERY named id is
// descendant-scope-checked (isOwnDescendant) BEFORE any Get; one
// out-of-scope id fails the WHOLE call loud with ErrTaskNotOwnDescendant
// (atomic validation, matching CallParallel's "any branch's invalid args
// fails the whole call" precedent — never a silent partial result that
// quietly omits ids the caller can't see).
//
// Each row is {task_id, status, description, group_id}; group_id is
// resolved from the caller's identity-scoped ListGroups reverse index
// (the same derivation the tasks/protocol registry projector uses — no
// Task.GroupID field exists on the persisted record).
func (e *toolExecutor) taskStatus(ctx context.Context, rc planner.RunContext, d planner.TaskStatusQuery) (any, any, error) {
	if e.tasks == nil {
		return nil, nil, fmt.Errorf("%w: TaskStatusQuery (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported)
	}
	taskCtx, idErr := identity.With(ctx, rc.Quadruple.Identity)
	if idErr != nil {
		return nil, nil, fmt.Errorf("TaskStatusQuery: attach identity: %w", idErr)
	}
	callerID := tasks.TaskID(rc.Quadruple.RunID)

	var ids []tasks.TaskID
	if len(d.TaskIDs) == 0 {
		collected, cErr := e.collectDescendants(taskCtx, rc.Quadruple.Identity, callerID)
		if cErr != nil {
			return nil, nil, fmt.Errorf("TaskStatusQuery: collect descendants: %w", cErr)
		}
		ids = collected
	} else {
		for _, id := range d.TaskIDs {
			if !e.isOwnDescendant(taskCtx, id, callerID) {
				return nil, nil, fmt.Errorf("%w: id=%q (caller run task %q)", ErrTaskNotOwnDescendant, id, callerID)
			}
		}
		ids = d.TaskIDs
	}

	groupOf, err := e.taskGroupIndex(taskCtx, rc.Quadruple.Identity)
	if err != nil {
		return nil, nil, fmt.Errorf("TaskStatusQuery: group index: %w", err)
	}

	rows := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		task, gErr := e.tasks.Get(taskCtx, id)
		if gErr != nil {
			return nil, nil, fmt.Errorf("TaskStatusQuery: get %q: %w", id, gErr)
		}
		rows = append(rows, map[string]any{
			"task_id":     string(task.ID),
			"status":      string(task.Status),
			"description": task.Description,
			"group_id":    string(groupOf[task.ID]),
		})
	}
	raw := map[string]any{"tasks": rows}
	return raw, raw, nil
}

// cancelTask dispatches a planner.CancelTask — the model cancelling one
// task its own run spawned. It descendant-scope-checks d.TaskID against
// the calling run's task (isOwnDescendant) BEFORE touching the registry,
// then calls TaskRegistry.Cancel and returns {task_id, cancelled}. A
// target outside the run's lineage fails loud with
// ErrTaskNotOwnDescendant (never a bare not-found). Cancel's own
// (bool, error) contract is idempotent on a terminal target — cancelling
// an already-terminal descendant returns cancelled:false, not an error.
// A direct cancel is never gated on the target's own PropagateOnCancel:
// isolate detaches a task from an ANCESTOR's cascade, never from the
// spawning run's own CancelTask. Identity is attached exactly like
// spawnTask / awaitTask (never a global — CLAUDE.md §6).
func (e *toolExecutor) cancelTask(ctx context.Context, rc planner.RunContext, d planner.CancelTask) (any, any, error) {
	if e.tasks == nil {
		return nil, nil, fmt.Errorf("%w: CancelTask (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported)
	}
	if d.TaskID == "" {
		return nil, nil, errors.New("CancelTask: TaskID is empty")
	}
	taskCtx, idErr := identity.With(ctx, rc.Quadruple.Identity)
	if idErr != nil {
		return nil, nil, fmt.Errorf("CancelTask: attach identity: %w", idErr)
	}
	callerID := tasks.TaskID(rc.Quadruple.RunID)
	if !e.isOwnDescendant(taskCtx, d.TaskID, callerID) {
		return nil, nil, fmt.Errorf("%w: id=%q (caller run task %q)", ErrTaskNotOwnDescendant, d.TaskID, callerID)
	}
	cancelled, err := e.tasks.Cancel(taskCtx, d.TaskID, d.Reason)
	if err != nil {
		return nil, nil, fmt.Errorf("CancelTask(%q): %w", d.TaskID, err)
	}
	raw := map[string]any{
		"task_id":   string(d.TaskID),
		"cancelled": cancelled,
	}
	return raw, raw, nil
}

// steerTask dispatches a planner.SteerTask — the model steering one task
// its own run spawned by enqueuing a free-text directive onto that
// descendant's per-sub-run steering inbox, the SAME inbox the operator's
// steering targets (no second steering channel — CLAUDE.md §13). It
// descendant-scope-checks d.TaskID against the calling run's task
// (isOwnDescendant) BEFORE touching the inbox; a target outside the run's
// lineage — including a sibling run's task in the same session — fails loud
// with ErrTaskNotOwnDescendant. The operator's control surface always
// supersedes: it reaches any task through the same inbox with its own
// scope. Steering a terminal descendant whose inbox has been retired
// returns {steered: false}, not an error (idempotent-on-terminal, mirroring
// _cancel_task). Identity is attached exactly like cancelTask (never a
// global — CLAUDE.md §6).
func (e *toolExecutor) steerTask(ctx context.Context, rc planner.RunContext, d planner.SteerTask) (any, any, error) {
	inbox, descQuad, live, err := e.resolveDescendantInbox(ctx, rc, d.TaskID, "SteerTask")
	if err != nil {
		return nil, nil, err
	}
	if !live {
		return controlOutcome(d.TaskID, "steered", false), controlOutcome(d.TaskID, "steered", false), nil
	}
	payload := map[string]any{
		"directive":  d.Directive,
		"source":     "agent",
		"issuer_run": rc.Quadruple.RunID,
	}
	done, eqErr := e.enqueueDescendantControl(inbox, descQuad, rc, steering.ControlInjectContext, payload)
	if eqErr != nil {
		return nil, nil, fmt.Errorf("SteerTask(%q): %w", d.TaskID, eqErr)
	}
	raw := controlOutcome(d.TaskID, "steered", done)
	return raw, raw, nil
}

// pauseTask dispatches a planner.PauseTask — the model pausing one task
// its own run spawned by enqueuing a PAUSE control onto that descendant's
// steering inbox, which the descendant's own RunLoop routes through the
// Runtime's unified pause/resume primitive (RFC §3.3). This adds NO new
// pause mechanism — it is a new planner-facing PRODUCER of the existing
// primitive, exactly the operator's PAUSE entry point. Pausing a
// descendant NEVER pauses the run issuing the verb: only the resolved
// descendant's inbox receives the control. Descendant-scope enforcement
// and the terminal/idempotent contract are identical to steerTask.
//
// The agent-supplied PAUSE payload is validated against the fail-loud
// serialization contract (trajectory.ErrUnserializable — CLAUDE.md §5)
// BEFORE enqueue, so a non-encodable payload leaf never rides the control
// silently. This guards the AGENT payload only; the descendant's own run
// state (its trajectory) is serialized fail-loud DOWNSTREAM, unchanged, by
// the unified primitive itself when the descendant's RunLoop parks it
// through pauseresume.Coordinator.Request — this dispatch edge does not
// (and cannot) inspect the descendant's run state. Identity is attached
// exactly like cancelTask (never a global — CLAUDE.md §6).
func (e *toolExecutor) pauseTask(ctx context.Context, rc planner.RunContext, d planner.PauseTask) (any, any, error) {
	inbox, descQuad, live, err := e.resolveDescendantInbox(ctx, rc, d.TaskID, "PauseTask")
	if err != nil {
		return nil, nil, err
	}
	if !live {
		return controlOutcome(d.TaskID, "paused", false), controlOutcome(d.TaskID, "paused", false), nil
	}
	payload := map[string]any{
		"source":     "agent",
		"issuer_run": rc.Quadruple.RunID,
	}
	if d.Reason != "" {
		payload["reason"] = d.Reason
	}
	// Honor the unified pause/resume primitive's fail-loud serialization
	// contract at the dispatch edge: a pause payload carrying a
	// non-JSON-encodable leaf raises trajectory.ErrUnserializable loud, the
	// same contract Coordinator.Request enforces on a pause record's
	// payload — never a silent drop (CLAUDE.md §5, §13).
	if verr := validatePausePayload(payload); verr != nil {
		return nil, nil, fmt.Errorf("PauseTask(%q): %w", d.TaskID, verr)
	}
	done, eqErr := e.enqueueDescendantControl(inbox, descQuad, rc, steering.ControlPause, payload)
	if eqErr != nil {
		return nil, nil, fmt.Errorf("PauseTask(%q): %w", d.TaskID, eqErr)
	}
	raw := controlOutcome(d.TaskID, "paused", done)
	return raw, raw, nil
}

// resumeTask dispatches a planner.ResumeTask — the model resuming one
// paused task its own run spawned by enqueuing a RESUME control onto that
// descendant's steering inbox, which the descendant's RunLoop routes
// through the SAME unified pause/resume primitive pauseTask parks it with
// (RFC §3.3). A non-empty Directive rides the resume via the RESUME
// control's payload, which the descendant's RunLoop forwards to
// pauseresume.Coordinator.Resume's `payload` parameter (the existing
// resume-payload seam merged into the pause record — no new mechanism).
// Descendant-scope enforcement and the terminal/idempotent contract are
// identical to steerTask. The agent-supplied RESUME payload is validated
// against the fail-loud serialization contract BEFORE enqueue (the same
// agent-payload guard pauseTask applies — see its godoc). Identity is
// attached exactly like cancelTask (never a global — CLAUDE.md §6).
func (e *toolExecutor) resumeTask(ctx context.Context, rc planner.RunContext, d planner.ResumeTask) (any, any, error) {
	inbox, descQuad, live, err := e.resolveDescendantInbox(ctx, rc, d.TaskID, "ResumeTask")
	if err != nil {
		return nil, nil, err
	}
	if !live {
		return controlOutcome(d.TaskID, "resumed", false), controlOutcome(d.TaskID, "resumed", false), nil
	}
	payload := map[string]any{
		"source":     "agent",
		"issuer_run": rc.Quadruple.RunID,
	}
	if d.Directive != "" {
		payload["directive"] = d.Directive
	}
	if verr := validatePausePayload(payload); verr != nil {
		return nil, nil, fmt.Errorf("ResumeTask(%q): %w", d.TaskID, verr)
	}
	done, eqErr := e.enqueueDescendantControl(inbox, descQuad, rc, steering.ControlResume, payload)
	if eqErr != nil {
		return nil, nil, fmt.Errorf("ResumeTask(%q): %w", d.TaskID, eqErr)
	}
	raw := controlOutcome(d.TaskID, "resumed", done)
	return raw, raw, nil
}

// resolveDescendantInbox is the shared front half of steer/pause/resume:
// it fails loud when the steering Registry or TaskRegistry is not wired,
// attaches the run's identity (never a global — CLAUDE.md §6), enforces
// the descendant-scope guard (isOwnDescendant — reused verbatim from the
// task observation/cancel controls, ONE guard, ONE sentinel), and resolves
// the descendant's live per-sub-run steering inbox.
//
// The descendant task id doubles as its run id at this layer (RFC §6.8),
// so the inbox is keyed by the run's identity triple with RunID == the
// task id. It returns live=false (with a nil error) when the descendant's
// inbox has been retired — the run reached a terminal state — so callers
// surface the idempotent-on-terminal {..: false} outcome instead of an
// error, mirroring _cancel_task. An out-of-scope target, a missing
// registry, or an identity-attach failure is returned as a loud error.
func (e *toolExecutor) resolveDescendantInbox(ctx context.Context, rc planner.RunContext, targetID tasks.TaskID, verb string) (*steering.Inbox, identity.Quadruple, bool, error) {
	if e.steer == nil {
		return nil, identity.Quadruple{}, false, fmt.Errorf("%w: %s (no steering Registry wired)", steering.ErrDecisionShapeUnsupported, verb)
	}
	if e.tasks == nil {
		return nil, identity.Quadruple{}, false, fmt.Errorf("%w: %s (no TaskRegistry wired)", steering.ErrDecisionShapeUnsupported, verb)
	}
	if targetID == "" {
		return nil, identity.Quadruple{}, false, fmt.Errorf("%s: TaskID is empty", verb)
	}
	taskCtx, idErr := identity.With(ctx, rc.Quadruple.Identity)
	if idErr != nil {
		return nil, identity.Quadruple{}, false, fmt.Errorf("%s: attach identity: %w", verb, idErr)
	}
	callerID := tasks.TaskID(rc.Quadruple.RunID)
	if !e.isOwnDescendant(taskCtx, targetID, callerID) {
		return nil, identity.Quadruple{}, false, fmt.Errorf("%w: id=%q (caller run task %q)", ErrTaskNotOwnDescendant, targetID, callerID)
	}
	descQuad := identity.Quadruple{Identity: rc.Quadruple.Identity, RunID: string(targetID)}
	inbox, err := e.steer.Lookup(descQuad)
	if err != nil {
		if errors.Is(err, steering.ErrInboxNotFound) {
			return nil, descQuad, false, nil
		}
		return nil, identity.Quadruple{}, false, fmt.Errorf("%s: resolve inbox for %q: %w", verb, targetID, err)
	}
	return inbox, descQuad, true, nil
}

// enqueueDescendantControl enqueues one agent-issued ControlEvent onto a
// descendant's steering inbox. The event's Identity is the descendant's
// run quadruple (Enqueue rejects a mismatch — an event for run A must
// never land on run B's inbox). The agent acts with the run owner's
// authority over its OWN descendants — never admin, never cross-tenant —
// so it presents ScopeOwnerUser under the run's own tenant; the descendant
// is in the same session, so the steering scope check passes while the
// operator's higher scope still supersedes. A retire that races the
// enqueue (ErrInboxNotFound) collapses to the idempotent-on-terminal
// done=false outcome rather than a loud error.
func (e *toolExecutor) enqueueDescendantControl(inbox *steering.Inbox, descQuad identity.Quadruple, rc planner.RunContext, ctype steering.ControlType, payload map[string]any) (bool, error) {
	err := inbox.Enqueue(steering.ControlEvent{
		Type:         ctype,
		Identity:     descQuad,
		CallerScope:  steering.ScopeOwnerUser,
		CallerTenant: rc.Quadruple.TenantID,
		Payload:      payload,
	})
	if err != nil {
		if errors.Is(err, steering.ErrInboxNotFound) {
			// The descendant's inbox was retired between Lookup and Enqueue
			// (its run ended). Idempotent-on-terminal — not an error.
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// controlOutcome builds the compact observation the planner reads for a
// steer/pause/resume dispatch: {task_id, <field>} where <field> is
// steered / paused / resumed. done=false is the idempotent-on-terminal
// signal (the descendant's run had already ended), never an error.
func controlOutcome(taskID tasks.TaskID, field string, done bool) map[string]any {
	return map[string]any{
		"task_id": string(taskID),
		field:     done,
	}
}

// validatePausePayload enforces the fail-loud serialization contract on
// the AGENT-supplied pause / resume control payload: a non-JSON-encodable
// leaf surfaces trajectory.ErrUnserializable naming the offending field
// path, mirroring the contract pauseresume.Coordinator.Request applies to
// a pause record's payload (CLAUDE.md §5, §11) — never a silent
// dropped-context pause.
//
// Scope note: this guards only the payload THIS dispatch edge constructs
// from the agent's decision (source / issuer_run / reason|directive). The
// descendant's own run-state serialization — the trajectory checkpointed
// when the descendant actually parks — is enforced fail-loud DOWNSTREAM by
// the unified primitive (Coordinator.Request) inside the descendant's
// RunLoop, unchanged; the parent verb neither sees nor re-enforces it.
func validatePausePayload(payload map[string]any) error {
	return trajectory.ValidateEncodable(payload, "PauseRecord.payload")
}

// collectDescendants returns the ids of every task in the caller's own
// descendant subtree — a BFS over TaskRegistry.List filtered by ParentID
// starting from callerID, bounded to maxSpawnDepth levels of descent (the
// same depth the spawn tree is already capped at; no new cap is
// introduced). The caller's own task is NOT included — it is not a
// descendant of itself. ctx MUST carry the run's identity so List is
// identity-scoped.
func (e *toolExecutor) collectDescendants(ctx context.Context, sessionID identity.Identity, callerID tasks.TaskID) ([]tasks.TaskID, error) {
	var out []tasks.TaskID
	frontier := []tasks.TaskID{callerID}
	seen := map[tasks.TaskID]struct{}{callerID: {}}
	for level := 0; level < e.maxSpawnDepth && len(frontier) > 0; level++ {
		var next []tasks.TaskID
		for _, parent := range frontier {
			pid := parent
			children, err := e.tasks.List(ctx, sessionID, tasks.TaskFilter{ParentID: &pid})
			if err != nil {
				return nil, err
			}
			for _, c := range children {
				if _, dup := seen[c.ID]; dup {
					continue
				}
				seen[c.ID] = struct{}{}
				out = append(out, c.ID)
				next = append(next, c.ID)
			}
		}
		frontier = next
	}
	return out, nil
}

// taskGroupIndex builds the task→group reverse index the status rows use
// for their group_id column, mirroring the tasks/protocol registry
// projector's "Group enrichment" derivation: ListGroups is
// identity-scoped; a registry without group support returns an empty
// slice, so an absent membership is the honest "" default, never a silent
// degradation of a known value. ctx MUST carry the run's identity.
func (e *toolExecutor) taskGroupIndex(ctx context.Context, sessionID identity.Identity) (map[tasks.TaskID]tasks.TaskGroupID, error) {
	groups, err := e.tasks.ListGroups(ctx, sessionID, nil)
	if err != nil {
		return nil, err
	}
	groupOf := make(map[tasks.TaskID]tasks.TaskGroupID, len(groups))
	for _, g := range groups {
		for _, member := range g.Members {
			groupOf[member] = g.ID
		}
	}
	return groupOf, nil
}

// taskOutcomeObservation projects a terminal task record into the
// planner-readable observation for AwaitTask / retain-turn SpawnTask.
// The answer envelope on Result.Value is JSON — the per-task driver's
// [planner.AnswerEnvelope] `{answer, finish_reason, tool_calls_seen}`
// shape (exported for run-loop drivers). The additive `answer_payload`
// key rides this projection whenever the awaited task carried an output
// schema: a `start` request with `output_schema` set produces a
// validated `answer_payload` on the task envelope, and this generic
// parse surfaces it to the awaiting parent with no shape change. It is
// embedded parsed-generic (not as the typed struct) so the planner sees
// structured data rather than a JSON-string AND so non-envelope
// Result.Values (a TaskResult is not guaranteed to be an envelope)
// round-trip without field loss. A failed / cancelled task carries its
// error code + message instead (a schema-invalid answer fails the task
// with the `output_invalid` code, which the parent observes here). A
// large `answer_payload` rides the SAME heavy-output offload the rest of
// this projection path already applies (see `projectForLLM` below) — no
// second content-size mechanism.
func taskOutcomeObservation(task *tasks.Task) any {
	out := map[string]any{
		"task_id": string(task.ID),
		"status":  string(task.Status),
	}
	if task.Result != nil && len(task.Result.Value) > 0 {
		var v any
		if err := json.Unmarshal(task.Result.Value, &v); err == nil {
			out["result"] = v
		} else {
			out["result"] = string(task.Result.Value)
		}
	}
	if task.Error != nil {
		out["error"] = map[string]any{
			"code":    task.Error.Code,
			"message": task.Error.Message,
		}
	}
	return out
}

// projectForLLM applies heavy-content discipline to the tool
// result before it reaches the planner's next-step renderer. When the
// JSON encoding is small enough (< heavyThreshold), the projection is
// the raw value (the planner sees the full result). When it exceeds
// the threshold, the projection is a summary map referencing an
// ArtifactRef stored in the artifact store — the planner sees a small
// representation + a stable id it can mention in its Finish answer.
//
// If artifact storage is unavailable OR fails, the projection
// degrades to a truncated string preview. We log a Warn (silent
// degradation is forbidden) but do not fail the run — losing a
// tool's full result is recoverable in the planner's eyes.
func (e *toolExecutor) projectForLLM(ctx context.Context, rc planner.RunContext, tool string, raw any) any {
	if raw == nil {
		return raw
	}
	encoded, encErr := json.Marshal(raw)
	if encErr != nil {
		// Marshaling failure: hand the planner a summary string so
		// SOMETHING lands — silent context loss is §13-forbidden.
		return map[string]any{
			"tool":  tool,
			"error": fmt.Sprintf("observation could not be JSON-encoded: %v", encErr),
		}
	}
	size := len(encoded)
	if size < e.heavyThreshold {
		return raw
	}
	// Heavy result — promote to artifact store.
	if e.artifacts == nil {
		// No artifact store wired (degraded stack) — truncate
		// loudly so the operator can see exactly what was elided.
		e.logger.Warn("dispatch: heavy tool result without artifact store; truncating",
			slog.String("tool", tool),
			slog.Int("size_bytes", size))
		return HeavyTruncationSummary(tool, raw, encoded, size, "")
	}
	scope := artifacts.ArtifactScope{
		TenantID:  rc.Quadruple.TenantID,
		UserID:    rc.Quadruple.UserID,
		SessionID: rc.Quadruple.SessionID,
	}
	// W6: stamp `created_at` on the Source map so the
	// Protocol wire layer's `extractCreatedAt` populates the row with
	// a real timestamp. Without this the Console renders the Go
	// zero-value `0001-01-01T00:00:00Z` for every heavy-promoted
	// artifact. The wire layer accepts a time.Time directly.
	ref, putErr := e.artifacts.PutText(ctx, scope, string(encoded), artifacts.PutOpts{
		Filename: fmt.Sprintf("tool-result-%s.json", tool),
		MimeType: "application/json",
		Source: map[string]any{
			// stamp the canonical `source`
			// discriminator so artifacts.list and the session-artifact
			// manifest project a real provenance ("tool") instead of a
			// blank source. The `tool`/`producer` keys stay for the
			// originating-tool name. The `producer` value is preserved
			// verbatim from the pre-110a executor (byte-for-byte
			// provenance parity — pre-existing consumers may key on it).
			"source":     "tool",
			"producer":   "dev-tool-executor",
			"tool":       tool,
			"run_id":     rc.Quadruple.RunID,
			"created_at": time.Now().UTC(),
		},
	})
	if putErr != nil {
		e.logger.Warn("dispatch: artifact PutText failed; truncating",
			slog.String("tool", tool),
			slog.Int("size_bytes", size),
			slog.String("err", putErr.Error()))
		return HeavyTruncationSummary(tool, raw, encoded, size, "")
	}
	return HeavyTruncationSummary(tool, raw, encoded, size, ref.ID)
}

// previewFieldMaxBytes caps each top-level field's serialized form in
// the field-aware preview. Fields whose serialized value exceeds this
// budget are replaced with a `[omitted: N bytes]` sentinel so they
// still appear as keys (the model sees what's available) but don't
// blow the preview budget. 1 KiB is chosen as the threshold because
// it captures normal scalar fields (numbers, short strings, small
// arrays of tags/categories) but prunes nested heavy objects like
// yt-dlp's `automatic_captions`, `formats`, `subtitles` (each
// hundreds of KB).
const previewFieldMaxBytes = 1024

// previewTotalMaxBytes is the hard cap on the entire field-aware
// preview's serialized size. Even with per-field pruning a result
// with hundreds of small scalar fields could still grow large; this
// is the back-stop.
const previewTotalMaxBytes = 16384

// HeavyTruncationSummary builds the small llmObservation the
// planner renders for a heavy tool result. For JSON-object results
// it emits a field-aware preview that preserves every top-level
// scalar / small field verbatim and replaces oversized nested
// values with a `[omitted: N bytes]` sentinel — so the model sees
// both what's available and what was pruned. For non-object
// results (arrays, scalars at top level) it falls back to
// byte-truncation at `previewTotalMaxBytes`.
//
// Carries: the tool name, byte size of the full result, the
// preview, the `truncated: true` signal, and the artifact ID
// when available.
//
// This exported identifier IS the heavy-truncation shape contract:
// the React planner's prompt renderer
// (`internal/planner/react/prompt.go::renderHeavyContentMap`)
// pattern-matches the `{tool, size_bytes, truncated, preview,
// artifact_ref}` map this function emits. Changing a key here is a
// prompt-renderer change in the same PR (re-pointed the
// renderer's citation from the pre-promotion `cmd/harbor` copy to
// this function).
func HeavyTruncationSummary(tool string, raw any, encoded []byte, size int, artifactID string) any {
	prev := buildPreview(raw, encoded)
	out := map[string]any{
		"tool":       tool,
		"size_bytes": size,
		"truncated":  true,
		"preview":    prev,
	}
	if artifactID != "" {
		out["artifact_ref"] = artifactID
	}
	return out
}

// buildPreview renders the field-aware preview when the result is a
// JSON object (after unwrapping common single-key wrappers like
// `{"result": {...}}` that MCP tools and Go structs produce), or
// falls back to byte-truncation for non-object shapes (arrays,
// scalars at top). Returns a string so the existing `preview` key
// shape on the observation map is preserved.
//
// Why the unmarshal step: `raw` here may be a typed Go struct (the
// MCP driver returns its own value type), not a `map[string]any`.
// A type assertion against `map[string]any` would miss those. The
// encoded bytes are guaranteed JSON, so we re-derive the generic
// shape from them.
//
// Why the unwrap step: MCP tools (and many in-process tools)
// wrap their payload in `{"result": <value>}` so the top-level has
// exactly one key whose value is the real data. Applying
// field-aware preview to the outer wrapper would prune `result`
// itself as oversized — defeating the whole point. The unwrap is
// bounded to one level and only fires when the outer has exactly
// one key AND that key's value is itself a map.
func buildPreview(raw any, encoded []byte) string {
	var m map[string]any
	if asMap, ok := raw.(map[string]any); ok {
		m = asMap
	} else if err := json.Unmarshal(encoded, &m); err != nil || m == nil {
		// Top-level is an array or scalar (not a JSON object) —
		// fall back to byte truncation.
		prev := string(encoded)
		if len(prev) > previewTotalMaxBytes {
			prev = prev[:previewTotalMaxBytes] + "...(truncated)"
		}
		return prev
	}

	// Unwrap a single-key wrapper one level when its value is itself
	// a map. Captures the `{"result": {<actual metadata>}}` shape MCP
	// tools emit.
	if len(m) == 1 {
		for _, v := range m {
			if inner, ok := v.(map[string]any); ok && len(inner) > 1 {
				m = inner
			}
		}
	}

	if s, ok := fieldAwarePreview(m); ok {
		return s
	}
	// Field-aware build failed — fall back to byte truncation.
	prev := string(encoded)
	if len(prev) > previewTotalMaxBytes {
		prev = prev[:previewTotalMaxBytes] + "...(truncated)"
	}
	return prev
}

// fieldAwarePreview emits a JSON object where each top-level key from
// `m` is included verbatim when its serialized form is under
// `previewFieldMaxBytes`, OR replaced with a `[omitted: N bytes]`
// sentinel string otherwise. Returns (preview, true) on success; the
// false return signals the caller to fall back to byte-truncation
// (e.g. the marshal of the assembled preview failed somehow).
func fieldAwarePreview(m map[string]any) (string, bool) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, len(m))
	for _, k := range keys {
		v := m[k]
		vBytes, err := json.Marshal(v)
		if err != nil {
			out[k] = fmt.Sprintf("[unrenderable: %v]", err)
			continue
		}
		if len(vBytes) > previewFieldMaxBytes {
			out[k] = fmt.Sprintf("[omitted: %d bytes]", len(vBytes))
			continue
		}
		// Embed the parsed value (not the raw bytes) so the assembled
		// preview is one JSON document, not a JSON-string of JSON.
		out[k] = v
	}

	prevBytes, err := json.Marshal(out)
	if err != nil {
		return "", false
	}
	if len(prevBytes) > previewTotalMaxBytes {
		// Even after per-field pruning the assembled doc is too big
		// — most often happens when there are hundreds of small
		// scalar fields. Truncate the assembled doc but signal it.
		return string(prevBytes[:previewTotalMaxBytes]) + "...(truncated)", true
	}
	return string(prevBytes), true
}

// ensure interface satisfaction at compile time.
var _ steering.ToolExecutor = (*toolExecutor)(nil)
