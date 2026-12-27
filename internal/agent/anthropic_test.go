package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"
)

type capture struct {
	Model     string            `json:"model"`
	MaxTokens int64             `json:"max_tokens"`
	Stream    bool              `json:"stream"`
	System    []map[string]any  `json:"system"`
	Tools     []json.RawMessage `json:"tools"`
	Messages  []struct {
		Role    string `json:"role"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   *bool           `json:"is_error"`
		} `json:"content"`
	} `json:"messages"`
}

// modelServer answers with reply and records what the adapter sent. A nil reply
// means the handler writes status instead.
func modelServer(t *testing.T, status int, reply string) (*AnthropicModel, *capture, *int32) {
	t.Helper()
	var sent capture
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"type":"error","error":{"type":"api_error","message":"synthetic"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		streamMessage(w, reply)
	}))
	t.Cleanup(srv.Close)
	m := NewAnthropicModel("test-key", loopbackOnly(t), option.WithBaseURL(srv.URL))
	return m, &sent, &calls
}

func sseEvent(w io.Writer, name, data string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
}

// streamMessage replays a whole Message as the events the API streams, so a
// fake still describes its reply once.
func streamMessage(w io.Writer, reply string) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(reply), &top); err != nil {
		// A malformed reply travels verbatim so the adapter still meets a decode failure.
		sseEvent(w, "message_start", fmt.Sprintf(`{"type":"message_start","message":%s}`, reply))
		return
	}

	var blocks []json.RawMessage
	_ = json.Unmarshal(top["content"], &blocks)
	head := make(map[string]json.RawMessage, len(top))
	for k, v := range top {
		head[k] = v
	}
	head["content"] = json.RawMessage("[]")
	start, _ := json.Marshal(head)
	sseEvent(w, "message_start", fmt.Sprintf(`{"type":"message_start","message":%s}`, start))

	for i, b := range blocks {
		sseEvent(w, "content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":%s}`, i, b))
		sseEvent(w, "content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
	}

	stop := json.RawMessage("null")
	if raw, ok := top["stop_reason"]; ok {
		stop = raw
	}
	out := json.RawMessage("0")
	var usage struct {
		OutputTokens json.RawMessage `json:"output_tokens"`
	}
	if err := json.Unmarshal(top["usage"], &usage); err == nil && usage.OutputTokens != nil {
		out = usage.OutputTokens
	}
	sseEvent(w, "message_delta", fmt.Sprintf(
		`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null},"usage":{"output_tokens":%s}}`,
		stop, out))
	sseEvent(w, "message_stop", `{"type":"message_stop"}`)
}

// eventServer answers with a verbatim event sequence, for streams a whole
// Message cannot describe.
func eventServer(t *testing.T, events string) *AnthropicModel {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, events)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropicModel("test-key", loopbackOnly(t), option.WithBaseURL(srv.URL))
}

