package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/tanrikuluozlem/burn/internal/plan"
)

type fakeModel struct {
	estimate int
	steps    []func(req Request) (Response, error)
	reqs     []Request
	calls    int
}

func (m *fakeModel) EstimateInputTokens(Request) int { return m.estimate }

func (m *fakeModel) Complete(_ context.Context, req Request) (Response, error) {
	m.reqs = append(m.reqs, req)
	i := m.calls
	m.calls++
	if i < len(m.steps) {
		return m.steps[i](req)
	}
	return declines("script exhausted")(req)
}

type fakeTools struct {
	analyze   func(context.Context, AnalyzeInput) ([]plan.Evidence, error)
	spot      func(context.Context, SpotInput) ([]plan.Evidence, error)
	reconcile func(context.Context, ReconcileInput) ([]plan.Evidence, error)
	calls     int
}

func (f *fakeTools) Analyze(ctx context.Context, in AnalyzeInput) ([]plan.Evidence, error) {
	f.calls++
	if f.analyze == nil {
		return nil, errors.New("not configured")
	}
	return f.analyze(ctx, in)
}

func (f *fakeTools) SpotReadiness(ctx context.Context, in SpotInput) ([]plan.Evidence, error) {
	f.calls++
	if f.spot == nil {
		return nil, errors.New("not configured")
	}
	return f.spot(ctx, in)
}

func (f *fakeTools) Reconcile(ctx context.Context, in ReconcileInput) ([]plan.Evidence, error) {
	f.calls++
	if f.reconcile == nil {
		return nil, errors.New("not configured")
	}
	return f.reconcile(ctx, in)
}

type timeoutError struct{}

func (timeoutError) Error() string { return "i/o timeout" }
func (timeoutError) Timeout() bool { return true }

func turn(stop StopReason, blocks ...Block) Response {
	return Response{Assistant: Message{Role: RoleAssistant, Blocks: blocks}, StopReason: stop}
}

func call(id, name, args string) Block {
	return Block{Kind: BlockToolCall, Call: &ToolCall{ID: id, Name: name, Args: json.RawMessage(args)}}
}

func mustArgs(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(out)
}

func callsTool(name, args string) func(Request) (Response, error) {
	return func(Request) (Response, error) {
		return turn(StopToolUse, call("id-"+name, name, args)), nil
	}
}

func declines(reason string) func(Request) (Response, error) {
	return func(Request) (Response, error) {
		return turn(StopToolUse, call("id-decline", toolDecline, mustArgs(declineInput{Reason: reason}))), nil
	}
}

func submits(p *plan.Plan) func(Request) (Response, error) {
	return func(Request) (Response, error) {
		return turn(StopToolUse, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p}))), nil
	}
}

func testBudget() Budget {
	return Budget{Steps: 10, InputTokens: 1000, OutputTokens: 1000, WallClock: time.Minute, RetriesPerCall: 2}
}

func evidenceAndPlan(t *testing.T) (plan.Evidence, *plan.Plan) {
	t.Helper()
	rec := workloadRecord(t, overProvisionedPod("prod", "api-1", "Deployment", "api"))

	var doc workloadEvidence
	if err := json.Unmarshal(rec.Data, &doc); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	w := doc.Workloads[0]
	if w.CurrentCPUMillicores == nil || w.CandidateCPUMillicores == nil || w.CandidateCPUSavingsMonthly == nil {
		t.Fatalf("fixture produced no priced cpu candidate: %+v", w)
	}

	ref := func(path string) plan.EvidenceRef {
		return plan.EvidenceRef{EvidenceID: rec.ID, Path: path}
	}
	p := &plan.Plan{
		SchemaVersion: plan.SchemaVersion,
		ID:            "run-1",
		CreatedAt:     time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC),
		Goal:          "reduce cost without reliability risk",
		Readiness:     plan.ReadinessInvestigation,
		Target:        plan.Target{Kind: "Deployment", Namespace: "prod", Name: "api"},
		Current: plan.Resources{
			CPUMillicores: &plan.Value{Amount: *w.CurrentCPUMillicores, Source: ref("workloads.0.current_cpu_millicores")},
		},
		Proposed: plan.Resources{
			CPUMillicores: &plan.Value{Amount: *w.CandidateCPUMillicores, Source: ref("workloads.0.candidate_cpu_millicores")},
		},
		ExpectedSavings: &plan.Value{
			Amount: *w.CandidateCPUSavingsMonthly,
			Source: ref("workloads.0.candidate_cpu_savings_monthly"),
		},
		Confidence:               "medium",
		Blockers:                 w.Blockers,
		UnsupportedPrerequisites: doc.NotCollected,
	}
	return rec, p
}

func returning(rec plan.Evidence) func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
	return func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
		return []plan.Evidence{rec}, nil
	}
}

func TestRunProducesValidatedPlan(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
	}}

	res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedPlan {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedPlan)
	}
	if res.Plan == nil {
		t.Fatal("a validated plan must be returned")
	}
	if len(res.Ledger) != 1 {
		t.Errorf("ledger holds %d records, want 1", len(res.Ledger))
	}
}

func TestRunRejectsFabricatedPlan(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	p.ExpectedSavings.Amount = 9999

	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedInvalidPlan {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedInvalidPlan)
	}
	if res.Plan != nil {
		t.Error("an unvalidated plan must never be returned")
	}
}

func TestConfidenceDoesNotBypassValidation(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	p.Confidence = "high"
	p.ExpectedSavings.Amount = 4242

	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if res.Plan != nil || res.Termination != TerminatedInvalidPlan {
		t.Errorf("termination = %q with plan %v, want the plan refused", res.Termination, res.Plan)
	}
}

func TestRunDeclines(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){declines("metrics are missing")}}

	res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedDeclined || res.Plan != nil {
		t.Errorf("termination = %q, plan = %v; want a clean decline", res.Termination, res.Plan)
	}
}

func TestRunStopsAtStepBudget(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: func(_ context.Context, in AnalyzeInput) ([]plan.Evidence, error) {
		return []plan.Evidence{rec}, nil
	}}

	var steps []func(Request) (Response, error)
	for i := range 20 {
		steps = append(steps, callsTool(toolAnalyze, fmt.Sprintf(`{"namespace":"ns-%d"}`, i)))
	}
	model := &fakeModel{steps: steps}

	b := testBudget()
	b.Steps = 5
	res, _ := NewRunner(model, tools, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedStepBudget {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedStepBudget)
	}
	if res.Spent.Steps > b.Steps {
		t.Errorf("spent %d steps, want at most %d", res.Spent.Steps, b.Steps)
	}
	if res.Spent.ModelCalls+res.Spent.ToolCalls > b.Steps {
		t.Errorf("model calls %d + tool calls %d exceed the step budget %d",
			res.Spent.ModelCalls, res.Spent.ToolCalls, b.Steps)
	}
}

func TestRunRefusesOversizedRequestBeforeCalling(t *testing.T) {
	model := &fakeModel{estimate: 10_000, steps: []func(Request) (Response, error){declines("unused")}}

	res, _ := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedTokenBudget {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedTokenBudget)
	}
	if model.calls != 0 {
		t.Errorf("model called %d times, want none", model.calls)
	}
}

// Reported usage decides, not the estimate.
func TestRunRejectsOverBudgetResponseCarryingAPlan(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		func(Request) (Response, error) {
			r := turn(StopToolUse, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})))
			r.Usage = Usage{OutputTokens: 5000}
			return r, nil
		},
	}}

	b := testBudget()
	b.OutputTokens = 100
	res, _ := NewRunner(model, tools, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedTokenBudget {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedTokenBudget)
	}
	if res.Plan != nil {
		t.Error("an over-budget response must not yield a plan")
	}
}

func TestRunEnforcesInputTokensAfterTheCall(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			r := turn(StopToolUse, call("id-decline", toolDecline, mustArgs(declineInput{Reason: "late"})))
			r.Usage = Usage{InputTokens: 5000}
			return r, nil
		},
	}}

	b := testBudget()
	b.InputTokens = 100
	res, _ := NewRunner(model, &fakeTools{}, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedTokenBudget {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedTokenBudget)
	}
}

