package advisor

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/analyzer"
)

func f64(v float64) *float64 { return &v }

func TestCalculateSpotSavings(t *testing.T) {
	tests := []struct {
		name           string
		spotSavings    float64
		wantApplicable bool
		wantSavings    float64
	}{
		{
			name:           "eligible workloads with savings",
			spotSavings:    36.43,
			wantApplicable: true,
			wantSavings:    36.43,
		},
		{
			name:           "no spot-ready workloads",
			spotSavings:    0,
			wantApplicable: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &analyzer.CostReport{SpotSavings: tt.spotSavings}
			result := calculateSpotSavings(report)

			if result.Applicable != tt.wantApplicable {
				t.Errorf("Applicable = %v, want %v", result.Applicable, tt.wantApplicable)
			}
			if tt.wantApplicable && result.MonthlySavings != tt.wantSavings {
				t.Errorf("MonthlySavings = %v, want %v", result.MonthlySavings, tt.wantSavings)
			}
		})
	}
}

func TestSpotSavingsUsesEligibleWorkloads(t *testing.T) {
	// SpotConversion must equal report.SpotSavings, NOT fleet-level node cost × discount
	report := &analyzer.CostReport{
		SpotSavings: 36.43,
		Nodes: []analyzer.NodeCost{
			{Name: "node-1", IsSpot: false, MonthlyPrice: 100},
			{Name: "node-2", IsSpot: false, MonthlyPrice: 100},
		},
	}
	result := calculateSpotSavings(report)

	if result.MonthlySavings != 36.43 {
		t.Errorf("SpotConversion = %.2f, want 36.43 (eligible workloads only, not %.2f fleet-level)", result.MonthlySavings, 200*0.79)
	}
}

func TestCalculateConsolidationSavings(t *testing.T) {
	tests := []struct {
		name           string
		nodes          []analyzer.NodeCost
		wantApplicable bool
		wantSavings    float64
	}{
		{
			name: "high idle cluster - should consolidate",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, IdlePercent: f64(0.40)}, // 60% used
				{Name: "node-2", MonthlyPrice: 70, IdlePercent: f64(0.70)},  // 30% used - most idle
				{Name: "node-3", MonthlyPrice: 100, IdlePercent: f64(0.45)}, // 55% used
			},
			wantApplicable: true,
			wantSavings:    70, // remove node-2
		},
		{
			name: "low idle cluster - should NOT consolidate",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, IdlePercent: f64(0.25)}, // 75% used
				{Name: "node-2", MonthlyPrice: 100, IdlePercent: f64(0.20)}, // 80% used
			},
			wantApplicable: false,
		},
		{
			name: "single node - cannot consolidate",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, IdlePercent: f64(0.80)}, // 20% used
			},
			wantApplicable: false,
		},
		{
			name: "most idle node below 50% - should NOT consolidate",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, IdlePercent: f64(0.45)}, // 55% used
				{Name: "node-2", MonthlyPrice: 100, IdlePercent: f64(0.40)}, // 60% used
			},
			wantApplicable: false,
		},
		{
			name: "remaining nodes cannot absorb workload - should NOT consolidate",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, IdlePercent: f64(0.55)}, // 45% used - most idle
				{Name: "node-2", MonthlyPrice: 100, IdlePercent: f64(0.35)}, // 65% used
			},
			// Remove node-1: node-2 would become 65% + 45% = 110% → overloaded
			wantApplicable: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &analyzer.CostReport{Nodes: tt.nodes, TotalIdleCost: f64(0)}
			result := calculateConsolidationSavings(report)

			if result.Applicable != tt.wantApplicable {
				t.Errorf("Applicable = %v, want %v", result.Applicable, tt.wantApplicable)
			}
			if tt.wantApplicable && result.MonthlySavings != tt.wantSavings {
				t.Errorf("MonthlySavings = %v, want %v", result.MonthlySavings, tt.wantSavings)
			}
		})
	}
}

