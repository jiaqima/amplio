// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package claudecode

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"amplio/internal/agent/toolset"
	"amplio/internal/config"
	"amplio/internal/session"
	"amplio/internal/tool"

	"github.com/google/uuid"
)

// startMCP exposes a stateless Streamable HTTP MCP server bound to loopback,
// protected by a per-session random token. Closing the agent closes the server;
// resuming builds a new endpoint rather than persisting a dead port or token.
func (a *Agent) startMCP(ctx context.Context) (string, func(), error) {
	tools := toolset.Build(toolset.Deps{RunID: a.env.RunID, SessionID: a.cfg.SessionID, Cwd: a.env.Workspace.Root(),
		ArtifactDir: config.ArtifactDir(a.env.RunID), Store: a.env.Store, Registry: a.env.Registry, Env: a.env,
		Handle: func() *session.Handle { return a.handle }, SkillIndex: a.env.SkillIndex, LessonIndex: a.env.LessonIndex})
	selected := make(map[string]*tool.Tool)
	// Claude Code supplies filesystem/shell tools. Only Amplio-owned services
	// cross this boundary; native subagents remain Claude Code's responsibility.
	for _, t := range tools {
		switch t.Name {
		case "bash", "view_file", "edit_file":
			continue
		}
		selected[t.Name] = t
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	token := uuid.NewString() + uuid.NewString()
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, Handler: mcpHandler(token, selected)}
	go func() { _ = srv.Serve(listener) }()
	configJSON, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"amplio": map[string]any{
		"type": "http", "url": "http://" + listener.Addr().String() + "/mcp", "headers": map[string]string{"Authorization": "Bearer " + token},
	}}})
	if err != nil {
		_ = srv.Close()
		return "", nil, err
	}
	return string(configJSON), func() { _ = srv.Close() }, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func mcpHandler(token string, tools map[string]*tool.Tool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// There are no server-initiated notifications or persistent MCP sessions.
		if r.Method == http.MethodGet || r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid JSON-RPC", 400)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		rpcError := func(code int, message string) { response["error"] = map[string]any{"code": code, "message": message} }
		switch req.Method {
		case "initialize":
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &params)
			version := params.ProtocolVersion
			if version != "2025-03-26" && version != "2025-06-18" && version != "2025-11-25" {
				version = "2025-03-26"
			}
			response["result"] = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "amplio", "version": "1"}}
		case "ping":
			response["result"] = map[string]any{}
		case "tools/list":
			defs := make([]any, 0, len(tools))
			for _, t := range tools {
				d := t.Def()
				defs = append(defs, map[string]any{"name": d.Name, "description": d.Description, "inputSchema": d.Schema})
			}
			response["result"] = map[string]any{"tools": defs}
		case "tools/call":
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				rpcError(-32602, "invalid tool arguments")
				break
			}
			t, ok := tools[params.Name]
			if !ok {
				rpcError(-32602, "unknown tool")
				break
			}
			if len(params.Arguments) == 0 {
				params.Arguments = json.RawMessage(`{}`)
			}
			result := t.ParseAndExecute(r.Context(), string(params.Arguments))
			content := []any{map[string]string{"type": "text", "text": result.Content}}
			for _, att := range result.Attachments {
				if strings.HasPrefix(att.MimeType, "image/") {
					content = append(content, map[string]string{"type": "image", "mimeType": att.MimeType, "data": base64.StdEncoding.EncodeToString(att.Data)})
				}
			}
			response["result"] = map[string]any{"content": content, "isError": result.IsError}
		default:
			rpcError(-32601, fmt.Sprintf("unknown method %s", req.Method))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	})
}
