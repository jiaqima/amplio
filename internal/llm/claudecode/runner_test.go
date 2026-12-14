// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"amplio/internal/llm"
)

func fake(t *testing.T, model string) *Provider {
	t.Helper()
	path, err := filepath.Abs("testdata/fake_claude.py")
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(model, 1000, url.Values{"bin": {path}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p.(*Provider)
}
func TestExecuteStreamsAndResumes(t *testing.T) {
	p := fake(t, "normal")
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-child")
	var frames []string
	result, err := p.Execute(t.Context(), Invocation{Directory: t.TempDir(), Prompt: "a prompt with `shell` $syntax", SessionID: "test-id", Resume: true}, func(f Frame) error { frames = append(frames, f.Type); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Result != "Done" || !slices.Contains(frames, "stream_event") || result.TokenUsage().TotalTokens != 14 {
		t.Fatalf("result=%+v frames=%v", result, frames)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var call struct {
		Args   []string `json:"args"`
		Prompt string   `json:"prompt"`
		APIKey *string  `json:"api_key"`
	}
	if err = json.Unmarshal(data, &call); err != nil {
		t.Fatal(err)
	}
	if call.APIKey != nil || !slices.Contains(call.Args, "--resume") || call.Prompt != "a prompt with `shell` $syntax" {
		t.Fatalf("call=%+v", call)
	}
}
func TestExecuteFailuresAreNotRetried(t *testing.T) {
	for _, mode := range []string{"fail", "bad-stream", "missing-result", "denied"} {
		t.Run(mode, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "calls")
			t.Setenv("FAKE_CLAUDE_LOG", log)
			_, err := fake(t, mode).Execute(t.Context(), Invocation{Prompt: "test", SessionID: "id"}, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			data, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 1 {
				t.Fatal("retried a potentially side-effecting run")
			}
		})
	}
}
func TestCallbackFailureStopsProcess(t *testing.T) {
	sentinel := errors.New("database unavailable")
	_, err := fake(t, "normal").Execute(t.Context(), Invocation{Prompt: "test", SessionID: "id"}, func(Frame) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("got %v", err)
	}
}
func TestExecuteCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	before := time.Now()
	_, err := fake(t, "block").Execute(ctx, Invocation{Prompt: "test", SessionID: "id"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if time.Since(before) > 5*time.Second {
		t.Fatal("cancellation did not stop child process")
	}
}
func TestStatelessWorkerTools(t *testing.T) {
	p := fake(t, "normal")
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FAKE_CLAUDE_LOG", log)
	req := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "summarize"}}, Tools: []llm.ToolDef{{Name: "inspect", Schema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)}}}
	resp, err := p.Call(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "inspect" {
		t.Fatalf("got %+v", resp)
	}
	req.DisableToolCalls = true
	resp, err = p.Call(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatal("tools not disabled")
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--no-session-persistence") || !strings.Contains(string(data), "--strict-mcp-config") || strings.Contains(string(data), "--bare") {
		t.Fatalf("unsafe worker arguments: %s", data)
	}
}
func TestProviderOptions(t *testing.T) {
	if _, err := New("sonnet", 100, url.Values{"bin": {"/does/not/exist"}}, nil); err == nil {
		t.Fatal("missing binary accepted")
	}
	p := fake(t, "normal")
	if _, err := New("sonnet", 100, url.Values{"bin": {p.Binary}, "permission_mode": {"invalid"}}, nil); err == nil {
		t.Fatal("invalid permissions accepted")
	}
	if _, err := New("sonnet", 100, url.Values{"bin": {p.Binary}}, url.Values{"temperature": {"0"}}); err == nil {
		t.Fatal("ignored argument")
	}
}
