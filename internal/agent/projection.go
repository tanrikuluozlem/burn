package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tanrikuluozlem/burn/internal/plan"
)

// modelFacingFields is a default-deny allowlist for what a model may read
// back out of a record. A field nobody listed is removed, so a new field on an
// evidence struct stays unreadable until someone lists it.
//
// The ledger keeps every record as the tool produced it; content addressing
// and plan.Validate depend on that and do not see this file.
//
// "*" stands for any array index. A listed path carries its whole subtree.
var modelFacingFields = map[string][]string{
	plan.SavingsTool: {
		"total", "spot", "consolidation", "right_sizing",
	},

	toolSpot: {
		"potential_savings_monthly", "spot_savings_partial",
		"workloads.*.name", "workloads.*.namespace", "workloads.*.kind",
		"workloads.*.replicas", "workloads.*.status", "workloads.*.reason",
		"workloads.*.monthly_cost", "workloads.*.cost_estimated",
		"workloads.*.discount",
		"workloads.*.interruption_rate", "workloads.*.pricing_source",
	},

	// Node and pod detail is withheld: a node name carries the private address
	// on most clouds.
	toolAnalyze: {
		"GeneratedAt", "TotalNodes", "TotalPods", "SkippedNodes",
		"HourlyCost", "MonthlyCost", "TotalIdleCost", "MetricsSource",
		"period", "total_monthly_cost",
		"total_pv_cost", "total_lb_cost", "total_network_cost",
		"spot_savings",
		"WasteAnalysis.UnderutilizedNodes", "WasteAnalysis.PotentialSavings",
		"network_cost.egress_gib_per_month", "network_cost.monthly_cost",
		"namespaces.*.name", "namespaces.*.pod_count",
		"namespaces.*.cpu_request", "namespaces.*.cpu_usage",
		"namespaces.*.mem_request", "namespaces.*.mem_usage",
		"namespaces.*.monthly_cost", "namespaces.*.cpu_cost",
		"namespaces.*.ram_cost", "namespaces.*.storage_cost",
	},

	// Anything naming cloud infrastructure is withheld. A load balancer's CUR
	// resource id is an ARN, which carries the account number.
	toolReconcile: {
		"generated_at", "period_start", "period_end", "data_delay",
		"cost_basis", "discount_note",
		"total_estimated_cost", "total_actual_cost", "total_difference",
		"total_diff_percent",
		"ri_node_count", "sp_node_count", "spot_node_count",
		"on_demand_node_count",
		"total_ri_savings", "total_sp_savings", "total_spot_savings",
		"unmatched_cur_items", "unmatched_nodes", "missing_cur_columns",
		"days_queried", "days_failed", "data_scanned_bytes", "warnings",

		"infra_cost.compute_estimated", "infra_cost.compute_actual",
		"infra_cost.unmatched_compute", "infra_cost.disk_estimated",
		"infra_cost.disk_actual", "infra_cost.lb_estimated",
		"infra_cost.lb_actual", "infra_cost.public_ip_actual",
		"infra_cost.management_fee", "infra_cost.total_estimated",
		"infra_cost.total_actual",

		"namespaces.*.name", "namespaces.*.estimated_cost",
		"namespaces.*.actual_cost", "namespaces.*.difference",
		"namespaces.*.diff_percent", "namespaces.*.has_split_cost",

		"nodes.*.instance_type", "nodes.*.region", "nodes.*.is_spot",
		"nodes.*.estimated_monthly_cost", "nodes.*.actual_cost",
		"nodes.*.actual_compute_cost", "nodes.*.actual_transfer_cost",
		"nodes.*.actual_hours", "nodes.*.pricing_term",
		"nodes.*.on_demand_cost", "nodes.*.spot_cost",
		"nodes.*.ri_cost", "nodes.*.sp_cost",
		"nodes.*.cost_difference", "nodes.*.difference_percent",
		"nodes.*.match_method", "nodes.*.drift_alert",

		"disks.*.pvc_name", "disks.*.pvc_namespace", "disks.*.storage_class",
		"disks.*.capacity_gib", "disks.*.estimated_cost", "disks.*.actual_cost",
		"disks.*.difference", "disks.*.diff_percent", "disks.*.is_orphaned",
		"disks.*.match_method",

		"orphaned_disks.*.pvc_name", "orphaned_disks.*.pvc_namespace",
		"orphaned_disks.*.storage_class", "orphaned_disks.*.capacity_gib",
		"orphaned_disks.*.estimated_cost", "orphaned_disks.*.actual_cost",
		"orphaned_disks.*.difference", "orphaned_disks.*.diff_percent",
		"orphaned_disks.*.is_orphaned", "orphaned_disks.*.match_method",

		// Spend stays visible; is_orphaned is absent because none was reached.
		"unverified_disks.*.actual_cost", "unverified_disks.*.match_method",

		"load_balancers.*.service_name", "load_balancers.*.service_namespace",
		"load_balancers.*.estimated_cost", "load_balancers.*.actual_cost",
		"load_balancers.*.difference", "load_balancers.*.diff_percent",
		"load_balancers.*.is_orphaned", "load_balancers.*.match_method",

		"public_ips.*.actual_cost",

		"coverage_gaps.*.instance_type", "coverage_gaps.*.region",
		"coverage_gaps.*.monthly_cost", "coverage_gaps.*.on_demand_cost",
		"coverage_gaps.*.potential_saving", "coverage_gaps.*.recommendation",
	},

	// Every path a plan may cite is here: a figure a model cannot read is a
	// figure it cannot cite.
	plan.WorkloadsTool: {
		"version", "metrics_source", "period_requested", "period_effective",
		"not_collected",
		"savings_semantics.basis", "savings_semantics.stage",
		"savings_semantics.financial_verification",
		"savings_semantics.realization_factors",
		"coverage.inventory_unavailable", "coverage.pods_discovered",
		"coverage.pods_analyzed", "coverage.pods_excluded",
		"coverage.pods_attributed", "coverage.pods_unattributed",
		"coverage.excluded_unscheduled", "coverage.excluded_no_requests",
		"coverage.excluded_other",
		"workloads.*.kind", "workloads.*.namespace", "workloads.*.name",
		"workloads.*.pods_scheduled", "workloads.*.pods_analyzed",
		"workloads.*.pods_with_recommendation",
		"workloads.*.pods_with_cpu_recommendation",
		"workloads.*.pods_with_mem_recommendation",
		"workloads.*.current_requests_uniform",
		"workloads.*." + pathCurrentCPU, "workloads.*." + pathCurrentMem,
		"workloads.*." + pathCandidateCPU, "workloads.*." + pathCandidateMem,
		"workloads.*.advisor_pod_savings_monthly",
		"workloads.*." + pathCPUSavings, "workloads.*." + pathMemSavings,
		"workloads.*." + pathAllocationSavings,
		"workloads.*.blockers",
	},
}

