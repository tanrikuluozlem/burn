package advisor

import (
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/analyzer"
)

// The analyzer has already excluded costs it could not establish. The advisor
// must take that figure as given: the workloads still carry the excluded amounts.
func TestAdvisorCannotReintroduceExcludedCosts(t *testing.T) {
	// Every workload is spot-ready and priced, but none was established.
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready",
				MonthlyCost: 18.78, Discount: 0.65, CostEstimated: true},
			{Name: "tiny", Kind: "Deployment", Status: "spot-ready",
				MonthlyCost: 18.78, Discount: 0.65, CostEstimated: true},
		},
		SpotSavings:        0,
		SpotSavingsPartial: true,
	}

	savings := CalculateSavings(report, SavingsConfig{})
	if got := savings.ApplicableSavings(savings.SpotConversion); got != 0 {
		t.Errorf("advisor spot savings = $%.2f, want 0: the excluded costs came back", got)
	}
	if savings.SpotConversion.Applicable {
		t.Error("an aggregate of nothing was reported as an applicable opportunity")
	}
	// The old reason claimed there were no spot-ready workloads at all.
	if strings.Contains(savings.SpotConversion.Reason, "No spot-ready workloads") {
		t.Errorf("reason misstates why there is no figure: %q", savings.SpotConversion.Reason)
	}
	if savings.TotalSavings() != 0 {
		t.Errorf("total savings = $%.2f, want 0", savings.TotalSavings())
	}
}

// A non-zero partial aggregate passes through unchanged and says it is partial.
func TestAdvisorPassesAPartialAggregateThrough(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready",
				MonthlyCost: 100, Discount: 0.65, CostEstimated: true},
		},
		SpotSavings:        1.03,
		SpotSavingsPartial: true,
	}
	savings := CalculateSavings(report, SavingsConfig{})
	if got := savings.ApplicableSavings(savings.SpotConversion); got != 1.03 {
		t.Errorf("advisor spot savings = $%.2f, want the analyzer's 1.03", got)
	}
	if !strings.Contains(savings.SpotConversion.Reason, "partial") {
		t.Errorf("a partial figure is not described as partial: %q", savings.SpotConversion.Reason)
	}
}

// An established aggregate reads exactly as it did before.
func TestAdvisorLeavesEstablishedSavingsAlone(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready", MonthlyCost: 100, Discount: 0.65},
		},
		SpotSavings: 65,
	}
	savings := CalculateSavings(report, SavingsConfig{})
	if got := savings.ApplicableSavings(savings.SpotConversion); got != 65 {
		t.Errorf("advisor spot savings = $%.2f, want 65", got)
	}
	if strings.Contains(savings.SpotConversion.Reason, "partial") {
		t.Errorf("a complete figure was described as partial: %q", savings.SpotConversion.Reason)
	}
}
