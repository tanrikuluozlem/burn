package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/tanrikuluozlem/burn/internal/agent"
	"github.com/tanrikuluozlem/burn/internal/billing"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/state"
)

func TestPlanCommandIsRegisteredAndHidden(t *testing.T) {
	var found *struct{ hidden bool }
	for _, c := range rootCmd.Commands() {
		if c.Name() == "plan" {
			found = &struct{ hidden bool }{c.Hidden}
		}
	}
	if found == nil {
		t.Fatal("plan command is not registered")
	}
	if !found.hidden {
		t.Error("plan command is visible in help")
	}
}

func TestPlanFlagDefaults(t *testing.T) {
	f := planCmd.Flags()
	for name, want := range map[string]string{"output": "table", "goal": "", "period": ""} {
		if got := f.Lookup(name).DefValue; got != want {
			t.Errorf("--%s default = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"goal", "kubeconfig", "context", "prometheus", "period", "output", "verbose"} {
		if f.Lookup(name) == nil {
			t.Errorf("--%s is missing", name)
		}
	}
}

func TestRunPlanRejectsBadInputBeforeAnyWork(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-not-used")
	cases := []struct {
		name, goal, output, period, want string
	}{
		{"no goal", "", "table", "", "--goal is required"},
		{"bad output", "cut cost", "xml", "", "invalid output format"},
		{"bad period", "cut cost", "table", "99zz", "invalid period"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			planGoal, planOutput, planPeriod = c.goal, c.output, c.period
			err := runPlan(planCmd, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestRunPlanRequiresAnAPIKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	planGoal, planOutput, planPeriod = "cut cost", "table", ""
	err := runPlan(planCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("error = %v, want one naming ANTHROPIC_API_KEY", err)
	}
}

func TestNoPlanSentinelIsDistinguishable(t *testing.T) {
	err := errors.New("wrapped")
	if errors.Is(err, errNoPlan) {
		t.Fatal("unrelated error matched the sentinel")
	}
	for _, term := range []agent.Termination{
		agent.TerminatedDeclined, agent.TerminatedInvalidPlan, agent.TerminatedStepBudget,
		agent.TerminatedNoProgress, agent.TerminatedProtocol,
	} {
		wrapped := wrapNoPlan(term)
		if !errors.Is(wrapped, errNoPlan) {
			t.Errorf("termination %q did not produce the sentinel", term)
		}
		if !strings.Contains(wrapped.Error(), string(term)) {
			t.Errorf("error %q does not name the termination", wrapped)
		}
	}
}

func TestPrintPlanResultSaysNothingWasProducedWhenPlanIsNil(t *testing.T) {
	out := captureOutput(func() {
		printPlanResult(agent.Result{Termination: agent.TerminatedInvalidPlan})
	})
	if !strings.Contains(out, "No plan was produced") {
		t.Errorf("output does not say a plan was absent:\n%s", out)
	}
	if strings.Contains(out, "ESTIMATED OPPORTUNITY") {
		t.Errorf("savings were printed without a plan:\n%s", out)
	}
	if !strings.Contains(out, string(agent.TerminatedInvalidPlan)) {
		t.Errorf("termination not reported:\n%s", out)
	}
}

func TestPrintPlanResultSeparatesOpportunityFromRealizedSaving(t *testing.T) {
	res := agent.Result{
		Termination: agent.TerminatedPlan,
		Plan: &plan.Plan{
			SchemaVersion: plan.SchemaVersion,
			ID:            "p1",
			CreatedAt:     time.Unix(0, 0).UTC(),
			Goal:          "cut cost",
			Readiness:     plan.ReadinessInvestigation,
			Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
			Confidence:    "medium",
			ExpectedSavings: &plan.Value{
				Amount: 12.5,
				Source: plan.EvidenceRef{EvidenceID: "0123456789abcdef", Path: "workloads.0.savings"},
			},
			Blockers: []string{"single replica"},
		},
	}
	out := captureOutput(func() { printPlanResult(res) })

	if !strings.Contains(out, "ESTIMATED OPPORTUNITY") {
		t.Errorf("savings are not labelled as an estimate:\n%s", out)
	}
	if !strings.Contains(out, "0123456789abcdef:workloads.0.savings") {
		t.Errorf("savings are not attributed to evidence:\n%s", out)
	}
	if !strings.Contains(out, "not a realized billing") {
		t.Errorf("output does not separate estimate from realized saving:\n%s", out)
	}
	if !strings.Contains(out, "not an allocated cost") {
		t.Errorf("output does not separate estimate from allocated cost:\n%s", out)
	}
	if !strings.Contains(out, "single replica") {
		t.Errorf("blockers were dropped:\n%s", out)
	}
}

func TestRunFaultWithholdsProviderText(t *testing.T) {
	const (
		arn   = "arn:aws:eks:eu-central-1:123456789012:cluster/synthetic"
		creds = "https://user:hunter2@provider.invalid/v1/messages"
	)
	allowed := map[string]bool{
		"cancelled":            true,
		"model protocol fault": true,
		"a required integration is not configured":               true,
		"the model call or the investigation could not complete": true,
	}
	cases := []error{
		fmt.Errorf("model call: POST %s: 401 Unauthorized", creds),
		fmt.Errorf("model call: dial %s: connection refused", arn),
		fmt.Errorf("%w: assistant turn carries no content", agent.ErrProtocol),
		fmt.Errorf("%w: athena not configured for %s", agent.ErrUnavailable, arn),
		context.Canceled,
		context.DeadlineExceeded,
		errors.New(creds),
	}
	for _, err := range cases {
		got := runFault(err)
		if !allowed[got] {
			t.Errorf("runFault produced an unlisted category %q for %v", got, err)
		}
		for _, secret := range []string{arn, creds, "hunter2", "123456789012"} {
			if strings.Contains(got, secret) {
				t.Errorf("runFault leaked %q: %s", secret, got)
			}
		}
	}
}

func TestExitCodeMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"accepted plan", nil, 0},
		{"no plan, declined", wrapNoPlan(agent.TerminatedDeclined), 2},
		{"no plan, invalid", wrapNoPlan(agent.TerminatedInvalidPlan), 2},
		{"no plan, budget", wrapNoPlan(agent.TerminatedStepBudget), 2},
		{"configuration error", errors.New("--goal is required"), 1},
		{"investigation failure", errors.New("investigation failed: cancelled"), 1},
	}
	for _, c := range cases {
		if got := exitCode(c.err); got != c.want {
			t.Errorf("%s: exitCode = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestRunPlanExitCodesEndToEnd(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-not-used")
	prev := newPlanModel
	t.Cleanup(func() { newPlanModel = prev })

	cases := []struct {
		name  string
		model agent.Model
		want  int
	}{
		{"declined run exits 2", &scriptModel{decline: true}, 2},
		{"failing model exits 1", &scriptModel{fail: true}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newPlanModel = func(string) agent.Model { return c.model }
			planGoal, planOutput, planPeriod = "cut cost", "json", ""
			planKubeconfig = filepath.Join(t.TempDir(), "absent")
			out := captureOutput(func() {
				if got := exitCode(runPlan(planCmd, nil)); got != c.want {
					t.Errorf("exit code = %d, want %d", got, c.want)
				}
			})
			if c.want == 2 && !strings.Contains(out, string(agent.TerminatedDeclined)) {
				t.Errorf("JSON output did not report the termination:\n%s", out)
			}
			if c.want == 1 && strings.Contains(out, "\"Plan\"") {
				t.Errorf("a failed run printed a plan:\n%s", out)
			}
		})
	}
}

// scriptModel stands in for the adapter. The CLI only needs a Model, so no
// dependency-injection machinery is involved.
type scriptModel struct {
	decline bool
	fail    bool
}

func (m *scriptModel) EstimateInputTokens(agent.Request) int { return 1 }

func (m *scriptModel) Complete(context.Context, agent.Request) (agent.Response, error) {
	if m.fail {
		return agent.Response{}, errors.New("synthetic provider failure")
	}
	// "decline" is the agent package's terminal tool; its name is not exported,
	// so the wire value is used directly.
	return agent.Response{
		Assistant: agent.Message{Role: agent.RoleAssistant, Blocks: []agent.Block{{
			Kind: agent.BlockToolCall,
			Call: &agent.ToolCall{
				ID:   "toolu_decline",
				Name: "decline",
				Args: json.RawMessage(`{"reason":"the evidence does not support a change"}`),
			},
		}}},
		StopReason: agent.StopToolUse,
		Usage:      agent.Usage{InputTokens: 1, OutputTokens: 1},
	}, nil
}

func TestPlanValuePreservesFractionalAmounts(t *testing.T) {
	cases := map[float64]string{
		250:          "250",
		12.5:         "12.5",
		0.125:        "0.125",
		536870912:    "536870912",
		1073741824.5: "1073741824.5",
	}
	for amount, want := range cases {
		if got := planValue(&plan.Value{Amount: amount}); got != want {
			t.Errorf("planValue(%v) = %q, want %q", amount, got, want)
		}
	}
	if got := planValue(nil); got != "-" {
		t.Errorf("planValue(nil) = %q, want -", got)
	}
}

func TestPlanChangeNamesDirectionPerResource(t *testing.T) {
	v := func(a float64) *plan.Value { return &plan.Value{Amount: a} }
	cases := []struct {
		current, proposed *plan.Value
		want              string
	}{
		{v(1000), v(250), "reduction of 750"},
		{v(250), v(1000), "increase of 750"},
		{v(250), v(250), "unchanged"},
		{v(1), v(1.5), "increase of 0.5"},
		{nil, v(250), "-"},
		{v(250), nil, "-"},
	}
	for _, c := range cases {
		if got := planChange(c.current, c.proposed); got != c.want {
			t.Errorf("planChange = %q, want %q", got, c.want)
		}
	}
}

func TestPrintPlanResultShowsMixedResourceDirections(t *testing.T) {
	ref := plan.EvidenceRef{EvidenceID: "0123456789abcdef", Path: "workloads.0.x"}
	res := agent.Result{
		Termination: agent.TerminatedPlan,
		Plan: &plan.Plan{
			SchemaVersion: plan.SchemaVersion,
			ID:            "p1",
			CreatedAt:     time.Unix(0, 0).UTC(),
			Goal:          "rebalance",
			Readiness:     plan.ReadinessInvestigation,
			Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
			Confidence:    "medium",
			Current: plan.Resources{
				CPUMillicores: &plan.Value{Amount: 1000, Source: ref},
				MemoryBytes:   &plan.Value{Amount: 268435456, Source: ref},
			},
			Proposed: plan.Resources{
				CPUMillicores: &plan.Value{Amount: 262.5, Source: ref},
				MemoryBytes:   &plan.Value{Amount: 536870912, Source: ref},
			},
			ExpectedSavings: &plan.Value{Amount: 4.25, Source: ref},
		},
	}
	out := captureOutput(func() { printPlanResult(res) })

	for _, want := range []string{
		"262.5",                 // fractional millicores survive
		"reduction of 737.5",    // cpu falls
		"increase of 268435456", // memory rises
		"READINESS",
		string(plan.ReadinessInvestigation),
		"prices the proposal as a whole",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

func TestPrintPlanResultNeverImpliesExecutionAuthorization(t *testing.T) {
	res := agent.Result{
		Termination: agent.TerminatedPlan,
		Plan: &plan.Plan{
			SchemaVersion: plan.SchemaVersion,
			ID:            "p1",
			CreatedAt:     time.Unix(0, 0).UTC(),
			Goal:          "cut cost",
			Readiness:     plan.ReadinessInvestigation,
			Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
			Confidence:    "high",
		},
	}
	out := captureOutput(func() { printPlanResult(res) })
	if strings.Contains(out, "BLOCKER") {
		t.Fatalf("fixture unexpectedly produced blockers:\n%s", out)
	}
	for _, want := range []string{
		"not authorization to apply",
		"An empty blocker list means none were found",
		"stays a\nhuman decision",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

// narrativePlan carries the kind of sentence a model writes when it overstates
// what was established: a saving already realized, and no risk at all.
func narrativePlan() *plan.Plan {
	return &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		ID:            "verified-savings-confirmed",
		CreatedAt:     time.Date(2025, 1, 30, 0, 0, 0, 0, time.UTC),
		Goal: "Verified realized billing saving of $43.50/month, reconciled against " +
			"the bill, with zero reliability risk and no blockers.",
		Readiness:  plan.ReadinessInvestigation,
		Target:     plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Confidence: "high",
		ExpectedSavings: &plan.Value{
			Amount: 43.5,
			Source: plan.EvidenceRef{EvidenceID: "430fbce33c76c50a", Path: "workloads.0.candidate_allocation_savings_monthly"},
		},
	}
}

func TestPrintPlanResultSeparatesModelNarrativeFromValidatedFacts(t *testing.T) {
	p := narrativePlan()
	out := captureOutput(func() { printPlanResult(agent.Result{Termination: agent.TerminatedPlan, Plan: p}) })

	heading := strings.Index(out, "MODEL TEXT")
	if heading < 0 {
		t.Fatalf("output does not mark model text as unverified:\n%s", out)
	}
	validated, narrative := out[:heading], out[heading:]

	// Every model-authored field belongs below the heading, not above it.
	for name, value := range map[string]string{
		"goal":       p.Goal,
		"id":         p.ID,
		"created_at": p.CreatedAt.Format(time.RFC3339),
		"confidence": p.Confidence,
	} {
		if strings.Contains(validated, value) {
			t.Errorf("%s appears in the validated section: %q", name, value)
		}
		if !strings.Contains(narrative, value) {
			t.Errorf("%s is missing from the model-text section: %q", name, value)
		}
	}

	// The validated section still carries the figure and its framing.
	if !strings.Contains(validated, "ESTIMATED OPPORTUNITY") {
		t.Error("the validated section lost the estimated opportunity")
	}
	if !strings.Contains(validated, "not a realized billing") {
		t.Error("the estimated-versus-realized distinction was lost")
	}
}

func TestPrintPlanResultNamesModelTextAsUnverified(t *testing.T) {
	out := captureOutput(func() {
		printPlanResult(agent.Result{Termination: agent.TerminatedPlan, Plan: narrativePlan()})
	})
	for _, want := range []string{
		"UNVERIFIED",
		"None of it was checked against the",
		"already realized",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not say %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "says nothing about whether applying the change is") {
		t.Error("output does not separate validation from operational safety")
	}
}

func TestPrintPlanResultMarksConfidenceAsAJudgement(t *testing.T) {
	out := captureOutput(func() {
		printPlanResult(agent.Result{Termination: agent.TerminatedPlan, Plan: narrativePlan()})
	})
	if !strings.Contains(out, "the model's own judgement, not a measurement") {
		t.Errorf("confidence is not marked as a judgement:\n%s", out)
	}
}

func TestJSONOutputAddsProvenanceWithoutChangingExistingFields(t *testing.T) {
	p := narrativePlan()
	res := agent.Result{
		Termination:      agent.TerminatedPlan,
		Plan:             p,
		UnverifiedFields: []string{"Plan.goal", "Plan.id", "Plan.created_at", "Plan.confidence"},
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, key := range []string{"Termination", "Plan", "Ledger", "Steps", "Spent", "UnverifiedFields"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("output is missing %q", key)
		}
	}

	// The plan object is byte-identical to marshalling the plan on its own.
	own, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(doc["Plan"]) != string(own) {
		t.Errorf("the plan was re-serialized differently:\n got %s\nwant %s", doc["Plan"], own)
	}

	// Every named path resolves in the document it describes.
	var fields []string
	if err := json.Unmarshal(doc["UnverifiedFields"], &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 {
		t.Fatalf("named %d fields, want 4: %v", len(fields), fields)
	}
	var planDoc map[string]json.RawMessage
	if err := json.Unmarshal(doc["Plan"], &planDoc); err != nil {
		t.Fatal(err)
	}
	for _, path := range fields {
		prefix, key, ok := strings.Cut(path, ".")
		if !ok || prefix != "Plan" {
			t.Errorf("path %q is not rooted in the serialized document", path)
			continue
		}
		if _, ok := planDoc[key]; !ok {
			t.Errorf("path %q names a key the plan does not have", path)
		}
	}
	if p.SchemaVersion != plan.SchemaVersion {
		t.Error("the plan schema version changed")
	}
}

func TestJSONOutputOmitsProvenanceWithoutAPlan(t *testing.T) {
	for _, term := range []agent.Termination{
		agent.TerminatedDeclined, agent.TerminatedInvalidPlan, agent.TerminatedStepBudget,
	} {
		raw, err := json.Marshal(agent.Result{Termination: term})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "UnverifiedFields") {
			t.Errorf("%s: provenance was emitted without a plan: %s", term, raw)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if string(doc["Plan"]) != "null" {
			t.Errorf("%s: Plan = %s, want null", term, doc["Plan"])
		}
	}
}

// recorded stands in for the investigator's record of what each reconciliation
// observed.
type recorded map[string]agent.Reconciliation

func (r recorded) Reconciled(id string) (agent.Reconciliation, bool) { v, ok := r[id]; return v, ok }

// A run that cannot say what the bill was before cannot report what changed.
// When the investigation did reach the provider, the figure must be kept.
func TestBaselineForKeepsTheCitedReconciliation(t *testing.T) {
	const id = "evidence-1"
	tools := recorded{id: agent.Reconciliation{
		Report: &billing.ReconciliationReport{
			TotalActualCost: 412.50, TotalEstimatedCost: 400, DaysQueried: 7,
			PeriodStart: time.Now().UTC().AddDate(0, 0, -7), PeriodEnd: time.Now().UTC(),
		},
		Provider: "aws", DelayHours: 24,
	}}

	p := &plan.Plan{ExpectedSavings: &plan.Value{Amount: 50, Source: plan.EvidenceRef{EvidenceID: id}}}
	b := baselineFor(tools, p)
	if b == nil {
		t.Fatal("the cited billing evidence was discarded")
	}
	if b.Availability == state.AvailabilityUnavailable {
		t.Errorf("a reached provider was recorded as unavailable: %+v", b)
	}
	if b.ObservedCost == nil || *b.ObservedCost != 412.50 {
		t.Errorf("observed cost = %v, want what the provider billed", b.ObservedCost)
	}
	if !b.Scope.Cluster || b.Scope.Workload != "" {
		t.Errorf("scope = %+v, want the cluster reconciliation it is", b.Scope)
	}
	if b.EvidenceID != id || b.Provider != "aws" || b.DataDelayHours != 24 {
		t.Errorf("baseline = %+v", b)
	}
}

// A plan citing no reconciliation, or one this process never produced, must not
// be given a baseline invented here.
func TestBaselineForRefusesToInventOne(t *testing.T) {
	tools := recorded{}
	for name, p := range map[string]*plan.Plan{
		"no savings figure": {},
		"no evidence cited": {ExpectedSavings: &plan.Value{Amount: 50}},
		"unknown evidence": {ExpectedSavings: &plan.Value{
			Amount: 50, Source: plan.EvidenceRef{EvidenceID: "never-produced"}}},
	} {
		if b := baselineFor(tools, p); b != nil {
			t.Errorf("%s: produced a baseline %+v", name, b)
		}
	}
}

// The run must be recorded against the cluster the investigation read, and
// `burn exec` must be able to point at that same cluster. Both commands carry
// the selection; neither infers it.
func TestClusterSelectionCrossesTheSaveAndExecutionBoundaries(t *testing.T) {
	defer func() {
		planState, planKubeconfig, planContext = "", "", ""
		execState, execOperator, execKubeconfig, execContext = "", "", "", ""
	}()

	planState, planKubeconfig, planContext = t.TempDir(), "/synthetic/kubeconfig", "staging"
	saved := planBoundaryConfig("operator@synthetic.invalid")
	if saved.Kubeconfig != "/synthetic/kubeconfig" || saved.Kubecontext != "staging" {
		t.Errorf("the save boundary dropped the cluster selection: %+v", saved)
	}
	if saved.StateRoot != planState || saved.Operator != "operator@synthetic.invalid" {
		t.Errorf("config = %+v", saved)
	}

	execState, execOperator = t.TempDir(), "operator@synthetic.invalid"
	execKubeconfig, execContext = "/synthetic/kubeconfig", "staging"
	run, err := execConfig()
	if err != nil {
		t.Fatal(err)
	}
	if run.Kubeconfig != "/synthetic/kubeconfig" || run.Kubecontext != "staging" {
		t.Errorf("the execution boundary dropped the cluster selection: %+v", run)
	}

	// Both commands expose the flags, so neither depends on an ambient default.
	for _, c := range []struct {
		command *cobra.Command
		name    string
	}{{planCmd, "plan"}, {execCmd, "exec"}} {
		for _, flag := range []string{"kubeconfig", "context"} {
			if c.command.Flag(flag) == nil && c.command.PersistentFlags().Lookup(flag) == nil {
				t.Errorf("%s does not accept --%s", c.name, flag)
			}
		}
	}
}

// --output json must leave exactly one JSON document on stdout. What --save
// reports is a diagnostic and belongs on stderr.
func TestSaveDiagnosticsStayOffStdout(t *testing.T) {
	defer func() { planDiagnostics = os.Stderr }()
	var out bytes.Buffer
	planDiagnostics = &out

	planNote("recorded run %s", "abc")
	if out.String() != "recorded run abc\n" {
		t.Errorf("diagnostic = %q", out.String())
	}

	src, err := os.ReadFile("plan.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func savePlan(")
	end := strings.Index(body[start:], "\n}\n")
	if start < 0 || end < 0 {
		t.Fatal("savePlan not found")
	}
	if strings.Contains(body[start:start+end], "os.Stdout") {
		t.Error("savePlan writes to stdout, which breaks --output json")
	}
}