func TestRequestCarriesRemainingOutputBudget(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			r := turn(StopToolUse, call("id-analyze", toolAnalyze, `{}`))
			r.Usage = Usage{OutputTokens: 300}
			return r, nil
		},
		declines("done"),
	}}

	b := testBudget()
	b.OutputTokens = 1000
	if _, err := NewRunner(model, tools, b).Run(context.Background(), "cut cost"); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if len(model.reqs) < 2 {
		t.Fatalf("model called %d times, want 2", len(model.reqs))
	}
	if model.reqs[0].MaxOutputTokens != 1000 {
		t.Errorf("first request cap = %d, want 1000", model.reqs[0].MaxOutputTokens)
	}
	if model.reqs[1].MaxOutputTokens != 700 {
		t.Errorf("second request cap = %d, want the remaining 700", model.reqs[1].MaxOutputTokens)
	}
}

func TestRunStopsOnRepeatedToolCall(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{"period":"7d"}`),
		callsTool(toolAnalyze, `{"period":"7d"}`),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedNoProgress {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedNoProgress)
	}
	if tools.calls != 1 {
		t.Errorf("tool ran %d times, want the repeat caught before execution", tools.calls)
	}
}

// An omitted field and its zero value are the same call.
func TestEquivalentArgumentsShareOneProgressKey(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{"period":"7d"}`),
		callsTool(toolAnalyze, `{"period":"7d","namespace":""}`),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedNoProgress {
		t.Errorf("termination = %q, want equivalent arguments to count as a repeat", res.Termination)
	}
}

func TestRunRetriesTransientToolFailure(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	attempts := 0
	tools := &fakeTools{analyze: func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
		attempts++
		if attempts == 1 {
			return nil, timeoutError{}
		}
		return []plan.Evidence{rec}, nil
	}}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		declines("done"),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if attempts != 2 {
		t.Errorf("tool attempted %d times, want one retry", attempts)
	}
	if res.Spent.Retries != 1 {
		t.Errorf("retries counted = %d, want 1", res.Spent.Retries)
	}
	if len(res.Ledger) != 1 {
		t.Errorf("ledger holds %d records, want the successful retry recorded", len(res.Ledger))
	}
}

func TestRunDoesNotRetryUnavailableOrUnknownErrors(t *testing.T) {
	tests := map[string]error{
		"unavailable": fmt.Errorf("%w: cur not set", ErrUnavailable),
		"unknown":     errors.New("something broke"),
	}

	for name, toolErr := range tests {
		attempts := 0
		tools := &fakeTools{analyze: func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
			attempts++
			return nil, toolErr
		}}
		model := &fakeModel{steps: []func(Request) (Response, error){
			callsTool(toolAnalyze, `{}`),
			declines("done"),
		}}

		res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
		if attempts != 1 {
			t.Errorf("%s: tool attempted %d times, want no retry", name, attempts)
		}
		if res.Spent.Retries != 0 {
			t.Errorf("%s: retries = %d, want 0", name, res.Spent.Retries)
		}
	}
}

func TestRetriesCountAgainstTheStepBudget(t *testing.T) {
	tools := &fakeTools{analyze: func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
		return nil, timeoutError{}
	}}
	model := &fakeModel{steps: []func(Request) (Response, error){callsTool(toolAnalyze, `{}`)}}

	b := testBudget()
	b.Steps = 3
	b.RetriesPerCall = 10
	res, _ := NewRunner(model, tools, b).Run(context.Background(), "cut cost")

	if res.Spent.Steps > b.Steps {
		t.Errorf("spent %d steps, want at most %d", res.Spent.Steps, b.Steps)
	}
	if res.Spent.Retries >= b.RetriesPerCall {
		t.Errorf("retries = %d; the step budget should have stopped them first", res.Spent.Retries)
	}
}

func TestToolErrorsStayOutOfTheLedger(t *testing.T) {
	tools := &fakeTools{analyze: func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
		return nil, errors.New("collector unreachable")
	}}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		declines("no evidence"),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if len(res.Ledger) != 0 {
		t.Errorf("ledger holds %d records, want none", len(res.Ledger))
	}
	var logged bool
	for _, s := range res.Steps {
		if s.Error != "" {
			logged = true
		}
	}
	if !logged {
		t.Error("the failure should appear in the step log")
	}
}

func TestRunRejectsMalformedDecisionAndContinues(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse, call("id-bad", "kubectl", `{}`)), nil
		},
		declines("recovered"),
	}}

	res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue past a bad decision", res.Termination)
	}
	if model.calls != 2 {
		t.Errorf("model called %d times, want the rejection fed back", model.calls)
	}
}

func TestRunRejectsUnknownToolBeforeExecuting(t *testing.T) {
	tools := &fakeTools{}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool("kubectl", `{}`),
		declines("done"),
	}}

	if _, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost"); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if tools.calls != 0 {
		t.Errorf("tool ran %d times, want none for a tool off the allowlist", tools.calls)
	}
}

func TestRunStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	model := &fakeModel{steps: []func(Request) (Response, error){declines("unused")}}
	res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(ctx, "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedCancelled {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedCancelled)
	}
	if model.calls != 0 {
		t.Errorf("model called %d times after cancellation", model.calls)
	}
}

func TestCancellationBeforeAcceptingPlan(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	ctx, cancel := context.WithCancel(context.Background())

	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		func(Request) (Response, error) {
			cancel()
			return turn(StopToolUse, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p}))), nil
		},
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(ctx, "cut cost")
	if res.Termination != TerminatedCancelled {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedCancelled)
	}
	if res.Plan != nil {
		t.Error("a plan must not be accepted after cancellation")
	}
}

func TestRunStopsAtWallClock(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){declines("unused")}}

	b := testBudget()
	b.WallClock = time.Nanosecond
	res, _ := NewRunner(model, &fakeTools{}, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedWallClock {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedWallClock)
	}
}

func TestLocalRetrievalCountsAgainstTheBudget(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		callsTool(toolListWorkloads, `{}`),
		callsTool(toolGetEvidence, fmt.Sprintf(`{"evidence_id":%q,"path":"workloads.0.name"}`, rec.ID)),
		declines("done"),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if res.Spent.ToolCalls != 3 {
		t.Errorf("tool calls = %d, want the two local reads counted", res.Spent.ToolCalls)
	}
	if len(res.Ledger) != 1 {
		t.Errorf("ledger holds %d records, want local reads to add none", len(res.Ledger))
	}
}

