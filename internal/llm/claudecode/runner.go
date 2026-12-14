// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

// Package claudecode runs the official Claude Code CLI. Authentication stays in
// the CLI; Amplio never reads, copies, or refreshes its credentials.
package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"amplio/internal/llm"
)

var ClientArgs = map[string]bool{"bin": true, "permission_mode": true, "allowed_tools": true}

// Provider has two paths: Execute owns a native Claude Code conversation;
// Call is a tool-disabled, stateless adapter for Amplio's system workers.
type Provider struct {
	Binary         string
	Model          string
	PermissionMode string
	AllowedTools   string
	maxTokens      int
}

func New(model string, maxTokens int, client, args url.Values) (llm.Provider, error) {
	if len(args) != 0 {
		return nil, fmt.Errorf("claude-code: query arguments are unsupported; use {permission_mode=…&allowed_tools=…}")
	}
	binary := client.Get("bin")
	if binary == "" {
		binary = "claude"
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("claude-code: install Claude Code and sign in with `claude auth login`: %w", err)
	}
	mode := client.Get("permission_mode")
	if mode == "" {
		mode = "acceptEdits"
	}
	switch mode {
	case "default", "acceptEdits", "auto", "dontAsk":
	default:
		return nil, fmt.Errorf("claude-code: unsupported permission_mode %q", mode)
	}
	allowed := client.Get("allowed_tools")
	if allowed == "" {
		allowed = "Bash,Read,Edit,Write,Glob,Grep"
	}
	return &Provider{Binary: path, Model: model, PermissionMode: mode, AllowedTools: allowed, maxTokens: maxTokens}, nil
}
func (p *Provider) ModelID() string { return p.Model }
func (p *Provider) MaxTokens() int  { return p.maxTokens }

// Invocation is a whole Claude Code exchange, potentially containing many tool
// calls. Resume is explicit: a failed exchange is never automatically replayed.
type Invocation struct {
	Directory    string
	Prompt       string
	SystemPrompt string
	SessionID    string
	Resume       bool
	MCPConfig    string
	Stateless    bool
	JSONSchema   string
}

type Frame struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	SessionID        string          `json:"session_id"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	Errors           []string        `json:"errors"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Message          json.RawMessage `json:"message"`
	Event            json.RawMessage `json:"event"`
	ParentToolUseID  string          `json:"parent_tool_use_id"`
	Usage            struct {
		Input      int `json:"input_tokens"`
		Output     int `json:"output_tokens"`
		CacheRead  int `json:"cache_read_input_tokens"`
		CacheWrite int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
	PermissionDenials []json.RawMessage `json:"permission_denials"`
}

func (f Frame) TokenUsage() llm.Usage {
	return llm.Usage{PromptTokens: f.Usage.Input, CompletionTokens: f.Usage.Output,
		TotalTokens: f.Usage.Input + f.Usage.Output, CacheReadTokens: f.Usage.CacheRead, CacheWriteTokens: f.Usage.CacheWrite}
}

func (p *Provider) arguments(v Invocation) []string {
	args := []string{"-p", "--verbose", "--output-format", "stream-json", "--include-partial-messages", "--model", p.Model}
	if v.SystemPrompt != "" {
		args = append(args, "--append-system-prompt", v.SystemPrompt)
	}
	if v.Stateless {
		// Do not let a report/title worker act on a task or inherit project tools.
		// --bare is deliberately NOT used: it disables subscription authentication.
		args = append(args, "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--settings", `{"disableAllHooks":true}`, "--disable-slash-commands")
	} else {
		args = append(args, "--permission-mode", p.PermissionMode, "--allowedTools", p.AllowedTools+",mcp__amplio__*")
		if v.Resume {
			args = append(args, "--resume", v.SessionID)
		} else {
			args = append(args, "--session-id", v.SessionID)
		}
		if v.MCPConfig != "" {
			args = append(args, "--mcp-config", v.MCPConfig)
		}
	}
	if v.JSONSchema != "" {
		args = append(args, "--json-schema", v.JSONSchema)
	}
	return args
}

// subscriptionEnv prevents an inherited API/cloud credential from silently
// changing the billing source. Existing Claude Code login/config is untouched.
func subscriptionEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, v := range env {
		k, _, _ := strings.Cut(v, "=")
		switch k {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
			"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY":
			continue
		}
		out = append(out, v)
	}
	return out
}

// Execute parses NDJSON incrementally and bounds both stderr and each frame.
// Callbacks are synchronous; a persistence failure terminates the process.
func (p *Provider) Execute(ctx context.Context, v Invocation, onFrame func(Frame) error) (*Frame, error) {
	// The executable is operator-configured, resolved by LookPath. Arguments
	// are passed directly (no shell); the task itself is sent over stdin.
	cmd := exec.CommandContext(ctx, p.Binary, p.arguments(v)...) // #nosec G204
	cmd.Dir = v.Directory
	cmd.Env = subscriptionEnv(os.Environ())
	cmd.Stdin = strings.NewReader(v.Prompt)
	cmd.WaitDelay = 3 * time.Second
	configureProcess(cmd)
	var stderr tailBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Claude Code: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var result *Frame
	var readErr error
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var f Frame
		if err := json.Unmarshal(scanner.Bytes(), &f); err != nil {
			readErr = fmt.Errorf("invalid Claude Code stream: %w", err)
			break
		}
		if f.Type == "result" {
			copy := f
			result = &copy
		}
		if onFrame != nil {
			if err := onFrame(f); err != nil {
				readErr = err
				break
			}
		}
	}
	if readErr == nil {
		readErr = scanner.Err()
	}
	if readErr != nil {
		_ = cmd.Cancel()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if readErr != nil {
		return nil, readErr
	}
	if result != nil && (result.IsError || result.Subtype != "success") {
		return nil, fmt.Errorf("claude-code %s: %s %s", result.Subtype, result.Result, strings.Join(result.Errors, "; "))
	}
	if waitErr != nil {
		return nil, fmt.Errorf("claude-code: %w: %s", waitErr, stderr.String())
	}
	if result == nil {
		return nil, errors.New("claude-code exited without a result; session may contain partially completed work")
	}
	if len(result.PermissionDenials) > 0 {
		return nil, fmt.Errorf("claude-code denied %d tool permission request(s); configure allowed_tools or Claude Code permissions and resume", len(result.PermissionDenials))
	}
	return result, nil
}

// tailBuffer keeps the end of an error log without unbounded memory use.
type tailBuffer struct{ data []byte }

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= 8192 {
		b.data = append(b.data[:0], p[n-8192:]...)
	} else {
		b.data = append(b.data, p...)
		if len(b.data) > 8192 {
			b.data = append(b.data[:0], b.data[len(b.data)-8192:]...)
		}
	}
	return n, nil
}
func (b *tailBuffer) String() string { return string(b.data) }

var _ io.Writer = (*tailBuffer)(nil)
