package state

import (
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
)

func at() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

func syntheticPlan() *plan.Plan {
	return &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		ID:            "run-1",
		CreatedAt:     at(),
		Goal:          "reduce cost without reliability risk",
		Readiness:     plan.ReadinessInvestigation,
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Confidence:    "medium",
	}
}

func syntheticTarget() TargetRef {
	return TargetRef{
		Kind: "Deployment", Namespace: "prod", Name: "api",
		UID:             "11111111-2222-3333-4444-555555555555",
		ResourceVersion: "80021",
	}
}

func syntheticPreState() []ContainerState {
	return []ContainerState{{Name: "api", CPURequest: 2000, MemoryRequest: 4 << 30}}
}

// grantApproval records the operator decision a run needs before it can leave
// the recorded phase. Policy is exercised in its own package.
func grantApproval(t *testing.T, r *Run) {
	t.Helper()
	a, err := policy.Grant(policy.Decision{Allowed: true}, r.Plan, r.Target.UID,
		"synthetic-operator", at(), time.Hour)
	if err != nil {
		t.Fatalf("Grant: %v", err)
	}
	r.Approval = a
}

func newSyntheticRun(t *testing.T) *Run {
	t.Helper()
	r, err := NewRun(syntheticPlan(), syntheticTarget(), syntheticPreState(), at())
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return r
}

func TestLifecycleMachineIsClosed(t *testing.T) {
	for from, tos := range transitions {
		if !known(from) {
			t.Errorf("transitions name unknown phase %q", from)
		}
		for _, to := range tos {
			if !known(to) {
				t.Errorf("%s names unknown successor %q", from, to)
			}
			if to == from {
				t.Errorf("%s transitions to itself", from)
			}
		}
	}
	// ADR-004 refuses a verified outcome; it must not have crept in.
	for _, p := range Phases() {
		if p == "verified" {
			t.Error("a verified phase exists; ADR-004 refuses it")
		}
	}
	// Every phase but the first must be reachable.
	reachable := map[Phase]bool{PhaseRecorded: true}
	for i := 0; i < len(Phases()); i++ {
		for from, tos := range transitions {
			if reachable[from] {
				for _, to := range tos {
					reachable[to] = true
				}
			}
		}
	}
	for _, p := range Phases() {
		if !reachable[p] {
			t.Errorf("phase %q is unreachable", p)
		}
	}
}

func TestLegalAndIllegalTransitions(t *testing.T) {
	for _, tc := range []struct {
		from, to Phase
		legal    bool
	}{
		{PhaseRecorded, PhaseApproved, true},
		{PhaseRecorded, PhaseAbandoned, true},
		{PhaseApproved, PhasePRCreated, true},
		{PhaseVerifying, PhaseEstimated, true},
		{PhaseVerifying, PhaseRegressed, true},
		{PhaseRegressed, PhaseRollingBack, true},
		{PhaseRollingBack, PhaseRolledBack, true},
		{PhaseRegressed, PhaseRolledBack, false},

		// Skipping ahead is the move that matters: a run must not reach an
		// outcome without passing through delivery.
		{PhaseRecorded, PhaseDeployed, false},
		{PhaseRecorded, PhaseEstimated, false},
		{PhaseApproved, PhaseDeploying, false},
		{PhasePRCreated, PhaseDeployed, false},
		// Terminals stay terminal.
		{PhaseEstimated, PhaseVerifying, false},
		{PhaseRolledBack, PhaseApproved, false},
		{PhaseAbandoned, PhaseApproved, false},
	} {
		if got := CanTransition(tc.from, tc.to); got != tc.legal {
			t.Errorf("%s -> %s = %t, want %t", tc.from, tc.to, got, tc.legal)
		}
	}

	r := newSyntheticRun(t)
	grantApproval(t, r)
	if err := r.To(PhaseDeployed, at(), ""); err == nil {
		t.Error("a recorded run reached deployed in one move")
	}
	if err := r.To("invented", at(), ""); err == nil {
		t.Error("an unknown phase was accepted")
	}
	if err := r.To(PhaseApproved, at(), "approved by hand"); err != nil {
		t.Fatalf("legal transition refused: %v", err)
	}
	if r.Phase != PhaseApproved || len(r.History) != 1 {
		t.Errorf("phase = %q, history = %d entries", r.Phase, len(r.History))
	}
	if r.History[0].From != PhaseRecorded || r.History[0].Note != "approved by hand" {
		t.Errorf("history entry = %+v", r.History[0])
	}
}

