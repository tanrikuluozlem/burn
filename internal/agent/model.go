package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tanrikuluozlem/burn/internal/plan"
)

// Local tools read the ledger; they do not reach the cluster.
const (
	toolListWorkloads = "list_workloads"
	toolGetEvidence   = "get_evidence"

	toolSubmitPlan = "submit_plan"
	toolDecline    = "decline"
)

// Model is the provider boundary; an adapter owns tokenization and decoding.
//
// Adapters must disable the SDK's automatic retries. Counting a retry in Usage
// is not enough: the step limit and deadline still see one call.
type Model interface {
	// EstimateInputTokens is advisory; reported usage is checked after the
	// call. A negative estimate ends the run.
	EstimateInputTokens(req Request) int

	// Complete honours ctx for cancellation and the deadline.
	Complete(ctx context.Context, req Request) (Response, error)
}

type Request struct {
	System          string
	Messages        []Message
	Tools           []ToolSpec
	MaxOutputTokens int
}

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type BlockKind string

const (
	BlockText       BlockKind = "text"
	BlockToolCall   BlockKind = "tool_call"
	BlockToolResult BlockKind = "tool_result"
)

// Block is one piece of a message. Exactly one payload is set, chosen by Kind.
type Block struct {
	Kind   BlockKind
	Text   string
	Call   *ToolCall
	Result *ToolResult
}

// Message keeps the provider's block order: a tool result is matched to its
// call by id, but the order is what the next request has to reproduce.
type Message struct {
	Role   Role
	Blocks []Block
}

// ToolCall carries the provider's own id. The loop never generates one, so an
// adapter can return results under the id the provider will recognise.
type ToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

func textBlock(text string) Block {
	return Block{Kind: BlockText, Text: text}
}

func resultBlock(callID, content string, isError bool) Block {
	return Block{Kind: BlockToolResult, Result: &ToolResult{CallID: callID, Content: content, IsError: isError}}
}

func userMessage(blocks ...Block) Message {
	return Message{Role: RoleUser, Blocks: blocks}
}

// calls lists the turn's tool calls in block order.
func (m Message) calls() []*ToolCall {
	var out []*ToolCall
	for _, b := range m.Blocks {
		if b.Kind == BlockToolCall && b.Call != nil {
			out = append(out, b.Call)
		}
	}
	return out
}

type ToolSpec struct {
	Name        string
	Description string
	InputSchema Schema
}

// Schema advertises the contract; decodeArgs enforces it. Properties also
// fixes the keys an argument object may carry.
type Schema struct {
	Properties map[string]Property
	Required   []string
}

// Minimum and Maximum are pointers because zero is a legitimate bound.
// Properties, Items and Nullable describe the plan; the other tools take flat
// arguments.
type Property struct {
	Type        string
	Description string
	Enum        []string
	Pattern     string
	Format      string
	MinLength   int
	MaxLength   int
	Minimum     *int
	Maximum     *int
	Properties  map[string]Property
	Required    []string
	Items       *Property
	Nullable    bool
}

// Response is the model's turn. Assistant is the only authoritative record of
// what it said; the loop appends it unchanged.
type Response struct {
	Assistant  Message
	StopReason StopReason
	Usage      Usage
}

type Usage struct {
	InputTokens  int
	OutputTokens int
}

type StopReason string

const (
	StopToolUse       StopReason = "tool_use"
	StopEndTurn       StopReason = "end_turn"
	StopSequence      StopReason = "stop_sequence"
	StopMaxTokens     StopReason = "max_tokens"
	StopContextWindow StopReason = "model_context_window_exceeded"
	StopRefusal       StopReason = "refusal"
	StopPauseTurn     StopReason = "pause_turn"
)

func knownTool(name string) bool {
	switch name {
	case toolAnalyze, toolSpot, toolReconcile, toolListWorkloads, toolGetEvidence,
		toolSubmitPlan, toolDecline:
		return true
	}
	return false
}

// Terminal tools end the run in process. They reach no cluster and grant
// nothing; submit_plan still goes through plan.Validate.
func terminalTool(name string) bool {
	return name == toolSubmitPlan || name == toolDecline
}

