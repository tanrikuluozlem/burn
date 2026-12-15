package outcome

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/billing"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/rollout"
	"github.com/tanrikuluozlem/burn/internal/state"
)

func at() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

func run(t *testing.T) *state.Run {
	t.Helper()
	p := &plan.Plan{SchemaVersion: plan.SchemaVersion, ID: "run-1", CreatedAt: at(),
		Goal: "reduce cost", Readiness: plan.ReadinessInvestigation,
		Target: plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"}, Confidence: "medium"}
	target := state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "1"}
	r, err := state.NewRun(p, target, []state.ContainerState{{Name: "api"}}, at())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func approve(t *testing.T, r *state.Run) {
	t.Helper()
	a, err := policy.Grant(policy.Decision{Allowed: true}, r.Plan, r.Target.UID, "operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	r.Approval = a
}

func completeBaseline(t *testing.T) *state.Baseline {
	t.Helper()
	b, err := state.BaselineFrom(&billing.ReconciliationReport{
		PeriodStart: at().Add(-7 * 24 * time.Hour), PeriodEnd: at(),
		TotalActualCost: 1200, TotalEstimatedCost: 1000, DaysQueried: 7, CostBasis: "amortized",
	}, "aws", 24, state.BaselineScope{Cluster: true}, "evid", at())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// workloadReader is the seam a verification is produced through. outcome
// never builds a Verification itself: a hand-assembled one is refused as
// having no provenance.
type workloadReader struct{ w *rollout.Workload }

func (r workloadReader) ReadWorkload(context.Context, state.TargetRef) (*rollout.Workload, error) {
	return r.w, nil
}

func workload(r *state.Run, spec, healthy bool) *rollout.Workload {
	cpu := "500m" // the change this run's authorization records
	if !spec {
		cpu = "2" // still the old value
	}
	w := &rollout.Workload{
		Kind: "Deployment", Namespace: "prod", Name: "api", UID: r.Target.UID,
		Generation: 4, ObservedGeneration: 4, UpdateStrategy: "RollingUpdate",
		DesiredReplicas: replicas(3), StatusReplicas: 3, UpdatedReplicas: 3,
		ReadyReplicas: 3, AvailableReplicas: 3,
		Containers: []rollout.Container{{Name: "api", Requests: map[string]string{"cpu": cpu}}},
	}
	if !healthy {
		w.UpdatedReplicas, w.AvailableReplicas = 1, 1
	}
	return w
}

func replicas(n int32) *int32 { return &n }

// verify produces an answer the only way outcome will accept one: through
// rollout.Verify against a reader.
func verify(t *testing.T, r *state.Run, spec, healthy bool, when time.Time) *rollout.Verification {
	t.Helper()
	a := r.Operation.Authorized
	want := rollout.Expectation{RunID: r.ID, OperationDigest: a.Digest, Target: a.Target,
		Container: a.Container, Want: a.Expected}
	v, err := rollout.Verify(context.Background(), workloadReader{w: workload(r, spec, healthy)},
		want, func() time.Time { return when })
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return v
}

// healthy is a verification taken after this run's merge was observed.
func healthy(t *testing.T, r *state.Run) *rollout.Verification {
	t.Helper()
	return verify(t, r, true, true, at().Add(-time.Hour))
}

// observeMerge records the reconciliation that saw this run's own pull
// request merged, which is what gives "delivered" an instant.
func observeMerge(r *state.Run, when time.Time) {
	r.Operation.CommitSHA = "commit-1"
	r.Operation.Completed = []string{state.StepBranch, state.StepCommit, state.StepPullRequest}
	r.Operation.PRNumber = 42
	r.Operation.Observed = &state.Observation{
		TakenAt: when, At: when, Finding: state.ObservedMerged, Detail: "merged",
		PRNumber: r.Operation.PRNumber, PRURL: r.Operation.PRURL, HeadCommit: r.Operation.CommitSHA,
	}
}

func describe(t *testing.T, r *state.Run, v *rollout.Verification) *Report {
	t.Helper()
	rep, err := Describe(r, v, at())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestOperationalOutcomeFollowsTheLifecycle(t *testing.T) {
	r := run(t)
	if rep := describe(t, r, nil); rep.Operational != OpRecorded {
		t.Errorf("recorded = %q", rep.Operational)
	}
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	if rep := describe(t, r, nil); rep.Operational != OpApproved {
		t.Errorf("approved = %q", rep.Operational)
	}
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	r.To(state.PhasePRCreated, at(), "")
	rep := describe(t, r, nil)
	if rep.Operational != OpDispatched || rep.PullRequestURL != "https://pr.invalid/42" {
		t.Errorf("dispatched = %+v", rep)
	}
	if !strings.Contains(rep.OpReason, "does not merge") {
		t.Errorf("the report should say Burn does not merge: %q", rep.OpReason)
	}
	r.To(state.PhasePRMerged, at(), "")
	if rep := describe(t, r, nil); rep.Operational != OpMerged {
		t.Errorf("merged = %q", rep.Operational)
	}
}

func TestMergeIsNotDeployment(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	r.To(state.PhasePRCreated, at(), "")
	r.To(state.PhasePRMerged, at(), "")
	observeMerge(r, at().Add(-2*time.Hour))
	r.To(state.PhaseDeploying, at(), "")

	if rep := describe(t, r, nil); rep.Operational != OpInconclusive {
		t.Errorf("no observation = %q, want inconclusive", rep.Operational)
	}
	if rep := describe(t, r, verify(t, r, true, false, at().Add(-time.Hour))); rep.Operational != OpDeploying {
		t.Errorf("progressing = %q", rep.Operational)
	}
	if rep := describe(t, r, verify(t, r, false, false, at().Add(-time.Hour))); rep.Operational != OpInconclusive {
		t.Errorf("contradicted rollout = %q", rep.Operational)
	}
	// The spec carries the change and the pods are not healthy: deploying,
	// never deployed.
	half := verify(t, r, true, false, at().Add(-time.Hour))
	if rep := describe(t, r, half); rep.Operational == OpDeployed {
		t.Errorf("spec-only was reported deployed")
	}
	if rep := describe(t, r, half); rep.Facts.ChangeObserved != true || rep.Facts.Healthy != false {
		t.Errorf("facts = %+v", rep.Facts)
	}
}

func TestClaimedDispatchIsInconclusive(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationClaimed}}
	rep := describe(t, r, healthy(t, r))
	if rep.Operational != OpInconclusive || !strings.Contains(rep.OpReason, "not been confirmed") {
		t.Errorf("report = %+v", rep)
	}

	// A reconciliation note is carried into the report so an operator sees
	// what was established without reading the run file.
	r.Operation.Recovery = "partial: the head branch exists at the base commit"
	if rep := describe(t, r, healthy(t, r)); !strings.Contains(rep.OpReason, "head branch exists") {
		t.Errorf("the reconciliation note was dropped: %q", rep.OpReason)
	}
}

func TestFinancialOutcomeIsSeparateFromOperational(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	r.To(state.PhasePRCreated, at(), "")
	r.To(state.PhasePRMerged, at(), "")
	observeMerge(r, at().Add(-2*time.Hour))
	r.To(state.PhaseDeploying, at(), "")
	r.To(state.PhaseDeployed, at(), "")

	// Deployed and healthy, but no baseline at all.
	rep := describe(t, r, healthy(t, r))
	if rep.Operational != OpDeployed {
		t.Fatalf("operational = %q", rep.Operational)
	}
	if rep.Financial != FinInconclusive || !strings.Contains(rep.FinReason, "no baseline") {
		t.Errorf("no baseline = %+v", rep)
	}

	// An unavailable baseline is a different record from none, and still not
	// a saving.
	r.Baseline = state.UnavailableBaseline(at(), state.BaselineScope{Cluster: true}, "athena not configured")
	rep = describe(t, r, healthy(t, r))
	if rep.Financial != FinInconclusive || !strings.Contains(rep.FinReason, "no billing evidence") {
		t.Errorf("unavailable baseline = %+v", rep)
	}
	if !strings.Contains(rep.BaselineNote, "athena not configured") {
		t.Errorf("the reason was lost: %q", rep.BaselineNote)
	}

	// A partial window is observed but not complete.
	partial := completeBaseline(t)
	partial.Availability = state.AvailabilityPartial
	partial.Reason = "2 of 7 days could not be queried"
	r.Baseline = partial
	rep = describe(t, r, healthy(t, r))
	if rep.Financial != FinInconclusive || !strings.Contains(rep.FinReason, "incomplete") {
		t.Errorf("partial baseline = %+v", rep)
	}

	// Complete baseline, deployed and healthy: the strongest answer,
	// and it is still only an estimate.
	r.Baseline = completeBaseline(t)
	rep = describe(t, r, healthy(t, r))
	if rep.Financial != FinEstimated {
		t.Fatalf("financial = %q, want estimated", rep.Financial)
	}
	for _, want := range []string{"not a realized saving", "no post-change bill"} {
		if !strings.Contains(rep.FinReason, want) {
			t.Errorf("the estimate does not say %q: %q", want, rep.FinReason)
		}
	}
}

func TestFinancialOutcomeNeedsTheChangeDeployed(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Baseline = completeBaseline(t)
	if rep := describe(t, r, nil); rep.Financial != FinInconclusive {
		t.Errorf("approved but not deployed = %q", rep.Financial)
	}
	if rep := describe(t, r, nil); !strings.Contains(rep.FinReason, "never merged") {
		t.Errorf("reason = %q", rep.FinReason)
	}
}

// ADR-004: there is no verified state, and no constant spells it.
func TestNoVerifiedFinancialState(t *testing.T) {
	for _, f := range []Financial{FinEstimated, FinInconclusive, FinRegressed} {
		if strings.Contains(strings.ToLower(string(f)), "verif") {
			t.Errorf("a financial state spells verified: %q", f)
		}
	}
	// And the report type carries no field that could hold a realized figure.
	tp := reflect.TypeOf(Report{})
	for i := 0; i < tp.NumField(); i++ {
		name := strings.ToLower(tp.Field(i).Name)
		for _, forbidden := range []string{"realized", "saved", "savings", "verified"} {
			if strings.Contains(name, forbidden) {
				t.Errorf("Report carries a %q field", tp.Field(i).Name)
			}
		}
	}
}

func TestRollbackIsReportedStageByStage(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	r.To(state.PhasePRCreated, at(), "")
	r.Rollback = &state.RollbackRecord{
		Progress: state.Progress{Status: state.RollbackProposed, PRURL: "https://pr.invalid/43"}}
	r.To(state.PhaseRollingBack, at(), "")

	rep := describe(t, r, nil)
	if rep.Operational != OpRollingBack || rep.RevertURL != "https://pr.invalid/43" {
		t.Fatalf("report = %+v", rep)
	}
	if !strings.Contains(rep.OpReason, "complete when it is merged") {
		t.Errorf("the report claims the rollback finished: %q", rep.OpReason)
	}

	r.Rollback.Status = state.RollbackMerged
	if rep := describe(t, r, nil); !strings.Contains(rep.OpReason, "has not been observed carrying") {
		t.Errorf("merged = %q", rep.OpReason)
	}
	r.Rollback.Status = state.RollbackRestored
	if rep := describe(t, r, nil); !strings.Contains(rep.OpReason, "not reached its healthy state") {
		t.Errorf("restored = %q", rep.OpReason)
	}

	r.Rollback.Status = state.RollbackComplete
	r.To(state.PhaseRolledBack, at(), "")
	if rep := describe(t, r, nil); rep.Operational != OpRolledBack {
		t.Errorf("complete = %q", rep.Operational)
	}
}

func TestUnattributedVerificationsAreRejected(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)

	for _, tc := range []struct {
		name   string
		mutate func(*rollout.Verification)
		says   string
	}{
		{"another run", func(v *rollout.Verification) { v.RunID = "some-other-run" }, "not run"},
		{"another operation", func(v *rollout.Verification) { v.OperationDigest = "other-digest" }, "not run"},
		{"an unnamed run", func(v *rollout.Verification) { v.RunID = "" }, "not run"},
		{"another object", func(v *rollout.Verification) { v.Target.UID = "uid-9" }, "uid"},
		{"another container", func(v *rollout.Verification) { v.Container = "sidecar" }, "container"},
		{"different expected values", func(v *rollout.Verification) {
			other := rollout.Expectation{RunID: v.RunID, OperationDigest: v.OperationDigest,
				Target: v.Target, Container: v.Container,
				Want: state.ResourceDelta{Changed: []string{"cpu"},
					CPUFrom: state.ResourceValue{Present: true, Quantity: "2"},
					CPUTo:   state.ResourceValue{Present: true, Quantity: "250m"}}}
			v.Expectation = other.Fingerprint()
		}, "different question"},
		{"no expectation fingerprint at all", func(v *rollout.Verification) { v.Expectation = "" },
			"different question"},
	} {
		v := healthy(t, r)
		tc.mutate(v)
		rep := describe(t, r, v)

		if rep.Unattributed == "" || !strings.Contains(rep.Unattributed, tc.says) {
			t.Errorf("%s: unattributed = %q", tc.name, rep.Unattributed)
		}
		// And it is not used for anything: no observed change, no health, no
		// estimate, and an operational answer that says so.
		switch {
		case rep.Facts.ChangeObserved || rep.Facts.Healthy || rep.Facts.SavingsEstimated:
			t.Errorf("%s: an unrelated verification was used: %+v", tc.name, rep.Facts)
		case rep.Operational == OpDeployed:
			t.Errorf("%s: an unrelated verification produced a deployed outcome", tc.name)
		case rep.Financial != FinInconclusive:
			t.Errorf("%s: financial = %q", tc.name, rep.Financial)
		}
	}
}

func TestRolloutSuccessIsNotARealizedSaving(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)
	rep := describe(t, r, healthy(t, r))

	switch {
	case rep.Financial != FinEstimated:
		t.Fatalf("financial = %q", rep.Financial)
	case !rep.Facts.SavingsEstimated:
		t.Error("the estimate fact was not set")
	case rep.Facts.SavingsVerified:
		t.Error("a realized saving was claimed from a rollout observation")
	}
	for _, want := range []string{"not a realized saving", "no post-change bill"} {
		if !strings.Contains(rep.FinReason, want) {
			t.Errorf("the estimate does not say %q: %q", want, rep.FinReason)
		}
	}
}

