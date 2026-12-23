package slack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/advisor"
	"github.com/tanrikuluozlem/burn/internal/analyzer"
)

func text(m *Message) string {
	raw, _ := json.Marshal(m)
	return string(raw)
}

// Zero is the case that matters most: with no figure to hang the qualifier on,
// silence would read as no opportunity.
func TestZeroPartialSavingsIsStillMarkedPartial(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready", CostEstimated: true},
			{Name: "db", Kind: "StatefulSet", Status: "not-ready"},
		},
		SpotSavings:        0,
		SpotSavingsPartial: true,
	}
	got := text(FormatCostReport(report, false))
	if !strings.Contains(got, "Spot Readiness") {
		t.Fatalf("no spot section rendered: %s", got)
	}
	if !strings.Contains(got, "not counted") {
		t.Errorf("a zero partial aggregate rendered without saying so: %s", got)
	}
}

// A non-zero partial aggregate keeps its qualifier.
func TestNonZeroPartialSavingsIsMarkedPartial(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready", Discount: 0.65},
		},
		SpotSavings:        12.89,
		SpotSavingsPartial: true,
	}
	if got := text(FormatCostReport(report, false)); !strings.Contains(got, "partial") {
		t.Errorf("a partial aggregate rendered as established: %s", got)
	}
}

// An established aggregate reads as it did before.
func TestEstablishedSavingsCarryNoQualifier(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{
			{Name: "api", Kind: "Deployment", Status: "spot-ready", Discount: 0.65},
		},
		SpotSavings: 12.89,
	}
	got := text(FormatCostReport(report, false))
	if strings.Contains(got, "partial") || strings.Contains(got, "not counted") {
		t.Errorf("a complete aggregate was qualified: %s", got)
	}
}

// The AI report renders the same figure and had no qualifier.
func TestAIReportMarksPartialSavings(t *testing.T) {
	zero := text(FormatAIReport(&advisor.Report{SpotSavings: 0, SpotSavingsPartial: true}))
	if !strings.Contains(zero, "not counted") {
		t.Errorf("zero partial savings rendered without saying so: %s", zero)
	}
	some := text(FormatAIReport(&advisor.Report{SpotSavings: 12.89, SpotSavingsPartial: true}))
	if !strings.Contains(some, "partial") {
		t.Errorf("partial savings rendered as established: %s", some)
	}
	clean := text(FormatAIReport(&advisor.Report{SpotSavings: 12.89}))
	if strings.Contains(clean, "partial") || strings.Contains(clean, "not counted") {
		t.Errorf("a complete aggregate was qualified: %s", clean)
	}
}