func TestRunRejectsBadToolArgumentsWithoutRetrying(t *testing.T) {
	tools := &fakeTools{}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{"nonsense":1}`),
		declines("done"),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if tools.calls != 0 {
		t.Errorf("tool ran %d times, want arguments rejected first", tools.calls)
	}
	if res.Spent.Retries != 0 {
		t.Errorf("retries = %d, want none for a permanent argument error", res.Spent.Retries)
	}
}

func TestRunRejectsInvalidUsage(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	tests := map[string]Usage{
		"negative output":  {OutputTokens: -1},
		"negative input":   {InputTokens: -1},
		"both negative":    {InputTokens: -5, OutputTokens: -5},
		"output overflows": {OutputTokens: math.MaxInt},
		"input overflows":  {InputTokens: math.MaxInt},
	}

	for name, usage := range tests {
		tools := &fakeTools{analyze: returning(rec)}
		model := &fakeModel{steps: []func(Request) (Response, error){
			callsTool(toolAnalyze, `{}`),
			func(Request) (Response, error) {
				// The turn carries a plan that would otherwise validate.
				r := turn(StopToolUse, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})))
				r.Usage = usage
				return r, nil
			},
		}}

		res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
		if res.Termination != TerminatedTokenBudget {
			t.Errorf("%s: termination = %q, want %q", name, res.Termination, TerminatedTokenBudget)
		}
		if res.Plan != nil {
			t.Errorf("%s: a response with unusable usage must not yield a plan", name)
		}
		if res.Spent.OutputTokens < 0 || res.Spent.InputTokens < 0 {
			t.Errorf("%s: spend went negative: %+v", name, res.Spent)
		}
	}
}

func TestRunRejectsNegativeInputEstimate(t *testing.T) {
	model := &fakeModel{estimate: -1, steps: []func(Request) (Response, error){declines("unused")}}

	res, _ := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedTokenBudget {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedTokenBudget)
	}
	if model.calls != 0 {
		t.Errorf("model called %d times, want none", model.calls)
	}
}

func TestRunRejectsInvalidBudgetBeforeCalling(t *testing.T) {
	tests := map[string]func(*Budget){
		"no steps":          func(b *Budget) { b.Steps = 0 },
		"negative steps":    func(b *Budget) { b.Steps = -1 },
		"no input tokens":   func(b *Budget) { b.InputTokens = 0 },
		"no output tokens":  func(b *Budget) { b.OutputTokens = 0 },
		"no wall clock":     func(b *Budget) { b.WallClock = 0 },
		"negative retries":  func(b *Budget) { b.RetriesPerCall = -1 },
		"negative duration": func(b *Budget) { b.WallClock = -time.Second },
	}

	for name, break_ := range tests {
		b := testBudget()
		break_(&b)

		model := &fakeModel{steps: []func(Request) (Response, error){declines("unused")}}
		tools := &fakeTools{}

		_, err := NewRunner(model, tools, b).Run(context.Background(), "cut cost")
		if err == nil {
			t.Errorf("%s: expected an invalid budget to be refused", name)
		}
		if model.calls != 0 || tools.calls != 0 {
			t.Errorf("%s: model %d and tool %d calls, want none", name, model.calls, tools.calls)
		}
	}

	if err := DefaultBudget().validate(); err != nil {
		t.Errorf("DefaultBudget() is not usable: %v", err)
	}
}

func evidenceIDIn(msgs []Message, tool string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, b := range msgs[i].Blocks {
			if b.Kind != BlockToolResult || b.Result == nil {
				continue
			}
			at := strings.Index(b.Result.Content, tool+"=")
			if at < 0 {
				continue
			}
			rest := b.Result.Content[at+len(tool)+1:]
			if end := strings.IndexAny(rest, " ]"); end >= 0 {
				return rest[:end]
			}
		}
	}
	return ""
}

func lastResult(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		for j := len(msgs[i].Blocks) - 1; j >= 0; j-- {
			if b := msgs[i].Blocks[j]; b.Kind == BlockToolResult && b.Result != nil {
				return b.Result.Content
			}
		}
	}
	return ""
}

type adaptiveModel struct {
	plan  *plan.Plan
	used  []string
	gotID string
}

func (m *adaptiveModel) EstimateInputTokens(Request) int { return 1 }

func (m *adaptiveModel) Complete(_ context.Context, req Request) (Response, error) {
	id := evidenceIDIn(req.Messages, plan.WorkloadsTool)

	switch {
	case id == "":
		m.used = append(m.used, toolAnalyze)
		return callsTool(toolAnalyze, `{}`)(req)

	case m.gotID == "":
		m.gotID = id
		m.used = append(m.used, toolGetEvidence)
		args := fmt.Sprintf(`{"evidence_id":%q,"path":"workloads.0.candidate_cpu_millicores"}`, id)
		return callsTool(toolGetEvidence, args)(req)

	case strings.Contains(lastResult(req.Messages), `"data":null`):
		m.used = append(m.used, "decline")
		return declines("the workload has no candidate")(req)

	default:
		m.used = append(m.used, "plan")
		return submits(m.plan)(req)
	}
}

func TestRunAdaptsToReturnedEvidence(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	model := &adaptiveModel{plan: p}

	res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if model.gotID != rec.ID {
		t.Errorf("model used evidence id %q, want the one the tool returned %q", model.gotID, rec.ID)
	}
	want := []string{toolAnalyze, toolGetEvidence, "plan"}
	if len(model.used) != len(want) {
		t.Fatalf("tool path = %v, want %v", model.used, want)
	}
	for i := range want {
		if model.used[i] != want[i] {
			t.Fatalf("tool path = %v, want %v", model.used, want)
		}
	}
	if res.Termination != TerminatedPlan || res.Plan == nil {
		t.Errorf("termination = %q with plan %v, want a validated plan", res.Termination, res.Plan)
	}
}

// The same model declines when the evidence holds no candidate.
func TestRunAdaptsToEvidenceWithoutCandidate(t *testing.T) {
	pod := overProvisionedPod("prod", "api-1", "Deployment", "api")
	pod.CPUP95Available, pod.MemP95Available = false, false
	rec := workloadRecord(t, pod)

	tools := &fakeTools{analyze: returning(rec)}
	model := &adaptiveModel{}

	res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the model to decline on null evidence", res.Termination)
	}
	if got := model.used[len(model.used)-1]; got != "decline" {
		t.Errorf("last choice = %q, want decline", got)
	}
}

func decodeFor(tool, args string) (any, []byte, error) {
	return decodeArgs(ToolCall{Name: tool, Args: json.RawMessage(args)})
}

func rejects(t *testing.T, tool, args, names string) error {
	t.Helper()
	_, _, err := decodeFor(tool, args)
	if err == nil {
		t.Errorf("%s %s: expected rejection", tool, args)
		return nil
	}
	if names != "" && !strings.Contains(err.Error(), names) {
		t.Errorf("%s %s: error should name %q, got %v", tool, args, names, err)
	}
	if !strings.HasPrefix(err.Error(), tool+":") {
		t.Errorf("%s %s: error should name the tool, got %v", tool, args, err)
	}
	return err
}

func TestDecodeArgsAcceptsExistingValidInput(t *testing.T) {
	tests := []struct{ tool, args string }{
		{toolAnalyze, ``},
		{toolAnalyze, `{}`},
		{toolAnalyze, `{"period":"7d"}`},
		{toolAnalyze, `{"period":"07d"}`},
		{toolAnalyze, `{"namespace":"prod","period":"30d"}`},
		{toolAnalyze, `{"namespace":""}`},
		{toolSpot, `{"period":"1h"}`},
		{toolReconcile, `{}`},
		{toolReconcile, `{"provider":"aws"}`},
		{toolReconcile, `{"provider":"azure","days":30}`},
		{toolReconcile, `{"days":0}`},
		{toolReconcile, `{"provider":""}`},
		{toolListWorkloads, `{}`},
		{toolListWorkloads, `{"namespace":"prod","kind":"Deployment","name":"api"}`},
		{toolListWorkloads, `{"kind":"SomeCustomKind"}`},
		{toolListWorkloads, `{"offset":0,"limit":0}`},
		{toolListWorkloads, `{"offset":10,"limit":25}`},
		{toolGetEvidence, `{"evidence_id":"aff32ab449774efe"}`},
		{toolGetEvidence, `{"evidence_id":"aff32ab449774efe","path":"workloads.0.kind"}`},
	}

	for _, tt := range tests {
		if _, _, err := decodeFor(tt.tool, tt.args); err != nil {
			t.Errorf("%s %s: unexpected rejection %v", tt.tool, tt.args, err)
		}
	}
}

func TestDecodeArgsRequiresAJSONObject(t *testing.T) {
	for _, args := range []string{`null`, `[]`, `"7d"`, `7`, `true`, `[{"period":"7d"}]`} {
		rejects(t, toolAnalyze, args, "JSON object")
	}
}

// The decoder matches names case-insensitively, so exactness is enforced earlier.
func TestDecodeArgsRequiresCanonicalFieldNames(t *testing.T) {
	for _, args := range []string{
		`{"Period":"7d"}`, `{"PERIOD":"7d"}`, `{"pErIoD":"7d"}`, `{"Namespace":"prod"}`,
	} {
		rejects(t, toolAnalyze, args, "unknown field")
	}
	rejects(t, toolReconcile, `{"Days":7}`, "unknown field")
	rejects(t, toolGetEvidence, `{"Evidence_ID":"aff32ab449774efe"}`, "unknown field")
}

func TestDecodeArgsRejectsUnknownFieldsWithoutEchoingThem(t *testing.T) {
	err := rejects(t, toolAnalyze, `{"ZZSENTINELZZ":1}`, "unknown field")
	if err != nil && strings.Contains(err.Error(), "ZZSENTINELZZ") {
		t.Errorf("error echoes the submitted field name: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "namespace, period") {
		t.Errorf("error should list the accepted fields, got %v", err)
	}
}

func TestDecodeArgsRejectsDuplicateKeys(t *testing.T) {
	rejects(t, toolAnalyze, `{"period":"7d","period":"30d"}`, "more than once")
	rejects(t, toolReconcile, `{"days":7,"days":30}`, "more than once")
}

func TestDecodeArgsRejectsEscapedDuplicateKeys(t *testing.T) {
	escapedSecond := `{"period":"7d","\u0070eriod":"30d"}`
	escapedFirst := `{"\u0070eriod":"7d","period":"30d"}`
	escapedCase := `{"\u0050eriod":"7d"}`

	// A plain duplicate would pass these assertions without exercising escapes.
	for _, args := range []string{escapedSecond, escapedFirst, escapedCase} {
		if !strings.Contains(args, `\u00`) {
			t.Fatalf("fixture lost its JSON escape: %s", args)
		}
	}

	rejects(t, toolAnalyze, escapedSecond, "more than once")
	rejects(t, toolAnalyze, escapedFirst, "more than once")
	rejects(t, toolAnalyze, escapedCase, "unknown field")
}

func TestDecodeArgsRejectsExplicitNulls(t *testing.T) {
	rejects(t, toolAnalyze, `{"period":null}`, "null")
	rejects(t, toolAnalyze, `{"namespace":null}`, "null")
	rejects(t, toolReconcile, `{"days":null}`, "null")
	rejects(t, toolReconcile, `{"provider":null}`, "null")
	rejects(t, toolListWorkloads, `{"offset":null}`, "null")
	rejects(t, toolGetEvidence, `{"evidence_id":null}`, "null")
}

func TestDecodeArgsRejectsTrailingData(t *testing.T) {
	rejects(t, toolAnalyze, `{"period":"7d"} {"period":"30d"}`, "one JSON object")
	rejects(t, toolAnalyze, `{"period":"7d"} xyz`, "one JSON object")
	rejects(t, toolAnalyze, `{"period":"7d"} 7`, "one JSON object")
	rejects(t, toolAnalyze, `{} []`, "one JSON object")
}

func TestDecodeArgsRejectsWrongTypesWithoutEchoingValues(t *testing.T) {
	err := rejects(t, toolReconcile, `{"days":"ZZSENTINELZZ"}`, "days")
	if err != nil && strings.Contains(err.Error(), "ZZSENTINELZZ") {
		t.Errorf("error echoes the submitted value: %v", err)
	}

	overflow := rejects(t, toolReconcile, `{"days":99999999999999999999}`, "days")
	if overflow != nil && strings.Contains(overflow.Error(), "99999999999999999999") {
		t.Errorf("error echoes the submitted value: %v", overflow)
	}

	rejects(t, toolReconcile, `{"days":7.5}`, "days")
	rejects(t, toolAnalyze, `{"period":7}`, "period")
}

func TestDecodeArgsRejectsNestedStructures(t *testing.T) {
	rejects(t, toolAnalyze, `{"period":{"value":"7d"}}`, "period")
	rejects(t, toolAnalyze, `{"period":["7d"]}`, "period")
	rejects(t, toolAnalyze, `{"period":{"a":{"b":[1,2]}},"namespace":"prod"}`, "period")
}

func TestDecodeArgsErrorPrecedenceIsDeterministic(t *testing.T) {
	tests := []struct{ args, names string }{
		{`{"Period":"7d","period":"30d"}`, "unknown field"},
		{`{"period":"7d","Period":"30d"}`, "unknown field"},
		{`{"period":null,"period":"7d"}`, "null"},
		{`{"period":"7d","period":"30d"}`, "more than once"},
		{`{"ZZSENTINELZZ":1,"period":"7d","period":"30d"}`, "unknown field"},
		{`{"period":"0d","namespace":"NOT_A_NS!"}`, "namespace"},
	}

	for _, tt := range tests {
		for range 20 {
			err := rejects(t, toolAnalyze, tt.args, tt.names)
			if err == nil {
				break
			}
		}
	}
}

func TestSemanticErrorsFollowDeclaredFieldOrder(t *testing.T) {
	first := rejects(t, toolReconcile, `{"provider":"gcp","days":-1}`, "provider")
	second := rejects(t, toolReconcile, `{"days":-1,"provider":"gcp"}`, "provider")
	if first != nil && second != nil && first.Error() != second.Error() {
		t.Errorf("key order changed the error: %v then %v", first, second)
	}
}

func TestDecodeArgsEnforcesSemanticRules(t *testing.T) {
	rejects(t, toolAnalyze, `{"period":"0d"}`, "period")
	rejects(t, toolAnalyze, `{"period":"00d"}`, "period")
	rejects(t, toolAnalyze, `{"period":"10000d"}`, "period")
	rejects(t, toolAnalyze, `{"period":"7x"}`, "period")
	rejects(t, toolAnalyze, `{"namespace":"NOT_A_NS!"}`, "namespace")
	rejects(t, toolAnalyze, `{"namespace":"`+strings.Repeat("a", 64)+`"}`, "namespace")
	rejects(t, toolReconcile, `{"provider":"gcp"}`, "provider")
	rejects(t, toolReconcile, `{"provider":"Azure"}`, "provider")
	rejects(t, toolReconcile, `{"days":-1}`, "days")
	rejects(t, toolReconcile, `{"days":366}`, "days")
	rejects(t, toolListWorkloads, `{"offset":-1}`, "offset")
	rejects(t, toolListWorkloads, `{"limit":26}`, "limit")
	rejects(t, toolListWorkloads, `{"limit":-1}`, "limit")
	rejects(t, toolGetEvidence, `{"path":"a.b"}`, "evidence_id")
	rejects(t, toolGetEvidence, `{"evidence_id":"AFF32AB449774EFE"}`, "evidence_id")
}

func TestEvidenceIDRuleMatchesGeneratedIDs(t *testing.T) {
	rec := workloadRecord(t, overProvisionedPod("prod", "api-1", "Deployment", "api"))
	for _, id := range []string{rec.ID, plan.EvidenceID("x", nil), plan.EvidenceID(plan.WorkloadsTool, []byte(`{}`))} {
		if err := (&evidenceQuery{EvidenceID: id}).validate(); err != nil {
			t.Errorf("generated id %q rejected: %v", id, err)
		}
	}
}

func TestCanonicalArgumentsKeepOmittedAndZeroEquivalent(t *testing.T) {
	tests := [][2]string{
		{`{}`, `{"days":0}`},
		{`{}`, `{"provider":""}`},
		{`{"provider":"aws"}`, `{"provider":"aws","days":0}`},
	}

	for _, pair := range tests {
		_, a, errA := decodeFor(toolReconcile, pair[0])
		_, b, errB := decodeFor(toolReconcile, pair[1])
		if errA != nil || errB != nil {
			t.Fatalf("%v: unexpected rejection %v %v", pair, errA, errB)
		}
		if progressKey(toolReconcile, a) != progressKey(toolReconcile, b) {
			t.Errorf("%s and %s produced different progress keys", pair[0], pair[1])
		}
	}
}

func TestCanonicalArgumentsSeparateDifferentCalls(t *testing.T) {
	_, a, _ := decodeFor(toolReconcile, `{"days":7}`)
	_, b, _ := decodeFor(toolReconcile, `{"days":30}`)
	if progressKey(toolReconcile, a) == progressKey(toolReconcile, b) {
		t.Error("different arguments share one progress key")
	}
}

func historyOf(model *fakeModel) []Message {
	if len(model.reqs) == 0 {
		return nil
	}
	return model.reqs[len(model.reqs)-1].Messages
}

func resultsIn(m Message) []*ToolResult {
	var out []*ToolResult
	for _, b := range m.Blocks {
		if b.Kind == BlockToolResult && b.Result != nil {
			out = append(out, b.Result)
		}
	}
	return out
}

func TestOneCallIsAnsweredByOneResult(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		declines("done"),
	}}

	if _, err := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost"); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	msgs := historyOf(model)
	if len(msgs) != 3 {
		t.Fatalf("history holds %d messages, want user, assistant, user", len(msgs))
	}
	if msgs[0].Role != RoleUser || msgs[1].Role != RoleAssistant || msgs[2].Role != RoleUser {
		t.Fatalf("roles = %q %q %q", msgs[0].Role, msgs[1].Role, msgs[2].Role)
	}

	calls := msgs[1].calls()
	results := resultsIn(msgs[2])
	if len(calls) != 1 || len(results) != 1 {
		t.Fatalf("%d calls answered by %d results", len(calls), len(results))
	}
	if results[0].CallID != calls[0].ID {
		t.Errorf("result answers %q, call was %q", results[0].CallID, calls[0].ID)
	}
	if results[0].IsError {
		t.Error("a successful tool produced an error result")
	}
}

func TestSeveralCallsShareOneResultMessageInOrder(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse,
				call("id-1", toolAnalyze, `{}`),
				call("id-2", toolListWorkloads, `{}`),
				call("id-3", toolGetEvidence, `{"evidence_id":"ffffffffffffffff"}`),
			), nil
		},
		declines("done"),
	}}

	NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	msgs := historyOf(model)
	if len(msgs) != 3 {
		t.Fatalf("history holds %d messages, want 3", len(msgs))
	}
	results := resultsIn(msgs[2])
	if len(results) != 3 {
		t.Fatalf("%d results in the answering message, want 3", len(results))
	}
	for i, want := range []string{"id-1", "id-2", "id-3"} {
		if results[i].CallID != want {
			t.Errorf("result %d answers %q, want %q", i, results[i].CallID, want)
		}
	}
	if results[2].IsError != true {
		t.Error("an unknown evidence id should produce an error result")
	}
	if results[0].IsError || results[1].IsError {
		t.Error("the successful calls should not be error results")
	}
}

func TestAssistantTextAndBlockOrderSurvive(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse,
				Block{Kind: BlockText, Text: "looking at prod"},
				call("id-1", toolAnalyze, `{}`),
				Block{Kind: BlockText, Text: "and the ledger"},
				call("id-2", toolListWorkloads, `{}`),
			), nil
		},
		declines("done"),
	}}

	NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	blocks := historyOf(model)[1].Blocks
	wantKinds := []BlockKind{BlockText, BlockToolCall, BlockText, BlockToolCall}
	if len(blocks) != len(wantKinds) {
		t.Fatalf("assistant turn holds %d blocks, want %d", len(blocks), len(wantKinds))
	}
	for i, want := range wantKinds {
		if blocks[i].Kind != want {
			t.Fatalf("block %d is %s, want %s", i, blocks[i].Kind, want)
		}
	}
	if blocks[0].Text != "looking at prod" || blocks[2].Text != "and the ledger" {
		t.Errorf("assistant text was not preserved: %q %q", blocks[0].Text, blocks[2].Text)
	}
}

func TestResultsComeBeforeAnyUserText(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		declines("done"),
	}}

	NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	for _, m := range historyOf(model) {
		seenText := false
		for _, b := range m.Blocks {
			if b.Kind == BlockText {
				seenText = true
			}
			if b.Kind == BlockToolResult && seenText {
				t.Errorf("a tool result follows text in a %s message", m.Role)
			}
		}
	}
}

func TestNothingIsInsertedBetweenATurnAndItsResults(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		callsTool(toolListWorkloads, `{}`),
		declines("done"),
	}}

	NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	msgs := historyOf(model)
	for i, m := range msgs {
		if m.Role != RoleAssistant || len(m.calls()) == 0 {
			continue
		}
		if i+1 >= len(msgs) {
			t.Fatalf("message %d has calls and no answering message", i)
		}
		next := msgs[i+1]
		if next.Role != RoleUser {
			t.Fatalf("message %d is answered by a %s message", i, next.Role)
		}
		if len(resultsIn(next)) != len(m.calls()) {
			t.Errorf("message %d has %d calls answered by %d results",
				i, len(m.calls()), len(resultsIn(next)))
		}
	}
}

func TestFailedToolProducesAnErrorResult(t *testing.T) {
	tools := &fakeTools{analyze: func(context.Context, AnalyzeInput) ([]plan.Evidence, error) {
		return nil, errors.New("collector unreachable")
	}}
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		declines("done"),
	}}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

	results := resultsIn(historyOf(model)[2])
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("results = %+v, want one error result", results)
	}
	if len(res.Ledger) != 0 {
		t.Errorf("ledger holds %d records, want none", len(res.Ledger))
	}
}

func TestMalformedArgumentsProduceAnErrorResultAndContinue(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{"nonsense":1}`),
		declines("done"),
	}}
	tools := &fakeTools{}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

	results := resultsIn(historyOf(model)[2])
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("results = %+v, want one error result", results)
	}
	if strings.Contains(results[0].Content, "nonsense") {
		t.Errorf("the result echoes the submitted field name: %q", results[0].Content)
	}
	if tools.calls != 0 {
		t.Errorf("tool ran %d times, want none", tools.calls)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue", res.Termination)
	}
}