func TestFactsAreKeptDistinct(t *testing.T) {
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	r.To(state.PhasePRCreated, at(), "")

	// Proposed, and nothing more.
	f := describe(t, r, nil).Facts
	if !f.Proposed || f.Merged || f.ChangeObserved || f.Healthy || f.SavingsEstimated {
		t.Fatalf("proposed only = %+v", f)
	}

	// Merged, and still nothing observed in the cluster.
	r.To(state.PhasePRMerged, at(), "")
	observeMerge(r, at().Add(-2*time.Hour))
	f = describe(t, r, nil).Facts
	if !f.Merged || f.ChangeObserved || f.Healthy {
		t.Fatalf("merged = %+v", f)
	}

	// The spec carries it; the pods do not run it yet.
	r.To(state.PhaseDeploying, at(), "")
	f = describe(t, r, verify(t, r, true, false, at().Add(-time.Hour))).Facts
	if !f.ChangeObserved || f.Healthy || f.SavingsEstimated {
		t.Fatalf("spec only = %+v", f)
	}

	// Healthy, but no billing window: still no estimate.
	f = describe(t, r, healthy(t, r)).Facts
	if !f.Healthy || f.SavingsEstimated {
		t.Fatalf("healthy without a baseline = %+v", f)
	}
}

// must fails the test on a transition the machine refuses, so a fixture that
// silently does not move cannot make a test pass for the wrong reason.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("transition: %v", err)
	}
}