func textReply(text string) string {
	return fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
		"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","stop_sequence":null,
		"usage":{"input_tokens":10,"output_tokens":3,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`, text)
}

func TestCompleteSerializesTheWholeHistory(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))

	history := []Message{
		userMessage(textBlock("cut cost")),
		{Role: RoleAssistant, Blocks: []Block{
			textBlock("checking"),
			{Kind: BlockToolCall, Call: &ToolCall{ID: "call_a", Name: toolAnalyze, Args: json.RawMessage(`{"period":"7d"}`)}},
			{Kind: BlockToolCall, Call: &ToolCall{ID: "call_b", Name: toolGetEvidence, Args: json.RawMessage(`{"evidence_id":"ffffffffffffffff"}`)}},
		}},
		userMessage(
			resultBlock("call_a", `{"ok":true}`, false),
			resultBlock("call_b", "evidence not in ledger", true),
		),
	}

	if _, err := m.Complete(context.Background(), Request{
		System:          systemPrompt,
		Messages:        history,
		Tools:           toolSpecs(),
		MaxOutputTokens: 1000,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	if len(sent.Messages) != 3 {
		t.Fatalf("%d messages sent, want 3", len(sent.Messages))
	}
	for i, want := range []string{"user", "assistant", "user"} {
		if sent.Messages[i].Role != want {
			t.Errorf("message %d role = %q, want %q", i, sent.Messages[i].Role, want)
		}
	}

	assistant := sent.Messages[1].Content
	wantKinds := []string{"text", "tool_use", "tool_use"}
	if len(assistant) != len(wantKinds) {
		t.Fatalf("assistant holds %d blocks, want %d", len(assistant), len(wantKinds))
	}
	for i, want := range wantKinds {
		if assistant[i].Type != want {
			t.Fatalf("assistant block %d is %q, want %q", i, assistant[i].Type, want)
		}
	}
	if assistant[1].ID != "call_a" || assistant[1].Name != toolAnalyze {
		t.Errorf("tool call identity lost: id=%q name=%q", assistant[1].ID, assistant[1].Name)
	}
	if string(assistant[1].Input) != `{"period":"7d"}` {
		t.Errorf("arguments were rewritten: %s", assistant[1].Input)
	}

	results := sent.Messages[2].Content
	if results[0].ToolUseID != "call_a" || results[1].ToolUseID != "call_b" {
		t.Errorf("result correlation lost: %q %q", results[0].ToolUseID, results[1].ToolUseID)
	}
	if results[0].IsError == nil || *results[0].IsError {
		t.Errorf("successful result marked as error")
	}
	if results[1].IsError == nil || !*results[1].IsError {
		t.Errorf("failed result lost its error flag")
	}
	if sent.MaxTokens != 1000 {
		t.Errorf("max_tokens = %d, want 1000", sent.MaxTokens)
	}
	if len(sent.System) == 0 || sent.System[0]["text"] != systemPrompt {
		t.Errorf("system prompt not sent")
	}
}

func TestCompleteSendsEveryToolSchema(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))
	if _, err := m.Complete(context.Background(), Request{
		Messages:        []Message{userMessage(textBlock("hi"))},
		Tools:           toolSpecs(),
		MaxOutputTokens: 100,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	if len(sent.Tools) != len(toolSpecs()) {
		t.Fatalf("%d tools sent, want %d", len(sent.Tools), len(toolSpecs()))
	}
	var names []string
	for _, raw := range sent.Tools {
		var tool struct {
			Name        string `json:"name"`
			InputSchema struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatalf("tool is not JSON: %v", err)
		}
		if tool.InputSchema.Type != "object" {
			t.Errorf("tool %q schema type = %q", tool.Name, tool.InputSchema.Type)
		}
		names = append(names, tool.Name)
	}
	for _, spec := range toolSpecs() {
		found := false
		for _, n := range names {
			if n == spec.Name {
				found = true
			}
		}
		if !found {
			t.Errorf("tool %q was not sent", spec.Name)
		}
	}

	// submit_plan carries the nested plan schema; losing it would let the model
	// guess the plan shape.
	for _, raw := range sent.Tools {
		var tool struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"properties"`
			} `json:"input_schema"`
		}
		json.Unmarshal(raw, &tool)
		if tool.Name != toolSubmitPlan {
			continue
		}
		nested := tool.InputSchema.Properties["plan"]
		if len(nested.Properties) == 0 {
			t.Fatalf("submit_plan lost its nested plan properties")
		}
		for _, want := range []string{"schema_version", "target", "expected_savings", "confidence"} {
			if _, ok := nested.Properties[want]; !ok {
				t.Errorf("plan schema is missing %q", want)
			}
		}
	}
}

