package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/analyzer"
)

// The recorded evidence is all the model ever sees, so the qualifier has to be
// in it. Driven through the production construction, where it was dropped.
func TestSpotEvidenceCarriesThePartialQualifier(t *testing.T) {
	report := &analyzer.CostReport{
		SpotReadiness: []analyzer.SpotReadiness{{
			Name: "api", Namespace: "prod", Kind: "Deployment",
			Status: "spot-ready", MonthlyCost: 18.78, CostEstimated: true,
		}},
		SpotSavings:        0,
		SpotSavingsPartial: true,
	}

	evidence, err := spotEvidence(report)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 1 {
		t.Fatalf("recorded %d evidence records, want 1", len(evidence))
	}
	e := evidence[0]
	if !strings.Contains(string(e.Data), `"spot_savings_partial":true`) {
		t.Fatalf("the qualifier is absent from the recorded evidence: %s", e.Data)
	}

	var doc map[string]any
	if err := json.Unmarshal(e.Data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["spot_savings_partial"] != true {
		t.Errorf("spot_savings_partial = %v", doc["spot_savings_partial"])
	}
	// An established aggregate must not carry the qualifier at all.
	clean, err := spotEvidence(&analyzer.CostReport{SpotSavings: 12.89})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(clean[0].Data), "spot_savings_partial") {
		t.Errorf("a complete aggregate was marked partial: %s", clean[0].Data)
	}
}
