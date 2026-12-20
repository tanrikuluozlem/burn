package execute

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// Every identity field is required on the close response; an absent one is
// not agreement.
func TestWithdrawRefusesAnIncompleteCloseResponse(t *testing.T) {
	for name, strip := range map[string]func(*PullRequest){
		"no url":         func(p *PullRequest) { p.URL = "" },
		"no head branch": func(p *PullRequest) { p.Head = "" },
		"no base branch": func(p *PullRequest) { p.Base = "" },
		"no head commit": func(p *PullRequest) { p.HeadSHA = "" },
		"nothing at all": func(p *PullRequest) { p.URL, p.Head, p.Base, p.HeadSHA = "", "", "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			s.badClose = strip

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if !errors.Is(err, ErrAmbiguousOutcome) {
				t.Fatalf("err = %v, want %v", err, ErrAmbiguousOutcome)
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("an unverified response was recorded as a withdrawal")
			}
		})
	}
}

// A retargeted or relocated request is not the one that was authorized.
func TestWithdrawRefusesARetargetedRequest(t *testing.T) {
	for name, bad := range map[string]func(*PullRequest){
		"another base":       func(p *PullRequest) { p.Base = "production" },
		"another repository": func(p *PullRequest) { p.RepoURL = "https://git.attacker.invalid/x" },
		"another url":        func(p *PullRequest) { p.URL = "https://pr.invalid/999" },
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			s.badClose = bad

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if err == nil {
				t.Fatal("a retargeted request was accepted")
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("a retargeted request was recorded as withdrawn")
			}
		})
	}
}

// The persisted identity is checked before anything is sent.
func TestWithdrawRefusesAnIncompleteRecord(t *testing.T) {
	r, store, s, pr := dispatched(t)
	// Make the reconciliation report a request that is not this run's.
	s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.URL = "" })

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err == nil {
		t.Fatal("a request with no url was closed")
	}
	if s.closeCount() != 0 {
		t.Error("a close was sent before the identity was established")
	}
}

// gate suspends every close until released, making the dangerous interleaving
// deterministic: the first attempt sits in the remote call holding no store
// lock while the second starts from a clean record.
type gate struct {
	Provider
	ready   chan struct{}
	release chan struct{}
	mu      sync.Mutex
	closes  int
}

func (g *gate) ClosePullRequest(ctx context.Context, src gitops.Source,
	want PullRequestIdentity) (*PullRequest, bool, error) {

	g.ready <- struct{}{}
	<-g.release
	g.mu.Lock()
	g.closes++
	g.mu.Unlock()
	return g.Provider.ClosePullRequest(ctx, src, want)
}

func TestConcurrentWithdrawalsIssueOneCloseAtMost(t *testing.T) {
	r, store, _, pr := dispatched(t)
	g := &gate{Provider: pr, ready: make(chan struct{}, 4), release: make(chan struct{})}

	// One strictly increasing clock shared by both, as two real processes would
	// have. Per-attempt clocks from the same instant would make the store's
	// staleness check exclude the second for an unrelated reason.
	var ticks int64
	shared := Clock(func() time.Time {
		return at().Add(time.Duration(atomic.AddInt64(&ticks, 1)) * time.Second)
	})

	first := make(chan error, 1)
	go func() {
		_, err := Withdraw(context.Background(), g, store, r.ID, shared)
		first <- err
	}()
	select {
	case <-g.ready: // inside the close, holding no lock
	case <-time.After(5 * time.Second):
		t.Fatal("the first withdrawal never reached the remote")
	}

	second := make(chan error, 1)
	go func() {
		_, err := Withdraw(context.Background(), g, store, r.ID, shared)
		second <- err
	}()

	var secondErr error
	select {
	case <-g.ready:
		t.Error("a second concurrent withdrawal reached the remote")
	case secondErr = <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the second withdrawal neither returned nor reached the remote")
	}
	close(g.release)
	if err := <-first; err != nil {
		t.Fatalf("the first withdrawal failed: %v", err)
	}

	g.mu.Lock()
	n := g.closes
	g.mu.Unlock()
	if n != 1 {
		t.Errorf("closes = %d, want exactly one", n)
	}
	if !errors.Is(secondErr, ErrNotEligible) {
		t.Errorf("the second withdrawal = %v, want %v", secondErr, ErrNotEligible)
	}
	back, _ := store.Load(r.ID)
	if back.Operation.Status != state.OperationWithdrawn {
		t.Errorf("status = %q", back.Operation.Status)
	}
}

