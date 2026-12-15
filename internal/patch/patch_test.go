package patch

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
)

func at() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

func value(a float64) *plan.Value {
	return &plan.Value{Amount: a, Source: plan.EvidenceRef{EvidenceID: "430fbce33c76c50a", Path: "workloads.0.x"}}
}

func testPlan() *plan.Plan {
	return &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		ID:            "run-1",
		CreatedAt:     at(),
		Goal:          "reduce cost",
		Readiness:     plan.ReadinessInvestigation,
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:       plan.Resources{CPUMillicores: value(2000), MemoryBytes: value(4 << 30)},
		Proposed:      plan.Resources{CPUMillicores: value(500), MemoryBytes: value(1 << 30)},
		Confidence:    "medium",
	}
}

func target() state.TargetRef {
	return state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021"}
}

func preState() []state.ContainerState {
	return []state.ContainerState{{Name: "api", CPURequest: 2000, CPULimit: 4000,
		MemoryRequest: 4 << 30, MemoryLimit: 8 << 30}}
}

func request(t *testing.T, p *plan.Plan, pre []state.ContainerState) Request {
	t.Helper()
	a, err := policy.Grant(policy.Decision{Allowed: true}, p, target().UID, "operator", at(), time.Hour)
	if err != nil {
		t.Fatalf("Grant: %v", err)
	}
	return Request{Plan: p, Approval: a, Target: target(), PreState: pre, Now: at()}
}

func TestGeneratesOnlyTheApprovedRequests(t *testing.T) {
	p, err := Generate(request(t, testPlan(), preState()))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if p.Container != "api" {
		t.Errorf("container = %q", p.Container)
	}

	var doc map[string]any
	if err := json.Unmarshal(p.Document, &doc); err != nil {
		t.Fatal(err)
	}
	// Exactly one path is touched, all the way down.
	spec := doc["spec"].(map[string]any)
	if len(spec) != 1 {
		t.Errorf("spec carries %d keys, want only template", len(spec))
	}
	tmpl := spec["template"].(map[string]any)["spec"].(map[string]any)
	if len(tmpl) != 1 {
		t.Errorf("template spec carries %d keys, want only containers", len(tmpl))
	}
	c := tmpl["containers"].([]any)[0].(map[string]any)
	if len(c) != 2 {
		t.Errorf("the container carries %v, want name and resources", c)
	}
	res := c["resources"].(map[string]any)
	if _, ok := res["limits"]; ok {
		t.Error("the patch touches limits")
	}

	// Kubernetes quantity forms, not raw numbers.
	reqs := res["requests"].(map[string]any)
	if reqs["cpu"] != "500m" {
		t.Errorf("cpu = %v, want 500m", reqs["cpu"])
	}
	if reqs["memory"] != "1Gi" {
		t.Errorf("memory = %v, want 1Gi", reqs["memory"])
	}
}

func TestPatchTouchesNothingUnrelated(t *testing.T) {
	p, err := Generate(request(t, testPlan(), preState()))
	if err != nil {
		t.Fatal(err)
	}
	body := string(p.Document)
	for _, forbidden := range []string{
		"limits", "replicas", "image", "env", "securityContext",
		"annotations", "labels", "nodeSelector", "volumes", "command",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("the patch mentions %q: %s", forbidden, body)
		}
	}
}

