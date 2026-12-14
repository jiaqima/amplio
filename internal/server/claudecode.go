// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"strings"

	"amplio/internal/db"
	"amplio/internal/event"
)

// projectClaudeActivity is a display-only projection. Native tool calls remain
// activity records in SQLite, so the recovery loop never mistakes them for
// tool calls Amplio must execute or repair.
func projectClaudeActivity(records []db.EventRecord) []db.EventRecord {
	out := make([]db.EventRecord, 0, len(records))
	for _, r := range records {
		e, ok := r.Event.(*event.SystemEvent)
		if !ok || e.Marker != event.MarkerClaudeCodeActivity {
			out = append(out, r)
			continue
		}
		var frame struct {
			Type    string `json:"type"`
			Parent  string `json:"parent_tool_use_id"`
			Message struct {
				Content []struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Input     json.RawMessage `json:"input"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
					IsError   bool            `json:"is_error"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(e.Content), &frame) != nil {
			continue
		}
		// Native child activity belongs to Claude's own task tree. The parent
		// task-tool call remains visible without flattening child turns into chat.
		if frame.Parent != "" {
			continue
		}
		assistant := &event.AssistantEvent{}
		var texts []string
		for i, b := range frame.Message.Content {
			switch b.Type {
			case "text":
				texts = append(texts, b.Text)
			case "tool_use":
				assistant.ToolCalls = append(assistant.ToolCalls, event.ToolCall{ID: b.ID, Name: b.Name, Arguments: string(b.Input)})
			case "tool_result":
				result := r
				result.EventID = fmt.Sprintf("%s:native:%d", r.EventID, i)
				var content string
				if json.Unmarshal(b.Content, &content) != nil {
					content = string(b.Content)
				}
				result.Event = &event.ToolResultEvent{ToolCallID: b.ToolUseID, Content: content, IsError: b.IsError}
				out = append(out, result)
			}
		}
		// The CLI's final text is also in the committed result; show it once.
		// Intermediate tool-bearing messages still appear while work is in flight.
		if frame.Type == "assistant" && len(assistant.ToolCalls) > 0 {
			assistant.Content = strings.Join(texts, "\n\n")
			r.Event = assistant
			out = append(out, r)
		}
	}
	return out
}
