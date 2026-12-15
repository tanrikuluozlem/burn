package execute

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// undoable builds a run whose forward change has been dispatched and is in the
// base branch, with an independent rollback approval bound to the rollback.
//
// The stub's write lands on the file the base read returns, which is what a
// merged pull request leaves behind, so the drift check has something real to
// check against.
func undoable(t *testing.T) (*state.Run, RollbackPreflight, *stub, *httpProvider, *state.DirStore, string) {
	t.Helper()
	root := t.TempDir()
	store := newStoreAt(t, root)
	r, pf := approved(t, store, preState())
	s, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	mergeForward(t, store, pr, s, r.ID)
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return back, undoPreflight(t, store, back), s, pr, store, root
}

// mergeForward merges the run's own pull request and reconciles it, which is
// what attributes the values now in the source to this operation. A rollback
// refuses to proceed without it.
func mergeForward(t *testing.T, store *state.DirStore, pr Provider, s *stub, id string) {
	t.Helper()
	r := mustLoad(t, store, id)
	s.mutatePR(r.Operation.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	if _, err := store.Update(id, func(run *state.Run) error {
		return run.To(state.PhasePRMerged, at(), "merged")
	}); err != nil {
		t.Fatal(err)
	}
	res, err := Reconcile(context.Background(), pr, store, id, clk)
	if err != nil {
		t.Fatal(err)
	}
	if res.Finding != FindingMerged {
		t.Fatalf("the forward request was not observed merged: %q %s", res.Finding, res.Detail)
	}
}

// undoPreflight grants the second approval and builds the gate for it.
func undoPreflight(t *testing.T, store *state.DirStore, r *state.Run) RollbackPreflight {
	t.Helper()
	op, err := UndoOf(r)
	if err != nil {
		t.Fatal(err)
	}
	a, err := policy.Grant(policy.Evaluate(policyConfig(), subject(), r.Plan), r.Plan,
		target().UID, "second-operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Bind(op.Digest()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(r.ID, func(run *state.Run) error {
		run.RollbackApproval = a
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	back, err := store.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return RollbackPreflight{Run: back, Policy: policyConfig(), Subject: subject(),
		Current: target(), Mapping: resolution(), Operation: op}
}

func TestRollbackNeedsItsOwnApproval(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight)
		says  string
	}{
		{"no rollback approval at all", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error { run.RollbackApproval = nil; return nil })
		}, "does not authorise undoing it"},

		{"the forward approval reused", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error {
				run.RollbackApproval = run.Approval
				return nil
			})
		}, "bound to the FORWARD operation"},

		{"a copy of the forward approval", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error {
				copied := *run.Approval
				run.RollbackApproval = &copied
				return nil
			})
		}, "bound to the FORWARD operation"},

		{"bound to another operation", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error {
				run.RollbackApproval.OperationDigest = "some-other-operation"
				return nil
			})
		}, "authorises a different operation"},

		{"expired", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error {
				run.RollbackApproval.ExpiresAt = at().Add(-time.Minute)
				return nil
			})
		}, "expired"},

		{"for another object", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			mustUpdate(t, store, r.ID, func(run *state.Run) error {
				run.RollbackApproval.TargetUID = "uid-9"
				return nil
			})
		}, "different object"},

		{"policy now refuses the workload", func(t *testing.T, store *state.DirStore, r *state.Run, pf *RollbackPreflight) {
			pf.Policy.Namespaces = nil
		}, "policy refused"},
	} {
		r, pf, s, pr, store, _ := undoable(t)
		tc.stage(t, store, r, &pf)

		_, err := Rollback(context.Background(), pr, store, pf, clk)
		if err == nil {
			t.Errorf("%s: the rollback proceeded", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if n := s.mutations(); n != 3 {
			t.Errorf("%s: %d remote mutations, want only the forward dispatch's 3", tc.name, n)
		}
		back := mustLoad(t, store, r.ID)
		if back.Rollback != nil {
			t.Errorf("%s: a rollback was claimed anyway", tc.name)
		}
	}
}

func TestForwardAndRollbackDigestsCannotCollide(t *testing.T) {
	r, pf, _, _, _, _ := undoable(t)
	fwd := r.Operation.Authorized.Digest
	if got := pf.Operation.Digest(); got == fwd {
		t.Fatal("the rollback digest equals the forward digest")
	}
	// And it is stable: the same rollback produces the same digest.
	if pf.Operation.Digest() != pf.Operation.Digest() {
		t.Error("the rollback digest is not deterministic")
	}
	// Changing any bound field changes it.
	for _, mutate := range []func(*RollbackOperation){
		func(o *RollbackOperation) { o.Container = "sidecar" },
		func(o *RollbackOperation) { o.Forward = "another-operation" },
		func(o *RollbackOperation) { o.Source.Path = "apps/other.json" },
		func(o *RollbackOperation) { o.Restore.CPUTo.Quantity = "3" },
		func(o *RollbackOperation) { o.Restore.Changed = []string{"cpu"} },
	} {
		other := pf.Operation
		mutate(&other)
		if other.Digest() == pf.Operation.Digest() {
			t.Error("two different rollbacks produced one digest")
		}
	}
}

func TestRollbackSucceedsAndIsDistinctFromTheForwardOperation(t *testing.T) {
	r, pf, s, pr, store, _ := undoable(t)

	rec, err := Rollback(context.Background(), pr, store, pf, clk)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rec.Status != state.RollbackProposed {
		t.Errorf("status = %q", rec.Status)
	}

	back := mustLoad(t, store, r.ID)
	fwd, undo := back.Operation, back.Rollback
	switch {
	case undo.Authorized.Head == fwd.Authorized.Head:
		t.Error("the rollback reused the forward branch")
	case undo.Authorized.Head != "burn/revert/"+r.ID:
		t.Errorf("head = %q", undo.Authorized.Head)
	case undo.Authorized.ClaimID == fwd.Authorized.ClaimID:
		t.Error("the rollback reused the forward claim")
	case undo.CommitSHA == fwd.CommitSHA:
		t.Error("the rollback reused the forward commit")
	case undo.PRURL == fwd.PRURL:
		t.Error("the rollback reused the forward pull request")
	case back.Phase != state.PhaseRollingBack:
		t.Errorf("phase = %q", back.Phase)
	}
	// The forward record is untouched by the rollback's owner.
	if fwd.Status != state.OperationDispatched || fwd.Revision != 4 {
		t.Errorf("the forward record moved: %+v", fwd.Progress)
	}
	// The restored manifest is what landed.
	if !strings.Contains(s.file, `"cpu": "2"`) || !strings.Contains(s.file, `"memory": "4Gi"`) {
		t.Errorf("the restoration did not land: %s", s.file)
	}
}

func TestConcurrentRollbackClaimsAcrossStores(t *testing.T) {
	r, pf, s, pr, store, root := undoable(t)
	other, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}

	first, err1 := Rollback(context.Background(), pr, store, pf, clk)
	_, err2 := Rollback(context.Background(), pr, other, pf, clk)

	if err1 != nil || first == nil {
		t.Fatalf("the first rollback failed: %v", err1)
	}
	if err2 == nil {
		t.Fatal("a second rollback was dispatched")
	}
	if !strings.Contains(err2.Error(), "already has a rollback") {
		t.Errorf("second = %v", err2)
	}
	// Exactly one revert branch, one revert commit and one revert request on
	// top of the forward dispatch's three.
	if n := s.mutations(); n != 6 {
		t.Errorf("%d mutations, want 6", n)
	}
	back := mustLoad(t, store, r.ID)
	if back.Rollback.Authorized.ClaimID != first.Authorized.ClaimID {
		t.Error("the rollback claim moved")
	}
}

