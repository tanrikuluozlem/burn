package execute

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/state"
)

// moving advances, so successive observations of one run are ordered; the
// store refuses one that is not newer.
func moving() Clock {
	t := at()
	return func() time.Time { t = t.Add(time.Minute); return t }
}

func TestWithdrawClosesTheAuthorizedOpenRequest(t *testing.T) {
	r, store, s, pr := dispatched(t)
	before := s.mutations()

	rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if rec.Status != state.OperationWithdrawn {
		t.Errorf("status = %q, want %q", rec.Status, state.OperationWithdrawn)
	}
	if !rec.Did(state.StepClosed) {
		t.Error("the closure was not recorded as a step")
	}
	if s.closeCount() != 1 {
		t.Errorf("closes = %d, want exactly one", s.closeCount())
	}
	// Nothing was written to the repository.
	if s.mutations() != before {
		t.Errorf("a withdrawal made %d repository mutations", s.mutations()-before)
	}

	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Phase != state.PhaseAbandoned {
		t.Errorf("phase = %q, want %q", back.Phase, state.PhaseAbandoned)
	}
	// Withdrawing is terminal, not a removal.
	if !reflect.DeepEqual(back.Operation.Authorized, r.Operation.Authorized) {
		t.Error("the authorization was altered")
	}
	if back.Operation.PRNumber != r.Operation.PRNumber || back.Operation.PRURL != r.Operation.PRURL {
		t.Error("the request's identity was altered")
	}
	if back.Approval == nil {
		t.Error("the approval was removed")
	}
	if len(back.History) < len(r.History)+1 {
		t.Error("the withdrawal left no audit history")
	}
}

// A merged change is in the base branch, so closing its request undoes
// nothing. The refusal names the rollback.
func TestWithdrawRefusesAMergedRequest(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Merged, p.Closed = true, true })

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, ErrNotEligible)
	}
	if !strings.Contains(err.Error(), "rollback") {
		t.Errorf("the refusal does not name the rollback: %v", err)
	}
	if s.closeCount() != 0 {
		t.Error("a merged request was sent a close")
	}
	back, _ := store.Load(r.ID)
	if back.Operation.Status == state.OperationWithdrawn {
		t.Error("a merged run was recorded as withdrawn")
	}
}

// Someone else closing it first is the outcome the withdrawal wanted.
func TestWithdrawRecordsARequestAlreadyClosed(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Closed = true })

	rec, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if rec.Status != state.OperationWithdrawn {
		t.Errorf("status = %q", rec.Status)
	}
	if s.closeCount() != 0 {
		t.Errorf("closes = %d; an already closed request was closed again", s.closeCount())
	}
}

// Repeating the request must not repeat the mutation.
func TestWithdrawIsIdempotent(t *testing.T) {
	r, store, s, pr := dispatched(t)
	first, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err != nil {
		t.Fatal(err)
	}
	second, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err != nil {
		t.Fatalf("a repeated withdrawal failed: %v", err)
	}
	if s.closeCount() != 1 {
		t.Errorf("closes = %d, want one across two calls", s.closeCount())
	}
	if first.Revision != second.Revision || second.Status != state.OperationWithdrawn {
		t.Errorf("the record moved on the second call: %+v -> %+v", first, second)
	}
}

func TestWithdrawRefusesWhatIsNotThisOperation(t *testing.T) {
	for name, stage := range map[string]func(*testing.T, *state.Run, *stub){
		"a request from another branch": func(t *testing.T, r *state.Run, s *stub) {
			s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Head = "someone-elses-branch" })
		},
		"a request into another base": func(t *testing.T, r *state.Run, s *stub) {
			s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Base = "production" })
		},
		"a request touching another path": func(t *testing.T, r *state.Run, s *stub) {
			s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.Files = []string{"apps/other.json"} })
		},
		"content that is not the authorized change": func(t *testing.T, r *state.Run, s *stub) {
			s.setContentAt(s.headOf(BranchName(r.ID)), `{"something":"else"}`)
		},
		"a changed-file list that may be truncated": func(t *testing.T, r *state.Run, s *stub) {
			s.mutatePR(BranchName(r.ID), func(p *PullRequest) { p.FilesComplete = false })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			stage(t, r, s)

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if err == nil {
				t.Fatal("the withdrawal proceeded")
			}
			if s.closeCount() != 0 {
				t.Error("a refused withdrawal still sent a close")
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("a refused withdrawal was recorded")
			}
		})
	}
}