func TestCalculateRightSizingSavings(t *testing.T) {
	tests := []struct {
		name           string
		nodes          []analyzer.NodeCost
		wantApplicable bool
		wantSavings    float64
		wantNodes      int
	}{
		{
			name: "low CPU and memory - should right-size",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, CPURequested: f64(0.20), MemRequested: f64(0.25)},
				{Name: "node-2", MonthlyPrice: 100, CPURequested: f64(0.30), MemRequested: f64(0.30)},
			},
			wantApplicable: true,
			wantSavings:    100, // (100+100) * 0.50
			wantNodes:      2,
		},
		{
			name: "high memory - should NOT right-size",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, CPURequested: f64(0.20), MemRequested: f64(0.65)},
				{Name: "node-2", MonthlyPrice: 100, CPURequested: f64(0.30), MemRequested: f64(0.75)},
			},
			wantApplicable: false,
			wantNodes:      0,
		},
		{
			name: "low memory but high CPU - should NOT right-size",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, CPURequested: f64(0.85), MemRequested: f64(0.25)},
			},
			wantApplicable: false,
			wantNodes:      0,
		},
		{
			name: "mixed nodes - only low-util node right-sized",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, CPURequested: f64(0.20), MemRequested: f64(0.25)},
				{Name: "node-2", MonthlyPrice: 100, CPURequested: f64(0.70), MemRequested: f64(0.70)},
			},
			wantApplicable: true,
			wantSavings:    50, // only node-1: 100 * 0.50
			wantNodes:      1,
		},
		{
			name: "exactly at threshold (40%) - should NOT right-size",
			nodes: []analyzer.NodeCost{
				{Name: "node-1", MonthlyPrice: 100, CPURequested: f64(0.40), MemRequested: f64(0.40)},
			},
			wantApplicable: false,
			wantNodes:      0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &analyzer.CostReport{Nodes: tt.nodes, MetricsSource: "requests", TotalIdleCost: f64(0)}
			result := calculateRightSizingSavings(report)

			if result.Applicable != tt.wantApplicable {
				t.Errorf("Applicable = %v, want %v", result.Applicable, tt.wantApplicable)
			}
			if tt.wantApplicable && result.MonthlySavings != tt.wantSavings {
				t.Errorf("MonthlySavings = %v, want %v", result.MonthlySavings, tt.wantSavings)
			}
			if len(result.AffectedNodes) != tt.wantNodes {
				t.Errorf("AffectedNodes count = %v, want %v", len(result.AffectedNodes), tt.wantNodes)
			}
		})
	}
}

func TestPodRightSizingP95Availability(t *testing.T) {
	tests := []struct {
		name           string
		pods           []analyzer.PodEfficiency
		wantApplicable bool
		wantSavings    float64
	}{
		{
			name: "both CPU and MEM P95 available",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Usage: 0.2, CPUP95Available: true,
				MemoryP95Usage: 200 << 20, MemP95Available: true,
			}},
			wantApplicable: true,
		},
		{
			name: "CPU P95 available, MEM P95 unavailable — CPU only",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Usage: 0.2, CPUP95Available: true,
				MemP95Available: false,
			}},
			wantApplicable: true,
		},
		{
			name: "CPU P95 unavailable, MEM P95 available — MEM only",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Available: false,
				MemoryP95Usage:  200 << 20, MemP95Available: true,
			}},
			wantApplicable: true,
		},
		{
			name: "neither P95 available — no recommendation",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Available: false, MemP95Available: false,
			}},
			wantApplicable: false,
		},
		{
			name: "CPU P95 available but zero, avg > 0 — no CPU recommendation",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Usage: 0, CPUP95Available: true,
				MemP95Available: false,
			}},
			wantApplicable: false, // CPU P95=0 suppresses, MEM unavailable
		},
		{
			name: "MEM P95 available but zero, avg > 0 — no MEM recommendation",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				CPUP95Available: false,
				MemoryP95Usage:  0, MemP95Available: true,
			}},
			wantApplicable: false,
		},
		{
			name: "pod missing from P95 map — no recommendation",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
				// both Available=false (pod absent from P95 query results)
			}},
			wantApplicable: false,
		},
		{
			name: "valid P95 — recommendation uses P95 * 1.5",
			pods: []analyzer.PodEfficiency{{
				CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
				MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.50, RAMCost: 10,
				CPUP95Usage: 0.2, CPUP95Available: true,
				MemP95Available: false,
			}},
			wantApplicable: true,
			wantSavings:    14, // CPUCost * (1 - 300/1000) = 20 * 0.70 = 14
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &analyzer.CostReport{
				MetricsSource: "prometheus",
				Period:        "7d",
				AllPods:       tt.pods,
			}
			result := calculatePodRightSizingSavings(report)
			if result.Applicable != tt.wantApplicable {
				t.Errorf("Applicable = %v, want %v (reason: %s)", result.Applicable, tt.wantApplicable, result.Reason)
			}
			if tt.wantSavings > 0 && result.MonthlySavings != tt.wantSavings {
				t.Errorf("MonthlySavings = %.2f, want %.2f", result.MonthlySavings, tt.wantSavings)
			}
		})
	}
}