func TestCompleteSendsThePrerequisiteContract(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))
	if _, err := m.Complete(context.Background(), Request{
		Messages:        []Message{userMessage(textBlock("hi"))},
		Tools:           toolSpecs(),
		MaxOutputTokens: 100,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	var checked bool
	for _, raw := range sent.Tools {
		// Properties stay raw: a nullable one serializes its type as
		// ["object","null"], which a string field could not decode.
		var tool struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"properties"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatalf("tool is not JSON: %v", err)
		}
		if tool.Name != toolSubmitPlan {
			continue
		}
		checked = true

		nested := tool.InputSchema.Properties["plan"]
		if !slices.Contains(nested.Required, "unsupported_prerequisites") {
			t.Errorf("unsupported_prerequisites is not required on the wire; required = %v", nested.Required)
		}

		rawField, ok := nested.Properties["unsupported_prerequisites"]
		if !ok {
			t.Fatal("the serialized plan schema has no unsupported_prerequisites")
		}
		var field struct {
			Description string `json:"description"`
			Type        string `json:"type"`
			Items       struct {
				Type string `json:"type"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rawField, &field); err != nil {
			t.Fatalf("decode unsupported_prerequisites: %v", err)
		}
		if field.Type != "array" || field.Items.Type != "string" {
			t.Errorf("unsupported_prerequisites = %s, want an array of strings", rawField)
		}

		// Wording may change; these three meanings may not. The model is told
		// which evidence field to copy, that all of it is copied, and that the
		// order is part of the copy.
		described := strings.ToLower(field.Description)
		for _, meaning := range []string{"not_collected", "every", "order"} {
			if !strings.Contains(described, meaning) {
				t.Errorf("description %q no longer conveys %q", field.Description, meaning)
			}
		}
	}
	if !checked {
		t.Fatal("submit_plan was not sent")
	}

	// A second copy of the list in the schema would silently stop matching the
	// evidence the day evidence.go changes, so the values must not appear.
	for _, raw := range sent.Tools {
		for _, value := range notCollected {
			if strings.Contains(string(raw), value) {
				t.Errorf("a serialized tool schema hardcodes the prerequisite value %q", value)
			}
		}
	}
}

// The validator picks the savings field from the resources proposed, so the
// schema must name all three or the model has to guess.
func TestCompleteSendsTheSavingsPathContract(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))
	if _, err := m.Complete(context.Background(), Request{
		Messages:        []Message{userMessage(textBlock("hi"))},
		Tools:           toolSpecs(),
		MaxOutputTokens: 100,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	var checked bool
	for _, raw := range sent.Tools {
		var tool struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Properties map[string]struct {
						Description string `json:"description"`
					} `json:"properties"`
				} `json:"properties"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatalf("tool is not JSON: %v", err)
		}
		if tool.Name != toolSubmitPlan {
			continue
		}
		checked = true

		described := tool.InputSchema.Properties["plan"].Properties["expected_savings"].Description
		for _, c := range []struct{ path, wants, rejects string }{
			{pathCPUSavings, "cpu_millicores", "memory_bytes"},
			{pathMemSavings, "memory_bytes", "cpu_millicores"},
			{pathAllocationSavings, "cpu_millicores and memory_bytes", ""},
		} {
			i := strings.Index(described, c.path)
			if i < 0 {
				t.Errorf("description %q does not name %q", described, c.path)
				continue
			}
			clause := described[i+len(c.path):]
			if end := strings.IndexAny(clause, ",."); end >= 0 {
				clause = clause[:end]
			}
			if !strings.Contains(clause, c.wants) {
				t.Errorf("%s is not tied to %s: %q", c.path, c.wants, clause)
			}
			if c.rejects != "" && strings.Contains(clause, c.rejects) {
				t.Errorf("%s is wrongly tied to %s: %q", c.path, c.rejects, clause)
			}
		}
	}
	if !checked {
		t.Fatal("submit_plan was not sent")
	}
}

// The prerequisite list lives at the record root, which a scoped investigation
// cannot reach with a whole-record read, so both tools have to say so.
func TestCompleteSendsTheEvidenceRetrievalContract(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))
	if _, err := m.Complete(context.Background(), Request{
		Messages:        []Message{userMessage(textBlock("hi"))},
		Tools:           toolSpecs(),
		MaxOutputTokens: 100,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	var path, prerequisites string
	for _, raw := range sent.Tools {
		var tool struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Description string `json:"description"`
					Properties  map[string]struct {
						Description string `json:"description"`
					} `json:"properties"`
				} `json:"properties"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatalf("tool is not JSON: %v", err)
		}
		switch tool.Name {
		case toolGetEvidence:
			path = tool.InputSchema.Properties["path"].Description
		case toolSubmitPlan:
			prerequisites = tool.InputSchema.Properties["plan"].Properties["unsupported_prerequisites"].Description
		}
	}

	for _, meaning := range []string{
		"whole record", "scoped", "workload evidence", "workloads array", "not_collected",
	} {
		if !strings.Contains(strings.ToLower(path), meaning) {
			t.Errorf("get_evidence path %q no longer conveys %q", path, meaning)
		}
	}
	for _, meaning := range []string{toolGetEvidence, "not_collected"} {
		if !strings.Contains(prerequisites, meaning) {
			t.Errorf("unsupported_prerequisites %q no longer conveys %q", prerequisites, meaning)
		}
	}
}

func TestCompleteReturnsToolCallsWithProviderIdentity(t *testing.T) {
	reply := `{"id":"msg_2","type":"message","role":"assistant","model":"m","content":[
		{"type":"text","text":"looking"},
		{"type":"tool_use","id":"toolu_live","name":"analyze","input":{"period":"30d"}}],
		"stop_reason":"tool_use","stop_sequence":null,
		"usage":{"input_tokens":5,"output_tokens":7,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`
	m, _, _ := modelServer(t, http.StatusOK, reply)

	resp, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 100,
	})
	if err != nil {
		t.Fatalf("Complete error = %v", err)
	}
	if resp.StopReason != StopToolUse {
		t.Errorf("stop reason = %q, want %q", resp.StopReason, StopToolUse)
	}
	if resp.Assistant.Role != RoleAssistant {
		t.Errorf("role = %q", resp.Assistant.Role)
	}
	calls := resp.Assistant.calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	if calls[0].ID != "toolu_live" {
		t.Errorf("provider id lost: %q", calls[0].ID)
	}
	if !replayable(calls[0].Args) {
		t.Errorf("arguments are not replayable: %s", calls[0].Args)
	}
}

func TestCompleteMapsEverySupportedStopReason(t *testing.T) {
	for _, want := range []StopReason{
		StopEndTurn, StopMaxTokens, StopSequence, StopToolUse,
		StopPauseTurn, StopRefusal, StopContextWindow,
	} {
		reply := fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"x"}],"stop_reason":%q,"stop_sequence":null,
			"usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`, want)
		m, _, _ := modelServer(t, http.StatusOK, reply)
		resp, err := m.Complete(context.Background(), Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		})
		if err != nil {
			t.Fatalf("stop reason %q: Complete error = %v", want, err)
		}
		if resp.StopReason != want {
			t.Errorf("stop reason = %q, want %q", resp.StopReason, want)
		}
	}
}

