package plan

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func record(tool, data string) Evidence {
	return Evidence{
		ID:   EvidenceID(tool, []byte(data)),
		Tool: tool,
		Data: json.RawMessage(data),
	}
}

// Five shapes: fully measured, not measured, savings withheld, separate
// resource components, and a negative cpu component.
const workloadsDoc = `{"version":3,` +
	`"not_collected":["hpa","rollout_strategy"],` +
	`"workloads":[` +
	`{"kind":"Deployment","namespace":"prod","name":"api",` +
	`"current_cpu_millicores":2000,"current_mem_bytes":4294967296,` +
	`"candidate_cpu_millicores":450,"candidate_mem_bytes":2147483648,` +
	`"candidate_cpu_savings_monthly":100,"candidate_mem_savings_monthly":27.4,` +
	`"candidate_allocation_savings_monthly":127.4},` +
	`{"kind":"StatefulSet","namespace":"db","name":"pg",` +
	`"current_cpu_millicores":null,"current_mem_bytes":null,` +
	`"candidate_cpu_millicores":null,"candidate_mem_bytes":null,` +
	`"candidate_cpu_savings_monthly":null,"candidate_mem_savings_monthly":null,` +
	`"candidate_allocation_savings_monthly":null,` +
	`"blockers":["no pod-level recommendation"]},` +
	`{"kind":"Deployment","namespace":"prod","name":"web",` +
	`"current_cpu_millicores":1000,"current_mem_bytes":1073741824,` +
	`"candidate_cpu_millicores":300,"candidate_mem_bytes":null,` +
	`"candidate_cpu_savings_monthly":null,"candidate_mem_savings_monthly":null,` +
	`"candidate_allocation_savings_monthly":null,` +
	`"blockers":["cpu candidate savings withheld: not every scheduled pod was analyzed"]},` +
	`{"kind":"Deployment","namespace":"prod","name":"measured",` +
	`"current_cpu_millicores":2000,"current_mem_bytes":4294967296,` +
	`"candidate_cpu_millicores":450,"candidate_mem_bytes":1610612736,` +
	`"candidate_cpu_savings_monthly":31,"candidate_mem_savings_monthly":12.5,` +
	`"candidate_allocation_savings_monthly":43.5},` +
	`{"kind":"Deployment","namespace":"prod","name":"mixed",` +
	`"current_requests_uniform":false,` +
	`"current_cpu_millicores":null,"current_mem_bytes":null,` +
	`"candidate_cpu_millicores":4500,"candidate_mem_bytes":1610612736,` +
	`"candidate_cpu_savings_monthly":-16,"candidate_mem_savings_monthly":25,` +
	`"candidate_allocation_savings_monthly":9,` +
	`"blockers":["pods do not share the same requests",` +
	`"cpu candidate is above the current request of 1 of 2 analyzed pods"]}]}`

func at(e Evidence, path string) EvidenceRef {
	return EvidenceRef{EvidenceID: e.ID, Path: path}
}

// Tests mutate one field of this at a time.
func validPlan() (*Plan, []Evidence) {
	workloads := record(WorkloadsTool, workloadsDoc)
	ledger := []Evidence{workloads}

	p := &Plan{
		SchemaVersion: SchemaVersion,
		ID:            "run-1",
		CreatedAt:     time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC),
		Goal:          "reduce cost without reliability risk",
		Readiness:     ReadinessInvestigation,
		Target:        Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current: Resources{
			CPUMillicores: &Value{Amount: 2000, Source: at(workloads, "workloads.0.current_cpu_millicores")},
			MemoryBytes:   &Value{Amount: 4294967296, Source: at(workloads, "workloads.0.current_mem_bytes")},
		},
		Proposed: Resources{
			CPUMillicores: &Value{Amount: 450, Source: at(workloads, "workloads.0.candidate_cpu_millicores")},
			MemoryBytes:   &Value{Amount: 2147483648, Source: at(workloads, "workloads.0.candidate_mem_bytes")},
		},
		ExpectedSavings: &Value{Amount: 127.4,
			Source: at(workloads, "workloads.0.candidate_allocation_savings_monthly")},
		Confidence:               "medium",
		UnsupportedPrerequisites: []string{"hpa", "rollout_strategy"},
	}
	return p, ledger
}