func TestStructuralFaultsEndTheRun(t *testing.T) {
	rec, _ := evidenceAndPlan(t)

	tests := map[string]Response{
		"empty id": turn(StopToolUse, call("", toolAnalyze, `{}`)),
		"duplicate ids": turn(StopToolUse,
			call("same", toolAnalyze, `{}`), call("same", toolSpot, `{}`)),
		"unsupported block": turn(StopToolUse,
			Block{Kind: "thinking", Text: "secret"}, call("a", toolAnalyze, `{}`)),
		"result block in a model turn": turn(StopToolUse,
			Block{Kind: BlockToolResult, Result: &ToolResult{CallID: "a"}}),
		"call block with no call": turn(StopToolUse, Block{Kind: BlockToolCall}),
		"empty content":           turn(StopToolUse),
		"text block with a call": turn(StopToolUse,
			Block{Kind: BlockText, Text: "hi", Call: &ToolCall{ID: "ghost", Name: toolAnalyze}}),
		"wrong role": {
			Assistant:  Message{Role: RoleUser, Blocks: []Block{call("a", toolAnalyze, `{}`)}},
			StopReason: StopToolUse,
		},
		"malformed arguments":  turn(StopToolUse, call("a", toolAnalyze, `{not json`)),
		"empty arguments":      turn(StopToolUse, call("a", toolAnalyze, ``)),
		"trailing arguments":   turn(StopToolUse, call("a", toolAnalyze, `{} {}`)),
		"unknown tool masking": turn(StopToolUse, call("x", "kubectl", `{}`), call("x", toolSpot, `{}`)),
		"end_turn with a call": turn(StopEndTurn, call("a", toolAnalyze, `{}`)),
	}

	for name, bad := range tests {
		model := &fakeModel{steps: []func(Request) (Response, error){
			func(Request) (Response, error) { return bad, nil },
			declines("never reached"),
		}}
		tools := &fakeTools{analyze: returning(rec)}

		res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

		if !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: err = %v, want ErrProtocol", name, err)
		}
		if res.Termination != TerminatedProtocol {
			t.Errorf("%s: termination = %q, want %q", name, res.Termination, TerminatedProtocol)
		}
		if tools.calls != 0 {
			t.Errorf("%s: tool ran %d times, want none", name, tools.calls)
		}
		if model.calls != 1 {
			t.Errorf("%s: model called %d times, want no second request", name, model.calls)
		}
		for _, m := range historyOf(model) {
			if m.Role == RoleAssistant {
				t.Errorf("%s: a rejected turn entered history", name)
			}
			if len(resultsIn(m)) != 0 {
				t.Errorf("%s: a result was invented for a rejected turn", name)
			}
		}
		if res.Plan != nil {
			t.Errorf("%s: a plan was returned", name)
		}
	}
}