func TestRollbackIntentIsDurableBeforeAnyMutation(t *testing.T) {
	r, pf, s, pr, store, root := undoable(t)
	s.failCreateRef = true
	before := s.mutations()

	if _, err := Rollback(context.Background(), pr, store, pf, clk); err == nil {
		t.Fatal("the fixture did not stop at the first mutation")
	}
	observer, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	back, err := observer.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Rollback == nil || !back.Rollback.Claimed() {
		t.Fatalf("the rollback claim was not durable: %+v", back.Rollback)
	}
	if s.seen("PUT", "/contents/")-1 != 0 || s.seen("POST", "/pulls")-1 != 0 {
		t.Errorf("mutations continued after the first failure (total %d, before %d)", s.mutations(), before)
	}
}

func mustUpdate(t *testing.T, store *state.DirStore, id string, change func(*state.Run) error) {
	t.Helper()
	if _, err := store.Update(id, change); err != nil {
		t.Fatalf("staging: %v", err)
	}
}

func mustLoad(t *testing.T, store *state.DirStore, id string) *state.Run {
	t.Helper()
	r, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func settled(t *testing.T) (*state.Run, *state.DirStore, *stub, *httpProvider) {
	t.Helper()
	r, pf, s, pr, store, _ := undoable(t)
	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	return mustLoad(t, store, r.ID), store, s, pr
}

func TestARevertProposalIsNotARollback(t *testing.T) {
	r, store, s, pr := settled(t)

	// Open, not merged: reconciliation says so and nothing advances.
	found := reconcileRollbackAt(t, pr, store, r.ID, at())
	if found.Finding != FindingVerified {
		t.Fatalf("the revert request was not recognised: %q %s", found.Finding, found.Detail)
	}
	_, err := settleMerge(store, r.ID, clk)
	if err == nil || !strings.Contains(err.Error(), "not a merged one") {
		t.Fatalf("Settle on an open request = %v", err)
	}
	if back := mustLoad(t, store, r.ID); back.Phase != state.PhaseRollingBack ||
		back.Rollback.Status != state.RollbackProposed {
		t.Errorf("the run moved: %q %q", back.Phase, back.Rollback.Status)
	}

	// Merged, reconciled: the rollback advances exactly one step, and the
	// moment the merge was observed is written down.
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	if found := reconcileRollbackAt(t, pr, store, r.ID, mergedAt); found.Finding != FindingMerged {
		t.Fatalf("finding = %q: %s", found.Finding, found.Detail)
	}
	settleAt := func() time.Time { return mergedAt.Add(time.Minute) }
	rec, err := settleMerge(store, r.ID, settleAt)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	switch {
	case rec.Status != state.RollbackMerged:
		t.Fatalf("status = %q", rec.Status)
	case !rec.MergedAt.Equal(mergedAt.UTC()):
		t.Errorf("merged at %s, want the time it was observed, %s", rec.MergedAt, mergedAt.UTC())
	case len(rec.Evidence) != 1 || rec.Evidence[0].Status != state.RollbackMerged:
		t.Errorf("evidence = %+v", rec.Evidence)
	}
	if back := mustLoad(t, store, r.ID); back.Phase != state.PhaseRollingBack {
		t.Errorf("a merged revert marked the run %q", back.Phase)
	}

	// Merged and nothing observed in the cluster: still not complete.
	_, err = settleMerge(store, r.ID, settleAt)
	if err == nil || !strings.Contains(err.Error(), "needs a reader") {
		t.Fatalf("Settle with nothing to observe the workload with = %v", err)
	}
}

func TestPreMergeObservationsCannotSettleARestoration(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })

	mergedAt := at().Add(10 * time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err != nil {
		t.Fatal(err)
	}

	// The workload is restored and healthy; the observation is taken a minute
	// before the merge was seen.
	early := func() time.Time { return mergedAt.Add(-time.Minute) }
	_, err := settleWith(store, r.ID, restoredWorkload(true, true), early)
	if err == nil || !strings.Contains(err.Error(), "before the revert was observed merged") {
		t.Fatalf("Settle with a pre-merge clock = %v", err)
	}

	// A controller that has not caught up is not an observation of the spec
	// that is there.
	stale := restoredWorkload(true, true)
	stale.ObservedGeneration = stale.Generation - 1
	_, err = settleWith(store, r.ID, stale, laterThan(mergedAt))
	if err == nil || !strings.Contains(err.Error(), "had not acted on the spec it read") {
		t.Fatalf("Settle on a stale generation = %v", err)
	}

	// Taken after the merge, against a restored workload: accepted.
	rec, err := settleWith(store, r.ID, restoredWorkload(true, true), laterThan(mergedAt))
	if err != nil {
		t.Fatalf("Settle on a post-merge observation: %v", err)
	}
	if rec.Status != state.RollbackRestored {
		t.Errorf("status = %q", rec.Status)
	}
}

