package agent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/plan"
)

func TestDecisionValidate(t *testing.T) {
	call := ToolCall{Name: toolAnalyze, Args: json.RawMessage(`{}`)}

	tests := []struct {
		name     string
		decision Decision
		wantErr  string
	}{
		{"tools", Decision{Kind: DecisionTools, ToolCalls: []ToolCall{call}}, ""},
		{"plan", Decision{Kind: DecisionPlan, Plan: &plan.Plan{}}, ""},
		{"decline", Decision{Kind: DecisionDecline, Reason: "no usable evidence"}, ""},

		{"unknown kind", Decision{Kind: "think"}, "unknown decision"},
		{"empty kind", Decision{}, "unknown decision"},
		{"tools without calls", Decision{Kind: DecisionTools}, "no tool calls"},
		{"plan without plan", Decision{Kind: DecisionPlan}, "no plan"},
		{"decline without reason", Decision{Kind: DecisionDecline}, "no reason"},
		{
			"tool not on the allowlist",
			Decision{Kind: DecisionTools, ToolCalls: []ToolCall{{Name: "kubectl"}}},
			"unknown tool",
		},
		{
			"two payloads",
			Decision{Kind: DecisionPlan, Plan: &plan.Plan{}, ToolCalls: []ToolCall{call}},
			"carries 2 payloads",
		},
	}

	for _, tt := range tests {
		err := tt.decision.Validate()
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tt.name, err)
		case tt.wantErr != "" && err == nil:
			t.Errorf("%s: expected an error naming %q", tt.name, tt.wantErr)
		case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
			t.Errorf("%s: error %q does not name %q", tt.name, err, tt.wantErr)
		}
	}
}

func TestDecisionAcceptsSeveralToolCalls(t *testing.T) {
	d := Decision{Kind: DecisionTools, ToolCalls: []ToolCall{
		{Name: toolAnalyze}, {Name: toolSpot}, {Name: toolListWorkloads},
	}}
	if err := d.Validate(); err != nil {
		t.Errorf("Validate() error = %v", err)
	}
}

func TestToolSpecsCoverTheAllowlist(t *testing.T) {
	for _, s := range toolSpecs() {
		if !knownTool(s.Name) {
			t.Errorf("advertised tool %q is not on the allowlist", s.Name)
		}
	}
	if !knownTool(toolReconcile) || knownTool(toolWorkloads) {
		t.Error("allowlist should hold the three cluster tools, not the evidence name")
	}
}

// schemaAccepts evaluates the advertised constraints the way a provider would.
func schemaAccepts(p Property, raw string) bool {
	if p.Enum != nil && !slices.Contains(p.Enum, raw) {
		return false
	}
	if p.Pattern != "" && !regexp.MustCompile(p.Pattern).MatchString(raw) {
		return false
	}
	if p.MaxLength > 0 && len(raw) > p.MaxLength {
		return false
	}
	return true
}

func schemaAcceptsNumber(p Property, n int) bool {
	if p.Minimum != nil && n < *p.Minimum {
		return false
	}
	if p.Maximum != nil && n > *p.Maximum {
		return false
	}
	return true
}

func propertyOf(t *testing.T, tool, field string) Property {
	t.Helper()
	schema, ok := schemaFor(tool)
	if !ok {
		t.Fatalf("no schema for %q", tool)
	}
	p, ok := schema.Properties[field]
	if !ok {
		t.Fatalf("%s has no %q property", tool, field)
	}
	return p
}

func TestEveryToolAdvertisesASchema(t *testing.T) {
	for _, s := range toolSpecs() {
		if len(s.InputSchema.Properties) == 0 {
			t.Errorf("%s advertises no properties", s.Name)
		}
		for field, p := range s.InputSchema.Properties {
			if p.Type != "string" && p.Type != "integer" {
				t.Errorf("%s.%s has type %q", s.Name, field, p.Type)
			}
			if p.Description == "" {
				t.Errorf("%s.%s has no description", s.Name, field)
			}
			if p.Pattern != "" {
				if _, err := regexp.Compile(p.Pattern); err != nil {
					t.Errorf("%s.%s pattern does not compile: %v", s.Name, field, err)
				}
			}
		}
		for _, field := range s.InputSchema.Required {
			if _, ok := s.InputSchema.Properties[field]; !ok {
				t.Errorf("%s requires %q, which it does not declare", s.Name, field)
			}
		}
	}
}

