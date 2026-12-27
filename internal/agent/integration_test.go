package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/tanrikuluozlem/burn/internal/plan"
)

// scriptedAPI serves one reply per request from a script, over real HTTP, and
// keeps every request body so the history the adapter sent can be inspected.
type scriptedAPI struct {
	mu       sync.Mutex
	bodies   []map[string]any
	reply    func(turn int, body map[string]any) string
	requests int
}

func newScriptedAPI(t *testing.T, reply func(turn int, body map[string]any) string) (*scriptedAPI, *AnthropicModel) {
	t.Helper()
	api := &scriptedAPI{reply: reply}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request %d is not JSON: %v", api.requests, err)
		}
		api.mu.Lock()
		turn := api.requests
		api.requests++
		api.bodies = append(api.bodies, body)
		api.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		streamMessage(w, api.reply(turn, body))
	}))
	t.Cleanup(srv.Close)
	return api, NewAnthropicModel("test-key", loopbackOnly(t), option.WithBaseURL(srv.URL))
}

func (a *scriptedAPI) body(i int) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bodies[i]
}

func (a *scriptedAPI) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests
}

// The real estimator counts the full tool schemas, roughly 1.7k tokens before
// any conversation, so these runs need a budget sized like production rather
// than the minimal one the unit tests use.
func integrationBudget() Budget {
	return Budget{Steps: 10, InputTokens: 50_000, OutputTokens: 8_000, WallClock: time.Minute, RetriesPerCall: 2}
}

func apiToolUse(id, name, args string) string {
	return fmt.Sprintf(`{"id":"msg","type":"message","role":"assistant","model":"m","content":[
		{"type":"tool_use","id":%q,"name":%q,"input":%s}],
		"stop_reason":"tool_use","stop_sequence":null,
		"usage":{"input_tokens":12,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`,
		id, name, args)
}