func TestRightSizingNoperiodSuppression(t *testing.T) {
	// Instant metrics only — InefficientPods exist but no P95 available
	report := &analyzer.CostReport{
		MetricsSource: "prometheus",
		AllPods: []analyzer.PodEfficiency{{
			CPURequest: 1000, CPUUsage: 0.1, CPUEfficiency: 0.10, CPUCost: 20,
			MemRequest: 1 << 30, MemUsage: 100 << 20, MemEfficiency: 0.10, RAMCost: 10,
			// No P95 available — instant only
		}},
	}
	result := calculatePodRightSizingSavings(report)
	if result.Applicable {
		t.Errorf("should not produce rightsizing from instant metrics (no P95)")
	}
}

func TestRightSizingNodeFallbackUnchanged(t *testing.T) {
	report := &analyzer.CostReport{
		MetricsSource: "requests",
		TotalIdleCost: f64(0),
		Nodes: []analyzer.NodeCost{
			{Name: "node-1", CPURequested: f64(0.20), MemRequested: f64(0.20), MonthlyPrice: 100},
		},
	}
	result := calculateRightSizingSavings(report)
	if !result.Applicable {
		t.Error("node-level rightsizing should still work without Prometheus")
	}
	if result.MonthlySavings != 50 {
		t.Errorf("MonthlySavings = %.2f, want 50", result.MonthlySavings)
	}
}

func TestTotalSavings(t *testing.T) {
	savings := &PotentialSavings{
		SpotConversion:    &SavingsOpportunity{Applicable: true, MonthlySavings: 100},
		NodeConsolidation: &SavingsOpportunity{Applicable: true, MonthlySavings: 50},
		RightSizing:       &SavingsOpportunity{Applicable: false, MonthlySavings: 30}, // not applicable
	}

	total := savings.TotalSavings()
	if total != 100 {
		t.Errorf("TotalSavings = %v, want 100 (should return max of applicable strategies)", total)
	}
}

func TestApplicableSavings(t *testing.T) {
	savings := &PotentialSavings{}

	if savings.ApplicableSavings(nil) != 0 {
		t.Error("nil opportunity should return 0")
	}
	if savings.ApplicableSavings(&SavingsOpportunity{Applicable: false, MonthlySavings: 50}) != 0 {
		t.Error("non-applicable should return 0")
	}
	if savings.ApplicableSavings(&SavingsOpportunity{Applicable: true, MonthlySavings: 0}) != 0 {
		t.Error("zero savings should return 0")
	}
	if savings.ApplicableSavings(&SavingsOpportunity{Applicable: true, MonthlySavings: 42.5}) != 42.5 {
		t.Error("applicable with positive savings should return MonthlySavings")
	}
}