func deployed(t *testing.T) *state.Run {
	t.Helper()
	r := run(t)
	approve(t, r)
	r.To(state.PhaseApproved, at(), "")
	r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
		Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
	for _, p := range []state.Phase{state.PhasePRCreated, state.PhasePRMerged,
		state.PhaseDeploying, state.PhaseDeployed} {
		if err := r.To(p, at(), ""); err != nil {
			t.Fatal(err)
		}
	}
	observeMerge(r, at().Add(-2*time.Hour))
	return r
}

func authorizedFor(t *testing.T, r *state.Run) state.AuthorizedOperation {
	t.Helper()
	return state.AuthorizedOperation{
		Digest: "digest", PlanHash: r.PlanHash,
		RepoURL: "https://git.synthetic.invalid/org/infra", Base: "main", Path: "apps/api.json",
		Head: "burn/" + r.ID, Target: r.Target, Container: "api",
		BaseCommit: "commit-base", BlobSHA: "blob-1", PatchSHA256: "patch",
		Expected: state.ResourceDelta{Changed: []string{"cpu"},
			CPUFrom: state.ResourceValue{Present: true, Quantity: "2"},
			CPUTo:   state.ResourceValue{Present: true, Quantity: "500m"}},
		ClaimID: "claim-1", ClaimedAt: at(),
	}
}

