// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"amplio/internal/db"
	"amplio/internal/event"
	"testing"
)

func TestClaudeActivityProjection(t *testing.T) {
	records := []db.EventRecord{
		{EventID: "call", Step: 2, Event: &event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: `{"type":"assistant","message":{"content":[{"type":"text","text":"Reading"},{"type":"tool_use","id":"tc1","name":"Read","input":{"file_path":"README.md"}}]}}`}},
		{EventID: "result", Step: 2, Event: &event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tc1","content":"contents"}]}}`}},
		{EventID: "native-final", Step: 2, Event: &event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: `{"type":"assistant","message":{"content":[{"type":"text","text":"Done"}]}}`}},
		{EventID: "final", Step: 2, Event: &event.AssistantEvent{Content: "Done"}},
	}
	projected := projectClaudeActivity(records)
	if len(projected) != 3 {
		t.Fatalf("got %d events", len(projected))
	}
	assistant, ok := projected[0].Event.(*event.AssistantEvent)
	if !ok || assistant.Content != "Reading" || assistant.ToolCalls[0].Name != "Read" {
		t.Fatalf("bad assistant %+v", projected[0])
	}
	result, ok := projected[1].Event.(*event.ToolResultEvent)
	if !ok || result.ToolCallID != "tc1" || result.Content != "contents" {
		t.Fatalf("bad result %+v", projected[1])
	}
	if _, ok := records[0].Event.(*event.SystemEvent); !ok {
		t.Fatal("mutated persistent record")
	}
}
