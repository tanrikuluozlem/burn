package analyzer

import (
	"context"
	"math"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

func workload(kind, name string, replicas int32) collector.WorkloadInfo {
	return collector.WorkloadInfo{Name: name, Namespace: "prod", Kind: kind, Replicas: replicas}
}

func pods(owner string, kind string, costs ...float64) []PodEfficiency {
	out := make([]PodEfficiency, 0, len(costs))
	for i, c := range costs {
		out = append(out, PodEfficiency{
			Name: owner + "-" + string(rune('a'+i)), Namespace: "prod",
			OwnerKind: kind, OwnerName: owner, MonthlyCost: c,
		})
	}
	return out
}

func byName(ws []collector.WorkloadInfo) map[string]collector.WorkloadInfo {
	out := map[string]collector.WorkloadInfo{}
	for _, w := range ws {
		out[w.Name] = w
	}
	return out
}

// A measured figure and a residual share must not read alike.
func TestResidualAttributionIsMarkedEstimated(t *testing.T) {
	ws := []collector.WorkloadInfo{
		workload("Deployment", "api", 2), workload("Deployment", "orphan", 2)}
	ns := []NamespaceCost{{Name: "prod", MonthlyCost: 100}}
	assignWorkloadCosts(ws, pods("api", "Deployment", 30, 30), ns)

	got := byName(ws)
	if got["api"].CostEstimated {
		t.Error("a workload summed from its own pods was marked estimated")
	}
	if got["api"].MonthlyCost != 60 {
		t.Errorf("api cost = %v, want 60", got["api"].MonthlyCost)
	}
	if !got["orphan"].CostEstimated {
		t.Error("a residual share was presented as a measured cost")
	}
	if got["orphan"].MonthlyCost != 40 {
		t.Errorf("orphan cost = %v, want the 40 residual", got["orphan"].MonthlyCost)
	}
}

// A workload scaled to zero owns no pods, so zero is established.
func TestZeroReplicaWorkloadIsEstablishedNotEstimated(t *testing.T) {
	ws := []collector.WorkloadInfo{
		workload("Deployment", "api", 2), workload("Deployment", "ghost", 0)}
	assignWorkloadCosts(ws, pods("api", "Deployment", 10),
		[]NamespaceCost{{Name: "prod", MonthlyCost: 50}})
	ghost := byName(ws)["ghost"]
	if ghost.CostEstimated {
		t.Error("a scaled-to-zero workload was marked estimated")
	}
	if ghost.MonthlyCost != 0 {
		t.Errorf("ghost cost = %v, want 0", ghost.MonthlyCost)
	}
}

// ownedPod is what the collector records once a pod's controller is resolved.
func ownedPod(name, kind, owner string, cpu int64) collector.PodInfo {
	return collector.PodInfo{
		Name: name, Namespace: "prod", OwnerKind: kind, OwnerName: owner,
		CPURequest: cpu, MemoryRequest: 1 << 30,
	}
}

func clusterFor(ws []collector.WorkloadInfo, rs collector.Completeness,
	nodePods []collector.PodInfo) *collector.ClusterInfo {
	return &collector.ClusterInfo{
		Nodes: []collector.NodeInfo{{
			Name: "n1", InstanceType: "m5.large", CloudProvider: collector.CloudAWS,
			CPUCores: 4000, MemoryBytes: 16 << 30, CPUAllocatable: 4000, MemAllocatable: 16 << 30,
			Pods: nodePods,
		}},
		TotalNodes: 1, TotalPods: len(nodePods),
		Workloads: ws,
		Discovery: collector.Discovery{PDBs: collector.ReadComplete, ReplicaSets: rs},
	}
}

// An incomplete index leaves every Deployment's pod set possibly short. A
// StatefulSet names its controller on the pod, so it is established either way.
func TestIncompleteOwnerIndexDowngradesOnlyDeployments(t *testing.T) {
	for _, rs := range []collector.Completeness{collector.ReadFailed, collector.ReadPartial} {
		t.Run(string(rs), func(t *testing.T) {
			ws := []collector.WorkloadInfo{
				workload("Deployment", "api", 2),
				workload("StatefulSet", "db", 2),
				workload("DaemonSet", "agent", 2),
			}
			// All three resolve their own pods, so only the index can downgrade them.
			nodePods := []collector.PodInfo{
				ownedPod("api-a", "Deployment", "api", 500),
				ownedPod("api-b", "Deployment", "api", 500),
				ownedPod("db-a", "StatefulSet", "db", 250),
				ownedPod("db-b", "StatefulSet", "db", 250),
				ownedPod("agent-a", "DaemonSet", "agent", 100),
				ownedPod("agent-b", "DaemonSet", "agent", 100),
			}
			rep, err := New(&mockPricing{price: 0.10}).Analyze(context.Background(),
				clusterFor(ws, rs, nodePods))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]SpotReadiness{}
			for _, s := range rep.SpotReadiness {
				got[s.Name] = s
			}
			if !got["api"].CostEstimated {
				t.Error("a Deployment kept a measured cost through an incomplete owner index")
			}
			if got["db"].CostEstimated {
				t.Error("a StatefulSet lost its independently established attribution")
			}
			if got["agent"].CostEstimated {
				t.Error("a DaemonSet lost its independently established attribution")
			}
		})
	}
}

