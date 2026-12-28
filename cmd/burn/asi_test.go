package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/operator"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/state"
)

// Cases named for the OWASP Top 10 for Agentic Applications 2026 category they
// exercise. They pin the command boundary: which credential each command may
// read.

// investigationBoundary is what `burn plan --save` builds, against a recorded
// run. The kubeconfig is pinned to an absent path: operator.New otherwise
// loads whatever the environment offers, and Apply would reach that cluster.
func investigationBoundary(t *testing.T) (*operator.Boundary, string) {
	t.Helper()
	root := t.TempDir()
	store, err := state.NewDirStore(root)
	if err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		Goal:          "reduce over-provisioned requests",
		Readiness:     plan.ReadinessInvestigation,
		Confidence:    "medium",
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current:       plan.Resources{CPUMillicores: &plan.Value{Amount: 2000}},
		Proposed:      plan.Resources{CPUMillicores: &plan.Value{Amount: 1500}},
	}
	at := time.Now().UTC()
	run, err := state.NewRun(p, state.TargetRef{
		Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: "4210", Generation: 4,
	}, []state.ContainerState{{Name: "api", CPURequest: 2000,
		Presence: &state.RequestPresence{CPU: true}}}, at)
	if err != nil {
		t.Fatal(err)
	}
	run.Baseline = state.UnavailableBaseline(at, state.BaselineScope{Cluster: true},
		"no billing reconciliation was recorded for this fixture")
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { planState, planKubeconfig = "", "" })
	planState, planKubeconfig = root, filepath.Join(root, "absent-kubeconfig")

	b, err := operator.New(planBoundaryConfig("operator@synthetic.invalid"))
	if err != nil {
		t.Fatalf("the investigation path could not build its boundary: %v", err)
	}
	return b, run.ID
}

// ASI03 Identity and Privilege Abuse. The Git credential belongs to exec
// alone. GITHUB_TOKEN is set while asserting, so reading it is a failure and
// not merely a value that goes unused.
func TestASI03PlanPathCarriesNoGitCredential(t *testing.T) {
	const synthetic = "ghp_SYNTHETICplanPATHmustNOTreadTHIS000"
	t.Setenv("GITHUB_TOKEN", synthetic)
	t.Cleanup(func() { planState = "" })
	planState = t.TempDir()

	cfg := planBoundaryConfig("operator@synthetic.invalid")
	if !cfg.Token.Empty() {
		t.Error("the investigation path's boundary carries a Git credential")
	}
	if cfg.Token.Expose() == synthetic {
		t.Error("the investigation path read GITHUB_TOKEN")
	}
}

// ASI03. Holding no credential must mean the capability is absent, not unused.
// Asserted against a recorded run, so a refusal is not a record-load artifact:
// these three resolve the provider first and name the missing credential.
func TestASI03PlanBoundaryCannotReachAGitHost(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_SYNTHETICplanPATHmustNOTreadTHIS000")
	b, runID := investigationBoundary(t)
	ctx := t.Context()

	for name, call := range map[string]func() error{
		"Withdraw":          func() error { _, err := b.Withdraw(ctx, runID); return err },
		"Reconcile":         func() error { _, err := b.Reconcile(ctx, runID); return err },
		"ReconcileRollback": func() error { _, err := b.ReconcileRollback(ctx, runID); return err },
	} {
		err := call()
		if err == nil {
			t.Errorf("%s succeeded from the investigation path", name)
			continue
		}
		if !strings.Contains(err.Error(), "credential") {
			t.Errorf("%s refused for a reason other than the absent credential: %v", name, err)
		}
	}
}

// ASI03. Apply and ApplyRollback refuse before reaching the provider — Apply
// needs a cluster, ApplyRollback a dispatched operation — so neither is
// evidence of credential isolation. internal/operator covers them where a
// cluster fake exists.
func TestASI03PlanBoundaryRefusesExecutionForOtherReasonsToo(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_SYNTHETICplanPATHmustNOTreadTHIS000")
	b, runID := investigationBoundary(t)
	ctx := t.Context()

	for name, want := range map[string]string{
		"Apply":         "kubernetes client",
		"ApplyRollback": "no operation to undo",
	} {
		var err error
		switch name {
		case "Apply":
			_, err = b.Apply(ctx, runID)
		default:
			_, err = b.ApplyRollback(ctx, runID)
		}
		if err == nil {
			t.Errorf("%s succeeded from the investigation path", name)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s refused with %q, want a refusal naming %q", name, err, want)
		}
	}
}

// ASI03. The separation is one-directional: exec reads the credential and the
// investigation path does not.
func TestASI03ExecIsTheOnlyPathThatReadsTheGitCredential(t *testing.T) {
	const synthetic = "ghp_SYNTHETICexecONLYcredential00000000"
	t.Setenv("GITHUB_TOKEN", synthetic)
	t.Cleanup(func() { execState, execOperator, planState = "", "", "" })
	execState, execOperator = t.TempDir(), "operator@synthetic.invalid"

	cfg, err := execConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token.Expose() != synthetic {
		t.Error("exec did not read the credential it is the only reader of")
	}

	planState = t.TempDir()
	if !planBoundaryConfig("operator@synthetic.invalid").Token.Empty() {
		t.Error("the investigation path read the same credential")
	}
}

// ASI04 Agentic Supply Chain Vulnerabilities. Three mechanisms are distinct:
// go.sum records hashes of modules as downloaded, go mod verify checks the
// downloaded source cache has not been modified since, and replace redirects
// what the main module resolves to. A directory replacement substitutes a
// local tree that was never downloaded, so neither of the first two has
// anything to attest about it — go mod verify still reports "all modules
// verified". Burn's main module needs no replacement, so any is refused here.
func TestASI04ModuleGraphHasNoReplaceDirective(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "replace") {
			t.Errorf("go.mod:%d declares %q", i+1, trimmed)
		}
	}
}