func TestProtocolErrorsAreSanitized(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse, call("ZZIDZZ", "ZZTOOLZZ", `{"ZZFIELDZZ":1}`), call("ZZIDZZ", toolSpot, `{}`)), nil
		},
	}}

	_, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if err == nil {
		t.Fatal("expected a protocol error")
	}
	for _, sentinel := range []string{"ZZIDZZ", "ZZTOOLZZ", "ZZFIELDZZ"} {
		if strings.Contains(err.Error(), sentinel) {
			t.Errorf("error echoes %s: %v", sentinel, err)
		}
	}
}

func TestPartialDispatchEndsTheRun(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse,
				call("id-1", toolAnalyze, `{}`),
				call("id-2", toolListWorkloads, `{}`),
				call("id-3", toolSpot, `{}`),
			), nil
		},
	}}

	b := testBudget()
	b.Steps = 3
	res, _ := NewRunner(model, &fakeTools{analyze: returning(rec)}, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedStepBudget {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedStepBudget)
	}
	if model.calls != 1 {
		t.Fatalf("model called %d times, want no request after a partial turn", model.calls)
	}
}

func TestPartialDispatchAnswersOnlyWhatRan(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	var captured []Message
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(req Request) (Response, error) {
			captured = req.Messages
			return turn(StopToolUse,
				call("id-1", toolAnalyze, `{}`),
				call("id-2", toolListWorkloads, `{}`),
				call("id-3", toolSpot, `{}`),
			), nil
		},
	}}

	b := testBudget()
	b.Steps = 3
	res, _ := NewRunner(model, &fakeTools{analyze: returning(rec)}, b).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedStepBudget {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedStepBudget)
	}
	if len(captured) != 1 {
		t.Errorf("the model saw %d messages on its only call, want the goal alone", len(captured))
	}
	if res.Spent.ToolCalls != 2 {
		t.Errorf("tool calls = %d, want the two that fitted the budget", res.Spent.ToolCalls)
	}
}

func TestTerminalCallMixedWithAnInvestigationToolIsRejected(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse,
				call("id-1", toolAnalyze, `{}`),
				call("id-2", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})),
			), nil
		},
		declines("recovered"),
	}}
	tools := &fakeTools{analyze: returning(rec)}

	res, _ := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

	if tools.calls != 0 {
		t.Errorf("tool ran %d times, want the turn rejected before dispatch", tools.calls)
	}
	if res.Plan != nil {
		t.Error("a plan from a mixed turn must not be accepted")
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue", res.Termination)
	}
}