func TestUnproposedResourceIsAbsentNotZero(t *testing.T) {
	pl := testPlan()
	pl.Proposed.MemoryBytes = nil
	p, err := Generate(request(t, pl, preState()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(p.Document), "memory") {
		t.Errorf("memory appears in the patch: %s", p.Document)
	}
	if len(p.Changed) != 1 || p.Changed[0] != "cpu" {
		t.Errorf("changed = %v", p.Changed)
	}

	// An explicit zero is a real, different value and is written.
	zero := testPlan()
	zero.Proposed.MemoryBytes = value(0)
	z, err := Generate(request(t, zero, preState()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(z.Document), `"memory":"0"`) {
		t.Errorf("an explicit zero was not written: %s", z.Document)
	}
}

func TestMultipleContainersAreRefused(t *testing.T) {
	two := append(preState(), state.ContainerState{Name: "sidecar"})
	_, err := Generate(request(t, testPlan(), two))
	if !errors.Is(err, ErrAmbiguousContainer) {
		t.Fatalf("Generate = %v, want ErrAmbiguousContainer", err)
	}
	for _, want := range []string{"container-level requests", "which container"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not explain %q: %v", want, err)
		}
	}

	if _, err := Generate(request(t, testPlan(), nil)); !errors.Is(err, ErrUnsupported) {
		t.Errorf("no recorded container = %v, want ErrUnsupported", err)
	}
}

func TestUnauthorizedInputsProduceNoPatch(t *testing.T) {
	// No approval at all.
	req := request(t, testPlan(), preState())
	req.Approval = nil
	if _, err := Generate(req); !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("no approval = %v", err)
	}

	// A plan edited after approval.
	edited := request(t, testPlan(), preState())
	edited.Plan.Goal = "something else"
	if _, err := Generate(edited); !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("an edited plan = %v", err)
	}

	// A different object.
	other := request(t, testPlan(), preState())
	other.Target.UID = "uid-2"
	if _, err := Generate(other); !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("a different object = %v", err)
	}

	// An expired approval.
	stale := request(t, testPlan(), preState())
	stale.Now = at().Add(2 * time.Hour)
	if _, err := Generate(stale); !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("an expired approval = %v", err)
	}

	// A plan about another workload.
	wrong := request(t, testPlan(), preState())
	wrong.Target.Name = "other"
	wrong.Target.UID = target().UID
	if _, err := Generate(wrong); !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("a mismatched workload = %v", err)
	}
}

func TestUnusableQuantitiesAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*plan.Plan)
	}{
		{"negative cpu", func(p *plan.Plan) { p.Proposed.CPUMillicores = value(-1) }},
		{"fractional millicores", func(p *plan.Plan) { p.Proposed.CPUMillicores = value(500.5) }},
		{"fractional bytes", func(p *plan.Plan) { p.Proposed.MemoryBytes = value(1.5) }},
		{"nothing proposed", func(p *plan.Plan) {
			p.Proposed.CPUMillicores, p.Proposed.MemoryBytes = nil, nil
		}},
	} {
		pl := testPlan()
		tc.mutate(pl)
		if _, err := Generate(request(t, pl, preState())); err == nil {
			t.Errorf("%s was accepted", tc.name)
		}
	}
}

func TestGenerationIsDeterministic(t *testing.T) {
	var first []byte
	for i := 0; i < 20; i++ {
		p, err := Generate(request(t, testPlan(), preState()))
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = p.Document
			continue
		}
		if string(p.Document) != string(first) {
			t.Fatalf("run %d differed:\n got %s\nwant %s", i, p.Document, first)
		}
	}
}

func TestPatchCarriesThePreChangeState(t *testing.T) {
	p, err := Generate(request(t, testPlan(), preState()))
	if err != nil {
		t.Fatal(err)
	}
	if p.PreState.CPURequest != 2000 || p.PreState.MemoryRequest != 4<<30 {
		t.Errorf("pre-change state = %+v", p.PreState)
	}
	if p.PreState.CPULimit != 4000 || p.PreState.MemoryLimit != 8<<30 {
		t.Errorf("the limits a revert would need were lost: %+v", p.PreState)
	}
	if p.Target.ResourceVersion != "80021" {
		t.Error("the resource version the patch was written against was lost")
	}
}

func TestGenerateAppliesNothing(t *testing.T) {
	p, err := Generate(request(t, testPlan(), preState()))
	if err != nil {
		t.Fatal(err)
	}
	if p.Document == nil {
		t.Fatal("no document")
	}
	// The result is bytes and a description; there is no client, no context
	// and no apply path in this package's surface.
	t.Log("patch generated offline; application, admission and rollout are not exercised here")
}