func TestIndividualSavingsFields(t *testing.T) {
	tests := []struct {
		name       string
		spot       *SavingsOpportunity
		consol     *SavingsOpportunity
		rightsiz   *SavingsOpportunity
		wantSpot   float64
		wantConsol float64
		wantRight  float64
		wantTotal  float64
	}{
		{
			name:       "all three applicable",
			spot:       &SavingsOpportunity{Applicable: true, MonthlySavings: 40},
			consol:     &SavingsOpportunity{Applicable: true, MonthlySavings: 30},
			rightsiz:   &SavingsOpportunity{Applicable: true, MonthlySavings: 170},
			wantSpot:   40,
			wantConsol: 30,
			wantRight:  170,
			wantTotal:  170,
		},
		{
			name:       "only spot applicable",
			spot:       &SavingsOpportunity{Applicable: true, MonthlySavings: 40},
			consol:     &SavingsOpportunity{Applicable: false},
			rightsiz:   &SavingsOpportunity{Applicable: false},
			wantSpot:   40,
			wantConsol: 0,
			wantRight:  0,
			wantTotal:  40,
		},
		{
			name:       "only rightsizing applicable",
			spot:       &SavingsOpportunity{Applicable: false},
			consol:     &SavingsOpportunity{Applicable: false},
			rightsiz:   &SavingsOpportunity{Applicable: true, MonthlySavings: 170},
			wantSpot:   0,
			wantConsol: 0,
			wantRight:  170,
			wantTotal:  170,
		},
		{
			name:       "only consolidation applicable",
			spot:       &SavingsOpportunity{Applicable: false},
			consol:     &SavingsOpportunity{Applicable: true, MonthlySavings: 30},
			rightsiz:   &SavingsOpportunity{Applicable: false},
			wantSpot:   0,
			wantConsol: 30,
			wantRight:  0,
			wantTotal:  30,
		},
		{
			name:       "none applicable",
			spot:       &SavingsOpportunity{Applicable: false},
			consol:     &SavingsOpportunity{Applicable: false},
			rightsiz:   &SavingsOpportunity{Applicable: false},
			wantSpot:   0,
			wantConsol: 0,
			wantRight:  0,
			wantTotal:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &PotentialSavings{
				SpotConversion:    tt.spot,
				NodeConsolidation: tt.consol,
				RightSizing:       tt.rightsiz,
			}
			if got := s.ApplicableSavings(s.SpotConversion); got != tt.wantSpot {
				t.Errorf("SpotSavings = %.2f, want %.2f", got, tt.wantSpot)
			}
			if got := s.ApplicableSavings(s.NodeConsolidation); got != tt.wantConsol {
				t.Errorf("ConsolidationSavings = %.2f, want %.2f", got, tt.wantConsol)
			}
			if got := s.ApplicableSavings(s.RightSizing); got != tt.wantRight {
				t.Errorf("RightSizingSavings = %.2f, want %.2f", got, tt.wantRight)
			}
			if got := s.TotalSavings(); got != tt.wantTotal {
				t.Errorf("TotalSavings = %.2f, want %.2f", got, tt.wantTotal)
			}
		})
	}
}

// Node idle and node utilization are withheld for a namespaced read, so the
// opportunities derived from them decline rather than report a distorted figure.
func TestNodeOpportunitiesDeclineWithoutNodeIdle(t *testing.T) {
	// A namespaced read leaves the report-level idle unset.
	report := &analyzer.CostReport{
		MonthlyCost: 200,
		Nodes: []analyzer.NodeCost{
			{Name: "node-1", MonthlyPrice: 100},
			{Name: "node-2", MonthlyPrice: 100},
		},
	}
	if report.TotalIdleCost != nil {
		t.Fatal("fixture must leave TotalIdleCost unset")
	}

	// The reason must say the figure is unavailable, not that the cluster is healthy.
	got := calculateConsolidationSavings(report)
	if got.Applicable || !strings.Contains(got.Reason, "unavailable") {
		t.Errorf("consolidation = %+v, want it declined as unavailable", got)
	}
	rs := calculateNodeRightSizingSavings(report)
	if rs.Applicable || !strings.Contains(rs.Reason, "unavailable") {
		t.Errorf("node right-sizing = %+v, want it declined as unavailable", rs)
	}
}