func TestValidateAcceptsTraceablePlan(t *testing.T) {
	p, ledger := validPlan()
	if err := Validate(p, ledger); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestValidateRejectsFabricatedSavings(t *testing.T) {
	p, ledger := validPlan()
	p.ExpectedSavings.Amount = 9999

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a savings figure absent from evidence to be rejected")
	}
	if !strings.Contains(err.Error(), "expected_savings") {
		t.Errorf("error should name the failing field, got %v", err)
	}
}

func TestValidateRejectsFabricatedCurrentSpec(t *testing.T) {
	p, ledger := validPlan()
	p.Current.CPUMillicores.Amount = 8000

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected an invented current request to be rejected")
	}
}

func TestValidateRejectsUnknownEvidence(t *testing.T) {
	p, ledger := validPlan()
	p.Proposed.CPUMillicores.Source.EvidenceID = "ev-missing"

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a reference to absent evidence to be rejected")
	}
	if !strings.Contains(err.Error(), "ev-missing") {
		t.Errorf("error should name the missing evidence, got %v", err)
	}
}

func TestValidateRejectsUncitedValue(t *testing.T) {
	p, ledger := validPlan()
	p.Proposed.MemoryBytes.Source = EvidenceRef{}

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected a number with no evidence to be rejected")
	}
}

func TestValidateRejectsClusterSavingsForWorkloadTarget(t *testing.T) {
	p, ledger := validPlan()
	cluster := record(SavingsTool, `{"total":900.0,"right_sizing":127.4}`)
	ledger = append(ledger, cluster)
	p.ExpectedSavings.Source = at(cluster, "right_sizing")

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected cluster-wide savings to be refused for a workload target")
	}
	if !strings.Contains(err.Error(), WorkloadsTool) {
		t.Errorf("error should name the required producer, got %v", err)
	}
}

func TestValidateRejectsMismatchedWorkloadIdentity(t *testing.T) {
	p, ledger := validPlan()
	p.Target = Target{Kind: "StatefulSet", Namespace: "db", Name: "pg"}

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected evidence about another workload to be rejected")
	}
	if !strings.Contains(err.Error(), "pg") {
		t.Errorf("error should name the cited workload, got %v", err)
	}
}

func TestValidateRejectsCitationsSplitAcrossWorkloads(t *testing.T) {
	p, ledger := validPlan()
	workloads := ledger[0]
	p.Current.CPUMillicores = &Value{Amount: 2000, Source: at(workloads, "workloads.1.current_cpu_millicores")}

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected a plan drawing from two workloads to be rejected")
	}
}

func TestValidateRejectsValueFromTheWrongField(t *testing.T) {
	p, ledger := validPlan()
	p.Proposed.CPUMillicores.Source.Path = "workloads.0.current_cpu_millicores"
	p.Proposed.CPUMillicores.Amount = 2000

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a proposal citing the current request to be rejected")
	}
	if !strings.Contains(err.Error(), "candidate_cpu_millicores") {
		t.Errorf("error should name the required field, got %v", err)
	}
}

func TestValidateRejectsUnsupportedEvidenceVersion(t *testing.T) {
	older := strings.Replace(workloadsDoc, `"version":3`, `"version":2`, 1)
	workloads := record(WorkloadsTool, older)

	p, _ := validPlan()
	for _, v := range []*Value{p.Current.CPUMillicores, p.Current.MemoryBytes,
		p.Proposed.CPUMillicores, p.Proposed.MemoryBytes, p.ExpectedSavings} {
		v.Source.EvidenceID = workloads.ID
	}

	err := Validate(p, []Evidence{workloads})
	if err == nil {
		t.Fatal("expected evidence from another schema version to be refused")
	}
	if !strings.Contains(err.Error(), "version") {
		t.Errorf("error should report the version mismatch, got %v", err)
	}
}

func TestValidateRejectsWorkloadIndexOutOfRange(t *testing.T) {
	p, ledger := validPlan()
	for _, v := range []*Value{p.Current.CPUMillicores, p.Current.MemoryBytes,
		p.Proposed.CPUMillicores, p.Proposed.MemoryBytes, p.ExpectedSavings} {
		v.Source.Path = strings.Replace(v.Source.Path, "workloads.0.", "workloads.9.", 1)
	}

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected an index past the recorded workloads to be rejected")
	}
}