func TestEstimateNeedsDeliveryAndAnEligibleLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T) *state.Run
		says  string
	}{
		{"approved, nothing dispatched", func(t *testing.T) *state.Run {
			r := run(t)
			approve(t, r)
			r.To(state.PhaseApproved, at(), "")
			r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
				Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
			return r
		}, "never merged"},

		{"dispatched but unmerged", func(t *testing.T) *state.Run {
			r := run(t)
			approve(t, r)
			r.To(state.PhaseApproved, at(), "")
			r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
				Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
			r.To(state.PhasePRCreated, at(), "")
			return r
		}, "never merged"},

		// Abandonment after a merge is not reachable in the lifecycle:
		// abandoned follows recorded, approved and pr_created only. The
		// reachable case is abandoning a proposal that was never merged.
		{"abandoned before merging", func(t *testing.T) *state.Run {
			r := run(t)
			approve(t, r)
			must(t, r.To(state.PhaseApproved, at(), ""))
			r.Operation = &state.OperationRecord{Authorized: authorizedFor(t, r),
				Progress: state.Progress{Status: state.OperationDispatched, PRURL: "https://pr.invalid/42"}}
			must(t, r.To(state.PhasePRCreated, at(), ""))
			must(t, r.To(state.PhaseAbandoned, at(), ""))
			return r
		}, "never merged"},

		{"rolling back", func(t *testing.T) *state.Run {
			r := deployed(t)
			r.Rollback = &state.RollbackRecord{
				Progress: state.Progress{Status: state.RollbackProposed, PRURL: "https://pr.invalid/43"}}
			must(t, r.To(state.PhaseRollingBack, at(), ""))
			return r
		}, "rolled back or abandoned"},

		{"rolled back", func(t *testing.T) *state.Run {
			r := deployed(t)
			r.Rollback = &state.RollbackRecord{
				Progress: state.Progress{Status: state.RollbackComplete, PRURL: "https://pr.invalid/43"}}
			must(t, r.To(state.PhaseRollingBack, at(), ""))
			must(t, r.To(state.PhaseRolledBack, at(), ""))
			return r
		}, "rolled back or abandoned"},
	} {
		r := tc.build(t)
		r.Baseline = completeBaseline(t)
		rep := describe(t, r, healthy(t, r))

		if rep.Financial != FinInconclusive {
			t.Errorf("%s: financial = %q (%s)", tc.name, rep.Financial, rep.FinReason)
			continue
		}
		if !strings.Contains(rep.FinReason, tc.says) {
			t.Errorf("%s: reason = %q", tc.name, rep.FinReason)
		}
		if rep.Facts.SavingsEstimated {
			t.Errorf("%s: an estimate was claimed anyway", tc.name)
		}
	}
}

