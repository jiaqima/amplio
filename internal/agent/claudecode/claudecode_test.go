// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"amplio/internal/agent"
	"amplio/internal/config"
	"amplio/internal/config/configtest"
	"amplio/internal/db"
	"amplio/internal/db/sqlite"
	"amplio/internal/event"
	"amplio/internal/eventstream"
	cli "amplio/internal/llm/claudecode"
	"amplio/internal/session"
	"amplio/internal/tool"
	"amplio/internal/workspace/plain"
)

func TestMain(m *testing.M) { configtest.Main(m) }
func setup(t *testing.T, model string) (*Agent, string) {
	t.Helper()
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cwd := t.TempDir()
	err = store.CreateRun(t.Context(), db.RunRecord{RunID: "run", Config: config.RunConfig{Task: "original task", Workspace: cwd, AgentsMD: "Keep changes focused."}, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	path, err := filepath.Abs("../../llm/claudecode/testdata/fake_claude.py")
	if err != nil {
		t.Fatal(err)
	}
	p, err := cli.New(model, 1000, url.Values{"bin": {path}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg := session.NewRegistry()
	store.SetCommitListener(func(_ string, sid string, _ event.Event) { reg.Notify(sid) })
	env := &agent.Env{Store: store, RunID: "run", LLM: p, Registry: reg, Names: session.NewNameAllocator(store, "run"), Workspace: plain.New(cwd)}
	a, err := New(env, &agent.Config{SessionID: "root", Task: "original task"}, "standard_agent", false)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FAKE_CLAUDE_LOG", log)
	return a, log
}
func calls(t *testing.T, path string) []struct {
	Args   []string `json:"args"`
	Prompt string   `json:"prompt"`
} {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []struct {
		Args   []string `json:"args"`
		Prompt string   `json:"prompt"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var c struct {
			Args   []string `json:"args"`
			Prompt string   `json:"prompt"`
		}
		if err = json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}
func TestNativeLifecycleAndMCP(t *testing.T) {
	a, log := setup(t, "mcp")
	if err := a.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	sess, err := a.env.Store.GetSession(t.Context(), "run", "root")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Status != db.SessionConcluded {
		t.Fatalf("status %s", sess.Status)
	}
	rows, err := a.env.Store.GetEvents(t.Context(), "run", "root", db.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var activity, final int
	for _, r := range rows {
		if e, ok := r.Event.(*event.SystemEvent); ok && e.Marker == activityMarker {
			activity++
		}
		if e, ok := r.Event.(*event.AssistantEvent); ok {
			final++
			if len(e.ToolCalls) != 0 || e.Content != "Done" {
				t.Fatalf("bad final %+v", e)
			}
		}
	}
	if activity != 2 || final != 1 || len(calls(t, log)) != 1 {
		t.Fatalf("activity=%d final=%d", activity, final)
	}
}
func TestInterruptedExchangeResumesWithoutReplayingTask(t *testing.T) {
	a, log := setup(t, "fail")
	if err := a.Run(t.Context()); err == nil {
		t.Fatal("expected limit error")
	}
	a.provider.Model = "normal"
	b, err := New(a.env, a.cfg, a.agentType, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := calls(t, log)
	if len(c) != 2 || !strings.Contains(strings.Join(c[1].Args, " "), "--resume") || strings.Contains(c[1].Prompt, "original task") || !strings.Contains(c[1].Prompt, "interrupted") {
		t.Fatalf("calls %+v", c)
	}
}
func TestCommittedResultIsNotExecutedAgain(t *testing.T) {
	a, log := setup(t, "normal")
	if err := a.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := a.env.Store.AdvanceStep(t.Context(), "run", "root")
	if err != nil {
		t.Fatal(err)
	}
	a.state.Pending = &exchange{ID: "exchange", Step: next - 1, Prompt: "original task"}
	a.state.Started = true
	if err = a.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	err = a.env.Store.FinalizeStep(t.Context(), "run", "root", next-1, []event.Event{&event.AssistantEvent{Content: "already done", ProviderExtra: map[string]any{"claude_code_exchange": "exchange"}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(a.env, a.cfg, a.agentType, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(calls(t, log)) != 0 {
		t.Fatal("executed completed exchange")
	}
}

type injectingBroadcaster struct {
	eventstream.NoOpBroadcaster
	inject func()
}

func (b *injectingBroadcaster) Chunk(string, string, int, string, string) {
	if b.inject != nil {
		f := b.inject
		b.inject = nil
		f()
	}
}
func TestMessageDuringExecutionBecomesNextExchange(t *testing.T) {
	a, log := setup(t, "normal")
	a.env.Broadcaster = &injectingBroadcaster{inject: func() {
		if _, err := a.env.Store.AppendEvent(t.Context(), "run", "root", &event.UserEvent{Content: "follow-up"}); err != nil {
			t.Error(err)
		}
	}}
	if err := a.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := calls(t, log)
	if len(c) != 2 || !strings.Contains(c[1].Prompt, "follow-up") || strings.Contains(c[1].Prompt, "original task") {
		t.Fatalf("calls %+v", c)
	}
}
func TestCancellationPreservesRecoveryCheckpoint(t *testing.T) {
	a, _ := setup(t, "block")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_ = a.Run(ctx)
	sess, err := a.env.Store.GetSession(t.Context(), "run", "root")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Status != db.SessionOngoing {
		t.Fatalf("shutdown changed status to %s", sess.Status)
	}
	b, err := New(a.env, a.cfg, a.agentType, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.state.Pending == nil {
		t.Fatal("lost pending exchange")
	}
}
func TestVerificationRefused(t *testing.T) {
	a, _ := setup(t, "normal")
	cfg := *a.cfg
	cfg.Verify = &event.VerifyEvent{}
	if _, err := New(a.env, &cfg, a.agentType, false); err == nil {
		t.Fatal("verification silently accepted")
	}
}
func TestMCPAuthenticationAndDispatch(t *testing.T) {
	toolCalls := 0
	h := mcpHandler("secret", map[string]*tool.Tool{"test": {Name: "test", ParamType: &struct{}{}, Execute: func(context.Context, json.RawMessage) (*tool.Result, error) {
		toolCalls++
		return &tool.Result{Content: "ok"}, nil
	}}})
	for _, authorized := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"test","arguments":{}}}`))
		if authorized {
			req.Header.Set("Authorization", "Bearer secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if authorized && w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		if !authorized && w.Code != 401 {
			t.Fatal("unauthenticated tool access")
		}
	}
	if toolCalls != 1 {
		t.Fatalf("calls=%d", toolCalls)
	}
}

func TestInteractiveSessionWaitsAndAcceptsFollowup(t *testing.T) {
	a, log := setup(t, "normal")
	a.interactive = true
	a.agentType = config.ChatbotAgentType
	a.cfg.Task = ""
	a.cfg.FirstMessage = "first question"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	waitIdle := func(wantCalls int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sess, err := a.env.Store.GetSession(t.Context(), "run", "root")
			if err == nil && sess.Status == db.SessionIdle && len(calls(t, log)) == wantCalls {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("interactive session did not become idle")
	}
	waitIdle(1)
	if _, err := a.env.Store.AppendEvent(t.Context(), "run", "root", &event.UserEvent{Content: "second question"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(2)
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("interactive session did not stop")
	}
	c := calls(t, log)
	if !strings.Contains(c[1].Prompt, "second question") || strings.Contains(c[1].Prompt, "first question") {
		t.Fatalf("bad followup %+v", c[1])
	}
}