func TestValidateRejectsDroppedBlockers(t *testing.T) {
	p, ledger := blockedPlan()
	p.Blockers = nil

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a plan omitting the cited workload's blockers to be rejected")
	}
	if !strings.Contains(err.Error(), "blockers") {
		t.Errorf("error should name the field, got %v", err)
	}
}

func TestValidateAcceptsBlockedWorkloadWithItsBlockers(t *testing.T) {
	p, ledger := blockedPlan()

	if err := Validate(p, ledger); err != nil {
		t.Fatalf("a blocked workload should still be investigable: %v", err)
	}
}

// blockedPlan cites the workload whose savings were withheld.
func blockedPlan() (*Plan, []Evidence) {
	workloads := record(WorkloadsTool, workloadsDoc)

	p := &Plan{
		SchemaVersion: SchemaVersion,
		ID:            "run-3",
		CreatedAt:     time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC),
		Goal:          "find out why web cannot be priced",
		Readiness:     ReadinessInvestigation,
		Target:        Target{Kind: "Deployment", Namespace: "prod", Name: "web"},
		Current: Resources{
			CPUMillicores: &Value{Amount: 1000, Source: at(workloads, "workloads.2.current_cpu_millicores")},
		},
		Proposed: Resources{
			CPUMillicores: &Value{Amount: 300, Source: at(workloads, "workloads.2.candidate_cpu_millicores")},
		},
		Confidence:               "low",
		Blockers:                 []string{"cpu candidate savings withheld: not every scheduled pod was analyzed"},
		UnsupportedPrerequisites: []string{"hpa", "rollout_strategy"},
	}
	return p, []Evidence{workloads}
}

func TestValidateRejectsAlteredBlockers(t *testing.T) {
	p, ledger := validPlan()
	p.Blockers = []string{"none that matter"}

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected invented blockers to be rejected")
	}
	if !strings.Contains(err.Error(), "blockers") {
		t.Errorf("error should name the field, got %v", err)
	}
}

func TestValidateRejectsAlteredPrerequisites(t *testing.T) {
	p, ledger := validPlan()
	p.UnsupportedPrerequisites = []string{"hpa"}

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected a shortened prerequisite list to be rejected")
	}
}

// evidenceNotCollected reads the prerequisite sequence a plan has to reproduce
// straight from the ledger, so no test has to restate it and none can drift
// from the fixture.
func evidenceNotCollected(t *testing.T, ledger []Evidence) []string {
	t.Helper()
	for _, e := range ledger {
		if e.Tool != WorkloadsTool {
			continue
		}
		var doc workloadDoc
		if err := json.Unmarshal(e.Data, &doc); err != nil {
			t.Fatalf("decode workload evidence: %v", err)
		}
		return doc.NotCollected
	}
	t.Fatal("ledger holds no workload evidence")
	return nil
}

func TestValidatePrerequisitesMustCopyTheEvidenceExactly(t *testing.T) {
	_, fixture := validPlan()
	correct := evidenceNotCollected(t, fixture)
	if len(correct) < 2 {
		t.Fatalf("fixture lists %d prerequisites, need at least 2 to test ordering", len(correct))
	}

	reversed := make([]string, len(correct))
	for i, v := range correct {
		reversed[len(correct)-1-i] = v
	}
	substituted := append([]string(nil), correct...)
	substituted[0] += "-substituted"

	for _, tc := range []struct {
		name   string
		set    []string
		accept bool
	}{
		{"exact ordered copy", correct, true},
		{"omitted", nil, false},
		{"explicitly empty", []string{}, false},
		{"one entry dropped", correct[:len(correct)-1], false},
		{"an extra entry", append(append([]string(nil), correct...), "an-uncollected-input"), false},
		{"an entry duplicated", append(append([]string(nil), correct...), correct[0]), false},
		{"same entries, reversed", reversed, false},
		{"one entry substituted", substituted, false},
		{"entirely invented", []string{"nothing-was-missed"}, false},
	} {
		p, ledger := validPlan()
		p.UnsupportedPrerequisites = tc.set

		err := Validate(p, ledger)
		switch {
		case tc.accept && err != nil:
			t.Errorf("%s: expected acceptance, got %v", tc.name, err)
		case !tc.accept && err == nil:
			t.Errorf("%s: expected rejection, the plan was accepted", tc.name)
		case !tc.accept && !strings.Contains(err.Error(), "unsupported_prerequisites"):
			t.Errorf("%s: error should name the field, got %v", tc.name, err)
		}
	}
}

