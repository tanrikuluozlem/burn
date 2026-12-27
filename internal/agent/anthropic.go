package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// AnthropicModel translates between the loop's structured history and the
// SDK. It holds no conversation state.
type AnthropicModel struct {
	client *anthropic.Client
	model  anthropic.Model
}

func NewAnthropicModel(apiKey string, opts ...option.RequestOption) *AnthropicModel {
	client := anthropic.NewClient(append([]option.RequestOption{option.WithAPIKey(apiKey)}, opts...)...)
	return &AnthropicModel{client: &client, model: anthropic.ModelClaudeSonnet4_6}
}

// charsPerToken is a rough average for English prose and compact JSON.
const charsPerToken = 4

// EstimateInputTokens approximates the request locally, with no provider call
// behind it. It is advisory: an under-estimate does not stop the call, so the
// tokens are spent. The loop's check on reported usage runs afterwards and
// detects an overrun rather than preventing one, which bounds the budget at
// roughly one call's input beyond its nominal limit.
func (m *AnthropicModel) EstimateInputTokens(req Request) int {
	chars := len(req.System)
	for _, msg := range req.Messages {
		// Role and block framing cost tokens the text alone does not show.
		chars += 8
		for _, b := range msg.Blocks {
			switch b.Kind {
			case BlockText:
				chars += len(b.Text)
			case BlockToolCall:
				if b.Call != nil {
					chars += len(b.Call.Name) + len(b.Call.Args) + 16
				}
			case BlockToolResult:
				if b.Result != nil {
					chars += len(b.Result.Content) + len(b.Result.CallID) + 16
				}
			}
		}
	}
	for _, spec := range req.Tools {
		chars += len(spec.Name) + len(spec.Description)
		if schema, err := json.Marshal(schemaProperties(spec.InputSchema)); err == nil {
			chars += len(schema)
		}
	}
	return chars / charsPerToken
}

func (m *AnthropicModel) Complete(ctx context.Context, req Request) (Response, error) {
	if req.MaxOutputTokens <= 0 {
		return Response{}, fmt.Errorf("output budget exhausted")
	}
	msgs, err := messageParams(req.Messages)
	if err != nil {
		return Response{}, err
	}

	params := anthropic.MessageNewParams{
		Model:     m.model,
		MaxTokens: int64(req.MaxOutputTokens),
		Messages:  msgs,
		Tools:     toolParams(req.Tools),
	}
	if req.System != "" {
		params.System = []anthropic.TextBlockParam{{Text: req.System}}
	}

	// Streaming keeps max_tokens at the whole remaining budget: the SDK refuses
	// a non-streaming call implying more than ten minutes of generation.
	// Retries are disabled so one Complete is one request: the step limit and
	// the deadline each count it once.
	stream := m.client.Messages.NewStreaming(ctx, params, option.WithMaxRetries(0))
	defer stream.Close()

	var msg anthropic.Message
	var completed bool
	for stream.Next() {
		event := stream.Current()
		if err := msg.Accumulate(event); err != nil {
			return Response{}, err
		}
		completed = completed || event.Type == "message_stop"
	}
	if err := stream.Err(); err != nil {
		return Response{}, err
	}
	// A stream that ends early leaves blocks and tool arguments half written.
	if !completed {
		return Response{}, fmt.Errorf("provider ended the stream before the message completed")
	}
	return response(&msg)
}

func messageParams(history []Message) ([]anthropic.MessageParam, error) {
	params := make([]anthropic.MessageParam, 0, len(history))
	for _, msg := range history {
		blocks := make([]anthropic.ContentBlockParamUnion, 0, len(msg.Blocks))
		for _, b := range msg.Blocks {
			switch b.Kind {
			case BlockText:
				blocks = append(blocks, anthropic.NewTextBlock(b.Text))
			case BlockToolCall:
				if b.Call == nil {
					return nil, fmt.Errorf("tool call block carries no call")
				}
				blocks = append(blocks, anthropic.NewToolUseBlock(b.Call.ID, b.Call.Args, b.Call.Name))
			case BlockToolResult:
				if b.Result == nil {
					return nil, fmt.Errorf("tool result block carries no result")
				}
				blocks = append(blocks, anthropic.NewToolResultBlock(b.Result.CallID, b.Result.Content, b.Result.IsError))
			default:
				return nil, fmt.Errorf("block kind %q cannot be sent", b.Kind)
			}
		}
		if msg.Role == RoleAssistant {
			params = append(params, anthropic.NewAssistantMessage(blocks...))
		} else {
			params = append(params, anthropic.NewUserMessage(blocks...))
		}
	}
	return params, nil
}

