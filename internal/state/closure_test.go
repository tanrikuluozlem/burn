package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The authorization fingerprint protects what was authorized. Progress is
// what happened, and recovery reads it as fact: a record saying a pull
// request was opened is acted on whether or not one was. These cases are all
// coherent, so the only thing that can refuse them is the path they arrived
// through.

// dispatchedProgress is exactly what a successful owner write looks like.
// Through Update rather than UpdateOwned it is a forgery; nothing about the
// values distinguishes them.
func dispatchedProgress(r *Run) error {
	r.Operation.CommitSHA = "commit-1"
	r.Operation.Completed = []string{StepBranch, StepCommit, StepPullRequest}
	r.Operation.Status = OperationDispatched
	r.Operation.PRNumber = 42
	r.Operation.PRURL = "https://pr.invalid/42"
	return r.To(PhasePRCreated, at(), "pull request")
}

func TestGenericUpdateCannotWriteOperationProgress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Run) error
		says   string
	}{
		{"a whole dispatch", dispatchedProgress, "cannot change the operation's progress"},
		{"one completed step", func(r *Run) error {
			r.Operation.Completed = []string{StepBranch}
			return nil
		}, "cannot change the operation's progress"},
		{"a recovery note", func(r *Run) error {
			r.Operation.Recovery = "an operator should look at this"
			return nil
		}, "cannot change the operation's progress"},
		{"the revision", func(r *Run) error {
			r.Operation.Revision = 99
			return nil
		}, "cannot change the operation's progress"},
		{"an observation", func(r *Run) error {
			r.Operation.Observed = &Observation{TakenAt: at(), At: at(),
				Finding: "verified", Detail: "forged"}
			return nil
		}, "cannot change the operation's observation"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)
		owner, _ := claimed(t, s, r)

		_, err := s.Update(r.ID, tc.change)
		if !errors.Is(err, ErrNotOwner) {
			t.Errorf("%s: Update = %v, want ErrNotOwner", tc.name, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		back, lerr := s.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Operation.Status != OperationClaimed || back.Operation.Observed != nil ||
			len(back.Operation.Completed) != 0 || back.Operation.Revision != 1 {
			t.Errorf("%s: the refused write landed: %+v", tc.name, back.Operation)
		}

		// The same change through the owner's path is accepted, which is what
		// makes this a permission boundary rather than a validation rule.
		if tc.name == "a whole dispatch" {
			if _, err := s.UpdateOwned(r.ID, owner, tc.change); err != nil {
				t.Errorf("the owner could not make the same change: %v", err)
			}
		}
	}
}

func TestOwnerProgressIsMonotonic(t *testing.T) {
	// A dispatched operation: every identity is established.
	for _, tc := range []struct {
		name   string
		change func(*Run) error
		is     error
		says   string
	}{
		{"a completed step unrecorded", func(r *Run) error {
			r.Operation.Completed = []string{StepBranch, StepCommit}
			return nil
		}, ErrInvalidTransition, "cannot be unrecorded"},
		{"a completed step reordered", func(r *Run) error {
			r.Operation.Completed = []string{StepCommit, StepBranch, StepPullRequest}
			return nil
		}, ErrInvalidTransition, "was \"branch\" and is now \"commit\""},
		{"a status moved backwards", func(r *Run) error {
			r.Operation.Status = OperationClaimed
			return nil
		}, ErrInvalidTransition, "cannot go from \"dispatched\" back to \"claimed\""},
		{"an established commit replaced", func(r *Run) error {
			r.Operation.CommitSHA = "commit-somewhere-else"
			return nil
		}, ErrImmutable, "the commit is already commit-1"},
		{"an established pull request replaced", func(r *Run) error {
			r.Operation.PRURL = "https://pr.invalid/99"
			return nil
		}, ErrImmutable, "the pull request is already"},
		{"an established pull request number replaced", func(r *Run) error {
			r.Operation.PRNumber = 99
			return nil
		}, ErrImmutable, "the pull request number is already 42"},
		{"the start time moved", func(r *Run) error {
			r.Operation.StartedAt = at().Add(time.Hour)
			return nil
		}, ErrImmutable, "start time is fixed"},
		{"an observation written by the owner", func(r *Run) error {
			r.Operation.Observed = &Observation{TakenAt: at(), At: at(),
				Finding: "verified", Detail: "the owner's own opinion"}
			return nil
		}, ErrNotOwner, "cannot change the operation's observation"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)
		owner, _ := claimed(t, s, r)
		if _, err := s.UpdateOwned(r.ID, owner, dispatchedProgress); err != nil {
			t.Fatalf("%s: could not stage the case: %v", tc.name, err)
		}

		_, err := s.UpdateOwned(r.ID, owner, tc.change)
		if !errors.Is(err, tc.is) {
			t.Errorf("%s: UpdateOwned = %v, want %v", tc.name, err, tc.is)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestOwnerMayStillAddProgress(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	for i, step := range []string{StepBranch, StepCommit} {
		back, err := s.UpdateOwned(r.ID, owner, func(run *Run) error {
			if step == StepCommit {
				run.Operation.CommitSHA = "commit-1"
			}
			run.Operation.Completed = append(run.Operation.Completed, step)
			return nil
		})
		if err != nil {
			t.Fatalf("recording %s: %v", step, err)
		}
		if want := i + 2; back.Operation.Revision != want {
			t.Errorf("after %s the revision is %d, want %d", step, back.Operation.Revision, want)
		}
	}
}

func TestObservationsAreBoundToTheProgressTheySaw(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	// An observer reads the record here: claimed, revision 1, no steps.
	seen := seenAt(owner, 1)

	// The owner records the branch while the observer is asking its remote
	// questions. The status does not move.
	back, err := s.UpdateOwned(r.ID, owner, func(run *Run) error {
		run.Operation.Completed = append(run.Operation.Completed, StepBranch)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if back.Operation.Status != OperationClaimed {
		t.Fatalf("the fixture moved the status to %q; the point is that it does not", back.Operation.Status)
	}

	_, err = s.Observe(r.ID, seen, observation(at(), "no_observable_artifact"))
	if !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("Observe = %v, want a stale observation", err)
	}
	if !strings.Contains(err.Error(), "revision 1") {
		t.Errorf("the refusal does not name the revision: %v", err)
	}
	final, _ := s.Load(r.ID)
	if final.Operation.Observed != nil {
		t.Errorf("a stale observation was recorded: %+v", final.Operation.Observed)
	}
}

func TestASlowerQueryDoesNotOverwriteANewerObservation(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)
	seen := seenAt(owner, 1)

	early, late := at(), at().Add(time.Minute)

	// B was taken later and records first.
	if _, err := s.Observe(r.ID, seen, Observation{TakenAt: late, At: late.Add(time.Second),
		Finding: "verified", Detail: "taken second, recorded first"}); err != nil {
		t.Fatal(err)
	}
	// A was taken first and completes afterwards: a slow remote query. Its
	// completion time is the newest thing in the record and it is still the
	// older view.
	_, err := s.Observe(r.ID, seen, Observation{TakenAt: early, At: late.Add(time.Hour),
		Finding: "unknown", Detail: "taken first, recorded last"})
	if !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("Observe = %v, want a stale observation", err)
	}
	back, _ := s.Load(r.ID)
	if back.Operation.Observed.Finding != "verified" {
		t.Errorf("the slower query overwrote the newer observation: %+v", back.Operation.Observed)
	}
}

func TestObservationTimingMustBeCoherent(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	for _, tc := range []struct {
		name string
		obs  Observation
		says string
	}{
		{"no taken time", Observation{At: at(), Finding: "unknown", Detail: "d"}, "time it was taken"},
		{"no recorded time", Observation{TakenAt: at(), Finding: "unknown", Detail: "d"}, "time it was recorded"},
		{"recorded before it was taken",
			Observation{TakenAt: at().Add(time.Hour), At: at(), Finding: "unknown", Detail: "d"},
			"was taken later"},
	} {
		if _, err := s.Observe(r.ID, seenAt(owner, 1), tc.obs); err == nil ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Observe = %v", tc.name, err)
		}
	}
}

func TestObservingDoesNotMoveTheRevision(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)

	back, err := s.Observe(r.ID, seenAt(owner, 1), observation(at(), "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	if back.Operation.Revision != 1 {
		t.Fatalf("an observation moved the revision to %d", back.Operation.Revision)
	}
	if _, err := s.Observe(r.ID, seenAt(owner, 1),
		observation(at().Add(time.Minute), "no_observable_artifact")); err != nil {
		t.Fatalf("a second observation of the same revision was refused: %v", err)
	}
}

func TestContentIdentitiesMustBeSHA256(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*AuthorizedOperation)
		says   string
	}{
		{"a short content hash", func(a *AuthorizedOperation) { a.ContentSHA256 = "abc123" }, "not a sha-256"},
		{"a truncated content hash", func(a *AuthorizedOperation) {
			a.ContentSHA256 = syntheticContentSHA[:63]
		}, "not a sha-256"},
		{"an over-long content hash", func(a *AuthorizedOperation) {
			a.ContentSHA256 = syntheticContentSHA + "0"
		}, "not a sha-256"},
		{"an upper-case content hash", func(a *AuthorizedOperation) {
			a.ContentSHA256 = strings.ToUpper(syntheticContentSHA)
		}, "not a sha-256"},
		{"a non-hex content hash", func(a *AuthorizedOperation) {
			a.ContentSHA256 = strings.Repeat("z", 64)
		}, "not a sha-256"},
		{"a missing content hash", func(a *AuthorizedOperation) { a.ContentSHA256 = "" },
			"identity of the content it writes"},
		{"a short patch hash", func(a *AuthorizedOperation) { a.PatchSHA256 = "patch-1" }, "not a sha-256"},
	} {
		s := newStore(t)
		r := approvedRun(t, s)
		if err := claimWith(t, s, r, tc.mutate); err == nil {
			t.Errorf("%s: the claim was accepted", tc.name)
		} else if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestGitObjectIdentifiersAreNotAssumedToBeSHA256(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commit   string
		accepted bool
	}{
		{"a sha-1 object id", strings.Repeat("a1b2c3d4", 5), true},
		{"a sha-256 object id", syntheticContentSHA, true},
		{"an abbreviated object id", "a1b2c3d", true},
		{"a tag-like name", "v1.4.2-rc1", true},
		{"one with a space", "commit base", false},
		{"one with a newline", "commit\n", false},
		{"an empty one", "", false},
		{"an absurdly long one", strings.Repeat("a", maxOpaqueID+1), false},
	} {
		s := newStore(t)
		r := approvedRun(t, s)
		err := claimWith(t, s, r, func(a *AuthorizedOperation) { a.BaseCommit = tc.commit })
		switch {
		case tc.accepted && err != nil:
			t.Errorf("%s was refused: %v", tc.name, err)
		case !tc.accepted && err == nil:
			t.Errorf("%s was accepted", tc.name)
		}
	}
}

func TestMalformedPersistedIdentitiesFailClosed(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	claimed(t, s, r)
	path := filepath.Join(s.root, r.ID, runFile)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, to, says string }{
		{"short", `"content_sha256": "abc"`, "not a sha-256"},
		{"malformed", `"content_sha256": "` + strings.Repeat("q", 64) + `"`, "not a sha-256"},
		{"missing", `"content_sha256": ""`, "identity of the content it writes"},
	} {
		tampered := strings.Replace(string(original),
			`"content_sha256": "`+syntheticContentSHA+`"`, tc.to, 1)
		if tampered == string(original) {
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

func TestAnOlderSchemaIsRefusedAndLeftAlone(t *testing.T) {
	s := newStore(t)
	r := approvedRun(t, s)
	claimed(t, s, r)
	path := filepath.Join(s.root, r.ID, runFile)
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	older := strings.Replace(string(current), `"schema_version": 5`, `"schema_version": 4`, 1)
	if older == string(current) {
		t.Fatal("the fixture did not change; SchemaVersion is not 5")
	}
	if err := os.WriteFile(path, []byte(older), filePerm); err != nil {
		t.Fatal(err)
	}

	_, err = s.Load(r.ID)
	if err == nil {
		t.Fatal("a version 4 record loaded")
	}
	for _, want := range []string{"state schema 4", "reads 5", "not migrated"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}

	// Refused means untouched. Not migrated, not repaired, not deleted.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the record was removed: %v", err)
	}
	if string(after) != older {
		t.Error("the refused record was rewritten")
	}

	// Every other path refuses it too, and leaves it alone as well.
	if _, err := s.Update(r.ID, func(*Run) error { return nil }); err == nil {
		t.Error("Update accepted a version 4 record")
	}
	if _, err := s.Claim(r.ID, func(run *Run) (AuthorizedOperation, error) {
		return syntheticAuthorized(run, "claim-2"), nil
	}); err == nil {
		t.Error("Claim accepted a version 4 record")
	}
	if again, _ := os.ReadFile(path); string(again) != older {
		t.Error("a refused write rewrote the record")
	}
}
