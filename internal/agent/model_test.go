package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/tanrikuluozlem/burn/internal/collector"
)

func toolTurn(stop StopReason, blocks ...Block) Response {
	return Response{Assistant: Message{Role: RoleAssistant, Blocks: blocks}, StopReason: stop}
}

func argBlock(id, args string) Block {
	return Block{Kind: BlockToolCall, Call: &ToolCall{ID: id, Name: toolAnalyze, Args: json.RawMessage(args)}}
}

func toolCallBlock(id, name string) Block {
	return Block{Kind: BlockToolCall, Call: &ToolCall{ID: id, Name: name, Args: json.RawMessage(`{}`)}}
}

func TestCheckStructure(t *testing.T) {
	tests := []struct {
		name     string
		response Response
		wantErr  string
	}{
		{"one call", toolTurn(StopToolUse, toolCallBlock("a", toolAnalyze)), ""},
		{"several calls", toolTurn(StopToolUse,
			toolCallBlock("a", toolAnalyze), toolCallBlock("b", toolSpot), toolCallBlock("c", toolListWorkloads)), ""},
		{"text beside calls", toolTurn(StopToolUse,
			Block{Kind: BlockText, Text: "checking prod first"}, toolCallBlock("a", toolAnalyze)), ""},
		{"text only", toolTurn(StopEndTurn, Block{Kind: BlockText, Text: "nothing to do"}), ""},
		{"terminal alone", toolTurn(StopToolUse, toolCallBlock("a", toolSubmitPlan)), ""},
		{"unknown tool is not structural", toolTurn(StopToolUse, toolCallBlock("a", "kubectl")), ""},
		{"mixed terminal is not structural", toolTurn(StopToolUse,
			toolCallBlock("a", toolAnalyze), toolCallBlock("b", toolSubmitPlan)), ""},

		{"wrong role", Response{
			Assistant:  Message{Role: RoleUser, Blocks: []Block{toolCallBlock("a", toolAnalyze)}},
			StopReason: StopToolUse,
		}, "assistant role"},
		{"missing role", Response{
			Assistant:  Message{Blocks: []Block{toolCallBlock("a", toolAnalyze)}},
			StopReason: StopToolUse,
		}, "assistant role"},
		{"empty content", toolTurn(StopToolUse), "no content"},
		{"empty id", toolTurn(StopToolUse, toolCallBlock("", toolAnalyze)), "no id"},
		{"duplicate id", toolTurn(StopToolUse,
			toolCallBlock("a", toolAnalyze), toolCallBlock("a", toolSpot)), "share one id"},
		{"result block in a model turn", toolTurn(StopToolUse,
			Block{Kind: BlockToolResult, Result: &ToolResult{CallID: "a"}}), "unsupported block"},
		{"call block with no call", toolTurn(StopToolUse, Block{Kind: BlockToolCall}), "carries no call"},
		{"text block carrying a call", toolTurn(StopToolUse,
			Block{Kind: BlockText, Text: "hi", Call: &ToolCall{ID: "ghost", Name: toolAnalyze}}), "another payload"},
		{"call block carrying a result", toolTurn(StopToolUse,
			Block{Kind: BlockToolCall, Call: &ToolCall{ID: "a", Name: toolAnalyze, Args: json.RawMessage(`{}`)},
				Result: &ToolResult{CallID: "a"}}, toolCallBlock("b", toolSpot)),
			"another payload"},
		{"call block carrying text", toolTurn(StopToolUse,
			Block{Kind: BlockToolCall, Text: "about to look", Call: &ToolCall{ID: "a", Name: toolAnalyze,
				Args: json.RawMessage(`{}`)}}),
			"another payload"},
		{"unsupported block kind", toolTurn(StopToolUse, Block{Kind: "thinking", Text: "secret"}), "unsupported block"},
		{"tool_use with no call", toolTurn(StopToolUse, Block{Kind: BlockText, Text: "hi"}), "no tool call"},
		{"end_turn with a call", toolTurn(StopEndTurn, toolCallBlock("a", toolAnalyze)), "does not request one"},

		{"malformed arguments", toolTurn(StopToolUse, argBlock("a", `{not json`)), "not a JSON object"},
		{"empty arguments", toolTurn(StopToolUse, argBlock("a", ``)), "not a JSON object"},
		{"nil arguments", toolTurn(StopToolUse,
			Block{Kind: BlockToolCall, Call: &ToolCall{ID: "a", Name: toolAnalyze}}), "not a JSON object"},
		{"whitespace arguments", toolTurn(StopToolUse, argBlock("a", "   ")), "not a JSON object"},
		{"trailing arguments", toolTurn(StopToolUse, argBlock("a", `{} {}`)), "not a JSON object"},
		{"array arguments", toolTurn(StopToolUse, argBlock("a", `[1,2]`)), "not a JSON object"},
		{"string arguments", toolTurn(StopToolUse, argBlock("a", `"7d"`)), "not a JSON object"},
		{"number arguments", toolTurn(StopToolUse, argBlock("a", `7`)), "not a JSON object"},
		{"null arguments", toolTurn(StopToolUse, argBlock("a", `null`)), "not a JSON object"},
		{"boolean arguments", toolTurn(StopToolUse, argBlock("a", `true`)), "not a JSON object"},

		{"empty object arguments", toolTurn(StopToolUse, argBlock("a", `{}`)), ""},
		{"padded object arguments", toolTurn(StopToolUse, argBlock("a", "  {\"period\":\"7d\"}  ")), ""},
		{"schema-invalid object arguments", toolTurn(StopToolUse, argBlock("a", `{"nonsense":1}`)), ""},
	}

	for _, tt := range tests {
		err := checkStructure(tt.response)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tt.name, err)
		case tt.wantErr != "" && err == nil:
			t.Errorf("%s: expected an error naming %q", tt.name, tt.wantErr)
		case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
			t.Errorf("%s: error %q does not name %q", tt.name, err, tt.wantErr)
		case tt.wantErr != "" && !errors.Is(err, ErrProtocol):
			t.Errorf("%s: error does not wrap ErrProtocol: %v", tt.name, err)
		}
	}
}

