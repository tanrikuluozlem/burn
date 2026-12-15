package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Immutability says an authorization cannot be altered once written. It says
// nothing about whether what was written is coherent, or whether it still
// agrees with the run around it. These are the tests for the second question.

func claimWith(t *testing.T, s *DirStore, r *Run, mutate func(*AuthorizedOperation)) error {
	t.Helper()
	_, err := s.Claim(r.ID, func(run *Run) (AuthorizedOperation, error) {
		a := syntheticAuthorized(run, "claim-1")
		mutate(&a)
		return a, nil
	})
	return err
}

func TestClaimRefusesAnIncoherentAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*AuthorizedOperation)
		says   string
	}{
		{"no content identity", func(a *AuthorizedOperation) { a.ContentSHA256 = "" },
			"identity of the content it writes"},
		{"no patch identity", func(a *AuthorizedOperation) { a.PatchSHA256 = "" }, "approved patch identity"},
		{"no claim time", func(a *AuthorizedOperation) { a.ClaimedAt = time.Time{} }, "no start time"},
		{"no attempt", func(a *AuthorizedOperation) { a.Attempt = 0 }, "records attempt 0"},
		{"head is the base", func(a *AuthorizedOperation) { a.Head = a.Base }, "into itself"},

		{"a resource outside the scope", func(a *AuthorizedOperation) {
			a.Expected.Changed = []string{"cpu", "limits"}
		}, "only cpu and memory requests are in scope"},
		{"the same resource twice", func(a *AuthorizedOperation) {
			a.Expected.Changed = []string{"cpu", "cpu"}
		}, `names "cpu" twice`},
		{"nothing changed", func(a *AuthorizedOperation) { a.Expected.Changed = nil }, "names no resource"},
		{"a change with no value to write", func(a *AuthorizedOperation) {
			a.Expected.CPUTo = ResourceValue{}
		}, "records no value to write"},
		{"a value for a resource it does not change", func(a *AuthorizedOperation) {
			a.Expected.MemTo = ResourceValue{Present: true, Quantity: "1Gi"}
		}, "does not change memory"},
		{"present with no quantity", func(a *AuthorizedOperation) {
			a.Expected.CPUTo = ResourceValue{Present: true}
		}, "present with no quantity"},
		{"absent with a quantity", func(a *AuthorizedOperation) {
			a.Expected.MemFrom = ResourceValue{Quantity: "1Gi"}
		}, "absent and also holds"},
		{"a quantity that is not one", func(a *AuthorizedOperation) {
			a.Expected.CPUTo = ResourceValue{Present: true, Quantity: "half a core"}
		}, "not a valid quantity"},

		{"another plan", func(a *AuthorizedOperation) { a.PlanHash = "another-plan" }, "authorized for plan"},
		{"another object", func(a *AuthorizedOperation) { a.Target.UID = "uid-other" }, "but the run is about"},
		{"an operation the approval does not authorize", func(a *AuthorizedOperation) { a.Digest = "digest-2" },
			"the approval authorises operation"},
		{"another container", func(a *AuthorizedOperation) { a.Container = "sidecar" }, "the run recorded"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)

		if err := claimWith(t, s, r, tc.mutate); err == nil {
			t.Errorf("%s: the claim was accepted", tc.name)
		} else if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		back, err := s.Load(r.ID)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if back.Operation != nil {
			t.Errorf("%s: a refused claim was written anyway", tc.name)
		}
	}
}

func TestAnOperationNeedsAnApproval(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	err := claimWith(t, s, r, func(*AuthorizedOperation) {})
	if err == nil || !strings.Contains(err.Error(), "no approval") {
		t.Fatalf("Claim on an unapproved run = %v", err)
	}
}

func TestOperationProgressMustAgreeWithItsStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Run) error
		says   string
	}{
		{"a claim with a pull request", func(r *Run) error {
			r.Operation.PRURL = "https://pr.invalid/42"
			r.Operation.PRNumber = 42
			r.Operation.CommitSHA = "commit-1"
			r.Operation.Completed = []string{StepBranch, StepCommit, StepPullRequest}
			return nil
		}, "a claim is the state before"},
		{"a dispatch with no pull request", func(r *Run) error {
			r.Operation.Status = OperationDispatched
			return r.To(PhasePRCreated, at(), "")
		}, "no pull request recorded"},
		{"a commit with no identity", func(r *Run) error {
			r.Operation.Completed = []string{StepBranch, StepCommit}
			return nil
		}, "completed commit with no commit identity"},
		{"an identity with no step", func(r *Run) error {
			r.Operation.CommitSHA = "commit-1"
			return nil
		}, "without recording the commit step"},
		{"steps out of order", func(r *Run) error {
			r.Operation.Completed = []string{StepCommit}
			r.Operation.CommitSHA = "commit-1"
			return nil
		}, "the steps are"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)
		owner, _ := claimed(t, s, r)

		_, err := s.UpdateOwned(r.ID, owner, tc.mutate)
		if err == nil {
			t.Errorf("%s: the write was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestLoadRefusesAnInvalidRecord(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	claimed(t, s, r)

	path := filepath.Join(s.root, r.ID, runFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to, says string }{
		{"the container was changed", `"container": "api"`, `"container": "sidecar"`, "the run recorded"},
		{"the plan hash was changed", `"plan_hash": "` + r.PlanHash + `"`,
			`"plan_hash": "deadbeef"`, "does not match its plan"},
		{"a presence flag was flipped", `"present": true`, `"present": false`, "absent and also holds"},
		{"a quantity was corrupted", `"quantity": "500m"`, `"quantity": "many"`, "not a valid quantity"},
	} {
		tampered := strings.Replace(string(raw), tc.from, tc.to, 1)
		if tampered == string(raw) {
			t.Fatalf("%s: the fixture did not change", tc.name)
		}
		if err := os.WriteFile(path, []byte(tampered), filePerm); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load(r.ID); err == nil {
			t.Errorf("%s: the record loaded", tc.name)
		} else if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestUpdateRefusesIllegalLifecycleChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Run) error
		is     error
		says   string
	}{
		{"a phase assigned directly", func(r *Run) error {
			r.Phase = PhasePRCreated
			return nil
		}, ErrInvalidTransition, "not by assignment"},
		{"a transition the machine does not allow", func(r *Run) error {
			r.History = append(r.History, Transition{From: PhaseApproved, To: PhaseDeployed, At: at()})
			r.Phase = PhaseDeployed
			return nil
		}, ErrInvalidTransition, "cannot become"},
		{"a transition from somewhere the run has not been", func(r *Run) error {
			r.History = append(r.History, Transition{From: PhasePRMerged, To: PhaseDeploying, At: at()})
			r.Phase = PhaseDeploying
			return nil
		}, ErrInvalidTransition, "while the run was"},
		{"history shortened", func(r *Run) error {
			r.History = nil
			return nil
		}, ErrInvalidTransition, "cannot be shortened"},
		{"history rewritten", func(r *Run) error {
			r.History[0].Note = "something else"
			return nil
		}, ErrInvalidTransition, "was rewritten"},
		{"a transition with no phase to show for it", func(r *Run) error {
			r.History = append(r.History, Transition{From: PhaseApproved, To: PhasePRCreated, At: at()})
			return nil
		}, ErrInvalidTransition, "transitions end at"},
		{"an operation conjured outside the claim path", func(r *Run) error {
			r.Operation = &OperationRecord{
				Authorized: syntheticAuthorized(r, "forged"),
				Status:     OperationClaimed,
				StartedAt:  at(),
			}
			return nil
		}, ErrImmutable, "created only by its own claim path"},
		{"the target replaced", func(r *Run) error {
			r.Target.UID = "uid-other"
			return nil
		}, ErrImmutable, "fixed when the run is recorded"},
		{"the identity replaced", func(r *Run) error {
			r.ID = "another-run"
			return nil
		}, ErrImmutable, "identity cannot be changed"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)

		_, err := s.Update(r.ID, tc.change)
		if !errors.Is(err, tc.is) {
			t.Errorf("%s: Update = %v, want %v", tc.name, err, tc.is)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		back, lerr := s.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Phase != PhaseApproved || back.Operation != nil {
			t.Errorf("%s: the refused change was written: %q %+v", tc.name, back.Phase, back.Operation)
		}
	}
}

func TestApprovalIsFrozenOnceAnOperationIsClaimed(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	for _, tc := range []struct {
		name   string
		change func(*Run) error
	}{
		{"rebound", func(r *Run) error { r.Approval.OperationDigest = "digest-2"; return nil }},
		{"extended", func(r *Run) error { r.Approval.ExpiresAt = at().Add(100 * time.Hour); return nil }},
		{"reattributed", func(r *Run) error { r.Approval.Operator = "somebody-else"; return nil }},
		{"removed", func(r *Run) error { r.Approval = nil; return nil }},
	} {
		if _, err := s.Update(r.ID, tc.change); !errors.Is(err, ErrImmutable) {
			t.Errorf("the approval was %s: %v", tc.name, err)
		}
		if _, err := s.UpdateOwned(r.ID, owner, tc.change); !errors.Is(err, ErrImmutable) {
			t.Errorf("the owner %s the approval: %v", tc.name, err)
		}
	}
}

// observation is one taken and recorded at the same instant, which is what a
// test clock gives. takenAt is what Observe orders by.
func observation(takenAt time.Time, finding string) Observation {
	return Observation{TakenAt: takenAt, At: takenAt, Finding: finding, Detail: "synthetic observation"}
}

func seenAt(claimID string, revision int) OperationSeen {
	return OperationSeen{ClaimID: claimID, Status: OperationClaimed, Revision: revision}
}

func TestObserveRecordsOnlyTheFinding(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	back, err := s.Observe(r.ID, seenAt(owner, 1), observation(at(), "partial"))
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if back.Operation.Observed == nil || back.Operation.Observed.Finding != "partial" {
		t.Fatalf("observation = %+v", back.Operation.Observed)
	}
	// Everything the owner holds is untouched.
	switch {
	case back.Operation.Status != OperationClaimed:
		t.Errorf("status = %q", back.Operation.Status)
	case back.Operation.Authorized.ClaimID != owner:
		t.Error("the claim moved")
	case back.Phase != PhaseApproved:
		t.Errorf("phase = %q", back.Phase)
	case len(back.Operation.Completed) != 0 || back.Operation.PRURL != "":
		t.Errorf("progress appeared: %+v", back.Operation)
	}
}

func TestObserveRefusesAStaleOrForeignObservation(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	// Of a different operation than the one on disk.
	_, err := s.Observe(r.ID, seenAt("somebody-else", 1), observation(at(), "verified"))
	if !errors.Is(err, ErrStaleObservation) {
		t.Errorf("foreign claim = %v", err)
	}
	// Of a status the record has moved past.
	_, err = s.Observe(r.ID, OperationSeen{ClaimID: owner, Status: OperationDispatched, Revision: 1},
		observation(at(), "verified"))
	if !errors.Is(err, ErrStaleObservation) {
		t.Errorf("stale status = %v", err)
	}
	// Named by nothing at all.
	_, err = s.Observe(r.ID, OperationSeen{Status: OperationClaimed, Revision: 1}, observation(at(), "verified"))
	if !errors.Is(err, ErrStaleObservation) {
		t.Errorf("unnamed observation = %v", err)
	}

	// And an older observation does not replace a newer one.
	seen := seenAt(owner, 1)
	if _, err := s.Observe(r.ID, seen, observation(at().Add(time.Minute), "partial")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Observe(r.ID, seen, observation(at(), "unknown")); !errors.Is(err, ErrStaleObservation) {
		t.Errorf("older observation = %v", err)
	}
	back, _ := s.Load(r.ID)
	if back.Operation.Observed.Finding != "partial" {
		t.Errorf("the newer observation was replaced: %+v", back.Operation.Observed)
	}
}

func TestExpiredApprovalStillReadsAndObserves(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	if _, err := s.Update(r.ID, func(run *Run) error {
		run.Approval.ExpiresAt = at().Add(-time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	owner, _ := claimed(t, s, r)

	if _, err := s.Load(r.ID); err != nil {
		t.Fatalf("an expired approval made the record unreadable: %v", err)
	}
	if _, err := s.Observe(r.ID, seenAt(owner, 1), observation(at(), "unknown")); err != nil {
		t.Fatalf("an expired approval blocked a read-only observation: %v", err)
	}
}
