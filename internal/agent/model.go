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

type Message struct {
	Role    string
	Content string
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
type Property struct {
	Type        string
	Description string
	Enum        []string
	Pattern     string
	MaxLength   int
	Minimum     *int
	Maximum     *int
}

type Response struct {
	Decision Decision
	Usage    Usage
}

type Usage struct {
	InputTokens  int
	OutputTokens int
}

type ToolCall struct {
	Name string
	Args json.RawMessage
}

type DecisionKind string

const (
	DecisionTools   DecisionKind = "tools"
	DecisionPlan    DecisionKind = "plan"
	DecisionDecline DecisionKind = "decline"
)

// Decision is the only shape the loop accepts from a model. ToolCalls is a
// slice so parallel calls need no interface change; the loop runs them in order.
type Decision struct {
	Kind      DecisionKind
	ToolCalls []ToolCall
	Plan      *plan.Plan
	Reason    string
}

// Validate rejects malformed decisions. More than one payload is ambiguous
// even when one of them is well formed.
func (d Decision) Validate() error {
	payloads := 0
	if len(d.ToolCalls) > 0 {
		payloads++
	}
	if d.Plan != nil {
		payloads++
	}
	if d.Reason != "" {
		payloads++
	}
	if payloads > 1 {
		return fmt.Errorf("decision carries %d payloads, want one", payloads)
	}

	switch d.Kind {
	case DecisionTools:
		if len(d.ToolCalls) == 0 {
			return fmt.Errorf("decision %q has no tool calls", d.Kind)
		}
		for _, c := range d.ToolCalls {
			if !knownTool(c.Name) {
				// This reaches the model, so the name it supplied stays out.
				return fmt.Errorf("unknown tool, expected one of %s", toolNames())
			}
		}
	case DecisionPlan:
		if d.Plan == nil {
			return fmt.Errorf("decision %q has no plan", d.Kind)
		}
	case DecisionDecline:
		if d.Reason == "" {
			return fmt.Errorf("decision %q has no reason", d.Kind)
		}
	default:
		return fmt.Errorf("unknown decision %q", d.Kind)
	}
	return nil
}

func knownTool(name string) bool {
	switch name {
	case toolAnalyze, toolSpot, toolReconcile, toolListWorkloads, toolGetEvidence:
		return true
	}
	return false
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
					Description: "Dot-separated field path. Omit for the whole record.",
				},
			},
			Required: []string{"evidence_id"},
		}},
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