// Prometheus pod right-sizing reads pod requests and usage, so a namespaced
// read does not affect it.
func TestPodRightSizingSurvivesAWithheldNodeIdle(t *testing.T) {
	pod := analyzer.PodEfficiency{
		Name: "api-1", Namespace: "prod",
		CPURequest: 2000, CPUUsage: 0.3, CPUEfficiency: 0.15, CPUCost: 40,
		CPUP95Usage: 0.3, CPUP95Available: true,
		MemRequest: 4 << 30, MemUsage: 1 << 30, MemEfficiency: 0.25, RAMCost: 20,
		MemoryP95Usage: 1 << 30, MemP95Available: true,
	}
	report := &analyzer.CostReport{
		MetricsSource: "prometheus",
		MonthlyCost:   200,
		Nodes:         []analyzer.NodeCost{{Name: "node-1", MonthlyPrice: 100}},
		AllPods:       []analyzer.PodEfficiency{pod},
	}

	got := calculateRightSizingSavings(report)
	if !got.Applicable || got.MonthlySavings <= 0 {
		t.Errorf("right-sizing = %+v, want the pod-level opportunity to survive", got)
	}
}

// A node the analyzer could not price leaves its own figures unset on an
// otherwise cluster-wide report. The node heuristics must still run.
func TestNodeOpportunitiesSurviveAnUnpricedNode(t *testing.T) {
	report := &analyzer.CostReport{
		MonthlyCost:   1460,
		TotalIdleCost: f64(619.03),
		WasteAnalysis: &analyzer.WasteAnalysis{},
		Nodes: []analyzer.NodeCost{
			{Name: "ok1", MonthlyPrice: 730, IdlePercent: f64(0.70), CPURequested: f64(0.25), MemRequested: f64(0.25)},
			{Name: "ok2", MonthlyPrice: 730, IdlePercent: f64(0.05), CPURequested: f64(0.95), MemRequested: f64(0.95)},
			{Name: "unpriced", InstanceType: "m5.xlarge"},
		},
	}

	rs := calculateNodeRightSizingSavings(report)
	if !rs.Applicable || rs.MonthlySavings != 365 {
		t.Errorf("right-sizing = %+v, want the ok1 opportunity at 365", rs)
	}
	// Unknown utilization is not low utilization: the node must not be named.
	if slices.Contains(rs.AffectedNodes, "unpriced") {
		t.Errorf("AffectedNodes = %v, want the unpriced node excluded", rs.AffectedNodes)
	}
	if !slices.Contains(rs.AffectedNodes, "ok1") {
		t.Errorf("AffectedNodes = %v, want the measured low-utilization node kept", rs.AffectedNodes)
	}
	c := calculateConsolidationSavings(report)
	if strings.Contains(c.Reason, "unavailable") {
		t.Errorf("consolidation = %+v, want the ordinary verdict, not an availability refusal", c)
	}
}

// A priced node with no pods has a measured utilization of zero, which is a
// real right-sizing candidate. Unknown utilization is not the same figure.
func TestMeasuredZeroUtilizationStillQualifies(t *testing.T) {
	report := &analyzer.CostReport{
		MonthlyCost: 1460, TotalIdleCost: f64(1000),
		Nodes: []analyzer.NodeCost{
			{Name: "empty", MonthlyPrice: 730, IdlePercent: f64(1.0), CPURequested: f64(0), MemRequested: f64(0)},
			{Name: "unpriced", InstanceType: "m5.xlarge"},
		},
	}

	rs := calculateNodeRightSizingSavings(report)
	if !rs.Applicable || rs.MonthlySavings != 365 {
		t.Errorf("right-sizing = %+v, want the empty node priced at 365", rs)
	}
	if !slices.Contains(rs.AffectedNodes, "empty") {
		t.Errorf("AffectedNodes = %v, want the measured-zero node kept", rs.AffectedNodes)
	}
	if slices.Contains(rs.AffectedNodes, "unpriced") {
		t.Errorf("AffectedNodes = %v, want the unmeasured node excluded", rs.AffectedNodes)
	}
}