func TestValidateRejectsExecutionReadiness(t *testing.T) {
	for _, readiness := range []string{"execution_eligible", "approved", ""} {
		p, ledger := validPlan()
		p.Readiness = readiness

		err := Validate(p, ledger)
		if err == nil {
			t.Fatalf("readiness %q: expected rejection", readiness)
		}
		if !strings.Contains(err.Error(), ReadinessInvestigation) {
			t.Errorf("readiness %q: error should name the only supported value, got %v", readiness, err)
		}
	}
}

func TestValidateAcceptsInvestigationWithoutSavings(t *testing.T) {
	workloads := record(WorkloadsTool, workloadsDoc)

	p := &Plan{
		SchemaVersion:            SchemaVersion,
		ID:                       "run-2",
		CreatedAt:                time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC),
		Goal:                     "find out why pg cannot be sized",
		Readiness:                ReadinessInvestigation,
		Target:                   Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:                  Resources{CPUMillicores: &Value{Amount: 2000, Source: at(workloads, "workloads.0.current_cpu_millicores")}},
		Confidence:               "low",
		UnsupportedPrerequisites: []string{"hpa", "rollout_strategy"},
	}

	if err := Validate(p, []Evidence{workloads}); err != nil {
		t.Fatalf("an investigation with no savings should be valid: %v", err)
	}
}

func TestValidateRejectsPlanWithNoCitations(t *testing.T) {
	p, ledger := validPlan()
	p.Current = Resources{}
	p.Proposed = Resources{}
	p.ExpectedSavings = nil

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected a plan anchored to nothing to be rejected")
	}
}

func TestValidateRejectsNullEvidenceValue(t *testing.T) {
	p, ledger := validPlan()
	p.Target = Target{Kind: "StatefulSet", Namespace: "db", Name: "pg"}
	p.Blockers = []string{"no pod-level recommendation"}
	p.Current = Resources{}
	p.Proposed = Resources{
		CPUMillicores: &Value{Amount: 0, Source: at(ledger[0], "workloads.1.candidate_cpu_millicores")},
	}
	p.ExpectedSavings = nil

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a null evidence value to be rejected")
	}
	if !strings.Contains(err.Error(), "null") {
		t.Errorf("error should say the evidence holds nothing there, got %v", err)
	}
}

func TestValidateRejectsNonFiniteAmount(t *testing.T) {
	for _, amount := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		p, ledger := validPlan()
		p.ExpectedSavings.Amount = amount

		err := Validate(p, ledger)
		if err == nil {
			t.Errorf("amount %v: expected rejection", amount)
			continue
		}
		if !strings.Contains(err.Error(), "finite") {
			t.Errorf("amount %v: error should name the finite-value rule, got %v", amount, err)
		}
	}
}

func TestValidateToleratesFloatingPointNoise(t *testing.T) {
	p, ledger := validPlan()
	p.ExpectedSavings.Amount = 127.4 + 1e-12

	if err := Validate(p, ledger); err != nil {
		t.Fatalf("a difference below the tolerance should be accepted: %v", err)
	}

	p.ExpectedSavings.Amount = 127.5
	if err := Validate(p, ledger); err == nil {
		t.Fatal("a difference above the tolerance should be rejected")
	}
}

func TestValidateRejectsUnknownSchemaVersion(t *testing.T) {
	p, ledger := validPlan()
	p.SchemaVersion = SchemaVersion + 1

	if err := Validate(p, ledger); err == nil {
		t.Fatal("expected an unknown schema version to be refused, not migrated")
	}
}

func TestValidateRequiresTargetAndConfidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Plan)
	}{
		{"missing id", func(p *Plan) { p.ID = "" }},
		{"missing goal", func(p *Plan) { p.Goal = "" }},
		{"missing target name", func(p *Plan) { p.Target.Name = "" }},
		{"invalid confidence", func(p *Plan) { p.Confidence = "very high" }},
	}

	for _, tt := range tests {
		p, ledger := validPlan()
		tt.mutate(p)
		if err := Validate(p, ledger); err == nil {
			t.Errorf("%s: expected rejection", tt.name)
		}
	}
}

func TestEvidenceIDSeparatesToolFromData(t *testing.T) {
	if EvidenceID("ab", []byte("c")) == EvidenceID("a", []byte("bc")) {
		t.Error("tool and data boundary is ambiguous")
	}
}

