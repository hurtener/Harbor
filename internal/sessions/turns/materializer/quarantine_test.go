package materializer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hurtener/Harbor/internal/identity"
	"github.com/hurtener/Harbor/internal/sessions/turns"
	"github.com/hurtener/Harbor/internal/tasks"
)

// TestMaterialize_PoisonEventQuarantinesOnlyItsTurn pins the never-stall
// rule: one event whose task record cannot be projected (an inline answer
// that also carries a ref — still invalid) must not hold the single global
// cursor. The pass succeeds, the cursor advances past it, later events of
// OTHER sessions project, and only the affected turn is degraded: its
// answer stays unavailable and the row stays unsealed.
func TestMaterialize_PoisonEventQuarantinesOnlyItsTurn(t *testing.T) {
	h := newHarness(t, "")
	defer h.closeStore()
	other := identity.Identity{TenantID: "tenant-b", UserID: "user-b", SessionID: "sess-b"}
	reader := newFakeTaskReader().
		set("task-poison", TaskSnapshot{QueryPresent: true, Query: "q"}).
		set("task-ok", TaskSnapshot{AnswerPresent: true, Answer: turns.Answer{State: turns.AnswerStateInline, Inline: "fine"}})
	m := h.newMaterializer(t, WithTaskSnapshotReader(reader))

	quad := testQuad(h.id, "run-poison")
	h.src.publish(t, spawnEv(h.id, quad.RunID, "task-poison", tasks.KindForeground, ""))
	started := h.src.publish(t, startedEv(h.id, "task-poison"))
	if _, err := m.Materialize(context.Background()); err != nil {
		t.Fatalf("pass 1: %v", err)
	}

	// The record now reports a corrupt answer envelope for the completion.
	reader.set("task-poison", TaskSnapshot{AnswerPresent: true, Answer: turns.Answer{
		State: turns.AnswerStateInline, Inline: "x", Ref: &turns.AnswerRef{ID: "art"},
	}})
	h.src.publish(t, completedEv(h.id, "task-poison"))
	quadB := testQuad(other, "run-ok")
	h.src.publish(t, spawnEv(other, quadB.RunID, "task-ok", tasks.KindForeground, ""))
	h.src.publish(t, startedEv(other, "task-ok"))
	last := h.src.publish(t, completedEv(other, "task-ok"))

	res, err := m.Materialize(context.Background())
	if err != nil {
		t.Fatalf("pass 2 = %v, want the poison event quarantined (nil pass error)", err)
	}
	if res.Cursor != last.Sequence || m.Cursor() != last.Sequence {
		t.Errorf("cursor = %d/%d, want %d (advanced past the poison event)", res.Cursor, m.Cursor(), last.Sequence)
	}
	if res.EventsSkipped < 1 {
		t.Errorf("skipped = %d, want the quarantined event counted", res.EventsSkipped)
	}

	// The other session's later turn projected and sealed.
	ok, err := h.proj.Get(context.Background(), other, "task-ok")
	if err != nil {
		t.Fatalf("get other session turn: %v", err)
	}
	if !ok.Sealed || ok.Status != turns.StatusComplete || ok.Answer.Inline != "fine" {
		t.Errorf("other turn = sealed %v status %q answer %q, want sealed complete \"fine\"", ok.Sealed, ok.Status, ok.Answer.Inline)
	}

	// Only the poisoned turn is degraded: answer unavailable, unsealed.
	poisoned := mustGetRow(t, h, "task-poison")
	if poisoned.Sealed || poisoned.Status != turns.StatusRunning {
		t.Errorf("poisoned turn = sealed %v status %q, want unsealed running", poisoned.Sealed, poisoned.Status)
	}
	if poisoned.Answer.State != turns.AnswerStateUnavailable || poisoned.Answer.Inline != "" || poisoned.Answer.Ref != nil {
		t.Errorf("poisoned answer = %+v, want unavailable with no content", poisoned.Answer)
	}
	if cp, err := h.proj.Checkpoint(context.Background(), h.id); err != nil || cp != started.Sequence {
		t.Errorf("poisoned session checkpoint = %d (%v), want %d (the quarantined event wrote nothing)", cp, err, started.Sequence)
	}
	if res.PendingComplete != 0 {
		t.Errorf("pending = %d, want 0 (a quarantined completion never occupies the queue)", res.PendingComplete)
	}

	// A later pass stays healthy.
	if _, err := m.Materialize(context.Background()); err != nil {
		t.Fatalf("pass 3: %v", err)
	}
}