// The scan refuses any key the schema does not declare, so the lists must match.
func TestSchemaPropertiesAreTheAcceptedKeys(t *testing.T) {
	tests := map[string]any{
		toolAnalyze:       &AnalyzeInput{},
		toolSpot:          &SpotInput{},
		toolReconcile:     &ReconcileInput{},
		toolListWorkloads: &workloadQuery{},
		toolGetEvidence:   &evidenceQuery{},
	}

	for tool, input := range tests {
		schema, ok := schemaFor(tool)
		if !ok {
			t.Errorf("%s: no schema", tool)
			continue
		}

		tags := map[string]bool{}
		rt := reflect.TypeOf(input).Elem()
		for i := range rt.NumField() {
			name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			if name == "" {
				t.Errorf("%s: field %s has no json tag", tool, rt.Field(i).Name)
				continue
			}
			tags[name] = true
		}

		for field := range schema.Properties {
			if !tags[field] {
				t.Errorf("%s advertises %q with no matching json tag", tool, field)
			}
		}
		for tag := range tags {
			if _, ok := schema.Properties[tag]; !ok {
				t.Errorf("%s accepts %q with no matching schema property", tool, tag)
			}
		}
	}
}

func TestSchemaAndValidatorAgreeOnStrings(t *testing.T) {
	tests := []struct {
		tool, field string
		values      []string
		check       func(string) error
	}{
		{toolAnalyze, "namespace",
			[]string{"", "prod", "a", "kube-system", "x-1", "NOT_A_NS!", "-lead", "trail-", "a..b",
				strings.Repeat("a", 63), strings.Repeat("a", 64), "Prod", "pr od"},
			func(v string) error { return checkNamespace(toolAnalyze, v) }},
		{toolListWorkloads, "name",
			[]string{"", "api", "api.v2", "a-b.c-d", "API", "a..b", ".api", "api.",
				strings.Repeat("a", 253), strings.Repeat("a", 254)},
			func(v string) error { return checkWorkloadName(toolListWorkloads, v) }},
		{toolAnalyze, "period",
			[]string{"", "7d", "07d", "007d", "0007d", "00007d", "0d", "00d", "0s", "9999y",
				"10000d", "7x", "7", "d", "-7d", "7D", " 7d", "7d ", "0.5d", "1e3d", "1h", "7s", "1w", "30m"},
			func(v string) error { return checkPeriod(toolAnalyze, v) }},
		{toolReconcile, "provider",
			[]string{"", "aws", "azure", "AWS", "Azure", "gcp", " aws ", "../azure"},
			func(v string) error { return (&ReconcileInput{Provider: v}).validate() }},
		{toolGetEvidence, "evidence_id",
			[]string{"", "aff32ab449774efe", "AFF32AB449774EFE", "aff32ab449774ef", "aff32ab449774efef", "zzz2ab449774efe"},
			func(v string) error { return (&evidenceQuery{EvidenceID: v}).validate() }},
	}

	for _, tt := range tests {
		p := propertyOf(t, tt.tool, tt.field)
		for _, v := range tt.values {
			bySchema := schemaAccepts(p, v)
			byValidator := tt.check(v) == nil
			if bySchema != byValidator {
				t.Errorf("%s.%s %q: schema accepts=%v, validator accepts=%v",
					tt.tool, tt.field, v, bySchema, byValidator)
			}
		}
	}
}

