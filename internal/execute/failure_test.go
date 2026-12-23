package execute

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// A dispatch that stops partway leaves a claim and no confirmed operation.
// Re-dispatch is refused in execute_test.go; these cover the other two paths.

// Closing needs a confirmed request. A claim names none, so there is nothing
// to identify and nothing to close.
func TestWithdrawRefusesACrashedDispatch(t *testing.T) {
	for _, stopAt := range []string{"branch", "commit", "pr"} {
		t.Run(stopAt, func(t *testing.T) {
			r, store, s, pr := claimedOnly(t, stopAt)
			if r.Operation.Status != state.OperationClaimed {
				t.Fatalf("fixture status = %q, want %q", r.Operation.Status, state.OperationClaimed)
			}
			before := s.mutations()

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if !errors.Is(err, ErrNotEligible) {
				t.Fatalf("err = %v, want %v", err, ErrNotEligible)
			}
			if !strings.Contains(err.Error(), "no confirmed pull request") {
				t.Errorf("the refusal does not name the missing request: %v", err)
			}
			if s.closeCount() != 0 {
				t.Errorf("%d close requests were sent for an unconfirmed operation", s.closeCount())
			}
			if s.mutations() != before {
				t.Errorf("%d further mutations were made", s.mutations()-before)
			}

			back, err := store.Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if back.Operation.Status != state.OperationClaimed {
				t.Errorf("status = %q, want the claim left intact", back.Operation.Status)
			}
			if back.Operation.Did(state.StepClosed) {
				t.Error("a closure was recorded for an operation that was never confirmed")
			}
			if back.Phase == state.PhaseAbandoned {
				t.Error("the run was ended without its request being established")
			}
		})
	}
}

// Undoing needs a confirmed dispatch. A claim may or may not have reached the
// host, so a revert would act on an unestablished premise.
func TestRollbackRefusesACrashedDispatch(t *testing.T) {
	for _, stopAt := range []string{"branch", "commit", "pr"} {
		t.Run(stopAt, func(t *testing.T) {
			r, store, s, pr := claimedOnly(t, stopAt)
			before := s.mutations()
			pf := undoPreflight(t, store, r)

			if err := pf.Check(); !errors.Is(err, ErrNotEligible) {
				t.Fatalf("Check = %v, want %v", err, ErrNotEligible)
			} else if !strings.Contains(err.Error(), "no confirmed dispatch to undo") {
				t.Errorf("the refusal does not name the unconfirmed dispatch: %v", err)
			}

			if _, err := Rollback(context.Background(), pr, store, pf, moving()); err == nil {
				t.Fatal("a rollback proceeded against an unconfirmed dispatch")
			}
			if s.mutations() != before {
				t.Errorf("%d mutations were made", s.mutations()-before)
			}
			back, err := store.Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if back.Rollback != nil {
				t.Error("a rollback record was created")
			}
		})
	}
}

// A withdrawn run's request was closed unmerged, so a revert would undo a
// change that never landed.
func TestRollbackRefusesAWithdrawnRun(t *testing.T) {
	r, store, s, pr := dispatched(t)
	if _, err := Withdraw(context.Background(), pr, store, r.ID, moving()); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	withdrawn, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn.Operation.Status != state.OperationWithdrawn {
		t.Fatalf("fixture status = %q", withdrawn.Operation.Status)
	}
	before := s.mutations()

	pf := undoPreflight(t, store, withdrawn)
	if err := pf.Check(); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("Check = %v, want %v", err, ErrNotEligible)
	} else if !strings.Contains(err.Error(), state.OperationWithdrawn) {
		t.Errorf("the refusal does not name the withdrawn status: %v", err)
	}

	if _, err := Rollback(context.Background(), pr, store, pf, moving()); err == nil {
		t.Fatal("a rollback proceeded against a withdrawn run")
	}
	if s.mutations() != before {
		t.Errorf("%d mutations were made undoing a change that never merged", s.mutations()-before)
	}
	back, _ := store.Load(r.ID)
	if back.Rollback != nil {
		t.Error("a rollback record was created for a withdrawn run")
	}
}

