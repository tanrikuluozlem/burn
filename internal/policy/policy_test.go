package policy

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/plan"
)

func at() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

func permissive() Config {
	return Config{
		Namespaces:          []string{"prod"},
		Kinds:               []string{"Deployment"},
		MaxReductionPercent: 80,
		MinReplicas:         2,
		RequirePDB:          true,
	}
}

func subject() Subject {
	return Subject{Kind: "Deployment", Namespace: "prod", Name: "api", Replicas: 3, HasPDB: true}
}

func value(amount float64) *plan.Value {
	return &plan.Value{Amount: amount, Source: plan.EvidenceRef{EvidenceID: "430fbce33c76c50a", Path: "workloads.0.x"}}
}

func cpuPlan(current, proposed float64) *plan.Plan {
	return &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		ID:            "run-1",
		CreatedAt:     at(),
		Goal:          "reduce cost",
		Readiness:     plan.ReadinessInvestigation,
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:       plan.Resources{CPUMillicores: value(current)},
		Proposed:      plan.Resources{CPUMillicores: value(proposed)},
		Confidence:    "medium",
	}
}

func TestEmptyConfigPermitsNothing(t *testing.T) {
	d := Evaluate(Config{}, subject(), cpuPlan(1000, 900))
	if d.Allowed {
		t.Fatal("an empty configuration allowed a change")
	}
	for _, want := range []string{"namespace", "kind", "falls"} {
		if !containsReason(d.Reasons, want) {
			t.Errorf("reasons %v do not mention %q", d.Reasons, want)
		}
	}
}

func TestPermittedChangeIsAllowed(t *testing.T) {
	d := Evaluate(permissive(), subject(), cpuPlan(1000, 500))
	if !d.Allowed {
		t.Fatalf("a permitted change was refused: %v", d.Reasons)
	}
}

func TestEachRuleRefusesOnItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  func(*Config)
		sub  func(*Subject)
		p    *plan.Plan
		says string
	}{
		{"namespace", func(c *Config) { c.Namespaces = []string{"other"} }, nil, nil, "namespace"},
		{"kind", func(c *Config) { c.Kinds = []string{"StatefulSet"} }, nil, nil, "kind"},
		{"replicas", nil, func(s *Subject) { s.Replicas = 1 }, nil, "below the required"},
		{"pdb", nil, func(s *Subject) { s.HasPDB = false }, nil, "PodDisruptionBudget"},
		{"hpa", nil, func(s *Subject) { s.HasHPA = true }, nil, "HorizontalPodAutoscaler"},
		{"reduction cap", nil, nil, cpuPlan(1000, 100), "above the permitted"},
		{"no current request", nil, nil, cpuPlan(0, 100), "no current request"},
	} {
		cfg, sub := permissive(), subject()
		if tc.cfg != nil {
			tc.cfg(&cfg)
		}
		if tc.sub != nil {
			tc.sub(&sub)
		}
		p := tc.p
		if p == nil {
			p = cpuPlan(1000, 500)
		}
		d := Evaluate(cfg, sub, p)
		if d.Allowed {
			t.Errorf("%s: the change was allowed", tc.name)
			continue
		}
		if !containsReason(d.Reasons, tc.says) {
			t.Errorf("%s: reasons %v do not mention %q", tc.name, d.Reasons, tc.says)
		}
	}
}

func TestHPARequiresAnExplicitPermission(t *testing.T) {
	cfg, sub := permissive(), subject()
	sub.HasHPA = true
	if Evaluate(cfg, sub, cpuPlan(1000, 500)).Allowed {
		t.Error("an autoscaled workload was allowed by default")
	}
	cfg.AllowHPA = true
	if !Evaluate(cfg, sub, cpuPlan(1000, 500)).Allowed {
		t.Error("an explicit permission did not take effect")
	}
}

func TestPlanAndSubjectMustAgree(t *testing.T) {
	p := cpuPlan(1000, 500)
	p.Target.Name = "elsewhere"
	d := Evaluate(permissive(), subject(), p)
	if d.Allowed || !containsReason(d.Reasons, "but policy was asked about") {
		t.Errorf("reasons = %v", d.Reasons)
	}
}

func TestIncreaseIsNotCappedAsAReduction(t *testing.T) {
	cfg := permissive()
	cfg.MaxReductionPercent = 1
	if !Evaluate(cfg, subject(), cpuPlan(1000, 2000)).Allowed {
		t.Error("an increase was judged against the reduction cap")
	}
}

func TestGrantRefusesADeniedDecision(t *testing.T) {
	denied := Evaluate(Config{}, subject(), cpuPlan(1000, 500))
	if _, err := Grant(denied, cpuPlan(1000, 500), "uid", "op", at(), time.Hour); !errors.Is(err, ErrNoApproval) {
		t.Errorf("Grant of a denial = %v, want ErrNoApproval", err)
	}
}

func TestGrantRequiresItsInputs(t *testing.T) {
	ok := Decision{Allowed: true}
	p := cpuPlan(1000, 500)
	for _, tc := range []struct {
		name    string
		p       *plan.Plan
		uid, op string
		ttl     time.Duration
	}{
		{"no plan", nil, "uid", "op", time.Hour},
		{"no uid", p, "", "op", time.Hour},
		{"no operator", p, "uid", "", time.Hour},
		{"no expiry", p, "uid", "op", 0},
	} {
		if _, err := Grant(ok, tc.p, tc.uid, tc.op, at(), tc.ttl); err == nil {
			t.Errorf("%s was accepted", tc.name)
		}
	}
}

func TestApprovalCoverage(t *testing.T) {
	p := cpuPlan(1000, 500)
	a, err := Grant(Decision{Allowed: true}, p, "uid-1", "operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Covers(p, "uid-1", at()); err != nil {
		t.Fatalf("the approval does not cover its own plan: %v", err)
	}

	// An edited plan hashes differently.
	edited := cpuPlan(1000, 500)
	edited.Goal = "something else"
	if err := a.Covers(edited, "uid-1", at()); err == nil || !strings.Contains(err.Error(), "changed after") {
		t.Errorf("an edited plan = %v", err)
	}

	// A different object, including a workload recreated under the same name.
	if err := a.Covers(p, "uid-2", at()); err == nil || !strings.Contains(err.Error(), "different object") {
		t.Errorf("a different object = %v", err)
	}

	// Expiry.
	if err := a.Covers(p, "uid-1", at().Add(2*time.Hour)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("an expired approval = %v", err)
	}
	if err := a.Covers(p, "uid-1", a.ExpiresAt); err == nil {
		t.Error("an approval was valid at the instant it expired")
	}

	// No approval at all.
	var none *Approval
	if err := none.Covers(p, "uid-1", at()); !errors.Is(err, ErrNoApproval) {
		t.Errorf("a missing approval = %v", err)
	}
}

func TestApprovalDoesNotCoverAWidenedChange(t *testing.T) {
	p := cpuPlan(1000, 500)
	a, err := Grant(Decision{Allowed: true}, p, "uid-1", "operator", at(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Resources) != 1 || a.Resources[0] != "cpu" {
		t.Fatalf("approval covers %v", a.Resources)
	}

	widened := cpuPlan(1000, 500)
	widened.Current.MemoryBytes = value(4 << 30)
	widened.Proposed.MemoryBytes = value(2 << 30)
	if err := a.Covers(widened, "uid-1", at()); err == nil {
		t.Error("a widened change inherited the approval")
	}
}

func containsReason(reasons []string, want string) bool {
	for _, r := range reasons {
		if strings.Contains(r, want) {
			return true
		}
	}
	return false
}