func TestSchemaAndValidatorAgreeOnNumbers(t *testing.T) {
	values := []int{-100, -1, 0, 1, 7, 24, 25, 26, 365, 366, 100000}

	for _, n := range values {
		days := propertyOf(t, toolReconcile, "days")
		if got, want := schemaAcceptsNumber(days, n), (&ReconcileInput{Days: n}).validate() == nil; got != want {
			t.Errorf("reconcile.days %d: schema accepts=%v, validator accepts=%v", n, got, want)
		}

		limit := propertyOf(t, toolListWorkloads, "limit")
		if got, want := schemaAcceptsNumber(limit, n), (&workloadQuery{Limit: n}).validate() == nil; got != want {
			t.Errorf("list_workloads.limit %d: schema accepts=%v, validator accepts=%v", n, got, want)
		}

		offset := propertyOf(t, toolListWorkloads, "offset")
		if got, want := schemaAcceptsNumber(offset, n), (&workloadQuery{Offset: n}).validate() == nil; got != want {
			t.Errorf("list_workloads.offset %d: schema accepts=%v, validator accepts=%v", n, got, want)
		}
	}
}

// The advertised pattern must mean the same as the validator's two rules.
func TestPeriodPatternMatchesTheParsedContract(t *testing.T) {
	pattern := regexp.MustCompile(patternPeriod)

	for digits := 1; digits <= 4; digits++ {
		limit := 1
		for range digits {
			limit *= 10
		}
		for n := range limit {
			for _, unit := range []string{"s", "m", "h", "d", "w", "y"} {
				period := fmt.Sprintf("%0*d%s", digits, n, unit)
				byPattern := pattern.MatchString(period)
				byContract := validPeriod.MatchString(period) && collector.PeriodToDays(period) > 0
				if byPattern != byContract {
					t.Fatalf("period %q: pattern=%v contract=%v", period, byPattern, byContract)
				}
			}
		}
	}

	// Five digits is where ^0*[1-9][0-9]{0,3} starts accepting what we refuse.
	for _, period := range []string{"00007d", "000007d", "10000d", "99999d", "012345d"} {
		if pattern.MatchString(period) {
			t.Errorf("period %q: pattern accepts a five-digit duration", period)
		}
		if validPeriod.MatchString(period) {
			t.Errorf("period %q: contract accepts a five-digit duration", period)
		}
	}
}