// evidenceIDFromBody reads the id the tool reported back, so the scripted model
// cites evidence it actually saw rather than a constant.
func evidenceIDFromBody(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body["messages"])
	if err != nil {
		t.Fatalf("marshal messages: %v", err)
	}
	var msgs []struct {
		Content []struct {
			Type    string `json:"type"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	for _, m := range msgs {
		for _, c := range m.Content {
			if c.Type != "tool_result" {
				continue
			}
			for _, block := range c.Content {
				if _, after, ok := strings.Cut(block.Text, plan.WorkloadsTool+"="); ok {
					return strings.TrimRight(strings.Fields(after)[0], "];,")
				}
			}
		}
	}
	return ""
}

func TestEndToEndInvestigationProducesAValidatedPlan(t *testing.T) {
	rec, want := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}

	api, model := newScriptedAPI(t, func(turn int, body map[string]any) string {
		switch turn {
		case 0:
			return apiToolUse("toolu_analyze", toolAnalyze, `{"period":"7d"}`)
		default:
			id := evidenceIDFromBody(t, body)
			if id != rec.ID {
				t.Errorf("model was shown evidence id %q, want %q", id, rec.ID)
			}
			args, err := json.Marshal(submitPlanInput{Plan: want})
			if err != nil {
				t.Fatalf("marshal plan: %v", err)
			}
			return apiToolUse("toolu_submit", toolSubmitPlan, string(args))
		}
	})

	res, err := NewRunner(model, tools, integrationBudget()).Run(context.Background(), "reduce cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if res.Termination != TerminatedPlan || res.Plan == nil {
		t.Fatalf("termination = %q with plan %v, want a validated plan", res.Termination, res.Plan)
	}
	if res.Plan.Target.Name != want.Target.Name {
		t.Errorf("plan target = %q, want %q", res.Plan.Target.Name, want.Target.Name)
	}
	if len(res.Ledger) != 1 || res.Ledger[0].ID != rec.ID {
		t.Errorf("ledger = %v, want the single collected record", res.Ledger)
	}
	if res.Spent.ModelCalls != api.count() {
		t.Errorf("accounted %d model calls, server saw %d", res.Spent.ModelCalls, api.count())
	}

	// The second request must replay the first turn and answer it by id.
	second := api.body(1)
	msgs, _ := json.Marshal(second["messages"])
	var wire []struct {
		Role    string `json:"role"`
		Content []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			ToolUseID string `json:"tool_use_id"`
			IsError   *bool  `json:"is_error"`
		} `json:"content"`
	}
	if err := json.Unmarshal(msgs, &wire); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if len(wire) != 3 {
		t.Fatalf("replay held %d messages, want goal, assistant turn and results", len(wire))
	}
	for i, want := range []string{"user", "assistant", "user"} {
		if wire[i].Role != want {
			t.Errorf("replayed message %d role = %q, want %q", i, wire[i].Role, want)
		}
	}
	if wire[1].Content[0].Type != "tool_use" || wire[1].Content[0].ID != "toolu_analyze" {
		t.Errorf("native tool id lost on replay: %+v", wire[1].Content[0])
	}
	if wire[2].Content[0].ToolUseID != "toolu_analyze" {
		t.Errorf("result correlation lost: %q", wire[2].Content[0].ToolUseID)
	}
	if wire[2].Content[0].IsError == nil || *wire[2].Content[0].IsError {
		t.Errorf("successful collection was marked as an error")
	}
}

func TestEndToEndRejectsAFinanciallyInvalidPlan(t *testing.T) {
	rec, p := evidenceAndPlan(t)
	// Cite the savings figure but propose a different number, so the plan is
	// internally consistent yet unsupported by the evidence it points at.
	inflated := *p
	savings := *p.ExpectedSavings
	savings.Amount += 1000
	inflated.ExpectedSavings = &savings

	tools := &fakeTools{analyze: returning(rec)}
	_, model := newScriptedAPI(t, func(turn int, body map[string]any) string {
		if turn == 0 {
			return apiToolUse("toolu_analyze", toolAnalyze, `{"period":"7d"}`)
		}
		args, err := json.Marshal(submitPlanInput{Plan: &inflated})
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		return apiToolUse("toolu_submit", toolSubmitPlan, string(args))
	})

	res, err := NewRunner(model, tools, integrationBudget()).Run(context.Background(), "reduce cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if res.Termination != TerminatedInvalidPlan {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedInvalidPlan)
	}
	if res.Plan != nil {
		t.Errorf("a rejected plan was returned: %+v", res.Plan)
	}
}

// Usage now arrives as accumulated stream events rather than one response body,
// so the per-turn figures must still sum across the run.
func TestEndToEndAccountsTokensAcrossStreamedTurns(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	api, model := newScriptedAPI(t, func(turn int, body map[string]any) string {
		if turn == 0 {
			return apiToolUse("toolu_analyze", toolAnalyze, `{"period":"7d"}`)
		}
		return apiToolUse("toolu_decline", toolDecline, `{"reason":"the evidence does not support a change"}`)
	})

	res, err := NewRunner(model, tools, integrationBudget()).Run(context.Background(), "reduce cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	turns := api.count()
	if turns < 2 {
		t.Fatalf("%d model calls, want the run to span several turns", turns)
	}
	// apiToolUse reports 12 input and 5 output tokens per turn.
	if want := turns * 12; res.Spent.InputTokens != want {
		t.Errorf("input tokens = %d, want %d across %d turns", res.Spent.InputTokens, want, turns)
	}
	if want := turns * 5; res.Spent.OutputTokens != want {
		t.Errorf("output tokens = %d, want %d across %d turns", res.Spent.OutputTokens, want, turns)
	}
}

func TestEndToEndDeclinesSafely(t *testing.T) {
	rec, _ := evidenceAndPlan(t)
	tools := &fakeTools{analyze: returning(rec)}
	_, model := newScriptedAPI(t, func(turn int, body map[string]any) string {
		if turn == 0 {
			return apiToolUse("toolu_analyze", toolAnalyze, `{"period":"7d"}`)
		}
		return apiToolUse("toolu_decline", toolDecline, `{"reason":"the evidence does not support a change"}`)
	})

	res, err := NewRunner(model, tools, integrationBudget()).Run(context.Background(), "reduce cost")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if res.Termination != TerminatedDeclined {
		t.Errorf("termination = %q, want %q", res.Termination, TerminatedDeclined)
	}
	if res.Plan != nil {
		t.Errorf("a declined run returned a plan: %+v", res.Plan)
	}
}
