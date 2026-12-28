package agent

import (
	"testing"

	"github.com/tanrikuluozlem/burn/internal/advisor"
	"github.com/tanrikuluozlem/burn/internal/billing"
	"github.com/tanrikuluozlem/burn/internal/collector"
)

func workloadAt(uid, rv string, cpu int64) *collector.ClusterInfo {
	return &collector.ClusterInfo{Workloads: []collector.WorkloadInfo{{
		Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: uid, ResourceVersion: rv,
		Containers: []collector.ContainerSpec{{Name: "api", CPURequest: cpu}},
	}}}
}

// A workload deleted and recreated under the same name between two analyses is
// a different object. A plan built on the first must not resolve to the second.
func TestDiscoveredIsBoundToTheEvidenceItWasRecordedWith(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("evidence-first", workloadAt("uid-original", "100", 2000))
	tools.record("evidence-second", workloadAt("uid-recreated", "900", 8000))

	first, ok := tools.Discovered("evidence-first", "Deployment", "prod", "api")
	if !ok {
		t.Fatal("the first observation was lost")
	}
	if first.UID != "uid-original" || first.ResourceVersion != "100" {
		t.Errorf("the first evidence resolved to uid %s at %s", first.UID, first.ResourceVersion)
	}
	if first.Containers[0].CPURequest != 2000 {
		t.Errorf("the first evidence resolved to pre-state cpu %d", first.Containers[0].CPURequest)
	}

	second, _ := tools.Discovered("evidence-second", "Deployment", "prod", "api")
	if second.UID != "uid-recreated" {
		t.Errorf("the second evidence resolved to uid %s", second.UID)
	}
}

func TestDiscoveredRefusesAnUnknownEvidenceRecord(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("evidence-first", workloadAt("uid-original", "100", 2000))

	if _, ok := tools.Discovered("evidence-absent", "Deployment", "prod", "api"); ok {
		t.Error("metadata was returned for evidence that recorded none")
	}
	if _, ok := tools.Discovered("evidence-first", "Deployment", "prod", "other"); ok {
		t.Error("metadata was returned for a workload the evidence did not cover")
	}
}

// An evidence id is required: a snapshot with nowhere to attach is not kept.
func TestRecordWithoutAnEvidenceIDKeepsNothing(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("", workloadAt("uid-original", "100", 2000))
	if len(tools.discovered) != 0 {
		t.Errorf("recorded %d snapshots with no evidence to bind them to", len(tools.discovered))
	}
}

// A baseline must come from the reconciliation the plan cites. Keying the
// report by evidence id is what makes that possible; a second reconciliation
// must not answer for the first.
func TestReconciledIsBoundToTheEvidenceItWasRecordedWith(t *testing.T) {
	tools := NewTools(Config{}, nil)
	first := &billing.ReconciliationReport{TotalActualCost: 100, DaysQueried: 7}
	second := &billing.ReconciliationReport{TotalActualCost: 250, DaysQueried: 7}
	tools.recordReconciliation("evidence-1", Reconciliation{Report: first, Provider: "aws", DelayHours: 24})
	tools.recordReconciliation("evidence-2", Reconciliation{Report: second, Provider: "aws", DelayHours: 24})

	got, ok := tools.Reconciled("evidence-1")
	if !ok {
		t.Fatal("the recorded reconciliation was not found")
	}
	if got.Report.TotalActualCost != 100 {
		t.Errorf("cost = %v, want the figure recorded against evidence-1", got.Report.TotalActualCost)
	}
	if got.Provider != "aws" || got.DelayHours != 24 {
		t.Errorf("reconciliation = %+v", got)
	}
	if _, ok := tools.Reconciled("evidence-3"); ok {
		t.Error("an unknown evidence record answered")
	}
}

// Without a report there is nothing to base a figure on, and recording an empty
// entry would let a caller build a baseline out of nothing.
func TestRecordReconciliationKeepsNothingWithoutAReport(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.recordReconciliation("evidence-1", Reconciliation{Provider: "aws"})
	tools.recordReconciliation("", Reconciliation{Report: &billing.ReconciliationReport{}})
	if len(tools.reconciled) != 0 {
		t.Errorf("recorded %d entries, want none", len(tools.reconciled))
	}
}