func TestSettleDerivesTheQuestionFromTheRecord(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err != nil {
		t.Fatal(err)
	}
	back := mustLoad(t, store, r.ID)

	// The expectation Settle uses is the rollback's, never the forward one.
	want, err := RestorationExpectation(back)
	if err != nil {
		t.Fatal(err)
	}
	fwd, err := ChangeExpectation(back)
	if err != nil {
		t.Fatal(err)
	}
	if want.Fingerprint() == fwd.Fingerprint() {
		t.Fatal("the restoration and the change produce one fingerprint")
	}

	// A workload still carrying the forward values is a contradiction, and
	// no caller can assert otherwise because no caller supplies the answer.
	_, err = settleWith(store, r.ID, restoredWorkload(false, true), laterThan(mergedAt))
	if err == nil || !strings.Contains(err.Error(), "does not yet carry the restored requests") {
		t.Fatalf("Settle against the forward values = %v", err)
	}

	// A workload that is somebody else's object is refused by uid.
	other := restoredWorkload(true, true)
	other.UID = "uid-9"
	_, err = settleWith(store, r.ID, other, laterThan(mergedAt))
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("Settle against another object = %v", err)
	}
}

func TestConcurrentSettlementIsRefused(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)

	// Two callers read the same record and both try to settle the merge.
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err != nil {
		t.Fatal(err)
	}
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err == nil {
		t.Fatal("the same step settled twice")
	}

	// A settlement naming a revision the record has moved past is refused by
	// the store, not by the caller remembering to check.
	back := mustLoad(t, store, r.ID)
	seen := state.OperationSeen{ClaimID: back.Rollback.Authorized.ClaimID,
		Status: back.Rollback.Status, Revision: back.Rollback.Revision - 1}
	if _, err := store.SettleRollback(r.ID, seen, func(*state.Run) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "revision") {
		t.Fatalf("SettleRollback on a stale revision = %v", err)
	}
}