func TestCompleteRejectsUnsupportedContentBlocks(t *testing.T) {
	blocks := map[string]string{
		"thinking":          `{"type":"thinking","thinking":"hmm","signature":"sig"}`,
		"redacted_thinking": `{"type":"redacted_thinking","data":"zzz"}`,
		"server_tool_use":   `{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}`,
	}
	for name, block := range blocks {
		reply := fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"m",
			"content":[%s],"stop_reason":"end_turn","stop_sequence":null,
			"usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`, block)
		m, _, _ := modelServer(t, http.StatusOK, reply)
		if _, err := m.Complete(context.Background(), Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		}); err == nil {
			t.Errorf("%s block was accepted", name)
		}
	}
}

func TestCompleteCountsCacheTokensAsInput(t *testing.T) {
	cases := []struct {
		name                        string
		input, creation, read, want int64
	}{
		{"no cache", 100, 0, 0, 100},
		{"cache write", 50, 400, 0, 450},
		{"cache read", 50, 0, 900, 950},
		{"both", 10, 20, 30, 60},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reply := fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"m",
				"content":[{"type":"text","text":"x"}],"stop_reason":"end_turn","stop_sequence":null,
				"usage":{"input_tokens":%d,"output_tokens":7,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}}`,
				c.input, c.creation, c.read)
			m, _, _ := modelServer(t, http.StatusOK, reply)
			resp, err := m.Complete(context.Background(), Request{
				Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
			})
			if err != nil {
				t.Fatalf("Complete error = %v", err)
			}
			if resp.Usage.InputTokens != int(c.want) {
				t.Errorf("input tokens = %d, want %d", resp.Usage.InputTokens, c.want)
			}
			if resp.Usage.OutputTokens != 7 {
				t.Errorf("output tokens = %d, want 7", resp.Usage.OutputTokens)
			}
		})
	}
}

func TestCompleteRejectsNegativeUsage(t *testing.T) {
	reply := `{"id":"m","type":"message","role":"assistant","model":"m",
		"content":[{"type":"text","text":"x"}],"stop_reason":"end_turn","stop_sequence":null,
		"usage":{"input_tokens":-1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`
	m, _, _ := modelServer(t, http.StatusOK, reply)
	if _, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
	}); err == nil {
		t.Fatal("negative usage was accepted")
	}
}

func TestCompleteMakesOneRequestOnTransientFailure(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, 529} {
		m, _, calls := modelServer(t, status, "")
		if _, err := m.Complete(context.Background(), Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		}); err == nil {
			t.Fatalf("status %d was accepted", status)
		}
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Errorf("status %d produced %d requests, want exactly 1", status, got)
		}
	}
}

func TestCompleteRejectsMalformedAndTruncatedResponses(t *testing.T) {
	bodies := map[string]string{
		"not json":   `{nope`,
		"truncated":  `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"x"}`,
		"wrong role": `{"id":"m","type":"message","role":"user","model":"m","content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`,
	}
	for name, body := range bodies {
		m, _, _ := modelServer(t, http.StatusOK, body)
		if _, err := m.Complete(context.Background(), Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		}); err == nil {
			t.Errorf("%s response was accepted", name)
		}
	}
}

func sse(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		sseEvent(&b, pairs[i], pairs[i+1])
	}
	return b.String()
}