// Evidence ids are content addresses of what the model sees, and that
// excludes uids and resource versions. Two analyses of a workload deleted and
// recreated with the same figures therefore share an id while naming
// different objects. The later one must not answer for the earlier.
func TestACollidingEvidenceIDAnswersNothing(t *testing.T) {
	pod := overProvisionedPod("prod", "api-0", "Deployment", "api")
	report := workloadReport(pod)
	savings := advisor.CalculateSavings(report, advisor.DefaultSavingsConfig())

	withUID := func(uid, rv string) *collector.ClusterInfo {
		info := infoFor(pod)
		info.Workloads = []collector.WorkloadInfo{{
			Kind: "Deployment", Namespace: "prod", Name: "api",
			UID: uid, ResourceVersion: rv, Generation: 4,
			Containers: []collector.ContainerSpec{{Name: "api", CPURequest: 2000}},
		}}
		return info
	}

	first, second := withUID("uid-first", "100"), withUID("uid-second", "900")
	e1, err := buildWorkloadEvidence(report, first, savings, report.Period)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := buildWorkloadEvidence(report, second, savings, report.Period)
	if err != nil {
		t.Fatal(err)
	}
	if e1.ID != e2.ID {
		t.Fatalf("the two observations no longer collide (%s, %s); this test needs a case that does",
			e1.ID, e2.ID)
	}

	tools := NewTools(Config{}, nil)
	tools.record(e1.ID, first)
	tools.record(e2.ID, second)

	if _, ok := tools.Discovered(e1.ID, "Deployment", "prod", "api"); ok {
		t.Error("a colliding evidence id still answered; one of two objects would be chosen silently")
	}
}

// Recording the same observation twice is not a collision: it is the same
// answer, and it must keep answering.
func TestRecordingAnIdenticalObservationTwiceIsNotAmbiguous(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("evidence-1", workloadAt("uid-1", "100", 2000))
	tools.record("evidence-1", workloadAt("uid-1", "100", 2000))

	w, ok := tools.Discovered("evidence-1", "Deployment", "prod", "api")
	if !ok {
		t.Fatal("an identical second recording made the evidence unanswerable")
	}
	if w.UID != "uid-1" || w.ResourceVersion != "100" {
		t.Errorf("workload = %+v", w)
	}
}

// Once two observations have collided, the first must not come back: the
// ambiguity is a property of the id, not of the order it is asked about.
func TestACollisionIsNotForgotten(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("evidence-1", workloadAt("uid-1", "100", 2000))
	tools.record("evidence-1", workloadAt("uid-2", "900", 2000))
	tools.record("evidence-1", workloadAt("uid-1", "100", 2000))

	if _, ok := tools.Discovered("evidence-1", "Deployment", "prod", "api"); ok {
		t.Error("the collision was forgotten when the first observation was recorded again")
	}
}

// The same object read twice at different versions collides too: the payload
// is identical because neither the resource version nor the container block
// reaches the model.
func TestACollisionOnExecutionMetadataAloneAnswersNothing(t *testing.T) {
	pod := overProvisionedPod("prod", "api-0", "Deployment", "api")
	report := workloadReport(pod)
	savings := advisor.CalculateSavings(report, advisor.DefaultSavingsConfig())

	variant := func(rv string, gen int64, cpu int64) *collector.ClusterInfo {
		info := infoFor(pod)
		info.Workloads = []collector.WorkloadInfo{{
			Kind: "Deployment", Namespace: "prod", Name: "api",
			UID: "uid-same", ResourceVersion: rv, Generation: gen,
			Containers: []collector.ContainerSpec{{Name: "api", CPURequest: cpu, CPURequestSet: true}},
		}}
		return info
	}

	a, b := variant("100", 4, 2000), variant("900", 9, 1000)
	e1, err := buildWorkloadEvidence(report, a, savings, report.Period)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := buildWorkloadEvidence(report, b, savings, report.Period)
	if err != nil {
		t.Fatal(err)
	}
	if e1.ID != e2.ID {
		t.Fatalf("no collision to probe (%s vs %s)", e1.ID, e2.ID)
	}

	tools := NewTools(Config{}, nil)
	tools.record(e1.ID, a)
	tools.record(e2.ID, b)

	got, ok := tools.Discovered(e1.ID, "Deployment", "prod", "api")
	if ok {
		t.Errorf("a colliding id answered with resource version %q, generation %d",
			got.ResourceVersion, got.Generation)
	}
}

// Ambiguity belongs to the id that collided. An unrelated observation must
// keep answering.
func TestACollisionIsScopedToItsEvidenceID(t *testing.T) {
	tools := NewTools(Config{}, nil)
	tools.record("colliding", workloadAt("uid-1", "100", 2000))
	tools.record("colliding", workloadAt("uid-2", "900", 2000))
	tools.record("clean", workloadAt("uid-3", "300", 2000))

	if _, ok := tools.Discovered("colliding", "Deployment", "prod", "api"); ok {
		t.Error("the colliding id answered")
	}
	w, ok := tools.Discovered("clean", "Deployment", "prod", "api")
	if !ok {
		t.Fatal("an unrelated id stopped answering")
	}
	if w.UID != "uid-3" {
		t.Errorf("clean id = %+v", w)
	}
}
