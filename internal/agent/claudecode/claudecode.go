// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

// Package claudecode adapts a native Claude Code session to Amplio's lifecycle.
// One Amplio step is a whole CLI exchange. Native intermediate messages are
// recorded as activity, not as replayable Amplio tool calls.
package claudecode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"amplio/internal/agent"
	"amplio/internal/briefing"
	"amplio/internal/config"
	"amplio/internal/db"
	"amplio/internal/event"
	"amplio/internal/llm"
	cli "amplio/internal/llm/claudecode"
	"amplio/internal/session"
	"amplio/internal/tool/recall"
	"amplio/internal/workspace"

	"github.com/google/uuid"
)

const metadataKey = db.MetadataClaudeCode
const activityMarker = event.MarkerClaudeCodeActivity

type exchange struct {
	ID     string
	Step   int
	Prompt string
}
type state struct {
	Seeded       bool
	Bootstrapped bool
	FirstMessage string
	SessionID    string
	Started      bool
	Consumed     int
	Pending      *exchange
}

type Agent struct {
	env         *agent.Env
	cfg         *agent.Config
	provider    *cli.Provider
	agentType   string
	interactive bool
	handle      *session.Handle
	state       state
}

func New(env *agent.Env, cfg *agent.Config, agentType string, interactive bool) (*Agent, error) {
	p, ok := env.LLM.(*cli.Provider)
	if !ok {
		return nil, fmt.Errorf("claude-code agent requires a claude-code provider")
	}
	// Verification depends on Amplio's conclude handshake, not a native CLI
	// result. Reject explicitly instead of silently delivering an unchecked result.
	if cfg.Verify != nil || cfg.VerifierFor != "" {
		return nil, fmt.Errorf("claude-code native sessions do not support Amplio conclusion verification")
	}
	return &Agent{env: env, cfg: cfg, provider: p, agentType: agentType, interactive: interactive}, nil
}
func (a *Agent) SessionID() string { return a.cfg.SessionID }

