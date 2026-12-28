package analyzer

import (
	"context"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

// spotCandidate passes every check but the disruption budget, so only the PDB
// evidence decides its verdict.
func spotCandidate() collector.WorkloadInfo {
	return collector.WorkloadInfo{
		Name: "api", Namespace: "prod", Kind: "Deployment",
		Replicas: 3, MonthlyCost: 1000,
	}
}

func only(t *testing.T, rs []SpotReadiness) SpotReadiness {
	t.Helper()
	if len(rs) != 1 {
		t.Fatalf("results = %d, want 1", len(rs))
	}
	return rs[0]
}

// A budget never read is not a budget that does not exist: the workload is
// undetermined and carries no savings.
func TestUnreadBudgetsWithholdTheSpotRecommendation(t *testing.T) {
	for _, read := range []collector.Completeness{collector.ReadFailed, collector.ReadPartial} {
		t.Run(string(read), func(t *testing.T) {
			rs := CheckSpotReadiness([]collector.WorkloadInfo{spotCandidate()}, read)
			r := only(t, rs)
			if r.Status == "spot-ready" {
				t.Fatalf("a %s budget read still produced a recommendation: %+v", read, r)
			}
			if r.Status != "undetermined" {
				t.Errorf("status = %q, want %q", r.Status, "undetermined")
			}
			rs[0].Discount = 0.65
			if s := SpotSavings(rs); s != 0 {
				t.Errorf("savings = $%.2f, want none for an unestablished workload", s)
			}
		})
	}
}

// A clean read still recommends.
func TestACompleteReadStillRecommends(t *testing.T) {
	r := only(t, CheckSpotReadiness([]collector.WorkloadInfo{spotCandidate()}, collector.ReadComplete))
	if r.Status != "spot-ready" {
		t.Fatalf("status = %q (%s), want the recommendation preserved", r.Status, r.Reason)
	}
}

// A budget that was read is established on its own, so a zero-tolerance
// workload stays not-ready however the listing ended.
func TestZeroToleranceStaysNotReady(t *testing.T) {
	w := spotCandidate()
	w.PDBFound, w.PDBMinAvailable = true, 3
	for _, read := range []collector.Completeness{
		collector.ReadComplete, collector.ReadPartial, collector.ReadFailed,
	} {
		r := only(t, CheckSpotReadiness([]collector.WorkloadInfo{w}, read))
		if r.Status != "not-ready" {
			t.Errorf("%s: status = %q, want not-ready", read, r.Status)
		}
	}
}

// Verdicts settled by the workload itself must read the same either way.
func TestVerdictsIndependentOfBudgetsAreUnchanged(t *testing.T) {
	cases := map[string]func(*collector.WorkloadInfo){
		"StatefulSet":    func(w *collector.WorkloadInfo) { w.Kind = "StatefulSet" },
		"DaemonSet":      func(w *collector.WorkloadInfo) { w.Kind = "DaemonSet" },
		"single-replica": func(w *collector.WorkloadInfo) { w.Replicas = 1 },
		"local-storage":  func(w *collector.WorkloadInfo) { w.HasLocalStorage = true },
		"gpu":            func(w *collector.WorkloadInfo) { w.HasGPU = true },
		"critical":       func(w *collector.WorkloadInfo) { w.PriorityClass = "system-cluster-critical" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			w := spotCandidate()
			mutate(&w)
			complete := only(t, CheckSpotReadiness([]collector.WorkloadInfo{w}, collector.ReadComplete))
			failed := only(t, CheckSpotReadiness([]collector.WorkloadInfo{w}, collector.ReadFailed))
			if complete.Status != "not-ready" {
				t.Fatalf("status = %q, want not-ready", complete.Status)
			}
			if complete.Status != failed.Status || complete.Reason != failed.Reason {
				t.Errorf("the budget listing changed an independent verdict:\n"+
					" complete: %q %q\n failed:   %q %q",
					complete.Status, complete.Reason, failed.Status, failed.Reason)
			}
		})
	}
}

// The record must reach the verdict through Analyze, not only through
// CheckSpotReadiness, or the correction is wired to nothing.
func TestAnalyzeCarriesDiscoveryToTheSpotVerdict(t *testing.T) {
	info := func(pdbs collector.Completeness) *collector.ClusterInfo {
		return &collector.ClusterInfo{
			Nodes: []collector.NodeInfo{{
				Name: "n1", InstanceType: "m5.large", CPUCores: 2000,
				MemoryBytes: 8 << 30, CPUAllocatable: 1900, MemAllocatable: 7 << 30,
			}},
			TotalNodes: 1,
			Workloads:  []collector.WorkloadInfo{spotCandidate()},
			Discovery:  collector.Discovery{PDBs: pdbs},
		}
	}
	a := New(&mockPricing{price: 0.10})

	clean, err := a.Analyze(context.Background(), info(collector.ReadComplete))
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.SpotReadiness) != 1 || clean.SpotReadiness[0].Status != "spot-ready" {
		t.Fatalf("a clean read did not recommend: %+v", clean.SpotReadiness)
	}

	degraded, err := a.Analyze(context.Background(), info(collector.ReadFailed))
	if err != nil {
		t.Fatal(err)
	}
	if len(degraded.SpotReadiness) != 1 || degraded.SpotReadiness[0].Status != "undetermined" {
		t.Fatalf("a failed budget read still reached %+v", degraded.SpotReadiness)
	}
	if degraded.SpotSavings != 0 {
		t.Errorf("spot savings = $%.2f, want none when disruption safety is unestablished",
			degraded.SpotSavings)
	}
}