func TestStructuralFaultsAreNotMaskedBySemanticOnes(t *testing.T) {
	tests := map[string]Response{
		"unknown tool then duplicate id": toolTurn(StopToolUse,
			toolCallBlock("x", "kubectl"), toolCallBlock("x", toolSpot)),
		"unknown tool then empty id": toolTurn(StopToolUse,
			toolCallBlock("x", "kubectl"), toolCallBlock("", toolSpot)),
		"terminal mix then duplicate id": toolTurn(StopToolUse,
			toolCallBlock("x", toolDecline), toolCallBlock("x", toolAnalyze)),
		"duplicate id then empty id": toolTurn(StopToolUse,
			toolCallBlock("x", toolAnalyze), toolCallBlock("x", toolSpot), toolCallBlock("", toolSpot)),
	}

	for name, resp := range tests {
		if err := checkStructure(resp); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: err = %v, want a structural rejection", name, err)
		}
	}
}

func TestCheckSemantics(t *testing.T) {
	tests := []struct {
		name    string
		turn    Message
		wantErr string
	}{
		{"one call", toolTurn(StopToolUse, toolCallBlock("a", toolAnalyze)).Assistant, ""},
		{"terminal alone", toolTurn(StopToolUse, toolCallBlock("a", toolSubmitPlan)).Assistant, ""},
		{"unknown tool", toolTurn(StopToolUse, toolCallBlock("a", "kubectl")).Assistant, "unknown tool"},
		{"terminal with an investigation tool", toolTurn(StopToolUse,
			toolCallBlock("a", toolAnalyze), toolCallBlock("b", toolSubmitPlan)).Assistant, "only call"},
		{"terminal first", toolTurn(StopToolUse,
			toolCallBlock("a", toolSubmitPlan), toolCallBlock("b", toolAnalyze)).Assistant, "only call"},
		{"two terminals", toolTurn(StopToolUse,
			toolCallBlock("a", toolSubmitPlan), toolCallBlock("b", toolDecline)).Assistant, "only call"},
	}

	for _, tt := range tests {
		err := checkSemantics(tt.turn)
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

func TestTerminalStop(t *testing.T) {
	tests := map[StopReason]struct {
		want  Termination
		fatal bool
		stops bool
	}{
		StopToolUse:           {"", false, false},
		StopEndTurn:           {"", false, false},
		StopSequence:          {"", false, false},
		StopMaxTokens:         {TerminatedTokenBudget, false, true},
		StopContextWindow:     {TerminatedTokenBudget, false, true},
		StopRefusal:           {TerminatedDeclined, false, true},
		StopPauseTurn:         {"", true, true},
		StopReason("made up"): {"", true, true},
	}

	for reason, want := range tests {
		got, err, stops := terminalStop(reason)
		if stops != want.stops {
			t.Errorf("%s: stops = %v, want %v", reason, stops, want.stops)
		}
		if (err != nil) != want.fatal {
			t.Errorf("%s: err = %v, want fatal %v", reason, err, want.fatal)
		}
		if got != want.want {
			t.Errorf("%s: termination = %q, want %q", reason, got, want.want)
		}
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

var schemaTypes = []string{"string", "integer", "number", "object", "array"}

// Walks nested objects and items so the plan schema is held to the same rules.
func checkProperty(t *testing.T, path string, p Property) {
	t.Helper()
	if !slices.Contains(schemaTypes, p.Type) {
		t.Errorf("%s has type %q", path, p.Type)
	}
	if p.Pattern != "" {
		if _, err := regexp.Compile(p.Pattern); err != nil {
			t.Errorf("%s pattern does not compile: %v", path, err)
		}
	}
	for _, field := range p.Required {
		if _, ok := p.Properties[field]; !ok {
			t.Errorf("%s requires %q, which it does not declare", path, field)
		}
	}
	if p.Type == "array" && p.Items == nil {
		t.Errorf("%s is an array with no items", path)
	}
	if p.Items != nil {
		checkProperty(t, path+"[]", *p.Items)
	}
	for field, nested := range p.Properties {
		checkProperty(t, path+"."+field, nested)
	}
}

func TestEveryToolAdvertisesASchema(t *testing.T) {
	for _, s := range toolSpecs() {
		if len(s.InputSchema.Properties) == 0 {
			t.Errorf("%s advertises no properties", s.Name)
		}
		for field, p := range s.InputSchema.Properties {
			if p.Description == "" {
				t.Errorf("%s.%s has no description", s.Name, field)
			}
			checkProperty(t, s.Name+"."+field, p)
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

// Mirrors the mapping an adapter performs, so the comparisons below are against
// the advertised contract rather than the marshaller.
func propertyWire(p Property) map[string]any {
	entry := map[string]any{}
	if p.Nullable {
		entry["type"] = []string{p.Type, "null"}
	} else {
		entry["type"] = p.Type
	}
	if p.Description != "" {
		entry["description"] = p.Description
	}
	if p.Enum != nil {
		entry["enum"] = p.Enum
	}
	if p.Pattern != "" {
		entry["pattern"] = p.Pattern
	}
	if p.Format != "" {
		entry["format"] = p.Format
	}
	if p.MinLength > 0 {
		entry["minLength"] = p.MinLength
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
	if p.Items != nil {
		entry["items"] = propertyWire(*p.Items)
	}
	if len(p.Properties) > 0 {
		nested := map[string]any{}
		for field, child := range p.Properties {
			nested[field] = propertyWire(child)
		}
		entry["properties"] = nested
		if len(p.Required) > 0 {
			entry["required"] = p.Required
		}
	}
	return entry
}

// normalise pushes a value through JSON so Go types do not decide the compare.
func normalise(v any) map[string]any {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		panic(err)
	}
	return m
}

// Offline: every advertised constraint must survive, and none may be added.
func TestSchemasSerializeThroughTheSDK(t *testing.T) {
	for _, spec := range toolSpecs() {
		properties := map[string]any{}
		for field, p := range spec.InputSchema.Properties {
			properties[field] = propertyWire(p)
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
			if want := normalise(propertyWire(p)); !reflect.DeepEqual(got, want) {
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
	planProp := propertyOf(t, toolSubmitPlan, "plan")

	nestedDropped := planProp
	nestedDropped.Properties = map[string]Property{"id": planProp.Properties["id"]}

	nestedRequired := planProp
	nestedRequired.Required = []string{"id"}

	mutations := map[string]Property{
		"enum dropped":        {Type: provider.Type, Description: provider.Description},
		"enum shortened":      {Type: provider.Type, Description: provider.Description, Enum: []string{"aws", "azure"}},
		"minimum dropped":     {Type: days.Type, Description: days.Description, Maximum: days.Maximum},
		"maximum changed":     {Type: days.Type, Description: days.Description, Minimum: days.Minimum, Maximum: new(366)},
		"maxLength dropped":   {Type: namespace.Type, Description: namespace.Description, Pattern: namespace.Pattern},
		"pattern changed":     {Type: period.Type, Description: period.Description, Pattern: `^[0-9]{1,4}[smhdwy]$`},
		"description edited":  {Type: period.Type, Description: "something else", Pattern: period.Pattern},
		"nested fields lost":  nestedDropped,
		"nested required cut": nestedRequired,
	}

	originals := map[string]Property{
		"enum dropped": provider, "enum shortened": provider,
		"minimum dropped": days, "maximum changed": days,
		"maxLength dropped": namespace, "pattern changed": period, "description edited": period,
		"nested fields lost": planProp, "nested required cut": planProp,
	}

	for name, mutated := range mutations {
		if reflect.DeepEqual(normalise(propertyWire(mutated)), normalise(propertyWire(originals[name]))) {
			t.Errorf("%s: mutation is indistinguishable from the original", name)
		}
	}
}

// The history has to reach the SDK as the native sequence an adapter will send:
// assistant turns kept whole, results carrying the id they answer.
func TestMessageSequenceSerializesThroughTheSDK(t *testing.T) {
	history := []Message{
		userMessage(textBlock("cut cost")),
		{Role: RoleAssistant, Blocks: []Block{
			textBlock("checking prod"),
			{Kind: BlockToolCall, Call: &ToolCall{ID: "call_a", Name: toolAnalyze, Args: json.RawMessage(`{"period":"7d"}`)}},
			{Kind: BlockToolCall, Call: &ToolCall{ID: "call_b", Name: toolGetEvidence, Args: json.RawMessage(`{"evidence_id":"ffffffffffffffff"}`)}},
		}},
		userMessage(
			resultBlock("call_a", `{"ok":true}`, false),
			resultBlock("call_b", "evidence not in ledger", true),
		),
	}

	params := make([]anthropic.MessageParam, 0, len(history))
	for _, m := range history {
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
		t.Fatalf("marshal error = %v", err)
	}

	var wire []struct {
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
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatalf("round trip error = %v", err)
	}

	if len(wire) != 3 {
		t.Fatalf("%d messages survived, want 3", len(wire))
	}
	for i, want := range []string{"user", "assistant", "user"} {
		if wire[i].Role != want {
			t.Errorf("message %d has role %q, want %q", i, wire[i].Role, want)
		}
	}

	wantTypes := []string{"text", "tool_use", "tool_use"}
	if len(wire[1].Content) != len(wantTypes) {
		t.Fatalf("assistant turn holds %d blocks, want %d", len(wire[1].Content), len(wantTypes))
	}
	for i, want := range wantTypes {
		if wire[1].Content[i].Type != want {
			t.Fatalf("assistant block %d is %q, want %q", i, wire[1].Content[i].Type, want)
		}
	}
	if wire[1].Content[0].Text != "checking prod" {
		t.Errorf("assistant text = %q", wire[1].Content[0].Text)
	}
	if wire[1].Content[1].ID != "call_a" || wire[1].Content[1].Name != toolAnalyze {
		t.Errorf("first call serialized as %q/%q", wire[1].Content[1].ID, wire[1].Content[1].Name)
	}
	if string(wire[1].Content[1].Input) != `{"period":"7d"}` {
		t.Errorf("call arguments = %s", wire[1].Content[1].Input)
	}

	results := wire[2].Content
	if len(results) != 2 {
		t.Fatalf("%d result blocks, want 2", len(results))
	}
	for i, want := range []string{"call_a", "call_b"} {
		if results[i].Type != "tool_result" {
			t.Errorf("result %d is %q, want tool_result", i, results[i].Type)
		}
		if results[i].ToolUseID != want {
			t.Errorf("result %d answers %q, want %q", i, results[i].ToolUseID, want)
		}
	}
	if results[0].IsError == nil || *results[0].IsError {
		t.Error("the successful result should serialize with is_error false")
	}
	if results[1].IsError == nil || !*results[1].IsError {
		t.Error("the failed result should serialize with is_error true")
	}

	answered := map[string]bool{}
	for _, r := range results {
		answered[r.ToolUseID] = true
	}
	for _, b := range wire[1].Content {
		if b.Type == "tool_use" && !answered[b.ID] {
			t.Errorf("tool_use %q has no tool_result", b.ID)
		}
	}
}

func TestSemanticsRejectUnknownToolWithoutEchoingIt(t *testing.T) {
	err := checkSemantics(toolTurn(StopToolUse, toolCallBlock("a", "ZZSENTINELZZ")).Assistant)
	if err == nil {
		t.Fatal("expected an unknown tool to be rejected")
	}
	if strings.Contains(err.Error(), "ZZSENTINELZZ") {
		t.Errorf("error echoes the submitted tool name: %v", err)
	}
	for _, name := range []string{toolAnalyze, toolSpot, toolReconcile, toolListWorkloads, toolGetEvidence, toolSubmitPlan, toolDecline} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error should list %q, got %v", name, err)
		}
	}
}