// cancelAt cancels the context when the named provider call is reached, which
// is where an interrupted dispatch stops: mid-sequence, with the claim held.
type cancelAt struct {
	Provider
	on     string
	cancel context.CancelFunc
}

func (c *cancelAt) trip(name string) {
	if c.on == name {
		c.cancel()
	}
}

func (c *cancelAt) CreateBranch(ctx context.Context, src gitops.Source, head, base string) error {
	c.trip("branch")
	return c.Provider.CreateBranch(ctx, src, head, base)
}

func (c *cancelAt) WriteFile(ctx context.Context, src gitops.Source, head, msg string,
	content []byte, blob, expected string) (string, error) {

	c.trip("commit")
	return c.Provider.WriteFile(ctx, src, head, msg, content, blob, expected)
}

func (c *cancelAt) OpenPullRequest(ctx context.Context, src gitops.Source,
	head, title, body string) (*PullRequest, error) {

	c.trip("pr")
	return c.Provider.OpenPullRequest(ctx, src, head, title, body)
}

// An interrupted dispatch must not report success, and must leave the claim so
// a later reconciliation attributes whatever reached the host.
func TestDispatchInterruptedMidwayKeepsItsClaim(t *testing.T) {
	for _, on := range []string{"branch", "commit", "pr"} {
		t.Run(on, func(t *testing.T) {
			store := newStore(t)
			r, pf := approved(t, store, preState())
			_, base := newStub(t, manifest)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pr := &cancelAt{Provider: base, on: on, cancel: cancel}

			rec, err := Dispatch(ctx, pr, store, pf, clk)
			if err == nil {
				t.Fatalf("an interrupted dispatch reported success: %+v", rec)
			}

			back, err := store.Load(r.ID)
			if err != nil {
				t.Fatalf("the record became unreadable: %v", err)
			}
			if back.Operation == nil {
				t.Fatal("the claim was dropped, so recovery cannot attribute what ran")
			}
			if !back.Operation.OwnedBy(back.Operation.Authorized.ClaimID) {
				t.Error("the claim no longer names its owner")
			}
			if back.Operation.Status == state.OperationDispatched {
				t.Error("an interrupted dispatch was recorded as dispatched")
			}
			if back.Phase == state.PhasePRCreated {
				t.Error("the phase advanced without a confirmed request")
			}
		})
	}
}

// A settlement persists each step before the caller is told, so an operator
// who loses the process must run it again. Re-running must converge rather
// than accumulate. DirStore keeps nothing between calls, so a repeat here is
// what a restarted process does.
func TestAnInterruptedSettlementRepeatsNoStep(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)

	// More attempts than steps, evidence held still, so only the record decides.
	now := laterThan(mergedAt)
	var reached []string
	for i := 0; i < 8; i++ {
		rec, err := settleWith(store, r.ID, restoredWorkload(true, true), now)
		if err != nil {
			if !errors.Is(err, ErrNotEligible) {
				t.Fatalf("attempt %d failed for an unexpected reason: %v", i, err)
			}
			continue
		}
		reached = append(reached, rec.Status)
	}

	want := []string{state.RollbackMerged, state.RollbackRestored, state.RollbackComplete}
	if !slices.Equal(reached, want) {
		t.Errorf("the settlement reached %v, want %v", reached, want)
	}

	// Exactly one record per step, in order, despite the extra attempts.
	back := mustLoad(t, store, r.ID)
	var recorded []string
	for _, e := range back.Rollback.Evidence {
		recorded = append(recorded, e.Status)
	}
	if !slices.Equal(recorded, want) {
		t.Errorf("evidence = %v, want %v", recorded, want)
	}
	if back.Rollback.Status != state.RollbackComplete {
		t.Errorf("status = %q", back.Rollback.Status)
	}
	if back.Phase != state.PhaseRolledBack {
		t.Errorf("phase = %q", back.Phase)
	}
	if !back.Rollback.MergedAt.Equal(mergedAt.UTC()) {
		t.Errorf("the merge moment moved to %s, want %s", back.Rollback.MergedAt, mergedAt.UTC())
	}
}