func TestMergeHistorySurvivesARollback(t *testing.T) {
	r := deployed(t)
	r.Rollback = &state.RollbackRecord{
		Progress: state.Progress{Status: state.RollbackProposed, PRURL: "https://pr.invalid/43"}}
	must(t, r.To(state.PhaseRollingBack, at(), ""))
	r.Baseline = completeBaseline(t)

	rep := describe(t, r, healthy(t, r))
	switch {
	case !rep.Facts.Proposed:
		t.Error("the proposal was forgotten")
	case !rep.Facts.Merged:
		t.Error("entering rolling_back erased the merge history")
	case !rep.Facts.ChangeObserved || !rep.Facts.Healthy:
		t.Error("the observation was discarded")
	case rep.Facts.SavingsEstimated:
		t.Error("a rolled-back change was still described as an opportunity in effect")
	case rep.Operational != OpRollingBack:
		t.Errorf("operational = %q", rep.Operational)
	}
}

func TestAssembledVerificationsHaveNoProvenance(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)
	a := r.Operation.Authorized
	want := rollout.Expectation{RunID: r.ID, OperationDigest: a.Digest, Target: a.Target,
		Container: a.Container, Want: a.Expected}

	// Every exported field is right, including the fingerprint.
	forged := &rollout.Verification{
		Result: rollout.ResultVerified, Reason: "assembled", RunID: r.ID,
		OperationDigest: a.Digest, Target: a.Target, Container: a.Container,
		Expectation: want.Fingerprint(), At: at().Add(-time.Hour),
		Generation: 4, ObservedGeneration: 4, SpecMatches: true, Healthy: true,
	}
	if !forged.Verifies(want) || !forged.Answers(r.ID, a.Digest) {
		t.Fatal("the fixture does not carry the right labels")
	}
	if forged.FromVerify() {
		t.Fatal("a struct literal reported provenance")
	}

	rep := describe(t, r, forged)
	if !strings.Contains(rep.Unattributed, "did not come from observing a workload") {
		t.Fatalf("unattributed = %q", rep.Unattributed)
	}
	switch {
	case rep.Facts.ChangeObserved || rep.Facts.Healthy || rep.Facts.SavingsEstimated:
		t.Errorf("an assembled verification was used: %+v", rep.Facts)
	case rep.Financial != FinInconclusive:
		t.Errorf("financial = %q", rep.Financial)
	}

	// A copy of a real one keeps its provenance, which is what makes the
	// label checks above still worth having.
	real := healthy(t, r)
	copied := *real
	if !copied.FromVerify() {
		t.Error("a copy of a produced verification lost its provenance")
	}
}