const streamOpen = `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant",` +
	`"model":"m","content":[],"stop_reason":null,"stop_sequence":null,` +
	`"usage":{"input_tokens":4,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`

// max_tokens carries the whole remaining output budget, which only a streamed
// request accepts.
func TestCompleteSendsTheWholeRemainingOutputBudget(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))

	budget := DefaultBudget().OutputTokens
	if _, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: budget,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}
	if sent.MaxTokens != int64(budget) {
		t.Errorf("max_tokens = %d, want the whole remaining budget %d", sent.MaxTokens, budget)
	}
	if !sent.Stream {
		t.Error("stream = false, want the request streamed")
	}
}

func TestCompleteAssemblesDeltaStreamedContent(t *testing.T) {
	m := eventServer(t, sse(
		"message_start", streamOpen,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"look"}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ing"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":0}`,
		"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"analyze","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"period\":"}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"30d\"}"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":1}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}`,
		"message_stop", `{"type":"message_stop"}`,
	))

	resp, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 100,
	})
	if err != nil {
		t.Fatalf("Complete error = %v", err)
	}
	if got := resp.Assistant.Blocks[0].Text; got != "looking" {
		t.Errorf("text = %q, want the deltas joined", got)
	}
	calls := resp.Assistant.calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	if calls[0].ID != "toolu_1" || calls[0].Name != toolAnalyze {
		t.Errorf("call identity = %q/%q", calls[0].ID, calls[0].Name)
	}
	if string(calls[0].Args) != `{"period":"30d"}` {
		t.Errorf("arguments = %s, want the partial JSON joined", calls[0].Args)
	}
	if !replayable(calls[0].Args) {
		t.Errorf("arguments are not replayable: %s", calls[0].Args)
	}
	if resp.StopReason != StopToolUse {
		t.Errorf("stop reason = %q, want %q", resp.StopReason, StopToolUse)
	}
	if resp.Usage.InputTokens != 4 || resp.Usage.OutputTokens != 9 {
		t.Errorf("usage = %+v, want the streamed totals", resp.Usage)
	}
}

func TestCompleteRejectsAStreamThatNeverEnds(t *testing.T) {
	toolOpen := `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"analyze","input":{}}}`
	partial := `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"period\":"}}`

	streams := map[string]string{
		"no events":           "",
		"opened only":         sse("message_start", streamOpen),
		"tool arguments cut":  sse("message_start", streamOpen, "content_block_start", toolOpen, "content_block_delta", partial),
		"no message_stop":     sse("message_start", streamOpen, "content_block_start", toolOpen, "content_block_stop", `{"type":"content_block_stop","index":0}`, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}`),
		"error mid stream":    sse("message_start", streamOpen, "error", `{"type":"error","error":{"type":"overloaded_error","message":"synthetic"}}`),
		"block index skipped": sse("message_start", streamOpen, "content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"x"}}`),
	}

	for name, events := range streams {
		t.Run(name, func(t *testing.T) {
			m := eventServer(t, events)
			resp, err := m.Complete(context.Background(), Request{
				Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 100,
			})
			if err == nil {
				t.Fatal("an incomplete stream was accepted")
			}
			if len(resp.Assistant.Blocks) != 0 || len(resp.Assistant.calls()) != 0 {
				t.Errorf("response carries %+v, want nothing for the loop to act on", resp.Assistant)
			}
		})
	}
}

