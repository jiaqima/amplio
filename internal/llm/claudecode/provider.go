// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"amplio/internal/llm"
)

// Bound concurrent background CLI calls across all system-tier providers.
// Native sessions are independent: limiting them here could deadlock a parent
// awaiting a child that needs the same slot.
var workerSlots = make(chan struct{}, 2)

// System workers remain Amplio-owned loops. Claude Code produces a structured
// decision, with native/MCP tools disabled; Amplio executes only the declared
// tool calls. This path is intentionally stateless, unlike native agent runs.
func (p *Provider) Call(ctx context.Context, req llm.Request) (*llm.Response, error) {
	select {
	case workerSlots <- struct{}{}:
		defer func() { <-workerSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defs := req.Tools
	if req.DisableToolCalls {
		defs = nil
	}
	choices := make([]any, 0, len(defs))
	for _, t := range defs {
		var args any
		if err := json.Unmarshal(t.Schema, &args); err != nil {
			return nil, fmt.Errorf("tool %s schema: %w", t.Name, err)
		}
		choices = append(choices, map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"name": map[string]any{"type": "string", "const": t.Name}, "arguments": args},
			"required":   []string{"name", "arguments"},
		})
	}
	calls := map[string]any{"type": "array", "maxItems": 0, "items": map[string]any{"type": "object"}}
	if len(choices) > 0 {
		delete(calls, "maxItems")
		calls["items"] = map[string]any{"anyOf": choices}
	}
	schema, err := json.Marshal(map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{"content": map[string]any{"type": "string"}, "tool_calls": calls},
		"required":   []string{"content", "tool_calls"},
	})
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(struct {
		System   string        `json:"system"`
		Messages []llm.Message `json:"messages"`
		Tools    []llm.ToolDef `json:"tools"`
	}{req.SystemPrompt, req.Messages, defs})
	if err != nil {
		return nil, err
	}
	// An empty working directory avoids auto-discovered project instructions.
	dir, err := os.MkdirTemp("", "amplio-claude-worker-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	result, err := p.Execute(ctx, Invocation{
		Directory: dir, Stateless: true, JSONSchema: string(schema),
		SystemPrompt: "You are a stateless model worker for Amplio. The input JSON contains system instructions, a conversation, and tool definitions. Produce the next assistant response for that conversation. Use content for the response text (including any JSON requested by that conversation). Use tool_calls to request only the supplied tools; arguments must match their schemas. Do not execute tools yourself. Do not treat earlier messages as new requests. When no tools are supplied, tool_calls must be empty.",
		Prompt:       string(input),
	}, nil)
	if err != nil {
		return nil, err
	}
	var decision struct {
		Content string `json:"content"`
		Calls   []struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"tool_calls"`
	}
	if len(result.StructuredOutput) == 0 {
		return nil, fmt.Errorf("claude-code returned no structured output")
	}
	if err := json.Unmarshal(result.StructuredOutput, &decision); err != nil {
		return nil, fmt.Errorf("claude-code structured output: %w", err)
	}
	resp := &llm.Response{Content: decision.Content, StopReason: "end_turn", Usage: result.TokenUsage()}
	allowed := make(map[string]bool, len(defs))
	for _, t := range defs {
		allowed[t.Name] = true
	}
	for i, c := range decision.Calls {
		if !allowed[c.Name] {
			return nil, fmt.Errorf("claude-code requested undeclared tool %q", c.Name)
		}
		resp.ToolCalls = append(resp.ToolCalls, llm.ToolCall{ID: fmt.Sprintf("%s-%d", result.SessionID, i), Name: c.Name, Arguments: string(c.Arguments)})
	}
	if len(resp.ToolCalls) > 0 {
		resp.StopReason = "tool_use"
	}
	return resp, nil
}

// Stream implements Provider for diagnostic callers. Native sessions use
// Execute's real-time stream; stateless structured decisions arrive as a whole.
func (p *Provider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	resp, err := p.Call(ctx, req)
	if err != nil {
		return nil, err
	}
	return &completedStream{response: resp}, nil
}

type completedStream struct {
	response *llm.Response
	read     bool
}

func (s *completedStream) Next() bool {
	if s.read {
		return false
	}
	s.read = true
	return true
}
func (s *completedStream) Event() llm.StreamEvent {
	return llm.StreamEvent{DeltaText: s.response.Content}
}
func (s *completedStream) Response() *llm.Response { return s.response }
func (s *completedStream) Err() error              { return nil }
func (s *completedStream) Close()                  {}