func TestTerminalDecisionsAreNotToolCalls(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	declined := &fakeModel{steps: []func(Request) (Response, error){declines("no usable evidence")}}
	res, _ := NewRunner(declined, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedDeclined {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedDeclined)
	}
	if res.Spent.ToolCalls != 0 {
		t.Errorf("decline counted %d tool calls, want 0", res.Spent.ToolCalls)
	}
	if res.Spent.ModelCalls != 1 || res.Spent.Steps != 1 {
		t.Errorf("decline spent %d model calls over %d steps, want 1 and 1",
			res.Spent.ModelCalls, res.Spent.Steps)
	}

	submitted := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
	}}
	res, _ = NewRunner(submitted, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")
	if res.Termination != TerminatedPlan {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedPlan)
	}
	if res.Spent.ToolCalls != 1 {
		t.Errorf("tool calls = %d, want only the analyze call", res.Spent.ToolCalls)
	}
}

func TestTerminalDecisionMakesNoFurtherModelRequest(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
		callsTool(toolSpot, `{}`),
	}}
	tools := &fakeTools{analyze: returning(rec)}

	NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

	if model.calls != 2 {
		t.Errorf("model called %d times, want the run to end at submit_plan", model.calls)
	}
	if tools.calls != 1 {
		t.Errorf("tool ran %d times, want only the analyze call", tools.calls)
	}
}

// A cpu-only change may not claim the combined allocation figure.
func TestSubmitPlanKeepsResourceSpecificSavings(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	var doc workloadEvidence
	if err := json.Unmarshal(rec.Data, &doc); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	w := doc.Workloads[0]
	if w.CandidateAllocationSavingsMonthly == nil {
		t.Fatal("fixture has no allocation figure to misuse")
	}
	p.ExpectedSavings = &plan.Value{
		Amount: *w.CandidateAllocationSavingsMonthly,
		Source: plan.EvidenceRef{EvidenceID: rec.ID, Path: "workloads.0.candidate_allocation_savings_monthly"},
	}

	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
	}}

	res, _ := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedInvalidPlan {
		t.Fatalf("termination = %q, want %q", res.Termination, TerminatedInvalidPlan)
	}
	if res.Plan != nil {
		t.Error("a plan failing savings validation must not be returned")
	}
	if model.calls != 2 {
		t.Errorf("model called %d times, want no retry after an invalid plan", model.calls)
	}
}

func TestInvalidPlanIsNotRetried(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	p.ExpectedSavings.Amount = 9999

	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		submits(p),
		submits(p),
	}}

	res, _ := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedInvalidPlan || res.Plan != nil {
		t.Fatalf("termination = %q with plan %v", res.Termination, res.Plan)
	}
	if model.calls != 2 {
		t.Errorf("model called %d times, want the run to end at the first invalid plan", model.calls)
	}
}

func TestMalformedTerminalArgumentsAreRecoverable(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse, call("id-plan", toolSubmitPlan, `{"plan":null}`)), nil
		},
		declines("recovered"),
	}}

	res, _ := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")

	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue past bad arguments", res.Termination)
	}
	if res.Plan != nil {
		t.Error("no plan should be accepted")
	}
}

func TestStopReasonsThatEndTheRun(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	tests := map[StopReason]struct {
		want    Termination
		wantErr bool
	}{
		StopMaxTokens:          {TerminatedTokenBudget, false},
		StopContextWindow:      {TerminatedTokenBudget, false},
		StopRefusal:            {TerminatedDeclined, false},
		StopPauseTurn:          {"", true},
		StopReason("invented"): {"", true},
	}

	for reason, want := range tests {
		// The turn carries a plan that would otherwise validate.
		model := &fakeModel{steps: []func(Request) (Response, error){
			callsTool(toolAnalyze, `{}`),
			func(Request) (Response, error) {
				r := turn(reason, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})))
				return r, nil
			},
		}}

		res, err := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")
		if (err != nil) != want.wantErr {
			t.Errorf("%s: err = %v, want error %v", reason, err, want.wantErr)
		}
		if res.Plan != nil {
			t.Errorf("%s: a plan was accepted from a turn that should not dispatch", reason)
		}
		if !want.wantErr && res.Termination != want.want {
			t.Errorf("%s: termination = %q, want %q", reason, res.Termination, want.want)
		}
	}
}

func TestTextOnlyTurnIsNudged(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopEndTurn, Block{Kind: BlockText, Text: "I am thinking about it"}), nil
		},
		declines("done"),
	}}

	res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue", res.Termination)
	}
	if model.calls != 2 {
		t.Errorf("model called %d times, want the nudge to produce a second turn", model.calls)
	}
}

// checkHistory asserts the protocol invariants on every history the model was
// actually handed, and that each one survives the SDK mapping.
func checkHistory(t *testing.T, model *fakeModel) {
	t.Helper()
	for n, req := range model.reqs {
		msgs := req.Messages
		if len(msgs) == 0 || msgs[0].Role != RoleUser {
			t.Fatalf("request %d: history does not open with a user message", n)
		}

		for i, m := range msgs {
			where := fmt.Sprintf("request %d message %d", n, i)
			if m.Role != RoleUser && m.Role != RoleAssistant {
				t.Errorf("%s: role %q", where, m.Role)
			}
			if len(m.Blocks) == 0 {
				t.Errorf("%s: no content", where)
			}

			ids := map[string]bool{}
			sawText := false
			for _, b := range m.Blocks {
				switch b.Kind {
				case BlockText:
					sawText = true
					if b.Call != nil || b.Result != nil {
						t.Errorf("%s: text block carries another payload", where)
					}
				case BlockToolCall:
					if m.Role != RoleAssistant {
						t.Errorf("%s: a %s message carries a tool call", where, m.Role)
					}
					if b.Call == nil {
						t.Fatalf("%s: tool call block with no call", where)
					}
					if b.Call.ID == "" {
						t.Errorf("%s: tool call with an empty id", where)
					}
					if ids[b.Call.ID] {
						t.Errorf("%s: duplicate call id", where)
					}
					ids[b.Call.ID] = true
					if !replayable(b.Call.Args) {
						t.Errorf("%s: tool call arguments cannot be replayed", where)
					}
				case BlockToolResult:
					if m.Role != RoleUser {
						t.Errorf("%s: a %s message carries a tool result", where, m.Role)
					}
					if sawText {
						t.Errorf("%s: a tool result follows text", where)
					}
				default:
					t.Errorf("%s: unsupported block kind %q", where, b.Kind)
				}
			}
		}

		for i, m := range msgs {
			calls := m.calls()
			if m.Role != RoleAssistant || len(calls) == 0 {
				continue
			}
			if i+1 >= len(msgs) {
				t.Fatalf("request %d: turn %d has calls and no answering message", n, i)
			}
			results := resultsIn(msgs[i+1])
			if len(results) != len(calls) {
				t.Fatalf("request %d: turn %d has %d calls answered by %d results",
					n, i, len(calls), len(results))
			}
			for j, c := range calls {
				if results[j].CallID != c.ID {
					t.Errorf("request %d: result %d answers %q, want %q", n, j, results[j].CallID, c.ID)
				}
			}
		}

		for i, m := range msgs {
			if m.Role != RoleUser || i == 0 {
				continue
			}
			answered := map[string]bool{}
			for _, c := range msgs[i-1].calls() {
				answered[c.ID] = true
			}
			for _, r := range resultsIn(m) {
				if !answered[r.CallID] {
					t.Errorf("request %d message %d: orphan result for %q", n, i, r.CallID)
				}
			}
		}

		assertSerializes(t, n, msgs)
	}
}