// The correction must cost nothing when the index reads cleanly.
func TestCompleteOwnerIndexLeavesAttributionEstablished(t *testing.T) {
	ws := []collector.WorkloadInfo{workload("Deployment", "api", 2)}
	nodePods := []collector.PodInfo{
		ownedPod("api-a", "Deployment", "api", 500),
		ownedPod("api-b", "Deployment", "api", 500),
	}
	rep, err := New(&mockPricing{price: 0.10}).Analyze(context.Background(),
		clusterFor(ws, collector.ReadComplete, nodePods))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SpotReadiness) != 1 {
		t.Fatalf("results = %d", len(rep.SpotReadiness))
	}
	if rep.SpotReadiness[0].CostEstimated {
		t.Error("a clean index still marked attribution estimated")
	}
}

// With every pod unattributed the residual splits by replica count, landing an
// ineligible workload's cost on eligible ones and overstating the saving.
func TestIncompleteAttributionCannotInflateSpotSavings(t *testing.T) {
	// big is expensive and ineligible; api and tiny are cheap and eligible.
	// Equal replica counts, so the residual would hand big's cost to the two.
	ws := []collector.WorkloadInfo{
		workload("Deployment", "api", 2),
		workload("Deployment", "tiny", 2),
		workload("Deployment", "big", 2),
	}
	ws[2].HasLocalStorage = true

	resolved := []collector.PodInfo{
		ownedPod("api-a", "Deployment", "api", 100),
		ownedPod("api-b", "Deployment", "api", 100),
		ownedPod("tiny-a", "Deployment", "tiny", 100),
		ownedPod("tiny-b", "Deployment", "tiny", 100),
		ownedPod("big-a", "Deployment", "big", 3000),
		ownedPod("big-b", "Deployment", "big", 3000),
	}
	// What a failed ReplicaSet listing produces: the same pods, no owner.
	unresolved := make([]collector.PodInfo, len(resolved))
	copy(unresolved, resolved)
	for i := range unresolved {
		unresolved[i].OwnerKind, unresolved[i].OwnerName = "", ""
	}

	clean, err := New(&mockPricing{price: 0.10}).Analyze(context.Background(),
		clusterFor(ws, collector.ReadComplete, resolved))
	if err != nil {
		t.Fatal(err)
	}
	lost, err := New(&mockPricing{price: 0.10}).Analyze(context.Background(),
		clusterFor(build(ws), collector.ReadFailed, unresolved))
	if err != nil {
		t.Fatal(err)
	}

	if clean.SpotSavingsPartial {
		t.Error("a clean read reported a partial saving")
	}
	if clean.SpotSavings <= 0 {
		t.Fatalf("the fixture produced no baseline saving: %v", clean.SpotSavings)
	}
	if !lost.SpotSavingsPartial {
		t.Error("an unestablished aggregate was presented as established")
	}
	if lost.SpotSavings > clean.SpotSavings {
		t.Errorf("spot savings inflated from $%.2f to $%.2f on lost attribution",
			clean.SpotSavings, lost.SpotSavings)
	}
	// Nothing was established, so nothing may back the aggregate.
	if lost.SpotSavings != 0 {
		t.Errorf("savings = $%.2f, want none when no attribution was established",
			lost.SpotSavings)
	}
}

// The labelling must not move any money.
func TestWorkloadCostSumIsUnchangedByTheIndex(t *testing.T) {
	ws := []collector.WorkloadInfo{
		workload("Deployment", "api", 2), workload("Deployment", "tiny", 2),
	}
	resolved := []collector.PodInfo{
		ownedPod("api-a", "Deployment", "api", 900),
		ownedPod("api-b", "Deployment", "api", 900),
		ownedPod("tiny-a", "Deployment", "tiny", 50),
		ownedPod("tiny-b", "Deployment", "tiny", 50),
	}
	unresolved := make([]collector.PodInfo, len(resolved))
	copy(unresolved, resolved)
	for i := range unresolved {
		unresolved[i].OwnerKind, unresolved[i].OwnerName = "", ""
	}

	var sums, nsTotals []float64
	for _, tc := range []struct {
		rs   collector.Completeness
		pods []collector.PodInfo
	}{{collector.ReadComplete, resolved}, {collector.ReadFailed, unresolved}} {
		rep, err := New(&mockPricing{price: 0.10}).Analyze(context.Background(),
			clusterFor(build(ws), tc.rs, tc.pods))
		if err != nil {
			t.Fatal(err)
		}
		var sum float64
		for _, s := range rep.SpotReadiness {
			sum += s.MonthlyCost
		}
		sums = append(sums, sum)
		nsTotals = append(nsTotals, rep.Namespaces[0].MonthlyCost)
	}
	// The same money summed in a different order, so compare to the cent.
	if math.Abs(sums[0]-sums[1]) > 0.005 {
		t.Errorf("workload cost sum moved: $%.4f then $%.4f", sums[0], sums[1])
	}
	if math.Abs(nsTotals[0]-nsTotals[1]) > 0.005 {
		t.Errorf("namespace total moved: $%.4f then $%.4f", nsTotals[0], nsTotals[1])
	}
}

// build copies the fixture so one Analyze call cannot see another's writes.
func build(ws []collector.WorkloadInfo) []collector.WorkloadInfo {
	out := make([]collector.WorkloadInfo, len(ws))
	copy(out, ws)
	return out
}