type submitPlanInput struct {
	Plan *plan.Plan `json:"plan"`
}

// Shape only. plan.Validate stays the authority on provenance and savings.
func (in *submitPlanInput) validate() error {
	if in.Plan == nil {
		return fmt.Errorf("%s: plan is required", toolSubmitPlan)
	}
	return nil
}

type declineInput struct {
	Reason string `json:"reason"`
}

func (in *declineInput) validate() error {
	if in.Reason == "" {
		return fmt.Errorf("%s: reason is required", toolDecline)
	}
	return nil
}

func toolNames() string {
	specs := toolSpecs()
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

// "" is accepted because it selects the same default as omitting the key.
const (
	patternNamespace = `^$|^` + reDNSLabel + `$`
	patternName      = `^$|^` + reDNSSubdomain + `$`
	patternEvidence  = `^[0-9a-f]{16}$`
)

// Mirrors the levels plan.Validate accepts.
var confidenceLevels = []string{"low", "medium", "high"}

const (

	// One to four digits, nonzero. Leading zeros kept: 07d has always worked.
	patternPeriod = `^$|^(0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})[smhdwy]$`
)

func periodProperty() Property {
	return Property{
		Type:        "string",
		Description: "Measurement window such as 1h, 7d or 30d. Omit for the configured default.",
		Pattern:     patternPeriod,
	}
}

func namespaceProperty() Property {
	return Property{
		Type:        "string",
		Description: "Kubernetes namespace. Omit for the whole cluster.",
		Pattern:     patternNamespace,
		MaxLength:   maxNamespaceLen,
	}
}

func toolSpecs() []ToolSpec {
	return []ToolSpec{
		{toolAnalyze, "Collect cluster cost, savings and workload evidence.", Schema{
			Properties: map[string]Property{
				"namespace": namespaceProperty(),
				"period":    periodProperty(),
			},
		}},
		{toolSpot, "Collect spot readiness evidence.", Schema{
			Properties: map[string]Property{"period": periodProperty()},
		}},
		{toolReconcile, "Collect billing reconciliation evidence.", Schema{
			Properties: map[string]Property{
				"provider": {
					Type:        "string",
					Description: "Billing provider. Omit to detect it from the cluster.",
					Enum:        []string{"", providerAWS, providerAzure},
				},
				"days": {
					Type:        "integer",
					Description: "Days of billing data. Omit or use 0 for the default.",
					Minimum:     new(0),
					Maximum:     new(maxReconcileDays),
				},
			},
		}},
		{toolListWorkloads, "Page through workloads already in the ledger.", Schema{
			Properties: map[string]Property{
				"namespace": namespaceProperty(),
				"kind": {
					Type:        "string",
					Description: "Workload kind recorded in the ledger, such as Deployment.",
				},
				"name": {
					Type:        "string",
					Description: "Workload name.",
					Pattern:     patternName,
					MaxLength:   maxNameLen,
				},
				"offset": {
					Type:        "integer",
					Description: "Index of the first workload to return.",
					Minimum:     new(0),
				},
				"limit": {
					Type:        "integer",
					Description: "Workloads per page. Omit or use 0 for the default.",
					Minimum:     new(0),
					Maximum:     new(maxWorkloadPage),
				},
			},
		}},
		{toolGetEvidence, "Read one field path of one evidence record.", Schema{
			Properties: map[string]Property{
				"evidence_id": {
					Type:        "string",
					Description: "Evidence id returned by an earlier tool call.",
					Pattern:     patternEvidence,
				},
				"path": {
					Type:        "string",
					Description: "Dot-separated field path. Omitting it reads the whole record, which a scoped investigation refuses on workload evidence along with the whole workloads array; name a top-level field such as not_collected or a single workloads.<index> instead.",
				},
			},
			Required: []string{"evidence_id"},
		}},
		{toolSubmitPlan, "Submit a finished plan and end the run. The plan is validated against the evidence ledger.", Schema{
			Properties: map[string]Property{"plan": planProperty()},
			Required:   []string{"plan"},
		}},
		{toolDecline, "End the run without a plan.", Schema{
			Properties: map[string]Property{
				"reason": {
					Type:        "string",
					Description: "Why the evidence does not support a plan.",
					MinLength:   1,
				},
			},
			Required: []string{"reason"},
		}},
	}
}

func valueProperty(desc string) Property {
	return Property{
		Type:        "object",
		Description: desc,
		Nullable:    true,
		Properties: map[string]Property{
			"amount": {Type: "number", Description: "The figure the evidence holds."},
			"source": {
				Type:        "object",
				Description: "Where the figure was read.",
				Properties: map[string]Property{
					"evidence_id": {Type: "string", Description: "Evidence id from a tool result.", Pattern: patternEvidence},
					"path":        {Type: "string", Description: "Dot-separated field path within that record.", MinLength: 1},
				},
				Required: []string{"evidence_id", "path"},
			},
		},
		Required: []string{"amount", "source"},
	}
}

func resourcesProperty(desc string) Property {
	return Property{
		Type:        "object",
		Description: desc,
		Properties: map[string]Property{
			"cpu_millicores": valueProperty("CPU in millicores, or null."),
			"memory_bytes":   valueProperty("Memory in bytes, or null."),
		},
	}
}

func stringList(desc string) Property {
	return Property{Type: "array", Description: desc, Items: &Property{Type: "string"}}
}

// planProperty mirrors plan.Plan so the model is told the shape. It is not a
// second validator: plan.Validate decides what is acceptable.
func planProperty() Property {
	return Property{
		Type:        "object",
		Description: "The investigation plan. Every figure must cite evidence already returned by a tool call.",
		Properties: map[string]Property{
			"schema_version": {
				Type:        "integer",
				Description: "Plan schema version.",
				Minimum:     new(plan.SchemaVersion),
				Maximum:     new(plan.SchemaVersion),
			},
			"id":         {Type: "string", Description: "Identifier for this plan.", MinLength: 1},
			"created_at": {Type: "string", Description: "RFC 3339 timestamp.", Format: "date-time"},
			"goal":       {Type: "string", Description: "What the plan is trying to achieve.", MinLength: 1},
			"readiness": {
				Type:        "string",
				Description: "Only investigation is supported; execution prerequisites are not collected.",
				Enum:        []string{plan.ReadinessInvestigation},
			},
			"target": {
				Type:        "object",
				Description: "The workload the plan is about.",
				Properties: map[string]Property{
					"kind":      {Type: "string", Description: "Workload kind.", MinLength: 1},
					"namespace": {Type: "string", Description: "Namespace.", Pattern: patternNamespace, MaxLength: maxNamespaceLen},
					"name":      {Type: "string", Description: "Workload name.", Pattern: patternName, MaxLength: maxNameLen},
				},
				Required: []string{"kind", "namespace", "name"},
			},
			"current":  resourcesProperty("Requests the workload has now."),
			"proposed": resourcesProperty("Requests the plan proposes."),
			"expected_savings": valueProperty(
				"Monthly saving, citing the evidence field that prices exactly the resources proposed: " +
					pathCPUSavings + " when proposed sets only cpu_millicores, " +
					pathMemSavings + " when it sets only memory_bytes, " +
					pathAllocationSavings + " when it sets both cpu_millicores and memory_bytes."),
			"confidence": {
				Type:        "string",
				Description: "Confidence in the plan.",
				Enum:        confidenceLevels,
			},
			"blockers":                  stringList("Blockers copied from the cited workload."),
			"unsupported_prerequisites": stringList("Every entry of the cited evidence's not_collected, copied in the same order. Read it with get_evidence at path not_collected."),
		},
		Required: []string{"schema_version", "id", "created_at", "goal", "readiness", "target",
			"confidence", "unsupported_prerequisites"},
	}
}

func schemaFor(tool string) (Schema, bool) {
	for _, s := range toolSpecs() {
		if s.Name == tool {
			return s.InputSchema, true
		}
	}
	return Schema{}, false
}
