package analyzer

import (
	"context"
	"math"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

// idleCluster is idle enough to register as waste, with one workload
// spot-eligible on every check but the disruption budget.
func idleCluster(pdbs collector.Completeness) *collector.ClusterInfo {
	node := func(name, ip string) collector.NodeInfo {
		return collector.NodeInfo{
			Name: name, InternalIP: ip, InstanceType: "m5.large", Region: "eu-central-1",
			CloudProvider: collector.CloudAWS, CPUCores: 4000, MemoryBytes: 16 << 30,
			CPUAllocatable: 3900, MemAllocatable: 15 << 30,
			Labels: map[string]string{"node.kubernetes.io/instance-type": "m5.large"},
			Pods: []collector.PodInfo{{
				Name: "api-" + name, Namespace: "prod", OwnerKind: "Deployment", OwnerName: "api",
				CPURequest: 200, MemoryRequest: 512 << 20,
			}},
		}
	}
	return &collector.ClusterInfo{
		Nodes:      []collector.NodeInfo{node("n1", "10.0.0.1"), node("n2", "10.0.0.2")},
		TotalNodes: 2, TotalPods: 2,
		Workloads: []collector.WorkloadInfo{
			{Name: "api", Namespace: "prod", Kind: "Deployment", Replicas: 2},
		},
		Discovery: collector.Discovery{PDBs: pdbs, ReplicaSets: collector.ReadComplete},
	}
}

func analyze(t *testing.T, info *collector.ClusterInfo) *CostReport {
	t.Helper()
	rep, err := New(&mockPricing{price: 0.096}).Analyze(context.Background(), info)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// Withholding a spot recommendation must not raise the waste estimate.
func TestWithheldSpotRecommendationDoesNotRaiseWasteSavings(t *testing.T) {
	complete := analyze(t, idleCluster(collector.ReadComplete))
	if complete.WasteAnalysis.PotentialSavings <= 0 {
		t.Fatal("the fixture produced no waste savings to compare")
	}
	if complete.SpotReadiness[0].Status != "spot-ready" {
		t.Fatalf("fixture workload is %q, want spot-ready", complete.SpotReadiness[0].Status)
	}

	for _, pdbs := range []collector.Completeness{collector.ReadFailed, collector.ReadPartial} {
		t.Run(string(pdbs), func(t *testing.T) {
			got := analyze(t, idleCluster(pdbs))
			if got.SpotReadiness[0].Status != "undetermined" {
				t.Fatalf("workload is %q, want undetermined", got.SpotReadiness[0].Status)
			}
			if math.Abs(got.WasteAnalysis.PotentialSavings-complete.WasteAnalysis.PotentialSavings) > 0.0001 {
				t.Errorf("waste savings moved from %.4f to %.4f when the budget read failed",
					complete.WasteAnalysis.PotentialSavings, got.WasteAnalysis.PotentialSavings)
			}
		})
	}
}

// An undetermined workload contributes nothing, so the aggregate is partial.
func TestUndeterminedWorkloadsMarkTheAggregatePartial(t *testing.T) {
	complete := analyze(t, idleCluster(collector.ReadComplete))
	if complete.SpotSavingsPartial {
		t.Error("a complete read reported a partial aggregate")
	}
	if complete.SpotSavings <= 0 {
		t.Fatal("the fixture produced no baseline saving")
	}

	for _, pdbs := range []collector.Completeness{collector.ReadFailed, collector.ReadPartial} {
		t.Run(string(pdbs), func(t *testing.T) {
			got := analyze(t, idleCluster(pdbs))
			if !got.SpotSavingsPartial {
				t.Error("an aggregate missing an undetermined workload was not marked partial")
			}
			if got.SpotSavings > complete.SpotSavings {
				t.Errorf("savings rose from %.4f to %.4f", complete.SpotSavings, got.SpotSavings)
			}
		})
	}
}
