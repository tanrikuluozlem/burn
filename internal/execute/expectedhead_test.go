package execute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/state"
)

func TestTheWriteIsConditionedOnTheAuthorizedBaseCommit(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	back := mustLoad(t, store, r.ID)
	body := s.lastBody(http.MethodPut, "/contents/")
	if !strings.Contains(body, `"expected_head":"`+back.Operation.Authorized.BaseCommit+`"`) {
		t.Errorf("the write was not conditioned on the authorized base commit: %s", body)
	}
}

func TestAWriteOntoAMovedBranchIsRefused(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	s.pushAfterCreate = true

	_, err := Dispatch(context.Background(), pr, store, pf, clk)
	if !errors.Is(err, ErrRemoteConflict) {
		t.Fatalf("Dispatch = %v, want a remote conflict", err)
	}
	back := mustLoad(t, store, r.ID)
	switch {
	case back.Operation.Did(state.StepCommit):
		t.Error("a commit was recorded on a branch that had moved")
	case back.Operation.PRNumber != 0:
		t.Error("a pull request was opened anyway")
	case s.seen(http.MethodPost, "/pulls") != 0:
		t.Error("a pull request was proposed after a refused write")
	}
}

func TestTheRollbackIsConditionedOnItsOwnBaseCommit(t *testing.T) {
	r, pf, s, pr, store, _ := undoable(t)
	// Merging the forward request moved the base branch. The rollback reads
	// the source as it stands now, which is a later commit.
	s.advanceBase("commit-merged")

	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	back := mustLoad(t, store, r.ID)
	fwd, undo := back.Operation.Authorized, back.Rollback.Authorized
	if undo.BaseCommit == "" || undo.BaseCommit == fwd.BaseCommit {
		t.Fatalf("the rollback base commit is %q and the forward one is %q", undo.BaseCommit, fwd.BaseCommit)
	}
	body := s.lastBody(http.MethodPut, "/contents/")
	switch {
	case !strings.Contains(body, `"expected_head":"`+undo.BaseCommit+`"`):
		t.Errorf("the revert write was not conditioned on the rollback's own base: %s", body)
	case strings.Contains(body, `"expected_head":"`+fwd.BaseCommit+`"`):
		t.Errorf("the revert write reused the forward base commit: %s", body)
	}
}

func TestDispatchIsUnavailableWithoutWriterIsolation(t *testing.T) {
	for _, missing := range []string{"creation", "update", "deletion", "non_fast_forward"} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		s.rulesMissing = []string{missing}

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if !errors.Is(err, ErrNotEligible) || !strings.Contains(err.Error(), missing) {
			t.Errorf("missing %s: Dispatch = %v", missing, err)
			continue
		}
		// Nothing was claimed and nothing was sent.
		back := mustLoad(t, store, r.ID)
		switch {
		case back.Operation.Claimed():
			t.Errorf("missing %s: the run was claimed anyway", missing)
		case s.mutations() != 0:
			t.Errorf("missing %s: %d mutations were sent", missing, s.mutations())
		}
	}
}

func TestRulesThatCannotBeReadAreAlsoARefusal(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	s.rulesErr = true

	_, err := Dispatch(context.Background(), pr, store, pf, clk)
	if !errors.Is(err, ErrNotEligible) {
		t.Fatalf("Dispatch = %v, want a refusal", err)
	}
	if s.mutations() != 0 {
		t.Errorf("%d mutations were sent", s.mutations())
	}
	if mustLoad(t, store, r.ID).Operation.Claimed() {
		t.Error("the run was claimed")
	}
}

func TestRollbackIsUnavailableWithoutWriterIsolation(t *testing.T) {
	r, pf, s, pr, store, _ := undoable(t)
	s.rulesMissing = []string{"update"}

	_, err := Rollback(context.Background(), pr, store, pf, clk)
	if !errors.Is(err, ErrNotEligible) || !strings.Contains(err.Error(), "update") {
		t.Fatalf("Rollback = %v", err)
	}
	if back := mustLoad(t, store, r.ID); back.Rollback.Claimed() {
		t.Error("the rollback was claimed anyway")
	}
}

func TestACommitThatIsNotWhatWasAuthorizedIsNeverProposed(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*stub)
		says string
	}{
		{"it touches another path", func(s *stub) { s.alsoChanges = "infra/secrets.yaml" },
			"changes 2 paths"},
		{"somebody else's commit is in between", func(s *stub) { s.extraCommit = true },
			"carries 2 commits beyond"},
		{"the content at the commit is not the authorized content",
			func(s *stub) { s.corruptWrite = `{"kind":"Deployment"}` }, "hashes to"},
		{"the comparison is at its documented cap", func(s *stub) { s.compareCapped = true },
			"could not be established as complete"},
		{"the comparison contradicts itself", func(s *stub) { s.compareAheadMismatch = true },
			"could not be compared"},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		tc.set(s)

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if !errors.Is(err, ErrAmbiguousOutcome) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Dispatch = %v", tc.name, err)
			continue
		}
		back := mustLoad(t, store, r.ID)
		switch {
		case s.seen(http.MethodPost, "/pulls") != 0:
			t.Errorf("%s: a pull request was proposed anyway", tc.name)
		case back.Operation.PRNumber != 0 || back.Operation.PRURL != "":
			t.Errorf("%s: a pull request was recorded: %+v", tc.name, back.Operation)
		case !back.Operation.Did(state.StepCommit):
			t.Errorf("%s: the commit that landed was forgotten", tc.name)
		case !back.Operation.Claimed():
			t.Errorf("%s: the claim did not survive", tc.name)
		case back.Operation.Recovery == "":
			t.Errorf("%s: nothing was left for an operator to read", tc.name)
		}
	}
}

func TestARestoringCommitThatIsNotWhatWasAuthorizedIsNeverProposed(t *testing.T) {
	r, pf, s, pr, store, _ := undoable(t)
	before := s.seen(http.MethodPost, "/pulls")
	s.alsoChanges = "infra/secrets.yaml"

	_, err := Rollback(context.Background(), pr, store, pf, clk)
	if !errors.Is(err, ErrAmbiguousOutcome) || !strings.Contains(err.Error(), "changes 2 paths") {
		t.Fatalf("Rollback = %v", err)
	}
	back := mustLoad(t, store, r.ID)
	switch {
	case s.seen(http.MethodPost, "/pulls") != before:
		t.Error("a revert request was proposed anyway")
	case back.Rollback.PRNumber != 0:
		t.Errorf("a revert request was recorded: %+v", back.Rollback)
	case !back.Rollback.Did(state.StepCommit):
		t.Error("the restoring commit was forgotten")
	}
}

func TestACleanDispatchStillReachesAPullRequest(t *testing.T) {
	store := newStore(t)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)

	rec, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if rec.PRNumber == 0 || rec.Status != state.OperationDispatched {
		t.Fatalf("record = %+v", rec)
	}
	if s.seen(http.MethodGet, "/compare/") == 0 {
		t.Error("the comparison was never made")
	}
	if s.seen(http.MethodGet, "/rules/branches/") == 0 {
		t.Error("writer isolation was never established")
	}
	_ = r
}