func TestValidateRejectsDuplicateEvidenceIDs(t *testing.T) {
	p, ledger := validPlan()
	ledger = append(ledger, ledger[0])

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected a duplicated ledger entry to be rejected")
	}
	if !strings.Contains(err.Error(), "twice") {
		t.Errorf("error should report the duplicate, got %v", err)
	}
}

func TestValidateRejectsTamperedEvidence(t *testing.T) {
	p, ledger := validPlan()
	ledger[0].Data = json.RawMessage(strings.Replace(workloadsDoc, "127.4", "9999", 1))
	p.ExpectedSavings.Amount = 9999

	err := Validate(p, ledger)
	if err == nil {
		t.Fatal("expected edited evidence to be rejected")
	}
	if !strings.Contains(err.Error(), "does not match its content") {
		t.Errorf("error should report the content mismatch, got %v", err)
	}
}

func TestResolveErrors(t *testing.T) {
	data := json.RawMessage(`{"pods":[{"name":"api","cpu_request":2000,"p95":null}],"total":12.5}`)

	tests := []struct {
		name string
		path string
	}{
		{"missing key", "pods.0.missing"},
		{"index out of range", "pods.5.cpu_request"},
		{"index into object", "pods.0.name.0"},
		{"not a number", "pods.0.name"},
		{"null value", "pods.0.p95"},
		{"empty path", ""},
	}

	for _, tt := range tests {
		if _, err := resolve(data, tt.path); err == nil {
			t.Errorf("%s: expected an error for path %q", tt.name, tt.path)
		}
	}

	got, err := resolve(data, "total")
	if err != nil || got != 12.5 {
		t.Errorf("resolve(total) = %v, %v; want 12.5, nil", got, err)
	}
}

func TestHashSurvivesRoundTrip(t *testing.T) {
	p, _ := validPlan()

	before, err := p.Hash()
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}

	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var restored Plan
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	after, err := restored.Hash()
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	if before != after {
		t.Errorf("hash changed across round trip: %s then %s", before, after)
	}
}

func TestHashChangesWithContent(t *testing.T) {
	p, _ := validPlan()
	before, _ := p.Hash()

	p.Proposed.CPUMillicores.Amount = 500
	after, _ := p.Hash()

	if before == after {
		t.Error("hash did not change after editing the proposed request")
	}
}

func TestPlanCarriesNoExecutableField(t *testing.T) {
	forbidden := []string{"command", "cmd", "exec", "script", "shell", "action"}

	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type, string)
	walk = func(rt reflect.Type, path string) {
		for rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct || rt == reflect.TypeOf(time.Time{}) || seen[rt] {
			return
		}
		seen[rt] = true

		for i := range rt.NumField() {
			field := rt.Field(i)
			name := strings.ToLower(field.Name)
			for _, word := range forbidden {
				if strings.Contains(name, word) {
					t.Errorf("%s%s may let a model supply an executable string", path, field.Name)
				}
			}
			walk(field.Type, path+field.Name+".")
		}
	}

	walk(reflect.TypeOf(Plan{}), "")
}

// savingsPlan targets the fully measured workload at index 3, whose resource
// components are 31.00 CPU and 12.50 memory, summing to 43.50.
func savingsPlan() (*Plan, Evidence) {
	workloads := record(WorkloadsTool, workloadsDoc)
	p := &Plan{
		SchemaVersion:            SchemaVersion,
		ID:                       "run-savings",
		CreatedAt:                time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC),
		Goal:                     "reduce cost without reliability risk",
		Readiness:                ReadinessInvestigation,
		Target:                   Target{Kind: "Deployment", Namespace: "prod", Name: "measured"},
		Confidence:               "medium",
		UnsupportedPrerequisites: []string{"hpa", "rollout_strategy"},
	}
	return p, workloads
}

func proposeCPU(p *Plan, w Evidence) {
	p.Proposed.CPUMillicores = &Value{Amount: 450, Source: at(w, "workloads.3.candidate_cpu_millicores")}
}

func proposeMemory(p *Plan, w Evidence) {
	p.Proposed.MemoryBytes = &Value{Amount: 1610612736, Source: at(w, "workloads.3.candidate_mem_bytes")}
}