func TestMergeEvidenceMustMatchTheRecord(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	reconcileRollbackAt(t, pr, store, r.ID, at().Add(time.Minute))

	// Rewrite the persisted observation to be about another request. The
	// settlement reads the record, so this is the case it has to catch.
	mustUpdate(t, store, r.ID, func(run *state.Run) error { return nil })
	back := mustLoad(t, store, r.ID)
	if back.Rollback.Observed == nil {
		t.Fatal("no observation was recorded")
	}
	if back.Rollback.Observed.PRNumber != back.Rollback.PRNumber {
		t.Fatalf("the fixture is wrong: %+v", back.Rollback.Observed)
	}
	// A rollback whose commit does not match the observation cannot settle.
	s.setContentAt(s.headOf(back.Rollback.Authorized.Head), "{}")
	if found := reconcileRollbackAt(t, pr, store, r.ID, at().Add(2*time.Minute)); found.Finding == FindingMerged {
		t.Fatalf("a conflicting revert was still called merged: %s", found.Detail)
	}
	if _, err := settleMerge(store, r.ID, clk); err == nil {
		t.Fatal("a conflicting observation settled the rollback")
	}
}

// restoredWorkload is the workload carrying the values the rollback put back.
// spec false leaves the forward values in place; healthy false leaves the
// rollout unfinished.
func restoredWorkload(spec, healthy bool) *rollout.Workload {
	requests := map[string]string{"cpu": "2", "memory": "4Gi"}
	if !spec {
		requests = map[string]string{"cpu": "500m", "memory": "1Gi"}
	}
	w := &rollout.Workload{
		Kind: "Deployment", Namespace: "prod", Name: "api", UID: target().UID,
		Generation: 9, ObservedGeneration: 9, UpdateStrategy: "RollingUpdate",
		DesiredReplicas: replicas(3), StatusReplicas: 3, UpdatedReplicas: 3,
		ReadyReplicas: 3, AvailableReplicas: 3,
		Containers: []rollout.Container{{Name: "api", Requests: requests}},
	}
	if !healthy {
		w.UpdatedReplicas, w.AvailableReplicas = 1, 1
	}
	return w
}

func replicas(n int32) *int32 { return &n }

// workloadReader is the seam Settle reads the cluster through. In production
// it is the production Kubernetes reader; here it is a fixture, and Settle cannot
// tell the difference — which is exactly the trust boundary the closure
// report states.
type workloadReader struct {
	w   *rollout.Workload
	err error
}

func (r workloadReader) ReadWorkload(context.Context, state.TargetRef) (*rollout.Workload, error) {
	return r.w, r.err
}

func settleMerge(store state.Store, id string, now Clock) (*state.RollbackRecord, error) {
	return Settle(context.Background(), store, id, nil, now)
}

func settleWith(store state.Store, id string, w *rollout.Workload, now Clock) (*state.RollbackRecord, error) {
	return Settle(context.Background(), store, id, workloadReader{w: w}, now)
}

// laterThan is a settling clock that runs after the evidence it records, as a
// real one does.
func laterThan(t time.Time) Clock {
	return func() time.Time { return t.Add(time.Hour) }
}

func reconcileRollbackAt(t *testing.T, pr Provider, store state.Store, id string, when time.Time) *Reconciliation {
	t.Helper()
	res, err := ReconcileRollback(context.Background(), pr, store, id, func() time.Time { return when })
	if err != nil {
		t.Fatalf("ReconcileRollback: %v", err)
	}
	return res
}