// Evidence field paths the validator resolves. The fixtures cite the same
// constants, so a rename that reached only one side fails validation.
const (
	pathCurrentCPU        = "current_cpu_millicores"
	pathCurrentMem        = "current_mem_bytes"
	pathCandidateCPU      = "candidate_cpu_millicores"
	pathCandidateMem      = "candidate_mem_bytes"
	pathCPUSavings        = "candidate_cpu_savings_monthly"
	pathMemSavings        = "candidate_mem_savings_monthly"
	pathAllocationSavings = "candidate_allocation_savings_monthly"
)

// reach says what a path may do. Covered means a listed path is at or above
// it; partial means a listed path continues below it.
type reach struct{ covered, partial bool }

func segments(path string) []string {
	if path == "" {
		return nil
	}
	return strings.Split(path, ".")
}

func matchesSegment(pattern, got string) bool { return pattern == "*" || pattern == got }

func reachOf(tool string, path []string) reach {
	var r reach
	for _, listed := range modelFacingFields[tool] {
		want := segments(listed)
		n := min(len(want), len(path))

		same := true
		for i := 0; i < n; i++ {
			if !matchesSegment(want[i], path[i]) {
				same = false
				break
			}
		}
		if !same {
			continue
		}
		if len(want) <= len(path) {
			r.covered = true
			return r
		}
		r.partial = true
	}
	return r
}

// project returns the part of node a model may read. An object whose every
// child was removed is withheld rather than returned empty, which would say
// how much was hidden.
func project(tool string, path []string, node any) (any, bool) {
	r := reachOf(tool, path)
	if r.covered {
		return node, true
	}
	if !r.partial {
		return nil, false
	}

	switch typed := node.(type) {
	case map[string]any:
		kept := make(map[string]any, len(typed))
		for key, child := range typed {
			if v, ok := project(tool, append(path, key), child); ok {
				kept[key] = v
			}
		}
		return kept, len(kept) > 0

	case []any:
		kept := make([]any, 0, len(typed))
		for _, child := range typed {
			if v, ok := project(tool, append(path, "*"), child); ok {
				kept = append(kept, v)
			}
		}
		return kept, len(kept) > 0
	}

	return nil, false
}

// projectRecord decodes a canonical record and returns the model-facing view
// of one path within it. The record itself is never modified.
func projectRecord(tool string, data json.RawMessage, path string) (any, error) {
	if _, known := modelFacingFields[tool]; !known {
		return nil, fmt.Errorf("evidence from %q is not readable", tool)
	}

	node, err := walk(data, path)
	if err != nil {
		return nil, err
	}
	kept, ok := project(tool, segments(path), node)
	if !ok {
		return nil, fmt.Errorf("path %q is not available on %s evidence", path, tool)
	}
	return kept, nil
}
