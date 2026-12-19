package state

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/billing"
)

func clusterScope() BaselineScope { return BaselineScope{Cluster: true} }

func syntheticReport() *billing.ReconciliationReport {
	return &billing.ReconciliationReport{
		PeriodStart:        at().Add(-7 * 24 * time.Hour),
		PeriodEnd:          at(),
		TotalEstimatedCost: 1000,
		TotalActualCost:    1254.5,
		DaysQueried:        7,
		CostBasis:          "amortized",
		DiscountNote:       "commitments amortized across the window",
	}
}

func TestBaselineFromACompleteReconciliation(t *testing.T) {
	rep := syntheticReport()
	b, err := BaselineFrom(rep, "aws", 24, clusterScope(), "430fbce33c76c50a", at())
	if err != nil {
		t.Fatalf("BaselineFrom: %v", err)
	}

	if b.Availability != AvailabilityObserved || !b.Complete() {
		t.Errorf("availability = %q", b.Availability)
	}
	if !b.Observed() || *b.ObservedCost != rep.TotalActualCost {
		t.Errorf("observed cost = %v, want %v", b.ObservedCost, rep.TotalActualCost)
	}
	if *b.EstimatedCost != rep.TotalEstimatedCost {
		t.Errorf("estimated cost = %v", *b.EstimatedCost)
	}
	// The pricing assumption travels with the figure.
	if b.CostBasis != "amortized" || b.DiscountNote == "" {
		t.Error("the cost basis or discount note was dropped")
	}
	if b.WindowStart != rep.PeriodStart.UTC() || b.WindowEnd != rep.PeriodEnd.UTC() {
		t.Error("the observation window was not carried over")
	}
	if b.DataDelayHours != 24 {
		t.Errorf("data delay = %d", b.DataDelayHours)
	}
	if b.EvidenceID != "430fbce33c76c50a" {
		t.Error("the baseline cannot be traced back to the evidence it came from")
	}
	if err := b.validate(); err != nil {
		t.Errorf("validate: %v", err)
	}
}

func TestBaselineMarksIncompleteBillingAsPartial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*billing.ReconciliationReport)
		says   string
	}{
		{"failed days", func(r *billing.ReconciliationReport) { r.DaysFailed = 2 }, "could not be queried"},
		{"no days", func(r *billing.ReconciliationReport) { r.DaysQueried = 0 }, "no days"},
		{"missing columns", func(r *billing.ReconciliationReport) {
			r.MissingCURColumns = []string{"line_item_usage_account_id"}
		}, "columns were absent"},
		{"unmatched nodes", func(r *billing.ReconciliationReport) { r.UnmatchedNodes = 3 }, "did not match"},
		{"unmatched billing lines", func(r *billing.ReconciliationReport) { r.UnmatchedCURItems = 5 }, "matched no node"},
	} {
		rep := syntheticReport()
		tc.mutate(rep)
		b, err := BaselineFrom(rep, "aws", 24, clusterScope(), "", at())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if b.Availability != AvailabilityPartial {
			t.Errorf("%s: availability = %q, want partial", tc.name, b.Availability)
		}
		if b.Complete() {
			t.Errorf("%s: an incomplete window reported itself complete", tc.name)
		}
		if !b.Observed() {
			t.Errorf("%s: partial data withheld the figures entirely", tc.name)
		}
		if !strings.Contains(b.Reason, tc.says) {
			t.Errorf("%s: reason = %q", tc.name, b.Reason)
		}
	}
}

func TestUnavailableBaselineIsNotZeroCost(t *testing.T) {
	b := UnavailableBaseline(at(), clusterScope(), "athena is not configured")

	if b.Observed() {
		t.Error("an unavailable baseline reported an observation")
	}
	if b.ObservedCost != nil {
		t.Errorf("observed cost = %v, want nil", *b.ObservedCost)
	}
	if b.Complete() {
		t.Error("an unavailable baseline reported itself complete")
	}
	if err := b.validate(); err != nil {
		t.Errorf("validate: %v", err)
	}

	// Zero cost, actually observed, is a different record entirely.
	rep := syntheticReport()
	rep.TotalActualCost = 0
	zero, err := BaselineFrom(rep, "aws", 0, clusterScope(), "", at())
	if err != nil {
		t.Fatal(err)
	}
	if !zero.Observed() || *zero.ObservedCost != 0 {
		t.Error("an observed zero was not recorded as an observation")
	}
	if zero.Availability == b.Availability {
		t.Error("observed zero and unavailable are indistinguishable")
	}

	// And the distinction survives serialization, which is where a float would
	// have collapsed them.
	raw, _ := json.Marshal(b)
	var doc map[string]json.RawMessage
	json.Unmarshal(raw, &doc)
	if string(doc["observed_cost"]) != "null" {
		t.Errorf("unavailable serialized observed_cost as %s", doc["observed_cost"])
	}
}

