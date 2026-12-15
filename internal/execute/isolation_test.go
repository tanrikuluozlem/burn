package execute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A branch can carry all four restrictions and still be writable by every
// actor on a ruleset's bypass list. These tests pin that contract at the
// execution boundary.

// isolationRefusals are the four ways exclusive isolation fails to be
// established while the branch restrictions themselves are perfectly in
// place. Every one of them must refuse.
var isolationRefusals = []struct {
	name string
	set  func(*stub)
	says string
}{
	{"the bypass list is withheld — the ordinary production case",
		func(s *stub) { s.bypassHidden = true }, "is not visible to this credential"},
	{"a foreign actor may bypass",
		func(s *stub) { s.bypassForeign = true }, "a foreign bypass actor"},
	{"the execution credential cannot be identified",
		func(s *stub) { s.identityErr = true }, "own identity could not be established"},
	{"the rulesets cannot be listed",
		func(s *stub) { s.rulesetsErr = true }, "rulesets could not be listed"},
	{"Burn's own bypass does not permit a direct push",
		func(s *stub) { s.bypassMode = "pull_request" }, "does not permit the direct push"},
	{"nobody may bypass, so Burn may not write either",
		func(s *stub) { s.bypassMode = "exempt" }, "does not permit the direct push"},
	{"the ruleset collection cannot be enumerated completely",
		func(s *stub) { s.rulesetsTruncated = true }, "page 2 of the repository's rulesets"},
}

func TestActiveRestrictionsAloneDoNotAuthorizeDispatch(t *testing.T) {
	for _, tc := range isolationRefusals {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		tc.set(s)

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if !errors.Is(err, ErrNotEligible) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Dispatch = %v", tc.name, err)
			continue
		}
		// The restrictions were in place. That is the whole point: this is a
		// refusal of a branch whose four rules are active.
		if !strings.Contains(err.Error(), "isolation is not established") {
			t.Errorf("%s: the refusal does not say isolation was unestablished: %v", tc.name, err)
		}
		back := mustLoad(t, store, r.ID)
		switch {
		case back.Operation.Claimed():
			t.Errorf("%s: the run was claimed", tc.name)
		case back.Operation != nil:
			t.Errorf("%s: an operation record was written: %+v", tc.name, back.Operation)
		case s.mutations() != 0:
			t.Errorf("%s: %d mutations were sent", tc.name, s.mutations())
		case s.headOf(BranchName(r.ID)) != "":
			t.Errorf("%s: the operation branch was created", tc.name)
		}
	}
}

func TestRollbackEnforcesTheSameIsolationGuarantee(t *testing.T) {
	for _, tc := range isolationRefusals {
		r, pf, s, pr, store, _ := undoable(t)
		before := s.mutations()
		tc.set(s)

		_, err := Rollback(context.Background(), pr, store, pf, clk)
		if !errors.Is(err, ErrNotEligible) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Rollback = %v", tc.name, err)
			continue
		}
		back := mustLoad(t, store, r.ID)
		switch {
		case back.Rollback.Claimed():
			t.Errorf("%s: the rollback was claimed", tc.name)
		case s.mutations() != before:
			t.Errorf("%s: %d mutations were sent", tc.name, s.mutations()-before)
		case s.headOf(RollbackBranchName(r.ID)) != "":
			t.Errorf("%s: the revert branch was created", tc.name)
		}
	}
}

func TestEstablishedExclusiveIsolationAuthorizesDispatch(t *testing.T) {
	store := newStore(t)
	_, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	// The stub's default: four active restrictions, a visible bypass list
	// holding exactly Burn's own account with bypass mode "always", and a
	// readable identity.
	rec, err := Dispatch(context.Background(), pr, store, pf, clk)
	if err != nil {
		t.Fatalf("Dispatch = %v", err)
	}
	if rec.PRNumber == 0 {
		t.Fatalf("record = %+v", rec)
	}
	if s.seen(http.MethodGet, "/rulesets") == 0 {
		t.Error("the bypass list was never read")
	}
	if s.seen(http.MethodGet, "/user") == 0 {
		t.Error("the execution identity was never established")
	}
}