// Offline: every advertised constraint must survive, and none may be added.
func TestSchemasSerializeThroughTheSDK(t *testing.T) {
	for _, spec := range toolSpecs() {
		properties := map[string]any{}
		for field, p := range spec.InputSchema.Properties {
			entry := map[string]any{"type": p.Type, "description": p.Description}
			if p.Enum != nil {
				entry["enum"] = p.Enum
			}
			if p.Pattern != "" {
				entry["pattern"] = p.Pattern
			}
			if p.MaxLength > 0 {
				entry["maxLength"] = p.MaxLength
			}
			if p.Minimum != nil {
				entry["minimum"] = *p.Minimum
			}
			if p.Maximum != nil {
				entry["maximum"] = *p.Maximum
			}
			properties[field] = entry
		}

		tool := anthropic.ToolParam{
			Name:        spec.Name,
			Description: anthropic.String(spec.Description),
			InputSchema: anthropic.ToolInputSchemaParam{
				Properties:  properties,
				Required:    spec.InputSchema.Required,
				ExtraFields: map[string]any{"additionalProperties": false},
			},
		}

		out, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("%s: marshal error = %v", spec.Name, err)
		}

		var wire struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                    `json:"type"`
				Properties           map[string]map[string]any `json:"properties"`
				Required             []string                  `json:"required"`
				AdditionalProperties *bool                     `json:"additionalProperties"`
			} `json:"input_schema"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("%s: round trip error = %v", spec.Name, err)
		}

		if wire.Name != spec.Name || wire.Description != spec.Description {
			t.Errorf("%s: name/description became %q/%q", spec.Name, wire.Name, wire.Description)
		}
		if wire.InputSchema.Type != "object" {
			t.Errorf("%s: schema type = %q, want object", spec.Name, wire.InputSchema.Type)
		}
		if wire.InputSchema.AdditionalProperties == nil || *wire.InputSchema.AdditionalProperties {
			t.Errorf("%s: additionalProperties did not reach the wire as false", spec.Name)
		}
		if !slices.Equal(wire.InputSchema.Required, spec.InputSchema.Required) {
			t.Errorf("%s: required = %v, want %v", spec.Name, wire.InputSchema.Required, spec.InputSchema.Required)
		}
		if len(wire.InputSchema.Properties) != len(spec.InputSchema.Properties) {
			t.Errorf("%s: %d properties survived, want %d",
				spec.Name, len(wire.InputSchema.Properties), len(spec.InputSchema.Properties))
		}

		for field, p := range spec.InputSchema.Properties {
			got, ok := wire.InputSchema.Properties[field]
			if !ok {
				t.Errorf("%s: property %q is missing", spec.Name, field)
				continue
			}

			want := map[string]any{"type": p.Type, "description": p.Description}
			if p.Enum != nil {
				enum := make([]any, len(p.Enum))
				for i, v := range p.Enum {
					enum[i] = v
				}
				want["enum"] = enum
			}
			if p.Pattern != "" {
				want["pattern"] = p.Pattern
			}
			if p.MaxLength > 0 {
				want["maxLength"] = float64(p.MaxLength)
			}
			if p.Minimum != nil {
				want["minimum"] = float64(*p.Minimum)
			}
			if p.Maximum != nil {
				want["maximum"] = float64(*p.Maximum)
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s.%s serialized as %v, want %v", spec.Name, field, got, want)
			}
		}
	}
}

func TestSerializationComparisonDetectsAnAlteredConstraint(t *testing.T) {
	provider := propertyOf(t, toolReconcile, "provider")
	days := propertyOf(t, toolReconcile, "days")
	namespace := propertyOf(t, toolAnalyze, "namespace")
	period := propertyOf(t, toolAnalyze, "period")

	mutations := map[string]Property{
		"enum dropped":       {Type: provider.Type, Description: provider.Description},
		"enum shortened":     {Type: provider.Type, Description: provider.Description, Enum: []string{"aws", "azure"}},
		"minimum dropped":    {Type: days.Type, Description: days.Description, Maximum: days.Maximum},
		"maximum changed":    {Type: days.Type, Description: days.Description, Minimum: days.Minimum, Maximum: new(366)},
		"maxLength dropped":  {Type: namespace.Type, Description: namespace.Description, Pattern: namespace.Pattern},
		"pattern changed":    {Type: period.Type, Description: period.Description, Pattern: `^[0-9]{1,4}[smhdwy]$`},
		"description edited": {Type: period.Type, Description: "something else", Pattern: period.Pattern},
	}

	originals := map[string]Property{
		"enum dropped": provider, "enum shortened": provider,
		"minimum dropped": days, "maximum changed": days,
		"maxLength dropped": namespace, "pattern changed": period, "description edited": period,
	}

	for name, mutated := range mutations {
		if reflect.DeepEqual(wireForm(t, mutated), wireForm(t, originals[name])) {
			t.Errorf("%s: mutation is indistinguishable from the original", name)
		}
	}
}

func wireForm(t *testing.T, p Property) map[string]any {
	t.Helper()
	entry := map[string]any{"type": p.Type, "description": p.Description}
	if p.Enum != nil {
		entry["enum"] = p.Enum
	}
	if p.Pattern != "" {
		entry["pattern"] = p.Pattern
	}
	if p.MaxLength > 0 {
		entry["maxLength"] = p.MaxLength
	}
	if p.Minimum != nil {
		entry["minimum"] = *p.Minimum
	}
	if p.Maximum != nil {
		entry["maximum"] = *p.Maximum
	}

	out, err := json.Marshal(anthropic.ToolInputSchemaParam{Properties: map[string]any{"f": entry}})
	if err != nil {
		t.Fatalf("marshal error = %v", err)
	}
	var wire struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatalf("unmarshal error = %v", err)
	}
	return wire.Properties["f"]
}

func TestDecisionRejectsUnknownToolWithoutEchoingIt(t *testing.T) {
	d := Decision{Kind: DecisionTools, ToolCalls: []ToolCall{{Name: "ZZSENTINELZZ"}}}

	err := d.Validate()
	if err == nil {
		t.Fatal("expected an unknown tool to be rejected")
	}
	if strings.Contains(err.Error(), "ZZSENTINELZZ") {
		t.Errorf("error echoes the submitted tool name: %v", err)
	}
	for _, name := range []string{toolAnalyze, toolSpot, toolReconcile, toolListWorkloads, toolGetEvidence} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error should list %q, got %v", name, err)
		}
	}
}