func toolParams(specs []ToolSpec) []anthropic.ToolUnionParam {
	tools := make([]anthropic.ToolUnionParam, 0, len(specs))
	for _, spec := range specs {
		tool := anthropic.ToolParam{
			Name:        spec.Name,
			Description: anthropic.String(spec.Description),
			InputSchema: anthropic.ToolInputSchemaParam{
				Properties:  schemaProperties(spec.InputSchema),
				Required:    spec.InputSchema.Required,
				ExtraFields: map[string]any{"additionalProperties": false},
			},
		}
		tools = append(tools, anthropic.ToolUnionParam{OfTool: &tool})
	}
	return tools
}

func schemaProperties(s Schema) map[string]any {
	out := make(map[string]any, len(s.Properties))
	for name, p := range s.Properties {
		out[name] = property(p)
	}
	return out
}

func property(p Property) map[string]any {
	out := map[string]any{"type": p.Type}
	if p.Nullable {
		out["type"] = []string{p.Type, "null"}
	}
	if p.Description != "" {
		out["description"] = p.Description
	}
	if p.Enum != nil {
		out["enum"] = p.Enum
	}
	if p.Pattern != "" {
		out["pattern"] = p.Pattern
	}
	if p.Format != "" {
		out["format"] = p.Format
	}
	if p.MinLength > 0 {
		out["minLength"] = p.MinLength
	}
	if p.MaxLength > 0 {
		out["maxLength"] = p.MaxLength
	}
	if p.Minimum != nil {
		out["minimum"] = *p.Minimum
	}
	if p.Maximum != nil {
		out["maximum"] = *p.Maximum
	}
	if p.Items != nil {
		out["items"] = property(*p.Items)
	}
	// required describes the nested object, so it only travels with it.
	if len(p.Properties) > 0 {
		nested := make(map[string]any, len(p.Properties))
		for name, child := range p.Properties {
			nested[name] = property(child)
		}
		out["properties"] = nested
		if len(p.Required) > 0 {
			out["required"] = p.Required
		}
	}
	return out
}

func response(msg *anthropic.Message) (Response, error) {
	if msg == nil {
		return Response{}, fmt.Errorf("provider returned no message")
	}
	// The role and block type are provider-supplied, so neither is repeated
	// back.
	if msg.Role != "assistant" {
		return Response{}, fmt.Errorf("provider returned a message that is not an assistant turn")
	}

	blocks := make([]Block, 0, len(msg.Content))
	for _, raw := range msg.Content {
		switch block := raw.AsAny().(type) {
		case anthropic.TextBlock:
			blocks = append(blocks, textBlock(block.Text))
		case anthropic.ToolUseBlock:
			blocks = append(blocks, Block{Kind: BlockToolCall, Call: &ToolCall{
				ID:   block.ID,
				Name: block.Name,
				Args: block.Input,
			}})
		default:
			// Burn enables no thinking and no server tools, so anything else is a turn
			// it cannot record or replay.
			return Response{}, fmt.Errorf("unsupported content block")
		}
	}

	used, err := usage(msg.Usage)
	if err != nil {
		return Response{}, err
	}
	return Response{
		Assistant:  Message{Role: RoleAssistant, Blocks: blocks},
		StopReason: StopReason(msg.StopReason),
		Usage:      used,
	}, nil
}

// usage sums the three disjoint input categories the API reports. Cached
// tokens are excluded from input_tokens; the TTL breakdown in CacheCreation
// restates cache_creation_input_tokens and is not added again.
func usage(u anthropic.Usage) (Usage, error) {
	in, err := tokens(u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
	if err != nil {
		return Usage{}, fmt.Errorf("input tokens: %w", err)
	}
	out, err := tokens(u.OutputTokens)
	if err != nil {
		return Usage{}, fmt.Errorf("output tokens: %w", err)
	}
	return Usage{InputTokens: in, OutputTokens: out}, nil
}

func tokens(parts ...int64) (int, error) {
	var total int64
	for _, p := range parts {
		if p < 0 {
			return 0, fmt.Errorf("provider reported %d", p)
		}
		if p > math.MaxInt64-total {
			return 0, fmt.Errorf("provider reported a total that does not fit")
		}
		total += p
	}
	if total > math.MaxInt {
		return 0, fmt.Errorf("provider reported a total that does not fit")
	}
	return int(total), nil
}
