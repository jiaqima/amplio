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

	"amplio/internal/db"
	"amplio/internal/event"
	cli "amplio/internal/llm/claudecode"
)

func TestLiveOpus55NativeAndResume(t *testing.T) {
	if os.Getenv("AMPLIO_CLAUDE_CODE_INTEGRATION") != "1" {
		t.Skip("set AMPLIO_CLAUDE_CODE_INTEGRATION=1 to use the logged-in Claude CLI")
	}
	a, _ := setup(t, "normal")
	p, err := cli.New("claude-opus-5-5", 1024, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.provider = p.(*cli.Provider)
	a.env.LLM = p
	a.cfg.Task = "This is a harmless integration test. Remember the word ORBITAL. Call the Amplio MCP session_list tool to confirm this session exists. Do not use any shell or file-writing tools. Then reply exactly AMPLIO_NATIVE_OK."
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	if err = a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := a.lastResult(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "AMPLIO_NATIVE_OK") {
		t.Fatalf("unexpected result: %q", result)
	}
	rows, err := a.env.Store.GetEvents(ctx, "run", "root", db.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	sawMCP := false
	for _, r := range rows {
		if e, ok := r.Event.(*event.SystemEvent); ok && e.Marker == activityMarker && strings.Contains(e.Content, "mcp__amplio__session_list") {
			sawMCP = true
		}
	}
	if !sawMCP {
		t.Fatal("CLI did not call the live MCP server")
	}
	if _, err = a.env.Store.AppendEvent(ctx, "run", "root", &event.UserEvent{Content: "What word did I ask you to remember? Reply with only that word; do not use tools."}); err != nil {
		t.Fatal(err)
	}
	b, err := New(a.env, a.cfg, a.agentType, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Run(ctx); err != nil {
		t.Fatal(err)
	}
	result, err = b.lastResult(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(result) != "ORBITAL" {
		t.Fatalf("resume lost native context: %q", result)
	}
}