func TestCompletionNeedsTheRestorationObservedAndHealthy(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err != nil {
		t.Fatal(err)
	}
	later := laterThan(mergedAt)

	// Restored but not healthy: restored, and no further.
	rec, err := settleWith(store, r.ID, restoredWorkload(true, false), later)
	if err != nil {
		t.Fatalf("Settle to restored: %v", err)
	}
	if rec.Status != state.RollbackRestored {
		t.Fatalf("status = %q", rec.Status)
	}
	if back := mustLoad(t, store, r.ID); back.Phase != state.PhaseRollingBack {
		t.Errorf("an unhealthy restoration marked the run %q", back.Phase)
	}
	if _, err := settleWith(store, r.ID, restoredWorkload(true, false), later); err == nil ||
		!strings.Contains(err.Error(), "healthy state") {
		t.Fatalf("Settle to complete without health = %v", err)
	}

	// Healthy: complete, and only now is the run rolled back. Every step it
	// took is on disk with when it was established.
	rec, err = settleWith(store, r.ID, restoredWorkload(true, true), laterThan(mergedAt.Add(time.Minute)))
	if err != nil {
		t.Fatalf("Settle to complete: %v", err)
	}
	if rec.Status != state.RollbackComplete {
		t.Fatalf("status = %q", rec.Status)
	}
	if back := mustLoad(t, store, r.ID); back.Phase != state.PhaseRolledBack {
		t.Errorf("phase = %q", back.Phase)
	}
	if len(rec.Evidence) != 3 {
		t.Fatalf("evidence = %+v", rec.Evidence)
	}
	for i, want := range []string{state.RollbackMerged, state.RollbackRestored, state.RollbackComplete} {
		if rec.Evidence[i].Status != want {
			t.Errorf("evidence %d = %q, want %q", i, rec.Evidence[i].Status, want)
		}
		if rec.Evidence[i].TakenAt.IsZero() || rec.Evidence[i].RecordedAt.IsZero() {
			t.Errorf("evidence %d records no times: %+v", i, rec.Evidence[i])
		}
	}
	if !rec.Evidence[0].TakenAt.Equal(rec.MergedAt) {
		t.Error("the merge evidence does not match the recorded merge moment")
	}
	for i := 1; i < 3; i++ {
		if !rec.Evidence[i].TakenAt.After(rec.MergedAt) {
			t.Errorf("evidence %d was taken at or before the merge", i)
		}
	}
}

func TestSettlingARestorationNeedsAReader(t *testing.T) {
	r, store, s, pr := settled(t)
	s.mutatePR(r.Rollback.Authorized.Head, func(p *PullRequest) { p.Merged, p.Closed = true, true })
	mergedAt := at().Add(time.Minute)
	reconcileRollbackAt(t, pr, store, r.ID, mergedAt)
	if _, err := settleMerge(store, r.ID, laterThan(mergedAt)); err != nil {
		t.Fatal(err)
	}
	_, err := settleMerge(store, r.ID, laterThan(mergedAt))
	if err == nil || !strings.Contains(err.Error(), "needs a reader") {
		t.Fatalf("Settle with no reader = %v", err)
	}
}

// undoableOf is undoable for a chosen plan, so a test can arrange a forward
// operation that changed only one resource.
func undoableOf(t *testing.T, p *plan.Plan) (*state.Run, RollbackPreflight, *stub, *httpProvider, *state.DirStore) {
	t.Helper()
	store := newStoreAt(t, t.TempDir())
	r, pf := approvedOf(t, store, p, preState())
	s, pr := newStub(t, manifest)
	if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	mergeForward(t, store, pr, s, r.ID)
	back := mustLoad(t, store, r.ID)
	return back, undoPreflight(t, store, back), s, pr, store
}

func cpuOnlyPlan() *plan.Plan {
	p := testPlan()
	p.Proposed.MemoryBytes = nil
	return p
}

func memoryOnlyPlan() *plan.Plan {
	p := testPlan()
	p.Proposed.CPUMillicores = nil
	return p
}

func TestRestorationTouchesOnlyWhatWasChanged(t *testing.T) {
	for _, tc := range []struct {
		name           string
		plan           *plan.Plan
		restored, kept string
	}{
		{"cpu only", cpuOnlyPlan(), `"cpu": "2"`, `"memory": "4Gi"`},
		{"memory only", memoryOnlyPlan(), `"memory": "4Gi"`, `"cpu": "2"`},
	} {
		r, pf, s, pr, store := undoableOf(t, tc.plan)
		if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(s.file, tc.restored) {
			t.Errorf("%s: the restoration did not land: %s", tc.name, s.file)
		}
		if !strings.Contains(s.file, tc.kept) {
			t.Errorf("%s: an untouched request was changed: %s", tc.name, s.file)
		}
		back := mustLoad(t, store, r.ID)
		if got := back.Rollback.Authorized.Restore.Changed; len(got) != 1 {
			t.Errorf("%s: the rollback changed %v", tc.name, got)
		}

		// Nothing else in the file moved.
		for _, keep := range []string{`"replicas": 3`, `"team": "payments"`,
			`"name": "sidecar"`, `"image": "synthetic/api:1.0"`, `"LOG_LEVEL"`} {
			if !strings.Contains(s.file, keep) {
				t.Errorf("%s: %s was lost:\n%s", tc.name, keep, s.file)
			}
		}
		// Limits are untouched by a request rollback.
		if !strings.Contains(s.file, `"limits"`) || !strings.Contains(s.file, `"8Gi"`) {
			t.Errorf("%s: limits changed: %s", tc.name, s.file)
		}
	}
}