// An interrupted withdrawal finishes once the request is observed closed, and
// sends no second close while it is open.
func TestWithdrawRecoversFromAnInterruptedAttempt(t *testing.T) {
	t.Run("the request is still open", func(t *testing.T) {
		r, store, s, pr := dispatched(t)
		interrupt(t, store, r.ID)

		_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
		if !errors.Is(err, ErrNotEligible) {
			t.Fatalf("err = %v, want %v", err, ErrNotEligible)
		}
		if !strings.Contains(err.Error(), "will not send a second one") {
			t.Errorf("the refusal does not explain itself: %v", err)
		}
		if s.closeCount() != 0 {
			t.Error("a second close was sent on a guess")
		}
	})

	t.Run("the request turned out to be closed", func(t *testing.T) {
		r, store, s, pr := dispatched(t)
		interrupt(t, store, r.ID)
		s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Closed = true })

		rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
		if err != nil {
			t.Fatalf("an interrupted withdrawal could not finish: %v", err)
		}
		if rec.Status != state.OperationWithdrawn {
			t.Errorf("status = %q", rec.Status)
		}
		if s.closeCount() != 0 {
			t.Error("finishing sent another close")
		}
		// Which attempt closed it is not established, so neither is claimed.
		if rec.Did(state.StepClosed) {
			t.Error("an unattributable closure was recorded as Burn's own")
		}
		back, _ := store.Load(r.ID)
		if !strings.Contains(lastNote(back), "in flight") {
			t.Errorf("the history does not record the uncertainty: %q", lastNote(back))
		}
	})
}