// Kubernetes cannot express a request finer than one millicore or one byte, so
// a recommendation is rounded up before it is priced.
func TestRecommendationsQuantiseToWholeUnits(t *testing.T) {
	tests := []struct {
		name     string
		cpuP95   float64
		memP95   int64
		cpuAvail bool
		memAvail bool
		wantCPU  float64
		wantMem  float64
	}{
		{"sub-millicore cpu rounds up", 0.0003432852119285, 0, true, false, 1, 0},
		{"exact millicore is not inflated", 0.2, 0, true, false, 300, 0},
		{"float noise does not cost a millicore", 0.1, 0, true, false, 150, 0},
		{"fractional millicore rounds up", 0.333, 0, true, false, 500, 0},
		{"odd memory byte count rounds up", 0, 1234567891, false, true, 0, 1851851837},
		{"even memory byte count is exact", 0, 1234567890, false, true, 0, 1851851835},
		{"zero cpu p95 yields nothing", 0, 0, true, false, 0, 0},
		{"missing metrics yield nothing", 0, 0, false, false, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := analyzer.PodEfficiency{
				Namespace: "prod", Name: "api-1",
				CPURequest: 2000, CPUUsage: 0.01, CPUEfficiency: 0.01, CPUCost: 40,
				MemRequest: 4 << 30, MemUsage: 1 << 20, MemEfficiency: 0.01, RAMCost: 20,
				CPUP95Usage: tt.cpuP95, CPUP95Available: tt.cpuAvail,
				MemoryP95Usage: tt.memP95, MemP95Available: tt.memAvail,
			}
			s := CalculateSavings(&analyzer.CostReport{
				MetricsSource: "prometheus",
				AllPods:       []analyzer.PodEfficiency{pod},
			}, DefaultSavingsConfig())
			if s.RightSizing == nil || len(s.RightSizing.Pods) == 0 {
				if tt.wantCPU != 0 || tt.wantMem != 0 {
					t.Fatalf("no recommendation, want cpu=%v mem=%v", tt.wantCPU, tt.wantMem)
				}
				return
			}
			got := s.RightSizing.Pods[0]
			if got.RecommendedCPUMillicores != tt.wantCPU {
				t.Errorf("cpu = %v, want %v", got.RecommendedCPUMillicores, tt.wantCPU)
			}
			if got.RecommendedMemBytes != tt.wantMem {
				t.Errorf("memory = %v, want %v", got.RecommendedMemBytes, tt.wantMem)
			}
			for _, v := range []float64{got.RecommendedCPUMillicores, got.RecommendedMemBytes} {
				if v != math.Trunc(v) {
					t.Errorf("%v is not a whole unit", v)
				}
			}
		})
	}
}

// Rounding up can reach the current request, which is no longer a reduction.
func TestRecommendationReachingTheRequestIsNotProposed(t *testing.T) {
	pod := analyzer.PodEfficiency{
		Namespace: "prod", Name: "api-1",
		CPURequest: 1, CPUUsage: 0.0004, CPUEfficiency: 0.4, CPUCost: 40,
		CPUP95Usage: 0.0004, CPUP95Available: true, // 0.6m, rounds up to the 1m request
	}
	s := CalculateSavings(&analyzer.CostReport{
		MetricsSource: "prometheus",
		AllPods:       []analyzer.PodEfficiency{pod},
	}, DefaultSavingsConfig())
	if s.RightSizing != nil && len(s.RightSizing.Pods) > 0 {
		t.Errorf("a recommendation equal to the request was proposed: %+v", s.RightSizing.Pods[0])
	}
}
