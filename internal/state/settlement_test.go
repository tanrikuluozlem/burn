package state

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/policy"
)

// Every case below goes through Store.SettleRollback directly, with a
// callback that does what execute.Settle would never do: the invariants have
// to hold at the persistence boundary, not only in the one caller that
// currently writes through it.

func syntheticRollback(r *Run, claimID string) AuthorizedRollback {
	fwd := r.Operation.Authorized
	return AuthorizedRollback{
		Digest: "rollback-digest-1", Forward: fwd.Digest, ForwardClaimID: fwd.ClaimID,
		PlanHash: r.PlanHash, RepoURL: fwd.RepoURL, Base: fwd.Base, Path: fwd.Path,
		Head: "burn/revert/" + r.ID, Target: r.Target, Prepared: r.Target,
		Container: fwd.Container, BaseCommit: "commit-after-merge", BlobSHA: "blob-2",
		ContentSHA256: syntheticContentSHA,
		Restore: ResourceDelta{Changed: []string{"cpu"},
			CPUFrom: fwd.Expected.CPUTo, CPUTo: fwd.Expected.CPUFrom},
		ClaimID: claimID, ClaimedAt: at(), Attempt: 1,
	}
}

// proposedRollback builds a run whose rollback has opened its revert request
// and had it observed merged — the state settlement starts from.
func proposedRollback(t *testing.T, s *DirStore) (*Run, string) {
	t.Helper()
	r := approvedRun(t, s)
	owner, _ := claimed(t, s, r)
	if _, err := s.UpdateOwned(r.ID, owner, dispatchedProgress); err != nil {
		t.Fatal(err)
	}

	// A second operator decision, bound to the rollback.
	a, err := policy.Grant(policy.Decision{Allowed: true}, r.Plan, r.Target.UID, "second", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Bind("rollback-digest-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(r.ID, func(run *Run) error { run.RollbackApproval = a; return nil }); err != nil {
		t.Fatal(err)
	}

	id, err := NewClaimID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimRollback(r.ID, func(run *Run) (AuthorizedRollback, error) {
		return syntheticRollback(run, id), nil
	}); err != nil {
		t.Fatalf("ClaimRollback: %v", err)
	}
	if _, err := s.UpdateRollbackOwned(r.ID, id, func(run *Run) error {
		run.Rollback.CommitSHA = "revert-commit-1"
		run.Rollback.Completed = []string{StepBranch, StepCommit, StepPullRequest}
		run.Rollback.Status = RollbackProposed
		run.Rollback.PRNumber = 43
		run.Rollback.PRURL = "https://pr.invalid/43"
		return nil
	}); err != nil {
		t.Fatalf("recording the revert request: %v", err)
	}
	back, err := s.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return back, id
}

func seenRollback(r *Run) OperationSeen {
	return OperationSeen{ClaimID: r.Rollback.Authorized.ClaimID,
		Status: r.Rollback.Status, Revision: r.Rollback.Revision}
}

func mergedAtTime() time.Time { return at().Add(time.Hour) }

// settleMergeStep is the one well-formed settlement, used to reach the states
// the later cases need.
func settleMergeStep(t *testing.T, s *DirStore, r *Run) *Run {
	t.Helper()
	out, err := s.SettleRollback(r.ID, seenRollback(r), func(run *Run) error {
		run.Rollback.Status = RollbackMerged
		run.Rollback.MergedAt = mergedAtTime()
		run.Rollback.Evidence = append(run.Rollback.Evidence, SettlementEvidence{
			Status: RollbackMerged, TakenAt: mergedAtTime(), RecordedAt: mergedAtTime().Add(time.Minute),
			Revision: run.Rollback.Revision, Detail: "observed merged",
		})
		return nil
	})
	if err != nil {
		t.Fatalf("the well-formed merge settlement was refused: %v", err)
	}
	return out
}

func TestSettlementEvidenceChainIsEnforcedAtTheBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Run)
		says   string
	}{
		{"a status with no evidence at all", func(r *Run) {
			r.Rollback.Status = RollbackMerged
			r.Rollback.MergedAt = mergedAtTime()
		}, "records exactly one piece of evidence"},

		{"evidence for a status it did not reach", func(r *Run) {
			r.Rollback.Status = RollbackMerged
			r.Rollback.MergedAt = mergedAtTime()
			r.Rollback.Evidence = []SettlementEvidence{{Status: RollbackRestored,
				TakenAt: mergedAtTime(), RecordedAt: mergedAtTime(), Revision: r.Rollback.Revision,
				Detail: "wrong status"}}
		}, "recorded evidence for"},

		{"two pieces at once", func(r *Run) {
			r.Rollback.Status = RollbackMerged
			r.Rollback.MergedAt = mergedAtTime()
			e := SettlementEvidence{Status: RollbackMerged, TakenAt: mergedAtTime(),
				RecordedAt: mergedAtTime(), Revision: r.Rollback.Revision, Detail: "d"}
			r.Rollback.Evidence = []SettlementEvidence{e, e}
		}, "exactly one piece of evidence"},

		{"evidence taken against another revision", func(r *Run) {
			r.Rollback.Status = RollbackMerged
			r.Rollback.MergedAt = mergedAtTime()
			r.Rollback.Evidence = append(r.Rollback.Evidence, SettlementEvidence{
				Status: RollbackMerged, TakenAt: mergedAtTime(), RecordedAt: mergedAtTime(),
				Revision: r.Rollback.Revision + 7, Detail: "d"})
		}, "the record it was taken against was at"},

		{"a merge moment that disagrees with its evidence", func(r *Run) {
			r.Rollback.Status = RollbackMerged
			r.Rollback.MergedAt = mergedAtTime()
			r.Rollback.Evidence = append(r.Rollback.Evidence, SettlementEvidence{
				Status: RollbackMerged, TakenAt: mergedAtTime().Add(time.Hour),
				RecordedAt: mergedAtTime().Add(time.Hour), Revision: r.Rollback.Revision, Detail: "d"})
		}, "but the record says the revert was observed merged at"},

		{"a status jump", func(r *Run) {
			r.Rollback.Status = RollbackRestored
			r.Rollback.MergedAt = mergedAtTime()
			r.Rollback.Evidence = append(r.Rollback.Evidence, SettlementEvidence{
				Status: RollbackRestored, TakenAt: mergedAtTime(), RecordedAt: mergedAtTime(),
				Revision: r.Rollback.Revision, Detail: "d"})
		}, "advances one status at a time"},
	} {
		s := newStore(t)
		r, _ := proposedRollback(t, s)

		_, err := s.SettleRollback(r.ID, seenRollback(r), func(run *Run) error {
			tc.change(run)
			return nil
		})
		if err == nil {
			t.Errorf("%s: the settlement was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		back, lerr := s.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		if back.Rollback.Status != RollbackProposed || len(back.Rollback.Evidence) != 0 {
			t.Errorf("%s: the refused settlement landed: %+v", tc.name, back.Rollback)
		}
	}
}