// A withdrawal does not act on an unanswered question.
func TestWithdrawRefusesWhenTheRemoteCannotBeEstablished(t *testing.T) {
	r, store, s, pr := dispatched(t)
	s.findPRErr = true

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if err == nil {
		t.Fatal("the withdrawal proceeded on an unanswered question")
	}
	if s.closeCount() != 0 {
		t.Error("a close was sent despite an unestablished remote state")
	}
}

// A provider refusal leaves the claim intact.
func TestWithdrawKeepsTheClaimWhenTheProviderRefuses(t *testing.T) {
	for name, stage := range map[string]func(*stub){
		"refused":   func(s *stub) { s.refuseClose = true },
		"ambiguous": func(s *stub) { s.failClose = true },
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			stage(s)

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if err == nil {
				t.Fatal("the withdrawal reported success")
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("a failed close was recorded as a withdrawal")
			}
			if !back.Operation.OwnedBy(r.Operation.Authorized.ClaimID) {
				t.Error("the claim was cleared; a failed request is not evidence nothing changed")
			}
			if back.Operation.Recovery == "" {
				t.Error("nothing was recorded for an operator to act on")
			}
		})
	}
}

// A response that does not describe this run's closed request is not success.
func TestWithdrawRefusesAnUnusableCloseResponse(t *testing.T) {
	for name, bad := range map[string]func(*PullRequest){
		"another request": func(p *PullRequest) { p.Number += 7 },
		"reports merged":  func(p *PullRequest) { p.Merged = true },
		"not closed":      func(p *PullRequest) { p.Closed = false },
		"another head":    func(p *PullRequest) { p.Head = "elsewhere" },
		"another commit":  func(p *PullRequest) { p.HeadSHA = strings.Repeat("0", 40) },
	} {
		t.Run(name, func(t *testing.T) {
			r, store, s, pr := dispatched(t)
			s.badClose = bad

			_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
			if err == nil {
				t.Fatal("an unusable response was accepted")
			}
			if !errors.Is(err, ErrAmbiguousOutcome) {
				t.Errorf("err = %v, want %v", err, ErrAmbiguousOutcome)
			}
			back, _ := store.Load(r.ID)
			if back.Operation.Status == state.OperationWithdrawn {
				t.Error("an unusable response was recorded as a withdrawal")
			}
			if back.Operation.Recovery == "" {
				t.Error("nothing was recorded for an operator to act on")
			}
		})
	}
}

func TestWithdrawRefusesWithoutADispatchedOperation(t *testing.T) {
	store := newStore(t)
	r, _ := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, ErrNotEligible)
	}
	if s.closeCount() != 0 {
		t.Error("a close was sent for a run that dispatched nothing")
	}
}

func TestWithdrawNeedsAProviderAndAClock(t *testing.T) {
	r, store, _, pr := dispatched(t)
	if _, err := Withdraw(context.Background(), nil, store, r.ID, moving()); !errors.Is(err, ErrNotEligible) {
		t.Errorf("no provider: %v", err)
	}
	if _, err := Withdraw(context.Background(), pr, store, r.ID, nil); !errors.Is(err, ErrNotEligible) {
		t.Errorf("no clock: %v", err)
	}
}

// A rollback in progress means the change reached the base branch.
func TestWithdrawRefusesARunBeingRolledBack(t *testing.T) {
	r, store, s, pr := dispatched(t)
	if _, err := store.Update(r.ID, func(run *state.Run) error {
		return run.To(state.PhasePRMerged, at(), "merged")
	}); err != nil {
		t.Fatal(err)
	}
	_, err := Withdraw(context.Background(), pr, store, r.ID, moving())
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, ErrNotEligible)
	}
	if s.closeCount() != 0 {
		t.Error("a close was sent for a merged run")
	}
}