func TestContradictoryVerificationFieldsAreRejected(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)

	for _, tc := range []struct {
		name   string
		mutate func(*rollout.Verification)
	}{
		{"healthy without a matching spec", func(v *rollout.Verification) { v.SpecMatches = false }},
		{"verified without health", func(v *rollout.Verification) { v.Healthy = false }},
		{"contradicted and healthy", func(v *rollout.Verification) { v.Result = rollout.ResultContradicted }},
		{"unsupported and healthy", func(v *rollout.Verification) { v.Result = rollout.ResultUnsupported }},
	} {
		v := healthy(t, r)
		tc.mutate(v)
		rep := describe(t, r, v)
		if !strings.Contains(rep.Unattributed, "contradicts itself") {
			t.Errorf("%s: unattributed = %q", tc.name, rep.Unattributed)
		}
		if rep.Facts.SavingsEstimated {
			t.Errorf("%s: an estimate was claimed", tc.name)
		}
	}
}

func TestForwardObservationsMustPostdateTheMerge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T) (*state.Run, *rollout.Verification)
		says  string
	}{
		{"taken before the merge was observed", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			// The merge was seen two hours ago; this was taken three.
			return r, verify(t, r, true, true, at().Add(-3*time.Hour))
		}, "before the change was observed merged"},

		{"no merge observation at all", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			v := healthy(t, r)
			r.Operation.Observed = nil
			return r, v
		}, "no reconciliation has observed this run's own pull request merged"},

		{"the merge observation is of another request", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			v := healthy(t, r)
			r.Operation.Observed.PRNumber = 99
			return r, v
		}, "no reconciliation has observed"},

		{"the merge observation is of another commit", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			v := healthy(t, r)
			r.Operation.Observed.HeadCommit = "somewhere-else"
			return r, v
		}, "no reconciliation has observed"},

		{"future-dated", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			return r, verify(t, r, true, true, at().Add(time.Hour))
		}, "in the future"},

		{"no time at all", func(t *testing.T) (*state.Run, *rollout.Verification) {
			r := deployed(t)
			v := healthy(t, r)
			v.At = time.Time{}
			return r, v
		}, "records no time it was taken"},
	} {
		r, v := tc.build(t)
		r.Baseline = completeBaseline(t)
		rep := describe(t, r, v)

		if !strings.Contains(rep.Unattributed, tc.says) {
			t.Errorf("%s: unattributed = %q", tc.name, rep.Unattributed)
			continue
		}
		switch {
		case rep.Facts.ChangeObserved || rep.Facts.Healthy:
			t.Errorf("%s: a stale observation was used: %+v", tc.name, rep.Facts)
		case rep.Facts.SavingsEstimated:
			t.Errorf("%s: an estimate was claimed", tc.name)
		case rep.Financial != FinInconclusive:
			t.Errorf("%s: financial = %q", tc.name, rep.Financial)
		}
	}
}