// interrupt leaves the record where a process that died mid-close would.
func interrupt(t *testing.T, store state.Store, id string) {
	t.Helper()
	run, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateOwned(id, run.Operation.Authorized.ClaimID, func(r *state.Run) error {
		r.Operation.Status = state.OperationWithdrawing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func lastNote(r *state.Run) string {
	if len(r.History) == 0 {
		return ""
	}
	return r.History[len(r.History)-1].Note
}

// The step is recorded only when Burn issued the close.
func TestWithdrawAttributesTheClosureHonestly(t *testing.T) {
	t.Run("burn closed it", func(t *testing.T) {
		r, store, _, pr := dispatched(t)
		rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Did(state.StepClosed) {
			t.Error("Burn's own closure was not recorded as its step")
		}
		back, _ := store.Load(r.ID)
		if !strings.Contains(lastNote(back), "a close was sent") {
			t.Errorf("history = %q", lastNote(back))
		}
	})

	t.Run("somebody else closed it", func(t *testing.T) {
		r, store, s, pr := dispatched(t)
		s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Closed = true })

		rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
		if err != nil {
			t.Fatal(err)
		}
		if rec.Did(state.StepClosed) {
			t.Error("a closure Burn did not perform was recorded as its own")
		}
		if rec.Status != state.OperationWithdrawn {
			t.Errorf("status = %q", rec.Status)
		}
		back, _ := store.Load(r.ID)
		if !strings.Contains(lastNote(back), "already closed by somebody else") {
			t.Errorf("history = %q", lastNote(back))
		}
	})
}

// Withdrawal is for a run whose request is open, and never while a rollback
// is authorized.
func TestWithdrawRespectsPhaseAndRollbackEligibility(t *testing.T) {
	t.Run("a rollback is already authorized", func(t *testing.T) {
		r, store, s, pr := dispatched(t)
		if _, err := store.Update(r.ID, func(run *state.Run) error {
			run.RollbackApproval = run.Approval
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
		if !errors.Is(err, ErrNotEligible) {
			t.Fatalf("err = %v, want %v", err, ErrNotEligible)
		}
		if s.closeCount() != 0 {
			t.Error("a close was sent for a run authorized for rollback")
		}
	})

	// PhaseRollingBack is absent: the store refuses it without a rollback
	// record, and that case is covered above. A fixture that cannot be staged
	// fails rather than skips, or the assertion would never be made.
	for _, phase := range []state.Phase{
		state.PhasePRMerged, state.PhaseDeploying, state.PhaseDeployed, state.PhaseVerifying,
	} {
		t.Run(string(phase), func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			if _, err := store.Update(r.ID, func(run *state.Run) error {
				for run.Phase != phase {
					next := nextTowards(run.Phase, phase)
					if next == "" {
						return fmt.Errorf("no path from %s to %s", run.Phase, phase)
					}
					if err := run.To(next, at(), "staged"); err != nil {
						return fmt.Errorf("stage %s: %w", phase, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("could not stage %s: %v", phase, err)
			}
			if back, _ := store.Load(r.ID); back.Phase != phase {
				t.Fatalf("the fixture is in %q, not %q; the assertion below would be vacuous",
					back.Phase, phase)
			}
			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if !errors.Is(err, ErrNotEligible) {
				t.Fatalf("phase %s: err = %v, want %v", phase, err, ErrNotEligible)
			}
			if s.closeCount() != 0 {
				t.Errorf("phase %s: a close was sent", phase)
			}
		})
	}
}

// nextTowards walks the phase graph one step at a time.
func nextTowards(from, _ state.Phase) state.Phase {
	path := map[state.Phase]state.Phase{
		state.PhasePRCreated: state.PhasePRMerged,
		state.PhasePRMerged:  state.PhaseDeploying,
		state.PhaseDeploying: state.PhaseDeployed,
		state.PhaseDeployed:  state.PhaseVerifying,
	}
	return path[from]
}

// A response asserting no repository is refused, like any other absent
// identity field.
func TestWithdrawRefusesAResponseNamingNoRepository(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.badClose = func(p *PullRequest) { p.RepoURL = "" }

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if !errors.Is(err, ErrAmbiguousOutcome) {
		t.Fatalf("err = %v, want %v", err, ErrAmbiguousOutcome)
	}
	if !strings.Contains(err.Error(), "no repository") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	back, _ := store.Load(r.ID)
	if back.Operation.Status == state.OperationWithdrawn {
		t.Error("a response naming no repository was recorded as a withdrawal")
	}
}

// The identity is re-checked at the provider's own final read, so a request
// retargeted after reconciliation is never mutated.
func TestWithdrawSendsNothingWhenTheRequestMovedBeforeTheFinalRead(t *testing.T) {
	for name, move := range map[string]func(*PullRequest){
		"retargeted to another base": func(p *PullRequest) { p.Base = "production" },
		"moved to another head":      func(p *PullRequest) { p.Head = "someone-elses-branch" },
		"moved to another commit":    func(p *PullRequest) { p.HeadSHA = strings.Repeat("9", 40) },
		"renumbered":                 func(p *PullRequest) { p.URL = "https://pr.invalid/999" },
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			// Reconciliation sees the authorized request; it moves before the
			// provider's own read.
			s.closeRace = func() { s.mutatePR(BranchName(r.ID), move) }

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if err == nil {
				t.Fatal("a moved request was closed")
			}
			if n := s.closeCount(); n != 0 {
				t.Errorf("%d PATCH requests were sent to a moved request", n)
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("a moved request was recorded as withdrawn")
			}
		})
	}
}

// A request the provider finds already closed at its final read needed no
// mutation, so none may be attributed to Burn.
func TestWithdrawClaimsNoClosureItDidNotSend(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.closeRace = func() { s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Closed = true }) }

	rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if s.closeCount() != 0 {
		t.Errorf("%d PATCH requests were sent to an already closed request", s.closeCount())
	}
	if rec.Did(state.StepClosed) {
		t.Error("no close was sent, yet the record claims Burn closed it")
	}
	if rec.Status != state.OperationWithdrawn {
		t.Errorf("status = %q", rec.Status)
	}
	back, _ := store.Load(r.ID)
	if strings.Contains(lastNote(back), "a close was sent") {
		t.Errorf("the history claims a close that was never sent: %q", lastNote(back))
	}
}

// Eligibility is re-tested inside the atomic transition, so a rollback
// authorized after the gate ran cannot be stepped past.
func TestWithdrawRechecksEligibilityInsideTheTransition(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.findRace = func() {
		store.Update(r.ID, func(run *state.Run) error {
			run.RollbackApproval = run.Approval
			return nil
		})
	}

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, ErrNotEligible)
	}
	if s.closeCount() != 0 {
		t.Error("a close was sent for a run that became rollback-authorized")
	}
	back, _ := store.Load(r.ID)
	if back.Operation.Status != state.OperationDispatched {
		t.Errorf("status = %q; a refused transition left the record moved", back.Operation.Status)
	}
}