func TestRestorationRefusesDrift(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, says string
	}{
		{"the changed resource moved", `"cpu": "500m"`, `"cpu": "750m"`, "restoring would discard"},
		{"the changed resource was removed", `"cpu": "500m",`, ``, "restoring would discard"},
		{"the manifest is malformed", `"kind": "Deployment"`, `"kind": "Deployment",,`, "invalid character"},
		{"a key is duplicated", `"cpu": "500m"`, `"cpu": "500m", "cpu": "1"`, `names "cpu" twice`},
	} {
		r, pf, s, pr, store, _ := undoable(t)
		s.mu.Lock()
		changed := strings.Replace(s.file, tc.from, tc.to, 1)
		if changed == s.file {
			s.mu.Unlock()
			t.Fatalf("%s: the fixture did not change", tc.name)
		}
		s.file = changed
		s.mu.Unlock()
		before := s.mutations()

		_, err := Rollback(context.Background(), pr, store, pf, clk)
		if err == nil {
			t.Errorf("%s: the rollback proceeded", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if s.mutations() != before {
			t.Errorf("%s: %d remote mutations were made", tc.name, s.mutations()-before)
		}
		if back := mustLoad(t, store, r.ID); back.Rollback != nil {
			t.Errorf("%s: a rollback was claimed anyway", tc.name)
		}
	}
}

func TestIndependentChangesOutsideTheScopeSurvive(t *testing.T) {
	_, pf, s, pr, store := undoableOf(t, cpuOnlyPlan())
	s.mu.Lock()
	s.file = strings.Replace(s.file, `"memory": "4Gi"`, `"memory": "6Gi"`, 1)
	s.mu.Unlock()

	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !strings.Contains(s.file, `"memory": "6Gi"`) {
		t.Errorf("somebody else's memory change was discarded: %s", s.file)
	}
	if !strings.Contains(s.file, `"cpu": "2"`) {
		t.Errorf("the cpu request was not restored: %s", s.file)
	}
}

func TestRestorationRefusesAnAmbiguousContainer(t *testing.T) {
	_, pf, s, pr, store, _ := undoable(t)
	s.mu.Lock()
	s.file = strings.Replace(s.file, `"name": "sidecar"`, `"name": "api"`, 1)
	s.mu.Unlock()
	before := s.mutations()

	_, err := Rollback(context.Background(), pr, store, pf, clk)
	if err == nil || !strings.Contains(err.Error(), `names the container "api" 2 times`) {
		t.Fatalf("Rollback = %v", err)
	}
	if s.mutations() != before {
		t.Errorf("%d remote mutations were made", s.mutations()-before)
	}
}

func TestAbsentIsRestoredAsAbsentNotAsZero(t *testing.T) {
	withCPU := strings.Replace(manifest, `"requests": {"cpu": "2", "memory": "4Gi"}`,
		`"requests": {"cpu": "500m", "memory": "4Gi"}`, 1)
	op := RollbackOperation{
		Source: source(), Target: target(), Container: "api", Forward: "forward-digest",
		Restore: state.ResourceDelta{
			Changed: []string{"cpu"},
			CPUFrom: state.ResourceValue{Present: true, Quantity: "500m"},
			CPUTo:   state.ResourceValue{}, // absent before the forward change
		},
	}
	out, err := ApplyRestore([]byte(withCPU), op)
	if err != nil {
		t.Fatalf("ApplyRestore: %v", err)
	}
	if reqs := requestsOf(t, out); len(reqs) != 1 || reqs["memory"] != "4Gi" {
		t.Errorf("an absent request was not restored as absent: %v", reqs)
	}
	// The limits block still names cpu; only the request was removed.
	if !strings.Contains(string(out), `"limits"`) || !strings.Contains(string(out), `"4"`) {
		t.Errorf("limits were touched:\n%s", out)
	}

	// An explicitly present zero is restored as a zero, which is a different
	// instruction and a different document.
	op.Restore.CPUTo = state.ResourceValue{Present: true, Quantity: "0"}
	out, err = ApplyRestore([]byte(withCPU), op)
	if err != nil {
		t.Fatal(err)
	}
	if reqs := requestsOf(t, out); reqs["cpu"] != "0" {
		t.Errorf("an explicit zero was not restored: %v", reqs)
	}
}

func requestsOf(t *testing.T, manifest []byte) map[string]string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(manifest, &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	for _, raw := range spec["containers"].([]any) {
		c := raw.(map[string]any)
		if c["name"] != "api" {
			continue
		}
		res, _ := c["resources"].(map[string]any)
		req, _ := res["requests"].(map[string]any)
		out := map[string]string{}
		for k, v := range req {
			out[k], _ = v.(string)
		}
		return out
	}
	t.Fatal("the manifest has no api container")
	return nil
}

func TestEquivalentSpellingsAreNotRollbackDrift(t *testing.T) {
	_, pf, s, pr, store, _ := undoable(t)
	s.mu.Lock()
	s.file = strings.Replace(s.file, `"cpu": "500m"`, `"cpu": "0.5"`, 1)
	s.mu.Unlock()

	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !strings.Contains(s.file, `"cpu": "2"`) {
		t.Errorf("the restoration did not land: %s", s.file)
	}
}

type rollbackFailingStore struct {
	*state.DirStore
	n, failAt int
}

func (f *rollbackFailingStore) UpdateRollbackOwned(id, claimID string, change func(*state.Run) error) (*state.Run, error) {
	f.n++
	if f.n == f.failAt {
		return nil, errSynthetic
	}
	return f.DirStore.UpdateRollbackOwned(id, claimID, change)
}

var errSynthetic = errorString("synthetic persistence failure")

type errorString string

func (e errorString) Error() string { return string(e) }

func TestRollbackStopsWhenAStepCannotBeRecorded(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		failAt, refs, puts, pulls int
		says                      string
	}{
		{"after the revert branch", 1, 1, 0, 0, "was created at"},
		{"after the restoring commit", 2, 1, 1, 0, "was written to"},
		{"after the revert request", 3, 1, 1, 1, "could not be updated"},
	} {
		r, pf, s, pr, store, _ := undoable(t)
		base := map[string]int{"refs": s.seen("POST", "/git/refs"), "puts": s.seen("PUT", "/contents/"),
			"pulls": s.seen("POST", "/pulls")}
		broken := &rollbackFailingStore{DirStore: store, failAt: tc.failAt}

		_, err := Rollback(context.Background(), pr, broken, pf, clk)
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Rollback = %v", tc.name, err)
			continue
		}
		if got := s.seen("POST", "/git/refs") - base["refs"]; got != tc.refs {
			t.Errorf("%s: %d revert branches, want %d", tc.name, got, tc.refs)
		}
		if got := s.seen("PUT", "/contents/") - base["puts"]; got != tc.puts {
			t.Errorf("%s: %d restoring writes, want %d", tc.name, got, tc.puts)
		}
		if got := s.seen("POST", "/pulls") - base["pulls"]; got != tc.pulls {
			t.Errorf("%s: %d revert requests, want %d", tc.name, got, tc.pulls)
		}
		back := mustLoad(t, store, r.ID)
		if back.Rollback == nil || !back.Rollback.Claimed() {
			t.Errorf("%s: the rollback claim did not survive: %+v", tc.name, back.Rollback)
		}
		if back.Phase != state.PhaseRollingBack {
			t.Errorf("%s: phase = %q", tc.name, back.Phase)
		}
	}
}