func TestValidateRejectsCombinedSavingsForCPUOnlyChange(t *testing.T) {
	p, w := savingsPlan()
	proposeCPU(p, w)
	p.ExpectedSavings = &Value{Amount: 43.5, Source: at(w, "workloads.3.candidate_allocation_savings_monthly")}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a cpu-only change claiming the combined figure to be rejected")
	}
	if !strings.Contains(err.Error(), pathCPUSavings) {
		t.Errorf("error should name the required field, got %v", err)
	}
}

func TestValidateAcceptsCPUSavingsForCPUOnlyChange(t *testing.T) {
	p, w := savingsPlan()
	proposeCPU(p, w)
	p.ExpectedSavings = &Value{Amount: 31, Source: at(w, "workloads.3."+pathCPUSavings)}

	if err := Validate(p, []Evidence{w}); err != nil {
		t.Fatalf("a cpu-only change citing its own saving should be valid: %v", err)
	}
}

func TestValidateRejectsCombinedSavingsForMemoryOnlyChange(t *testing.T) {
	p, w := savingsPlan()
	proposeMemory(p, w)
	p.ExpectedSavings = &Value{Amount: 43.5, Source: at(w, "workloads.3.candidate_allocation_savings_monthly")}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a memory-only change claiming the combined figure to be rejected")
	}
	if !strings.Contains(err.Error(), pathMemSavings) {
		t.Errorf("error should name the required field, got %v", err)
	}
}

func TestValidateAcceptsMemorySavingsForMemoryOnlyChange(t *testing.T) {
	p, w := savingsPlan()
	proposeMemory(p, w)
	p.ExpectedSavings = &Value{Amount: 12.5, Source: at(w, "workloads.3."+pathMemSavings)}

	if err := Validate(p, []Evidence{w}); err != nil {
		t.Fatalf("a memory-only change citing its own saving should be valid: %v", err)
	}
}

func TestValidateAcceptsCombinedSavingsForBothResources(t *testing.T) {
	p, w := savingsPlan()
	proposeCPU(p, w)
	proposeMemory(p, w)
	p.ExpectedSavings = &Value{Amount: 43.5, Source: at(w, "workloads.3.candidate_allocation_savings_monthly")}

	if err := Validate(p, []Evidence{w}); err != nil {
		t.Fatalf("a combined change citing the combined saving should be valid: %v", err)
	}
}

func TestValidateRejectsResourceSavingsForCombinedChange(t *testing.T) {
	p, w := savingsPlan()
	proposeCPU(p, w)
	proposeMemory(p, w)
	p.ExpectedSavings = &Value{Amount: 31, Source: at(w, "workloads.3."+pathCPUSavings)}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a combined change citing only the cpu saving to be rejected")
	}
	if !strings.Contains(err.Error(), pathAllocationSavings) {
		t.Errorf("error should name the required field, got %v", err)
	}
}

func TestValidateRejectsSavingsWithoutAProposedChange(t *testing.T) {
	p, w := savingsPlan()
	p.Current.CPUMillicores = &Value{Amount: 2000, Source: at(w, "workloads.3.current_cpu_millicores")}
	p.ExpectedSavings = &Value{Amount: 43.5, Source: at(w, "workloads.3.candidate_allocation_savings_monthly")}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected savings claimed without a proposed change to be rejected")
	}
	if !strings.Contains(err.Error(), "expected_savings") {
		t.Errorf("error should name the failing field, got %v", err)
	}
}

func TestValidateRejectsNegativeSavings(t *testing.T) {
	p, w := savingsPlan()
	p.Target = Target{Kind: "Deployment", Namespace: "prod", Name: "mixed"}
	p.Blockers = []string{
		"pods do not share the same requests",
		"cpu candidate is above the current request of 1 of 2 analyzed pods",
	}
	p.Proposed.CPUMillicores = &Value{Amount: 4500, Source: at(w, "workloads.4.candidate_cpu_millicores")}
	p.ExpectedSavings = &Value{Amount: -16, Source: at(w, "workloads.4."+pathCPUSavings)}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a negative saving to be rejected even though it matches the evidence")
	}
	if !strings.Contains(err.Error(), "increases allocated cost") {
		t.Errorf("error should explain why a negative figure is not a saving, got %v", err)
	}
}