func TestSettlementEvidenceIsAppendOnly(t *testing.T) {
	s := newStore(t)
	r, _ := proposedRollback(t, s)
	merged := settleMergeStep(t, s, r)

	restored := func(e ...SettlementEvidence) func(*Run) error {
		return func(run *Run) error {
			run.Rollback.Status = RollbackRestored
			run.Rollback.Evidence = e
			return nil
		}
	}
	good := SettlementEvidence{Status: RollbackRestored, TakenAt: mergedAtTime().Add(time.Minute),
		RecordedAt: mergedAtTime().Add(2 * time.Minute), Revision: merged.Rollback.Revision,
		Detail: "restored"}
	first := merged.Rollback.Evidence[0]

	for _, tc := range []struct {
		name   string
		change func(*Run) error
		says   string
	}{
		{"the earlier entry rewritten", restored(
			SettlementEvidence{Status: RollbackMerged, TakenAt: first.TakenAt,
				RecordedAt: first.RecordedAt, Revision: first.Revision, Detail: "edited"}, good),
			"was rewritten"},
		{"the earlier entry dropped", restored(good), "exactly one piece of evidence"},
		{"the entries reordered", restored(good, first), "recorded evidence for"},
		// Taken exactly at the merge: the restoration cannot have reached the
		// workload in no time at all.
		{"restoration evidence taken at the merge", restored(first,
			SettlementEvidence{Status: RollbackRestored, TakenAt: mergedAtTime(),
				RecordedAt: mergedAtTime().Add(5 * time.Minute), Revision: merged.Rollback.Revision,
				Detail: "d"}),
			"not after the revert was observed merged"},
		// Taken before it: refused by the chain's own ordering rule, which
		// reaches the same conclusion one step earlier.
		{"restoration evidence taken before the merge", restored(first,
			SettlementEvidence{Status: RollbackRestored, TakenAt: mergedAtTime().Add(-time.Minute),
				RecordedAt: mergedAtTime().Add(5 * time.Minute), Revision: merged.Rollback.Revision,
				Detail: "d"}),
			"before the evidence before it"},
	} {
		_, err := s.SettleRollback(r.ID, seenRollback(merged), tc.change)
		if err == nil {
			t.Errorf("%s: the settlement was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// The well-formed one is accepted, which is what makes the rest a rule
	// rather than a refusal of everything.
	out, err := s.SettleRollback(r.ID, seenRollback(merged), restored(first, good))
	if err != nil {
		t.Fatalf("the well-formed restoration settlement was refused: %v", err)
	}
	if len(out.Rollback.Evidence) != 2 || out.Rollback.Status != RollbackRestored {
		t.Fatalf("rollback = %+v", out.Rollback)
	}
}

func TestTheMergeMomentIsWrittenOnce(t *testing.T) {
	s := newStore(t)
	r, _ := proposedRollback(t, s)

	// It cannot be set while settling something else: there is nothing else
	// to settle from proposed, and from merged onwards it already exists.
	merged := settleMergeStep(t, s, r)
	first := merged.Rollback.Evidence[0]

	_, err := s.SettleRollback(r.ID, seenRollback(merged), func(run *Run) error {
		run.Rollback.Status = RollbackRestored
		run.Rollback.MergedAt = mergedAtTime().Add(time.Hour) // rewritten
		run.Rollback.Evidence = append(run.Rollback.Evidence, SettlementEvidence{
			Status: RollbackRestored, TakenAt: mergedAtTime().Add(2 * time.Hour),
			RecordedAt: mergedAtTime().Add(2 * time.Hour), Revision: merged.Rollback.Revision,
			Detail: "d"})
		return nil
	})
	if !errors.Is(err, ErrImmutable) || !strings.Contains(err.Error(), "cannot be rewritten") {
		t.Fatalf("rewriting the merge moment = %v", err)
	}
	back, _ := s.Load(r.ID)
	if !back.Rollback.MergedAt.Equal(mergedAtTime().UTC()) {
		t.Errorf("the merge moment moved to %s", back.Rollback.MergedAt)
	}
	if len(back.Rollback.Evidence) != 1 || back.Rollback.Evidence[0] != first {
		t.Errorf("the chain changed: %+v", back.Rollback.Evidence)
	}
}

func TestCompletionNeedsItsWholeChain(t *testing.T) {
	s := newStore(t)
	r, _ := proposedRollback(t, s)
	merged := settleMergeStep(t, s, r)

	// Straight from merged to complete, with evidence for complete.
	_, err := s.SettleRollback(r.ID, seenRollback(merged), func(run *Run) error {
		run.Rollback.Status = RollbackComplete
		run.Rollback.Evidence = append(run.Rollback.Evidence, SettlementEvidence{
			Status: RollbackComplete, TakenAt: mergedAtTime().Add(time.Minute),
			RecordedAt: mergedAtTime().Add(time.Minute), Revision: merged.Rollback.Revision,
			Detail: "healthy"})
		return nil
	})
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("merged -> complete = %v", err)
	}
	if back, _ := s.Load(r.ID); back.Rollback.Status != RollbackMerged {
		t.Errorf("status = %q", back.Rollback.Status)
	}
}

// This is an existing invariant — check() compares the settlement fingerprint
// and refuses any path but a rollback settlement. It is asserted here rather
// than guarded again.

func TestOnlyASettlementCanWriteSettlementEvidence(t *testing.T) {
	forge := func(r *Run) error {
		r.Rollback.MergedAt = mergedAtTime()
		r.Rollback.Evidence = append(r.Rollback.Evidence, SettlementEvidence{
			Status: RollbackMerged, TakenAt: mergedAtTime(), RecordedAt: mergedAtTime(),
			Revision: r.Rollback.Revision, Detail: "forged"})
		return nil
	}

	s := newStore(t)
	r, _ := proposedRollback(t, s)
	owner := r.Rollback.Authorized.ClaimID

	if _, err := s.Update(r.ID, forge); !errors.Is(err, ErrNotOwner) {
		t.Errorf("a generic update wrote settlement evidence: %v", err)
	}
	if _, err := s.UpdateRollbackOwned(r.ID, owner, forge); !errors.Is(err, ErrNotOwner) {
		t.Errorf("the rollback's own owner wrote settlement evidence: %v", err)
	}
	if _, err := s.UpdateOwned(r.ID, r.Operation.Authorized.ClaimID, forge); err == nil {
		t.Error("the forward owner wrote settlement evidence")
	}
	// An observation path writes only the observation, and the store builds
	// that change itself, so there is no callback to forge with at all.
	if _, err := s.ObserveRollback(r.ID, seenRollback(r), Observation{
		TakenAt: at(), At: at(), Finding: ObservedMerged, Detail: "seen"}); err != nil {
		t.Fatalf("a legitimate observation was refused: %v", err)
	}
	back, _ := s.Load(r.ID)
	if len(back.Rollback.Evidence) != 0 || !back.Rollback.MergedAt.IsZero() {
		t.Errorf("an observation produced settlement evidence: %+v", back.Rollback)
	}
}