func TestMalformedRevertResponseIsNotAProposal(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*stub)
		says string
	}{
		{"no number", func(s *stub) { s.badPR = func(p *PullRequest) { p.Number = 0 } }, "no number"},
		{"no url", func(s *stub) { s.badPR = func(p *PullRequest) { p.URL = "" } }, "carries no url"},
		{"no commit identity", func(s *stub) { s.badPR = func(p *PullRequest) { p.HeadSHA = "" } }, "carries no commit identity"},
		{"a contradictory commit", func(s *stub) { s.badPR = func(p *PullRequest) { p.HeadSHA = "elsewhere" } }, "but this dispatch wrote"},
		{"the forward branch", func(s *stub) { s.badPR = func(p *PullRequest) { p.Head = "burn/other" } }, "is from"},
		{"merged on creation", func(s *stub) { s.badPR = func(p *PullRequest) { p.Merged = true } }, "merged at the moment"},
		{"no commit returned", func(s *stub) { s.noCommit = true }, "without returning a commit identity"},
	} {
		r, pf, s, pr, store, _ := undoable(t)
		tc.set(s)

		_, err := Rollback(context.Background(), pr, store, pf, clk)
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Rollback = %v", tc.name, err)
			continue
		}
		back := mustLoad(t, store, r.ID)
		switch {
		case back.Rollback == nil || !back.Rollback.Claimed():
			t.Errorf("%s: the claim did not survive", tc.name)
		case back.Rollback.PRURL != "":
			t.Errorf("%s: a revert request was recorded anyway", tc.name)
		case back.Phase == state.PhaseRolledBack:
			t.Errorf("%s: the run was marked rolled back", tc.name)
		}
	}
}

