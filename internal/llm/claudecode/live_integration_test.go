// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package claudecode

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"amplio/internal/llm"
)

// Explicit opt-in: this uses the local CLI's login and consumes plan usage.
func TestLiveOpus55Worker(t *testing.T) {
	if os.Getenv("AMPLIO_CLAUDE_CODE_INTEGRATION") != "1" {
		t.Skip("set AMPLIO_CLAUDE_CODE_INTEGRATION=1 to use the logged-in Claude CLI")
	}
	p, err := New("claude-opus-5-5", 1024, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	resp, err := p.Call(ctx, llm.Request{SystemPrompt: "Return exactly AMPLIO_WORKER_OK as the response text. Do not use tools.", Messages: []llm.Message{{Role: llm.RoleUser, Content: "Run the smoke test."}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(resp.Content) != "AMPLIO_WORKER_OK" {
		t.Fatalf("unexpected response: %q", resp.Content)
	}
}

func TestLiveOpus55WorkerToolDecision(t *testing.T) {
	if os.Getenv("AMPLIO_CLAUDE_CODE_INTEGRATION") != "1" {
		t.Skip("requires explicit live CLI opt-in")
	}
	p, err := New("claude-opus-5-5", 1024, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	req := llm.Request{SystemPrompt: "Request the supplied echo tool with value AMPLIO_TOOL_OK. After its result arrives, reply with only its result text.", Messages: []llm.Message{{Role: llm.RoleUser, Content: "Run this tool decision smoke test."}}, Tools: []llm.ToolDef{{Name: "echo", Description: "Returns its value.", Schema: []byte(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`)}}}
	resp, err := p.Call(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "echo" {
		t.Fatalf("unexpected tool decision: %+v", resp)
	}
	req.Messages = append(req.Messages, llm.Message{Role: llm.RoleAssistant, Content: resp.Content, ToolCalls: resp.ToolCalls}, llm.Message{Role: llm.RoleToolResult, ToolCallID: resp.ToolCalls[0].ID, Content: "AMPLIO_TOOL_OK"})
	req.DisableToolCalls = true
	resp, err = p.Call(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(resp.Content) != "AMPLIO_TOOL_OK" || len(resp.ToolCalls) != 0 {
		t.Fatalf("unexpected final decision: %+v", resp)
	}
}