func TestBaselineValidationRejectsContradictions(t *testing.T) {
	cost := 10.0
	for _, tc := range []struct {
		name string
		b    *Baseline
	}{
		{"unavailable with a cost", &Baseline{
			Availability: AvailabilityUnavailable, ObservedCost: &cost, Scope: clusterScope()}},
		{"observed without a cost", &Baseline{
			Availability: AvailabilityObserved, Scope: clusterScope()}},
		{"unknown availability", &Baseline{
			Availability: "guessed", Scope: clusterScope()}},
		{"no scope", &Baseline{
			Availability: AvailabilityUnavailable}},
		{"window ends before it starts", &Baseline{
			Availability: AvailabilityObserved, ObservedCost: &cost, Scope: clusterScope(),
			WindowStart: at(), WindowEnd: at().Add(-time.Hour)}},
	} {
		if err := tc.b.validate(); err == nil {
			t.Errorf("%s was accepted", tc.name)
		}
	}
	if _, err := BaselineFrom(nil, "aws", 0, clusterScope(), "", at()); err == nil {
		t.Error("a baseline was built without a report")
	}
}

func TestBaselineRecordsItsScope(t *testing.T) {
	scope := BaselineScope{Namespace: "prod", Kind: "Deployment", Workload: "api"}
	b, err := BaselineFrom(syntheticReport(), "aws", 24, scope, "", at())
	if err != nil {
		t.Fatal(err)
	}
	if b.Scope.Cluster {
		t.Error("a namespace-scoped baseline claimed cluster scope")
	}
	if b.Scope.Workload != "api" || b.Scope.Kind != "Deployment" {
		t.Errorf("scope = %+v", b.Scope)
	}
}

func TestBaselineCarriesNoRealizedSaving(t *testing.T) {
	names := map[string]bool{}
	tp := reflect.TypeOf(Baseline{})
	for i := 0; i < tp.NumField(); i++ {
		names[strings.ToLower(tp.Field(i).Name)] = true
	}
	for _, forbidden := range []string{"realized", "realizedsaving", "savings", "verified"} {
		if names[forbidden] {
			t.Errorf("Baseline carries a %q field; a pre-change record cannot hold one", forbidden)
		}
	}
}

func TestBaselinePersistsWithTheRun(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	b, err := BaselineFrom(syntheticReport(), "aws", 24, clusterScope(), "430fbce33c76c50a", at())
	if err != nil {
		t.Fatal(err)
	}
	r.Baseline = b
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	got, err := s.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Baseline.Observed() || *got.Baseline.ObservedCost != 1254.5 {
		t.Errorf("baseline did not survive: %+v", got.Baseline)
	}

	unavailable := newSyntheticRun(t)
	unavailable.Plan.ID = "run-2" // a different plan, so a different run id
	unavailable.ID, _ = unavailable.Plan.Hash()
	unavailable.PlanHash = unavailable.ID
	unavailable.Baseline = UnavailableBaseline(at(), clusterScope(), "athena is not configured")
	if err := s.Create(unavailable); err != nil {
		t.Fatal(err)
	}
	back, err := s.Load(unavailable.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Baseline.Observed() {
		t.Error("an unavailable baseline came back as observed")
	}
	if back.Baseline.Reason == "" {
		t.Error("the reason no billing was read was lost")
	}
}

func TestRunPersistsNoArbitraryMetadata(t *testing.T) {
	names := map[string]bool{}
	tp := reflect.TypeOf(Run{})
	for i := 0; i < tp.NumField(); i++ {
		names[strings.ToLower(tp.Field(i).Name)] = true
	}
	for _, forbidden := range []string{"annotations", "labels", "workloadinfo", "containers", "env"} {
		if names[forbidden] {
			t.Errorf("Run carries a %q field; arbitrary metadata must not reach durable state", forbidden)
		}
	}

	// An allowlist rather than a count, so a new field has to be named here to
	// pass and nothing author-supplied can be added quietly.
	allowed := map[string]bool{
		"Name": true, "CPURequest": true, "CPULimit": true,
		"MemoryRequest": true, "MemoryLimit": true,
		// Which of those requests the container actually set: booleans about
		// figures already present, carrying no text from the workload.
		"Presence": true,
	}
	cs := reflect.TypeOf(ContainerState{})
	for i := 0; i < cs.NumField(); i++ {
		if name := cs.Field(i).Name; !allowed[name] {
			t.Errorf("ContainerState gained %q; it carries a name, four figures and their presence", name)
		}
	}
	if cs.NumField() != len(allowed) {
		t.Errorf("ContainerState carries %d fields, want the %d allowlisted", cs.NumField(), len(allowed))
	}

	// Ownership is recorded as plain controller and application text, never as
	// the marker maps it was read from.
	or := reflect.TypeOf(OwnershipRef{})
	for i := 0; i < or.NumField(); i++ {
		switch or.Field(i).Name {
		case "Controller", "Application", "Conflicted":
		default:
			t.Errorf("OwnershipRef gained %q", or.Field(i).Name)
		}
	}

	// And nothing resembling an annotation survives a serialized run.
	s := newStore(t)
	r := newSyntheticRun(t)
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"annotation", "label", "AKIA", "env"} {
		if strings.Contains(strings.ToLower(string(raw)), leak) {
			t.Errorf("a serialized run contains %q", leak)
		}
	}
}