// moved is the workload as it stands after a successful forward rollout: the
// same object, a different resource version. Requiring the pre-forward version
// would make a rollback impossible in exactly the case a rollback is for.
func moved(rv string) state.TargetRef {
	t := target()
	t.ResourceVersion = rv
	return t
}

func TestRollbackProceedsAfterTheWorkloadMoved(t *testing.T) {
	_, pf, s, pr, store, _ := undoable(t)
	pf.Current = moved("90155") // the forward rollout bumped it

	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("Rollback after a legitimate resource-version change: %v", err)
	}
	if !strings.Contains(s.file, `"cpu": "2"`) {
		t.Errorf("the restoration did not land: %s", s.file)
	}
}

func TestRollbackBindsToItsPreparationSnapshot(t *testing.T) {
	r, pf, s, pr, store, _ := undoable(t)
	pf.Current = moved("90155")
	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatal(err)
	}
	back := mustLoad(t, store, r.ID)
	a := back.Rollback.Authorized
	switch {
	case a.Prepared.ResourceVersion != "90155":
		t.Errorf("prepared against %q", a.Prepared.ResourceVersion)
	case a.Target.ResourceVersion != target().ResourceVersion:
		t.Errorf("the original target was rewritten: %q", a.Target.ResourceVersion)
	case a.Prepared.UID != a.Target.UID:
		t.Error("the snapshot is of another object")
	}
	_ = s
}

func TestRollbackRefusesAReplacedWorkload(t *testing.T) {
	_, pf, s, pr, store, _ := undoable(t)
	pf.Current = state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-2", ResourceVersion: "1"}
	before := s.mutations()

	_, err := Rollback(context.Background(), pr, store, pf, clk)
	if err == nil || !strings.Contains(err.Error(), "it was replaced") {
		t.Fatalf("Rollback = %v", err)
	}
	if s.mutations() != before {
		t.Errorf("%d remote mutations were made", s.mutations()-before)
	}
}

func TestRollbackRefusesAnIncompleteSnapshot(t *testing.T) {
	_, pf, _, pr, store, _ := undoable(t)
	pf.Current = state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api", UID: target().UID}

	_, err := Rollback(context.Background(), pr, store, pf, clk)
	if err == nil || !strings.Contains(err.Error(), "snapshot this rollback is prepared against") {
		t.Fatalf("Rollback = %v", err)
	}
}

func TestRollbackNeedsTheForwardChangeAttributedToThisRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage func(t *testing.T, store *state.DirStore, id string)
		says  string
	}{
		{"nothing reconciled the forward request", func(t *testing.T, store *state.DirStore, id string) {
			// undoable reconciles it; this run has not been reconciled at all.
		}, "no evidence that the values now in the source were delivered by this operation"},
		{"the forward request is open, not merged", func(t *testing.T, store *state.DirStore, id string) {
		}, "not a merged one"},
	} {
		store := newStoreAt(t, t.TempDir())
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		if _, err := Dispatch(context.Background(), pr, store, pf, clk); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, store, r.ID, func(run *state.Run) error {
			return run.To(state.PhasePRMerged, at(), "merged")
		})
		if tc.name == "the forward request is open, not merged" {
			// Reconciled, but the request was never merged.
			if _, err := Reconcile(context.Background(), pr, store, r.ID, clk); err != nil {
				t.Fatal(err)
			}
		}
		back := mustLoad(t, store, r.ID)
		rpf := undoPreflight(t, store, back)
		before := s.mutations()

		_, err := Rollback(context.Background(), pr, store, rpf, clk)
		if err == nil {
			t.Errorf("%s: the rollback proceeded", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if s.mutations() != before {
			t.Errorf("%s: %d remote mutations were made", tc.name, s.mutations()-before)
		}
	}
}

func TestRollbackPolicyIsAboutTheWorkloadNotThePlan(t *testing.T) {
	// A cap that would refuse the forward reduction does not refuse the undo.
	_, pf, _, pr, store, _ := undoable(t)
	pf.Policy.MaxReductionPercent = 0
	if _, err := Rollback(context.Background(), pr, store, pf, clk); err != nil {
		t.Fatalf("a forward-only reduction cap refused a rollback: %v", err)
	}

	// A workload constraint that is relevant now does refuse it.
	_, pf2, s2, pr2, store2, _ := undoable(t)
	pf2.Subject.HasPDB = false
	before := s2.mutations()
	_, err := Rollback(context.Background(), pr2, store2, pf2, clk)
	if err == nil || !strings.Contains(err.Error(), "PodDisruptionBudget") {
		t.Fatalf("Rollback = %v", err)
	}
	if s2.mutations() != before {
		t.Errorf("%d remote mutations were made", s2.mutations()-before)
	}
}