func (a *Agent) Run(ctx context.Context) (err error) {
	if a.cfg.Handle != nil {
		a.handle = a.cfg.Handle
	} else {
		var release func()
		var ok bool
		ctx, a.handle, release, ok = a.env.Registry.RegisterAndContext(ctx, a.cfg.SessionID)
		if !ok {
			return fmt.Errorf("claude-code session already running or registry closed")
		}
		defer release()
	}
	defer func() {
		if err == nil || ctx.Err() != nil || errors.Is(err, db.ErrStore) {
			return
		}
		_, e := a.env.Store.TerminateAndNotifyParent(ctx, a.env.RunID, a.cfg.SessionID, a.cfg.ParentID, db.SessionCrashed, err.Error(), nil,
			db.SelfEvent{Step: -1, Event: &event.SystemEvent{Marker: event.MarkerError, Content: err.Error()}})
		if e != nil {
			err = errors.Join(err, e)
		}
	}()
	if err = a.load(ctx); err != nil {
		return err
	}
	if err = a.env.Store.UpdateSessionStatus(ctx, a.env.RunID, a.cfg.SessionID, db.SessionOngoing); err != nil {
		return err
	}
	mcp, closeMCP, err := a.startMCP(ctx)
	if err != nil {
		return err
	}
	defer closeMCP()
	for ctx.Err() == nil {
		// Snapshot before checking durable input, so an arrival cannot be lost
		// between the DB read and waiting for the notification.
		counter := a.handle.Counter()
		if a.state.Pending != nil {
			completed, err := a.finishRecorded(ctx)
			if err != nil {
				return err
			}
			if !completed {
				if err = a.execute(ctx, mcp, true, true); err != nil {
					return err
				}
			}
			continue
		}
		records, err := a.pendingInputs(ctx)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			if a.interactive {
				if _, err = a.env.Store.SetStatusUnlessTerminal(ctx, a.env.RunID, a.cfg.SessionID, db.SessionIdle); err != nil {
					return err
				}
				n, err := a.handle.WaitAfter(ctx, counter, 30*time.Minute)
				if err != nil {
					return err
				}
				if n == counter {
					return nil
				}
				if _, err = a.env.Store.SetStatusUnlessTerminal(ctx, a.env.RunID, a.cfg.SessionID, db.SessionOngoing); err != nil {
					return err
				}
				continue
			}
			// Keep the parent alive while Amplio-managed children finish, even when
			// the native agent returned without explicitly waiting for them.
			children, err := a.env.Store.GetChildSessions(ctx, a.env.RunID, a.cfg.SessionID)
			if err != nil {
				return err
			}
			active := false
			for _, c := range children {
				if c.Status == db.SessionOngoing || c.Status == db.SessionAwaiting {
					active = true
				}
			}
			if active {
				if _, err = a.env.Store.SetStatusUnlessTerminal(ctx, a.env.RunID, a.cfg.SessionID, db.SessionAwaiting); err != nil {
					return err
				}
				if _, err = a.handle.WaitAfter(ctx, counter, time.Second); err != nil {
					return err
				}
				continue
			}
			result, err := a.lastResult(ctx)
			if err != nil {
				return err
			}
			_, err = a.env.Store.TerminateAndNotifyParent(ctx, a.env.RunID, a.cfg.SessionID, a.cfg.ParentID, db.SessionConcluded, result, nil)
			return err
		}
		if _, err = a.env.Store.SetStatusUnlessTerminal(ctx, a.env.RunID, a.cfg.SessionID, db.SessionOngoing); err != nil {
			return err
		}
		next, err := a.env.Store.AdvanceStep(ctx, a.env.RunID, a.cfg.SessionID)
		if err != nil {
			return err
		}
		// Read AFTER the bump to freeze the input boundary, including arrivals
		// between the first check and AdvanceStep.
		records, err = a.pendingInputsThrough(ctx, next-1)
		if err != nil {
			return err
		}
		var prompt strings.Builder
		for _, r := range records {
			prompt.WriteString(r.Event.ToText())
			prompt.WriteString("\n\n")
		}
		wasStarted := a.state.Started
		a.state.Pending = &exchange{ID: uuid.NewString(), Step: next - 1, Prompt: prompt.String()}
		a.state.Started = true
		if err = a.save(ctx); err != nil {
			return err
		}
		if err = a.execute(ctx, mcp, wasStarted, false); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (a *Agent) load(ctx context.Context) error {
	sess, err := a.env.Store.GetSession(ctx, a.env.RunID, a.cfg.SessionID)
	if err == nil {
		raw, err := json.Marshal(sess.Metadata[metadataKey])
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &a.state); err != nil {
			return err
		}
		if a.state.SessionID == "" {
			return fmt.Errorf("cannot switch an existing API session to Claude Code; start a new run")
		}
		return a.bootstrap(ctx)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	a.state = state{SessionID: uuid.NewString(), Consumed: -1, FirstMessage: a.cfg.FirstMessage}
	ws, err := workspace.Marshal(a.env.Workspace)
	if err != nil {
		return err
	}
	meta := map[string]any{metadataKey: a.state, workspace.SessionMetadataKey: string(ws)}
	if a.env.LLMSpec != "" {
		meta[llm.SessionMetadataKey] = a.env.LLMSpec
	}
	if err = a.env.Store.CreateSession(ctx, db.SessionRecord{RunID: a.env.RunID, SessionID: a.cfg.SessionID, AgentType: a.agentType,
		Task: a.cfg.Task, Status: db.SessionOngoing, ParentID: a.cfg.ParentID, Metadata: meta, CreatedAt: time.Now().UTC()}); err != nil {
		return err
	}
	return a.bootstrap(ctx)
}

// Each bootstrap phase records its cursor with its events, so a process exit
// between session creation and its first call cannot lose the opening task.
func (a *Agent) bootstrap(ctx context.Context) error {
	if a.state.Bootstrapped {
		return nil
	}
	if !a.state.Seeded {
		run, err := a.env.Store.GetRun(ctx, a.env.RunID)
		if err != nil {
			return err
		}
		instructions := "You are working inside Amplio using Claude Code. Use your native tools to do the task. Amplio's MCP tools provide coordination, inspection and recall. Prefer Amplio spawn_agent for work that should appear as independently resumable sessions. Wait for delegated work before your final answer. Finish with a self-contained result; no conclude tool is required. Artifacts for this run belong in " + config.ArtifactDir(a.env.RunID) + ".\n" + run.Config.AgentsMD + "\n" + briefing.ForRun(ctx, a.env.Store, a.env.RunID, a.cfg.ParentID == "")
		events := []event.Event{&event.SystemEvent{Marker: event.MarkerSystemPrompt, Content: instructions}}
		if seed := recall.Seeder(a.env.SkillIndex, a.env.LessonIndex); seed != nil {
			if body := seed(ctx, a.cfg.Task); body != "" {
				events = append(events, &event.SystemEvent{Marker: event.MarkerInitialRecall, Content: body})
			}
		}
		if a.cfg.Task != "" {
			events = append(events, &event.UserEvent{Content: a.cfg.Task})
		}
		a.state.Seeded = true
		if err = a.env.Store.AppendEventsIf(ctx, a.env.RunID, a.cfg.SessionID, nil, map[string]any{metadataKey: a.state}, events...); err != nil {
			return err
		}
	}
	sess, err := a.env.Store.GetSession(ctx, a.env.RunID, a.cfg.SessionID)
	if err != nil {
		return err
	}
	if sess.CurrentStep == 0 {
		if _, err = a.env.Store.AdvanceStep(ctx, a.env.RunID, a.cfg.SessionID); err != nil {
			return err
		}
	}
	var events []event.Event
	if a.state.FirstMessage != "" {
		events = append(events, &event.UserEvent{Content: a.state.FirstMessage})
	}
	a.state.FirstMessage = ""
	a.state.Bootstrapped = true
	return a.env.Store.AppendEventsIf(ctx, a.env.RunID, a.cfg.SessionID, nil, map[string]any{metadataKey: a.state}, events...)
}
func (a *Agent) save(ctx context.Context) error {
	return a.env.Store.MergeSessionMetadata(ctx, a.env.RunID, a.cfg.SessionID, map[string]any{metadataKey: a.state})
}
func (a *Agent) pendingInputs(ctx context.Context) ([]db.EventRecord, error) {
	return a.pendingInputsThrough(ctx, -1)
}
func (a *Agent) pendingInputsThrough(ctx context.Context, end int) ([]db.EventRecord, error) {
	start := a.state.Consumed + 1
	filter := db.EventFilter{StartStep: &start}
	if end >= 0 {
		filter.EndStep = &end
	}
	records, err := a.env.Store.GetEvents(ctx, a.env.RunID, a.cfg.SessionID, filter)
	if err != nil {
		return nil, err
	}
	out := make([]db.EventRecord, 0)
	for _, r := range records {
		switch r.Event.(type) {
		case *event.UserEvent, *event.MessageEvent, *event.ChildResultEvent, *event.RecoverEvent:
			out = append(out, r)
		}
	}
	return out, nil
}

func (a *Agent) execute(ctx context.Context, mcp string, resume, recovering bool) error {
	pending := a.state.Pending
	prompt := pending.Prompt
	// On cold recovery this prompt is replaced by Run before Execute only when
	// it cannot find a committed result. Do not reissue the original task.
	if resume && recovering {
		prompt = "Amplio reconnected after this exchange was interrupted. Continue from your persisted conversation. Inspect the workspace and any running work before acting; do not blindly repeat commands or other side effects. Finish the pending request and report what happened."
	}
	instructions, err := a.instructions(ctx)
	if err != nil {
		return err
	}
	result, err := a.provider.Execute(ctx, cli.Invocation{Directory: a.env.Workspace.Root(), Prompt: prompt, SystemPrompt: instructions,
		SessionID: a.state.SessionID, Resume: resume, MCPConfig: mcp}, func(f cli.Frame) error {
		if f.SessionID != "" && f.SessionID != a.state.SessionID && f.ParentToolUseID == "" {
			return fmt.Errorf("claude-code returned unexpected session id %q", f.SessionID)
		}
		if f.Type == "stream_event" && a.env.Broadcaster != nil && f.ParentToolUseID == "" {
			var e struct {
				Delta struct {
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
				} `json:"delta"`
			}
			if json.Unmarshal(f.Event, &e) == nil {
				a.env.Broadcaster.Chunk(a.env.RunID, a.cfg.SessionID, pending.Step, e.Delta.Text, e.Delta.Thinking)
			}
		}
		if f.Type == "assistant" || f.Type == "user" {
			// Preserve native activity without claiming that Amplio executed these
			// tools or can replay them at its own per-tool crash boundary.
			body, _ := json.Marshal(f)
			return a.env.Store.AppendEventAtStep(ctx, a.env.RunID, a.cfg.SessionID, pending.Step, &event.SystemEvent{Marker: activityMarker, Content: string(body)})
		}
		return nil
	})
	if err != nil {
		return err
	}
	usage := result.TokenUsage()
	if err = a.env.Store.FinalizeStep(ctx, a.env.RunID, a.cfg.SessionID, pending.Step, []event.Event{&event.AssistantEvent{
		Content: result.Result, StopReason: "end_turn", ProviderExtra: map[string]any{"claude_code_exchange": pending.ID, "claude_code_session": a.state.SessionID},
		Usage: &event.Usage{PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens, TotalTokens: usage.TotalTokens, CacheReadTokens: usage.CacheReadTokens, CacheWriteTokens: usage.CacheWriteTokens},
	}}); err != nil {
		return err
	}
	a.state.Consumed = pending.Step
	a.state.Pending = nil
	return a.save(ctx)
}

func (a *Agent) instructions(ctx context.Context) (string, error) {
	zero := 0
	records, err := a.env.Store.GetEvents(ctx, a.env.RunID, a.cfg.SessionID, db.EventFilter{EndStep: &zero})
	if err != nil {
		return "", err
	}
	var parts []string
	for _, r := range records {
		if e, ok := r.Event.(*event.SystemEvent); ok && (e.Marker == event.MarkerSystemPrompt || e.Marker == event.MarkerInitialRecall) {
			parts = append(parts, e.Content)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}
func (a *Agent) finishRecorded(ctx context.Context) (bool, error) {
	p := a.state.Pending
	records, err := a.env.Store.GetEvents(ctx, a.env.RunID, a.cfg.SessionID, db.EventFilter{StartStep: &p.Step, EndStep: &p.Step})
	if err != nil {
		return false, err
	}
	for _, r := range records {
		if e, ok := r.Event.(*event.AssistantEvent); ok && e.ProviderExtra["claude_code_exchange"] == p.ID {
			a.state.Consumed = p.Step
			a.state.Pending = nil
			return true, a.save(ctx)
		}
	}
	return false, nil
}
func (a *Agent) lastResult(ctx context.Context) (string, error) {
	records, err := a.env.Store.GetEvents(ctx, a.env.RunID, a.cfg.SessionID, db.EventFilter{Types: db.EventTypes(&event.AssistantEvent{})})
	if err != nil {
		return "", err
	}
	for i := len(records) - 1; i >= 0; i-- {
		if e, ok := records[i].Event.(*event.AssistantEvent); ok {
			return e.Content, nil
		}
	}
	return "", nil
}