// An incomplete stream must not reach a tool or a plan.
func TestRunnerExecutesNothingFromATruncatedStream(t *testing.T) {
	m := eventServer(t, sse(
		"message_start", streamOpen,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"analyze","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"period\":\"7d\"}"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":0}`,
	))
	tools := &fakeTools{}

	res, err := NewRunner(m, tools, integrationBudget()).Run(context.Background(), "reduce cost")
	if err == nil {
		t.Fatal("the run accepted a truncated stream")
	}
	if tools.calls != 0 {
		t.Errorf("%d tool calls ran, want none", tools.calls)
	}
	if res.Plan != nil || res.Termination == TerminatedPlan {
		t.Errorf("termination = %q with plan %v, want neither", res.Termination, res.Plan)
	}
}

// blockingServer parks a request until the test releases it, and reports when
// the request actually arrived. The release channel is owned by the test, so
// the handler always returns and Close can never wait on it.
func blockingServer(t *testing.T) (url string, inFlight <-chan struct{}, release func()) {
	t.Helper()
	arrived := make(chan struct{})
	released := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		select {
		case <-released:
		case <-r.Context().Done():
		}
	}))
	var releaseOnce sync.Once
	rel := func() { releaseOnce.Do(func() { close(released) }) }
	t.Cleanup(func() { rel(); srv.Close() })
	return srv.URL, arrived, rel
}

func TestCompleteHonoursCancellation(t *testing.T) {
	url, inFlight, release := blockingServer(t)
	m := NewAnthropicModel("test-key", loopbackOnly(t), option.WithBaseURL(url))

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := m.Complete(ctx, Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		})
		errc <- err
	}()

	// Cancel only once the request is provably in flight, so this exercises an
	// interrupted call rather than one that never started.
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("the request never reached the server")
	}
	cancel()

	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("cancelled call returned no error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want one matching context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Complete did not return after cancellation")
	}
	release()
}

func TestCompleteHonoursADeadline(t *testing.T) {
	url, inFlight, release := blockingServer(t)
	m := NewAnthropicModel("test-key", loopbackOnly(t), option.WithBaseURL(url))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := m.Complete(ctx, Request{
			Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
		})
		errc <- err
	}()

	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the server")
	}
	select {
	case err := <-errc:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want one matching context.DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Complete did not return after the deadline")
	}
	release()
}

func TestCompleteRefusesAnExhaustedOutputBudget(t *testing.T) {
	m, _, calls := modelServer(t, http.StatusOK, textReply("x"))
	if _, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 0,
	}); err == nil {
		t.Fatal("zero output budget was accepted")
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Errorf("%d requests made, want 0", got)
	}
}

func TestEstimateInputTokensGrowsWithTheRequest(t *testing.T) {
	m := NewAnthropicModel("test-key")
	small := Request{Messages: []Message{userMessage(textBlock("hi"))}}
	large := Request{
		System:   systemPrompt,
		Messages: []Message{userMessage(textBlock(strings.Repeat("workload ", 500)))},
		Tools:    toolSpecs(),
	}
	s, l := m.EstimateInputTokens(small), m.EstimateInputTokens(large)
	if s < 0 || l < 0 {
		t.Fatalf("estimates must not be negative: %d %d", s, l)
	}
	if l <= s {
		t.Errorf("larger request estimated %d, smaller %d", l, s)
	}
}

