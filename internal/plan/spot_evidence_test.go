package plan

import (
	"strings"
	"testing"
)

// The spot tool reports a cluster-wide view, where a workload's monthly_cost
// may be an estimate. A plan's numbers must come from the workload evidence,
// so citing it is refused whether or not it is marked estimated.
func TestSpotCostCannotBackAPlansSavings(t *testing.T) {
	const spotDoc = `{"potential_savings_monthly":24.41,"spot_savings_partial":true,` +
		`"workloads":[{"name":"api","namespace":"prod","kind":"Deployment",` +
		`"status":"spot-ready","monthly_cost":18.78,"cost_estimated":true}]}`

	spot := record("spot", spotDoc)
	p, ledger := validPlan()
	p.ExpectedSavings = &Value{Amount: 18.78, Source: at(spot, "workloads.0.monthly_cost")}
	ledger = append(ledger, spot)

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("a plan's savings were accepted from spot evidence")
	}
	// The path itself contains "workloads", so match the guard's own words.
	if !strings.Contains(err.Error(), "cluster-wide record") {
		t.Errorf("refused for some other reason than the evidence it cites: %v", err)
	}
}

// The control is the evidence a number comes from, not a flag on the number.
func TestEstablishedSpotCostIsAlsoRefused(t *testing.T) {
	const spotDoc = `{"potential_savings_monthly":1.03,` +
		`"workloads":[{"name":"api","namespace":"prod","kind":"Deployment",` +
		`"status":"spot-ready","monthly_cost":0.79}]}`

	spot := record("spot", spotDoc)
	p, ledger := validPlan()
	p.Current.CPUMillicores = &Value{Amount: 0.79, Source: at(spot, "workloads.0.monthly_cost")}
	ledger = append(ledger, spot)

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("a plan figure was accepted from spot evidence")
	}
	if !strings.Contains(err.Error(), "cluster-wide record") {
		t.Errorf("refused for some other reason than the evidence it cites: %v", err)
	}
}