// Performs the adapter's mapping offline and checks the JSON it produces. This
// does not establish live API compatibility.
func assertSerializes(t *testing.T, n int, msgs []Message) {
	t.Helper()
	params := make([]anthropic.MessageParam, 0, len(msgs))
	for _, m := range msgs {
		blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Blocks))
		for _, b := range m.Blocks {
			switch b.Kind {
			case BlockText:
				blocks = append(blocks, anthropic.NewTextBlock(b.Text))
			case BlockToolCall:
				blocks = append(blocks, anthropic.NewToolUseBlock(b.Call.ID, b.Call.Args, b.Call.Name))
			case BlockToolResult:
				blocks = append(blocks, anthropic.NewToolResultBlock(b.Result.CallID, b.Result.Content, b.Result.IsError))
			}
		}
		if m.Role == RoleAssistant {
			params = append(params, anthropic.NewAssistantMessage(blocks...))
		} else {
			params = append(params, anthropic.NewUserMessage(blocks...))
		}
	}

	out, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("request %d: history does not serialize: %v", n, err)
	}

	var wire []struct {
		Role    string `json:"role"`
		Content []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
			IsError   *bool  `json:"is_error"`
		} `json:"content"`
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatalf("request %d: round trip failed: %v", n, err)
	}
	if len(wire) != len(msgs) {
		t.Fatalf("request %d: %d messages serialized, want %d", n, len(wire), len(msgs))
	}

	for i, m := range wire {
		if m.Role != string(msgs[i].Role) {
			t.Errorf("request %d message %d: role %q, want %q", n, i, m.Role, msgs[i].Role)
		}
		if len(m.Content) == 0 {
			t.Errorf("request %d message %d: empty content array", n, i)
		}
		for _, b := range m.Content {
			if b.Type == "tool_use" && b.ID == "" {
				t.Errorf("request %d message %d: tool_use with no id", n, i)
			}
			if b.Type == "tool_result" && b.ToolUseID == "" {
				t.Errorf("request %d message %d: tool_result with no tool_use_id", n, i)
			}
		}
	}

	for i := range wire {
		if i+1 >= len(wire) {
			continue
		}
		uses := map[string]bool{}
		for _, b := range wire[i].Content {
			if b.Type == "tool_use" {
				uses[b.ID] = true
			}
		}
		if len(uses) == 0 {
			continue
		}
		for _, b := range wire[i+1].Content {
			if b.Type == "tool_result" {
				delete(uses, b.ToolUseID)
			}
		}
		if len(uses) != 0 {
			t.Errorf("request %d message %d: %d tool_use blocks have no tool_result", n, i, len(uses))
		}
	}
}

func TestHistoryInvariantsHoldOnRealRuns(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	scenarios := map[string][]func(Request) (Response, error){
		"single call then plan": {
			callsTool(toolAnalyze, `{}`),
			submits(p),
		},
		"several calls then decline": {
			func(Request) (Response, error) {
				return turn(StopToolUse,
					Block{Kind: BlockText, Text: "looking"},
					call("id-1", toolAnalyze, `{}`),
					call("id-2", toolListWorkloads, `{}`),
				), nil
			},
			declines("done"),
		},
		"recoverable unknown tool": {
			func(Request) (Response, error) {
				return turn(StopToolUse, call("id-x", "kubectl", `{}`)), nil
			},
			declines("recovered"),
		},
		"recoverable mixed terminal": {
			func(Request) (Response, error) {
				return turn(StopToolUse,
					call("id-1", toolAnalyze, `{}`),
					call("id-2", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})),
				), nil
			},
			declines("recovered"),
		},
		"recoverable bad arguments": {
			callsTool(toolAnalyze, `{"nonsense":1}`),
			declines("recovered"),
		},
		"failed ledger read": {
			callsTool(toolGetEvidence, `{"evidence_id":"ffffffffffffffff"}`),
			declines("recovered"),
		},
		"text only turn": {
			func(Request) (Response, error) {
				return turn(StopEndTurn, Block{Kind: BlockText, Text: "thinking"}), nil
			},
			declines("done"),
		},
	}

	for name, steps := range scenarios {
		t.Run(name, func(t *testing.T) {
			model := &fakeModel{steps: steps}
			NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")
			checkHistory(t, model)
		})
	}
}

func TestRejectedTurnKeepsItsContentAndCorrelation(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse,
				Block{Kind: BlockText, Text: "submitting now"},
				call("id-1", toolAnalyze, `{}`),
				call("id-2", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p})),
			), nil
		},
		declines("recovered"),
	}}
	tools := &fakeTools{analyze: returning(rec)}

	NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

	if tools.calls != 0 {
		t.Errorf("an investigation tool ran %d times from a rejected mixed turn", tools.calls)
	}

	msgs := historyOf(model)
	assistant := msgs[1]
	if len(assistant.Blocks) != 3 || assistant.Blocks[0].Kind != BlockText {
		t.Fatalf("the rejected turn lost its content: %d blocks", len(assistant.Blocks))
	}
	results := resultsIn(msgs[2])
	if len(results) != 2 {
		t.Fatalf("%d results, want one per call", len(results))
	}
	for i, want := range []string{"id-1", "id-2"} {
		if results[i].CallID != want || !results[i].IsError {
			t.Errorf("result %d = %+v, want an error answering %q", i, results[i], want)
		}
	}
	checkHistory(t, model)
}

func submitArgs(t *testing.T, p *plan.Plan) string {
	t.Helper()
	return mustArgs(submitPlanInput{Plan: p})
}

func TestNestedPlanArgumentsRejectAmbiguity(t *testing.T) {
	_, p := evidenceAndPlan(t)
	good := submitArgs(t, p)
	bs := string(rune(92))

	tests := map[string]struct {
		args  string
		names string
	}{
		"duplicate nested key": {
			strings.Replace(good, `"id":"run-1"`, `"id":"run-1","id":"run-2"`, 1), "more than once"},
		"escaped duplicate nested key": {
			strings.Replace(good, `"id":"run-1"`, `"id":"run-1","`+bs+`u0069d":"run-2"`, 1), "more than once"},
		"case-variant nested key": {
			strings.Replace(good, `"id":"run-1"`, `"ID":"run-1"`, 1), "unknown field"},
		"unknown nested field": {
			strings.Replace(good, `"id":"run-1"`, `"id":"run-1","mystery":1`, 1), "unknown field"},
		"duplicate deeper key": {
			strings.Replace(good, `"kind":"Deployment"`, `"kind":"Deployment","kind":"StatefulSet"`, 1), "more than once"},
		"case-variant deeper key": {
			strings.Replace(good, `"namespace":"prod"`, `"Namespace":"prod"`, 1), "unknown field"},
		"duplicate evidence reference": {
			strings.Replace(good, `"evidence_id"`, `"evidence_id":"ffffffffffffffff","evidence_id"`, 1), "more than once"},
	}

	for name, tt := range tests {
		_, _, err := decodeArgs(ToolCall{ID: "x", Name: toolSubmitPlan, Args: json.RawMessage(tt.args)})
		if err == nil {
			t.Errorf("%s: expected rejection", name)
			continue
		}
		if !strings.Contains(err.Error(), tt.names) {
			t.Errorf("%s: error should name %q, got %v", name, tt.names, err)
		}
		if !strings.HasPrefix(err.Error(), toolSubmitPlan+":") {
			t.Errorf("%s: error should name the tool, got %v", name, err)
		}
	}
}

// A nested null is how a plan says a value is absent, so the top-level rule
// must not be applied recursively.
func TestNestedPlanArgumentsKeepLegitimateNulls(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	good := submitArgs(t, p)

	if !strings.Contains(good, `"memory_bytes":null`) {
		t.Fatalf("fixture carries no nullable null: %s", good)
	}

	arg, _, err := decodeArgs(ToolCall{ID: "x", Name: toolSubmitPlan, Args: json.RawMessage(good)})
	if err != nil {
		t.Fatalf("a plan with nullable nulls was rejected: %v", err)
	}
	if err := plan.Validate(arg.(*submitPlanInput).Plan, []plan.Evidence{rec}); err != nil {
		t.Errorf("the plan no longer validates: %v", err)
	}

	// The argument object itself still refuses a null.
	rejects(t, toolSubmitPlan, `{"plan":null}`, "null")
}

// decodeArgs decides shape; plan.Validate decides meaning.
func TestNestedPlanArgumentsLeaveSemanticsToTheValidator(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	good := submitArgs(t, p)

	tests := map[string]string{
		"null on a required field": strings.Replace(good,
			`"goal":"reduce cost without reliability risk"`, `"goal":null`, 1),
		"required field omitted": strings.Replace(good,
			`"goal":"reduce cost without reliability risk",`, ``, 1),
	}

	for name, args := range tests {
		arg, _, err := decodeArgs(ToolCall{ID: "x", Name: toolSubmitPlan, Args: json.RawMessage(args)})
		if err != nil {
			t.Errorf("%s: decodeArgs should accept the shape, got %v", name, err)
			continue
		}
		in := arg.(*submitPlanInput)
		if verr := plan.Validate(in.Plan, []plan.Evidence{rec}); verr == nil {
			t.Errorf("%s: plan.Validate accepted it", name)
		}
	}

	// A wrong nested type is a shape fault and is reported without the value.
	wrong := strings.Replace(good, `"schema_version":2`, `"schema_version":"ZZSENTINELZZ"`, 1)
	_, _, err := decodeArgs(ToolCall{ID: "x", Name: toolSubmitPlan, Args: json.RawMessage(wrong)})
	if err == nil {
		t.Fatal("expected a wrong nested type to be rejected")
	}
	if strings.Contains(err.Error(), "ZZSENTINELZZ") {
		t.Errorf("error echoes the submitted value: %v", err)
	}
}