func TestValidateRejectsWithheldResourceSavings(t *testing.T) {
	p, w := savingsPlan()
	p.Target = Target{Kind: "Deployment", Namespace: "prod", Name: "web"}
	p.Blockers = []string{"cpu candidate savings withheld: not every scheduled pod was analyzed"}
	p.Proposed.CPUMillicores = &Value{Amount: 300, Source: at(w, "workloads.2.candidate_cpu_millicores")}
	p.ExpectedSavings = &Value{Amount: 12, Source: at(w, "workloads.2."+pathCPUSavings)}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a withheld resource saving to be rejected")
	}
	if !strings.Contains(err.Error(), "null") {
		t.Errorf("error should say the evidence holds nothing there, got %v", err)
	}
}

func TestValidateRejectsSavingsFromAnotherWorkload(t *testing.T) {
	p, w := savingsPlan()
	proposeCPU(p, w)
	p.ExpectedSavings = &Value{Amount: 100, Source: at(w, "workloads.0."+pathCPUSavings)}

	if err := Validate(p, []Evidence{w}); err == nil {
		t.Fatal("expected a saving cited from a different workload to be rejected")
	}
}

// Mixed resource savings.
func mixedPlan() (*Plan, Evidence) {
	workloads := record(WorkloadsTool, workloadsDoc)
	p := &Plan{
		SchemaVersion: SchemaVersion,
		ID:            "run-mixed",
		CreatedAt:     time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC),
		Goal:          "reduce cost without reliability risk",
		Readiness:     ReadinessInvestigation,
		Target:        Target{Kind: "Deployment", Namespace: "prod", Name: "mixed"},
		Confidence:    "medium",
		Blockers: []string{
			"pods do not share the same requests",
			"cpu candidate is above the current request of 1 of 2 analyzed pods",
		},
		UnsupportedPrerequisites: []string{"hpa", "rollout_strategy"},
	}
	return p, workloads
}

func TestValidateKeepsMixedResourceComponentsIntact(t *testing.T) {
	w := record(WorkloadsTool, workloadsDoc)

	for _, want := range []struct {
		path   string
		amount float64
	}{
		{"workloads.4." + pathCPUSavings, -16},
		{"workloads.4." + pathMemSavings, 25},
		{"workloads.4." + pathAllocationSavings, 9},
	} {
		got, err := resolve(w.Data, want.path)
		if err != nil {
			t.Fatalf("resolve(%s) error = %v", want.path, err)
		}
		if got != want.amount {
			t.Errorf("%s = %v, want %v", want.path, got, want.amount)
		}
	}
}

func TestValidateAcceptsMixedResourceNetReduction(t *testing.T) {
	p, w := mixedPlan()
	p.Proposed = Resources{
		CPUMillicores: &Value{Amount: 4500, Source: at(w, "workloads.4.candidate_cpu_millicores")},
		MemoryBytes:   &Value{Amount: 1610612736, Source: at(w, "workloads.4.candidate_mem_bytes")},
	}
	p.ExpectedSavings = &Value{Amount: 9, Source: at(w, "workloads.4."+pathAllocationSavings)}

	if err := Validate(p, []Evidence{w}); err != nil {
		t.Fatalf("a combined change citing its net allocation reduction should be valid: %v", err)
	}
}

func TestValidateRejectsNetReductionForCPUOnlyChange(t *testing.T) {
	p, w := mixedPlan()
	p.Proposed = Resources{
		CPUMillicores: &Value{Amount: 4500, Source: at(w, "workloads.4.candidate_cpu_millicores")},
	}
	p.ExpectedSavings = &Value{Amount: 9, Source: at(w, "workloads.4."+pathAllocationSavings)}

	err := Validate(p, []Evidence{w})
	if err == nil {
		t.Fatal("expected a cpu-only change to be refused the net allocation reduction")
	}
	if !strings.Contains(err.Error(), pathCPUSavings) {
		t.Errorf("error should name the required field, got %v", err)
	}
}

func TestValidateAcceptsMixedMemoryOnlySavings(t *testing.T) {
	p, w := mixedPlan()
	p.Proposed = Resources{
		MemoryBytes: &Value{Amount: 1610612736, Source: at(w, "workloads.4.candidate_mem_bytes")},
	}
	p.ExpectedSavings = &Value{Amount: 25, Source: at(w, "workloads.4."+pathMemSavings)}

	if err := Validate(p, []Evidence{w}); err != nil {
		t.Fatalf("a memory-only change citing its own saving should be valid: %v", err)
	}
}
