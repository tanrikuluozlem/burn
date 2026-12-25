package analyzer

import (
	"fmt"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

type SpotReadiness struct {
	Name             string  `json:"name"`
	Namespace        string  `json:"namespace"`
	Kind             string  `json:"kind"`
	Replicas         int32   `json:"replicas"`
	Status           string  `json:"status"`
	Reason           string  `json:"reason"`
	MonthlyCost      float64 `json:"monthly_cost"`
	Discount         float64 `json:"discount,omitempty"`
	InterruptionRate int     `json:"interruption_rate,omitempty"`
	PricingSource    string  `json:"pricing_source,omitempty"`
	// CostEstimated means MonthlyCost is a residual share or an attribution
	// taken while owner resolution was incomplete.
	CostEstimated bool `json:"cost_estimated,omitempty"`
}

// CheckSpotReadiness judges each workload against the interruption a spot node
// brings. A budget that was never read is not a budget that does not exist, so
// pdbs short of complete leaves a workload undetermined, not recommended.
func CheckSpotReadiness(workloads []collector.WorkloadInfo, pdbs collector.Completeness) []SpotReadiness {
	var results []SpotReadiness

	for _, w := range workloads {
		r := SpotReadiness{
			Name:        w.Name,
			Namespace:   w.Namespace,
			Kind:        w.Kind,
			Replicas:    w.Replicas,
			MonthlyCost: w.MonthlyCost, CostEstimated: w.CostEstimated,
		}

		if w.PriorityClass == "system-cluster-critical" || w.PriorityClass == "system-node-critical" {
			r.Status = "not-ready"
			r.Reason = fmt.Sprintf("priority %s — cluster-critical workload", w.PriorityClass)
			results = append(results, r)
			continue
		}

		if w.Kind == "DaemonSet" {
			r.Status = "not-ready"
			r.Reason = "DaemonSet — runs on every node, not a spot candidate"
			results = append(results, r)
			continue
		}

		if w.Kind == "StatefulSet" {
			r.Status = "not-ready"
			r.Reason = "StatefulSet — risk of data loss on interruption"
			results = append(results, r)
			continue
		}

		if w.Replicas < 2 {
			r.Status = "not-ready"
			r.Reason = "single replica — no redundancy if node is reclaimed"
			results = append(results, r)
			continue
		}

		if w.HasLocalStorage {
			r.Status = "not-ready"
			r.Reason = "uses local storage (emptyDir/hostPath) — data lost on eviction"
			results = append(results, r)
			continue
		}

		if w.HasGPU {
			r.Status = "not-ready"
			r.Reason = "GPU workload — interruption risks training loss or inference downtime"
			results = append(results, r)
			continue
		}

		if w.PDBFound && w.Replicas > 0 {
			zeroTolerance := false
			if w.PDBUsesMaxUnavailable {
				zeroTolerance = w.PDBMaxUnavailable == 0
			} else {
				zeroTolerance = w.PDBMinAvailable >= w.Replicas
			}
			if zeroTolerance {
				r.Status = "not-ready"
				r.Reason = "PDB requires all replicas available — zero disruption tolerance"
				results = append(results, r)
				continue
			}
		}

		// Last: every check above is established from the workload itself.
		if !pdbs.Established() {
			r.Status = "undetermined"
			r.Reason = "pod disruption budgets were not fully read — disruption tolerance is unestablished"
			results = append(results, r)
			continue
		}

		r.Status = "spot-ready"
		r.Reason = fmt.Sprintf("%d replicas, no local storage, %s", w.Replicas, w.Kind)
		results = append(results, r)
	}

	return results
}

func SpotSavings(results []SpotReadiness) float64 {
	var total float64
	for _, r := range results {
		if r.Status == "spot-ready" && r.Discount > 0 {
			total += r.MonthlyCost * r.Discount
		}
	}
	return total
}