// TestMaterialize_PoisonPendingCompletionIsDropped pins the same rule on
// the deferred-convergence path: a pending completion whose task record
// later reports an unprojectable answer is dropped from the queue instead
// of failing every later pass; the turn stays honestly unsealed.
func TestMaterialize_PoisonPendingCompletionIsDropped(t *testing.T) {
	h := newHarness(t, "")
	defer h.closeStore()
	reader := newFakeTaskReader().set("task-pp", TaskSnapshot{QueryPresent: true, Query: "q"})
	m := h.newMaterializer(t, WithTaskSnapshotReader(reader))
	quad := testQuad(h.id, "run-pp")
	h.src.publish(t, spawnEv(h.id, quad.RunID, "task-pp", tasks.KindForeground, ""))
	h.src.publish(t, startedEv(h.id, "task-pp"))
	h.src.publish(t, completedEv(h.id, "task-pp"))
	res, err := m.Materialize(context.Background())
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if res.PendingComplete != 1 {
		t.Fatalf("pending = %d, want 1 (answer not converged yet)", res.PendingComplete)
	}

	reader.set("task-pp", TaskSnapshot{AnswerPresent: true, Answer: turns.Answer{State: "bogus"}})
	res, err = m.Materialize(context.Background())
	if err != nil {
		t.Fatalf("pass 2 = %v, want the unprojectable pending completion dropped", err)
	}
	if res.PendingComplete != 0 {
		t.Errorf("pending = %d, want 0", res.PendingComplete)
	}
	row := mustGetRow(t, h, "task-pp")
	if row.Sealed || row.Answer.State != turns.AnswerStateUnavailable {
		t.Errorf("row = sealed %v answer %q, want unsealed / unavailable", row.Sealed, row.Answer.State)
	}
	if _, err := m.Materialize(context.Background()); err != nil {
		t.Fatalf("pass 3: %v", err)
	}
}

// TestMaterialize_InfrastructureErrorsStillFailThePass pins the other half
// of the distinction: store, lease, version-race, snapshot-read and context
// failures are never quarantined — the pass fails and the cursor stays put
// so the materializer retries from the same position.
func TestMaterialize_InfrastructureErrorsStillFailThePass(t *testing.T) {
	ctx := context.Background()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"invalid input", ctx, fmt.Errorf("turns: update answer: %w", turns.ErrInvalidInput), true},
		{"invalid status", ctx, fmt.Errorf("x: %w", turns.ErrInvalidStatus), true},
		{"store closed", ctx, fmt.Errorf("turns: update: %w", turns.ErrStoreClosed), false},
		{"stale version", ctx, fmt.Errorf("materializer: update: %w", turns.ErrStaleVersion), false},
		{"lease lost", ctx, fmt.Errorf("%w: %w", turns.ErrLeaseNotHeld, turns.ErrInvalidInput), false},
		{"run binding", ctx, ErrSnapshotRunIDMismatch, false},
		{"snapshot read", ctx, errors.New("task store transient failure"), false},
		{"context cancelled", cancelled, fmt.Errorf("%w", turns.ErrInvalidInput), false},
		{"context error wrapped", ctx, fmt.Errorf("%w: %w", context.DeadlineExceeded, turns.ErrInvalidInput), false},
	} {
		if got := quarantinable(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: quarantinable = %v, want %v", tc.name, got, tc.want)
		}
	}

	// End to end: a closed store fails the pass and the cursor stays.
	h := newHarness(t, "")
	m := h.newMaterializer(t)
	h.src.publish(t, spawnEv(h.id, "run-x", "task-x", tasks.KindForeground, ""))
	h.closeStore()
	if _, err := m.Materialize(ctx); err == nil {
		t.Fatal("a store failure must fail the pass")
	}
	if got := m.Cursor(); got != 0 {
		t.Errorf("cursor = %d after a failed pass, want 0", got)
	}
}