func TestStaleObservedGenerationIsNotAttributable(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)
	v := healthy(t, r)
	v.ObservedGeneration = v.Generation - 1

	rep := describe(t, r, v)
	if !strings.Contains(rep.Unattributed, "had not acted on the spec it read") {
		t.Fatalf("unattributed = %q", rep.Unattributed)
	}
	if rep.Facts.SavingsEstimated {
		t.Error("an estimate was claimed")
	}
}

func TestARecordedMergeWithNoObservationIsInconclusive(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)
	v := healthy(t, r)
	r.Operation.Observed = nil

	rep := describe(t, r, v)
	switch {
	case !rep.Facts.Merged:
		t.Error("the recorded merge was forgotten")
	case rep.Facts.MergeObserved:
		t.Error("an unobserved merge was reported as observed")
	case rep.Financial != FinInconclusive:
		t.Errorf("financial = %q", rep.Financial)
	}
	for _, want := range []string{"has not been observed", "requires verification against the actual environment"} {
		if !strings.Contains(rep.FinReason, want) {
			t.Errorf("the reason does not say %q: %q", want, rep.FinReason)
		}
	}
}

func TestAbandonmentAfterAMergeIsReachableAndEndsTheEstimate(t *testing.T) {
	r := deployed(t)
	r.Baseline = completeBaseline(t)
	v := healthy(t, r)

	r.Rollback = &state.RollbackRecord{
		Progress: state.Progress{Status: state.RollbackProposed, PRURL: "https://pr.invalid/43"}}
	must(t, r.To(state.PhaseRollingBack, at(), ""))
	must(t, r.To(state.PhaseAbandoned, at(), ""))

	rep := describe(t, r, v)
	switch {
	case !rep.Facts.Merged || !rep.Facts.MergeObserved:
		t.Errorf("the merge history was erased: %+v", rep.Facts)
	case rep.Facts.SavingsEstimated:
		t.Error("an abandoned run was still described as an opportunity in effect")
	case rep.Operational != OpAbandoned:
		t.Errorf("operational = %q", rep.Operational)
	}
	if !strings.Contains(rep.FinReason, "rolled back or abandoned") {
		t.Errorf("reason = %q", rep.FinReason)
	}
}