func TestAdapterSchemasMatchTheCanonicalContract(t *testing.T) {
	m, sent, _ := modelServer(t, http.StatusOK, textReply("ok"))
	if _, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, Tools: toolSpecs(), MaxOutputTokens: 10,
	}); err != nil {
		t.Fatalf("Complete error = %v", err)
	}

	wire := map[string]struct {
		Description string `json:"description"`
		InputSchema struct {
			Type                 string                    `json:"type"`
			Properties           map[string]map[string]any `json:"properties"`
			Required             []string                  `json:"required"`
			AdditionalProperties *bool                     `json:"additionalProperties"`
		} `json:"input_schema"`
	}{}
	for _, raw := range sent.Tools {
		var tool struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                    `json:"type"`
				Properties           map[string]map[string]any `json:"properties"`
				Required             []string                  `json:"required"`
				AdditionalProperties *bool                     `json:"additionalProperties"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatalf("tool is not JSON: %v", err)
		}
		wire[tool.Name] = struct {
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                    `json:"type"`
				Properties           map[string]map[string]any `json:"properties"`
				Required             []string                  `json:"required"`
				AdditionalProperties *bool                     `json:"additionalProperties"`
			} `json:"input_schema"`
		}{tool.Description, tool.InputSchema}
	}

	for _, spec := range toolSpecs() {
		got, ok := wire[spec.Name]
		if !ok {
			t.Errorf("%s was not sent", spec.Name)
			continue
		}
		if got.Description != spec.Description {
			t.Errorf("%s: description = %q", spec.Name, got.Description)
		}
		if got.InputSchema.Type != "object" {
			t.Errorf("%s: schema type = %q, want object", spec.Name, got.InputSchema.Type)
		}
		if got.InputSchema.AdditionalProperties == nil || *got.InputSchema.AdditionalProperties {
			t.Errorf("%s: additionalProperties did not reach the wire as false", spec.Name)
		}
		if !slices.Equal(got.InputSchema.Required, spec.InputSchema.Required) {
			t.Errorf("%s: required = %v, want %v", spec.Name, got.InputSchema.Required, spec.InputSchema.Required)
		}
		if len(got.InputSchema.Properties) != len(spec.InputSchema.Properties) {
			t.Errorf("%s: %d properties sent, want %d",
				spec.Name, len(got.InputSchema.Properties), len(spec.InputSchema.Properties))
		}
		for field, p := range spec.InputSchema.Properties {
			sentField, ok := got.InputSchema.Properties[field]
			if !ok {
				t.Errorf("%s: property %q is missing", spec.Name, field)
				continue
			}
			if want := normalise(propertyWire(p)); !reflect.DeepEqual(sentField, want) {
				t.Errorf("%s.%s\n  adapter sent %v\n  contract wants %v", spec.Name, field, sentField, want)
			}
		}
	}
}

func TestAdapterSchemaComparisonDetectsAnAlteredConstraint(t *testing.T) {
	provider := propertyOf(t, toolReconcile, "provider")
	days := propertyOf(t, toolReconcile, "days")
	namespace := propertyOf(t, toolAnalyze, "namespace")
	period := propertyOf(t, toolAnalyze, "period")
	evidence := propertyOf(t, toolSubmitPlan, "plan").Properties["expected_savings"]
	blockers := propertyOf(t, toolSubmitPlan, "plan").Properties["blockers"]

	mutations := map[string]struct{ original, altered Property }{
		"enum dropped":        {provider, Property{Type: provider.Type, Description: provider.Description}},
		"pattern changed":     {period, Property{Type: period.Type, Description: period.Description, Pattern: `^[0-9]+[smhdwy]$`}},
		"maxLength dropped":   {namespace, Property{Type: namespace.Type, Description: namespace.Description, Pattern: namespace.Pattern}},
		"zero minimum lost":   {days, Property{Type: days.Type, Description: days.Description, Maximum: days.Maximum}},
		"maximum changed":     {days, Property{Type: days.Type, Description: days.Description, Minimum: days.Minimum, Maximum: new(366)}},
		"nullable lost":       {evidence, Property{Type: evidence.Type, Description: evidence.Description, Properties: evidence.Properties, Required: evidence.Required}},
		"nested required cut": {evidence, Property{Type: evidence.Type, Description: evidence.Description, Nullable: evidence.Nullable, Properties: evidence.Properties}},
		"array items lost":    {blockers, Property{Type: blockers.Type, Description: blockers.Description}},
	}

	for name, m := range mutations {
		if reflect.DeepEqual(normalise(property(m.altered)), normalise(propertyWire(m.original))) {
			t.Errorf("%s: the adapter's serialization cannot tell the mutation from the original", name)
		}
	}
}

func TestAdapterAndCanonicalWriterAgreeOnEveryProperty(t *testing.T) {
	var checked int
	var walk func(path string, p Property)
	walk = func(path string, p Property) {
		checked++
		if got, want := normalise(property(p)), normalise(propertyWire(p)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s\n  adapter %v\n  canonical %v", path, got, want)
		}
		for name, child := range p.Properties {
			walk(path+"."+name, child)
		}
		if p.Items != nil {
			walk(path+"[]", *p.Items)
		}
	}
	for _, spec := range toolSpecs() {
		for field, p := range spec.InputSchema.Properties {
			walk(spec.Name+"."+field, p)
		}
	}
	if checked < 30 {
		t.Fatalf("only %d properties were compared, the walk is not reaching the nested plan", checked)
	}
	t.Logf("compared %d properties including nested", checked)
}