func TestAmbiguousNestedPlanCannotBeAccepted(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	ambiguous := strings.Replace(submitArgs(t, p), `"id":"run-1"`, `"id":"run-1","id":"run-SMUGGLED"`, 1)

	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{}`),
		func(Request) (Response, error) {
			return turn(StopToolUse, call("id-plan", toolSubmitPlan, ambiguous)), nil
		},
		declines("recovered"),
	}}

	res, _ := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")

	if res.Plan != nil {
		t.Errorf("an ambiguous plan was accepted with id %q", res.Plan.ID)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue past bad arguments", res.Termination)
	}
	checkHistory(t, model)
}

func TestInvestigationToolsKeepExistingValidation(t *testing.T) {
	accept := []struct{ tool, args string }{
		{toolAnalyze, `{}`},
		{toolAnalyze, `{"period":"07d"}`},
		{toolReconcile, `{"days":0}`},
		{toolListWorkloads, `{"offset":0,"limit":0}`},
		{toolGetEvidence, `{"evidence_id":"aff32ab449774efe"}`},
	}
	for _, tt := range accept {
		if _, _, err := decodeFor(tt.tool, tt.args); err != nil {
			t.Errorf("%s %s: unexpected rejection %v", tt.tool, tt.args, err)
		}
	}

	reject := []struct{ tool, args, names string }{
		{toolAnalyze, `{"Period":"7d"}`, "unknown field"},
		{toolAnalyze, `{"period":"7d","period":"30d"}`, "more than once"},
		{toolAnalyze, `{"period":null}`, "null"},
		{toolAnalyze, `{"period":"7d"} {}`, "one JSON object"},
		{toolAnalyze, `{"period":"0d"}`, "period"},
		{toolReconcile, `{"provider":"gcp"}`, "provider"},
		{toolListWorkloads, `{"limit":26}`, "limit"},
	}
	for _, tt := range reject {
		rejects(t, tt.tool, tt.args, tt.names)
	}
}

// The API types tool_use input as a required object, so anything else ends the
// run however cleanly it would serialize.
func TestNonObjectToolInputEndsTheRun(t *testing.T) {
	rec, _ := evidenceAndPlan(t)

	tests := map[string]json.RawMessage{
		"nil":        nil,
		"empty":      json.RawMessage(``),
		"whitespace": json.RawMessage(`   `),
		"malformed":  json.RawMessage(`{not json`),
		"trailing":   json.RawMessage(`{} {}`),
		"array":      json.RawMessage(`[1,2]`),
		"string":     json.RawMessage(`"7d"`),
		"number":     json.RawMessage(`7`),
		"null":       json.RawMessage(`null`),
		"boolean":    json.RawMessage(`true`),
	}

	for name, args := range tests {
		model := &fakeModel{steps: []func(Request) (Response, error){
			func(Request) (Response, error) {
				return turn(StopToolUse,
					Block{Kind: BlockToolCall, Call: &ToolCall{ID: "a", Name: toolAnalyze, Args: args}}), nil
			},
			declines("never reached"),
		}}
		tools := &fakeTools{analyze: returning(rec)}

		res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")

		if !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: err = %v, want ErrProtocol", name, err)
		}
		if res.Termination != TerminatedProtocol {
			t.Errorf("%s: termination = %q, want %q", name, res.Termination, TerminatedProtocol)
		}
		if tools.calls != 0 || model.calls != 1 {
			t.Errorf("%s: %d tool calls and %d model calls, want 0 and 1", name, tools.calls, model.calls)
		}
		for _, m := range historyOf(model) {
			if m.Role == RoleAssistant {
				t.Errorf("%s: a non-replayable turn entered history", name)
			}
		}
	}
}

func TestObjectToolInputWithBadArgumentsStaysRecoverable(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		callsTool(toolAnalyze, `{"nonsense":1}`),
		declines("recovered"),
	}}
	tools := &fakeTools{}

	res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want the loop to continue", res.Termination)
	}
	if tools.calls != 0 {
		t.Errorf("tool ran %d times, want none", tools.calls)
	}

	msgs := historyOf(model)
	if msgs[1].Role != RoleAssistant {
		t.Fatal("the turn should have been recorded")
	}
	results := resultsIn(msgs[2])
	if len(results) != 1 || !results[0].IsError || results[0].CallID != "id-analyze" {
		t.Errorf("results = %+v, want one correlated error result", results)
	}
	checkHistory(t, model)
}

func TestToolCallBlockWithTextEndsTheRun(t *testing.T) {
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopToolUse, Block{
				Kind: BlockToolCall,
				Text: "about to look",
				Call: &ToolCall{ID: "a", Name: toolAnalyze, Args: json.RawMessage(`{}`)},
			}), nil
		},
		declines("never reached"),
	}}
	tools := &fakeTools{}

	res, err := NewRunner(model, tools, testBudget()).Run(context.Background(), "cut cost")
	if !errors.Is(err, ErrProtocol) || res.Termination != TerminatedProtocol {
		t.Errorf("err = %v, termination = %q", err, res.Termination)
	}
	if tools.calls != 0 || model.calls != 1 {
		t.Errorf("%d tool calls and %d model calls, want 0 and 1", tools.calls, model.calls)
	}
}

func TestProtocolDiagnosticsDoNotEchoProviderValues(t *testing.T) {
	tests := map[string]Response{
		"block kind": turn(StopToolUse, Block{Kind: BlockKind("ZZKINDZZ"), Text: "x"}),
		"stop reason": {
			Assistant:  Message{Role: RoleAssistant, Blocks: []Block{{Kind: BlockText, Text: "x"}}},
			StopReason: StopReason("ZZSTOPZZ"),
		},
	}

	for name, resp := range tests {
		model := &fakeModel{steps: []func(Request) (Response, error){
			func(Request) (Response, error) { return resp, nil },
		}}

		res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
		if err == nil {
			t.Fatalf("%s: expected a protocol error", name)
		}
		if !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: err = %v, want ErrProtocol", name, err)
		}
		if res.Termination != TerminatedProtocol {
			t.Errorf("%s: termination = %q, want %q", name, res.Termination, TerminatedProtocol)
		}
		for _, sentinel := range []string{"ZZKINDZZ", "ZZSTOPZZ"} {
			if strings.Contains(err.Error(), sentinel) {
				t.Errorf("%s: error echoes %s: %v", name, sentinel, err)
			}
			for _, rec := range res.Steps {
				if strings.Contains(rec.Error, sentinel) {
					t.Errorf("%s: step record echoes %s: %q", name, sentinel, rec.Error)
				}
			}
		}
	}
}

func TestSupportedStopReasonsKeepTheirTermination(t *testing.T) {
	rec, p := evidenceAndPlan(t)

	tests := map[StopReason]Termination{
		StopMaxTokens:     TerminatedTokenBudget,
		StopContextWindow: TerminatedTokenBudget,
		StopRefusal:       TerminatedDeclined,
	}

	for reason, want := range tests {
		model := &fakeModel{steps: []func(Request) (Response, error){
			callsTool(toolAnalyze, `{}`),
			func(Request) (Response, error) {
				return turn(reason, call("id-plan", toolSubmitPlan, mustArgs(submitPlanInput{Plan: p}))), nil
			},
		}}

		res, err := NewRunner(model, &fakeTools{analyze: returning(rec)}, testBudget()).Run(context.Background(), "cut cost")
		if err != nil {
			t.Errorf("%s: unexpected error %v", reason, err)
		}
		if res.Termination != want {
			t.Errorf("%s: termination = %q, want %q", reason, res.Termination, want)
		}
		if res.Plan != nil {
			t.Errorf("%s: a plan was accepted", reason)
		}
	}

	// pause_turn is unsupported and classifies as a protocol fault.
	model := &fakeModel{steps: []func(Request) (Response, error){
		func(Request) (Response, error) {
			return turn(StopPauseTurn, Block{Kind: BlockText, Text: "paused"}), nil
		},
	}}
	res, err := NewRunner(model, &fakeTools{}, testBudget()).Run(context.Background(), "cut cost")
	if !errors.Is(err, ErrProtocol) || res.Termination != TerminatedProtocol {
		t.Errorf("pause_turn: err = %v, termination = %q", err, res.Termination)
	}
}