func TestNewRunCarriesNoAuthority(t *testing.T) {
	r := newSyntheticRun(t)
	if r.Phase != PhaseRecorded {
		t.Errorf("a new run is %q, want %q", r.Phase, PhaseRecorded)
	}
	if len(r.History) != 0 {
		t.Errorf("a new run already has history: %+v", r.History)
	}
	if r.ID != r.PlanHash {
		t.Error("the run id is not the plan hash, so duplicates would not collide")
	}
}

func TestTargetIdentityIsTheUID(t *testing.T) {
	a := syntheticTarget()

	recreated := a
	recreated.UID = "99999999-2222-3333-4444-555555555555"
	if a.SameObject(recreated) {
		t.Error("a workload recreated under the same name matched the original")
	}

	renamed := a
	renamed.Name = "api-2"
	if !renamed.SameObject(a) {
		t.Error("the same object stopped matching when its description changed")
	}

	// An empty uid never matches, including another empty one.
	var empty TargetRef
	if empty.SameObject(empty) || a.SameObject(empty) {
		t.Error("an unidentified target matched something")
	}
}

func TestResourceVersionIsComparedForEqualityOnly(t *testing.T) {
	a := syntheticTarget()
	same := a
	if !a.Unchanged(same) {
		t.Error("an unmodified object was reported as changed")
	}

	moved := a
	moved.ResourceVersion = "80022"
	if a.Unchanged(moved) {
		t.Error("a modified object was reported as unchanged")
	}

	// A lower string does not mean older. Unchanged must answer false either
	// way, which is the only safe answer for an opaque value.
	older := a
	older.ResourceVersion = "9"
	if a.Unchanged(older) {
		t.Error("an opaque version was treated as comparable")
	}

	other := a
	other.UID = "different"
	other.ResourceVersion = a.ResourceVersion
	if a.Unchanged(other) {
		t.Error("a different object with a coinciding version was reported unchanged")
	}
}

func TestNewRunRejectsIncompleteIdentityAndMismatchedPlans(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target TargetRef
	}{
		{"no uid", TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api", ResourceVersion: "1"}},
		{"no resource version", TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api", UID: "u"}},
		{"no name", TargetRef{Kind: "Deployment", Namespace: "prod", UID: "u", ResourceVersion: "1"}},
	} {
		if _, err := NewRun(syntheticPlan(), tc.target, nil, at()); err == nil {
			t.Errorf("%s: an incomplete identity was accepted", tc.name)
		}
	}

	elsewhere := syntheticTarget()
	elsewhere.Name = "other"
	if _, err := NewRun(syntheticPlan(), elsewhere, nil, at()); err == nil {
		t.Error("a run was recorded against a workload the plan is not about")
	}
	if _, err := NewRun(nil, syntheticTarget(), nil, at()); err == nil {
		t.Error("a run was recorded without a plan")
	}
}

func TestRunRefusesAPlanEditedAfterRecording(t *testing.T) {
	r := newSyntheticRun(t)
	if err := r.validate(); err != nil {
		t.Fatalf("a fresh run does not validate: %v", err)
	}
	r.Plan.Goal = "something else entirely"
	if err := r.validate(); err == nil {
		t.Error("an edited plan still validated against its recorded hash")
	}
}

func TestPreChangeStateIsRecordedVerbatim(t *testing.T) {
	r := newSyntheticRun(t)
	if len(r.PreState) != 1 || r.PreState[0].CPURequest != 2000 {
		t.Fatalf("pre-change state = %+v", r.PreState)
	}
}
