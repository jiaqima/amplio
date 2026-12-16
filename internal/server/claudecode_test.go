// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"amplio/internal/db"
	"amplio/internal/event"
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

func TestClaudeActivityChatModes(t *testing.T) {
	srv, _, store := newTestServer(t)
	ctx := t.Context()
	const sid = "native-chat"
	if err := store.CreateRun(ctx, db.RunRecord{RunID: testRun}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, db.SessionRecord{
		RunID: testRun, SessionID: sid, AgentType: "standard_agent", Status: db.SessionConcluded,
	}); err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 2; step++ {
		if _, err := store.AdvanceStep(ctx, testRun, sid); err != nil {
			t.Fatal(err)
		}
		evs := []event.Event{
			&event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"Reading"},{"type":"tool_use","id":"tc%d","name":"Read","input":{"file_path":"README.md"}}]}}`, step)},
			&event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tc%d","content":"contents"}]}}`, step)},
			&event.SystemEvent{Marker: event.MarkerClaudeCodeActivity, Content: `{"type":"assistant","message":{"content":[{"type":"text","text":"Done"}]}}`},
			&event.AssistantEvent{Content: "Done", Usage: &event.Usage{TotalTokens: 42}},
		}
		if err := store.FinalizeStep(ctx, testRun, sid, step, evs); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, query string
		steps       []int
		more, usage bool
	}{
		{"live", "", []int{1, 2}, false, true},
		{"ranged", "&from_step=1&to_step=1", []int{1}, false, false},
		{"newest-page", "&limit=1", []int{2}, true, true},
		{"older-page", "&limit=1&before_step=2", []int{1}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/runs/"+testRun+"/sessions/"+sid+"/chat?token=secret"+tc.query, nil)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			var feed chatFeed
			if err := json.Unmarshal(w.Body.Bytes(), &feed); err != nil {
				t.Fatal(err)
			}
			if len(feed.Messages) != 2*len(tc.steps) || feed.HasMore != tc.more {
				t.Fatalf("unexpected feed: %+v", feed)
			}
			if (feed.Usage != nil) != tc.usage || (feed.Usage != nil && feed.Usage.TotalTokens != 42) {
				t.Fatalf("unexpected usage: %+v", feed.Usage)
			}
			for i, step := range tc.steps {
				call, final := feed.Messages[2*i], feed.Messages[2*i+1]
				if call.Step != step || call.Content != "Reading" || len(call.ToolCalls) != 1 || !call.ToolCalls[0].Completed || call.ToolCalls[0].Name != "Read" {
					t.Fatalf("missing native activity or completion: %+v", call)
				}
				if final.Step != step || final.Content != "Done" || len(final.ToolCalls) != 0 {
					t.Fatalf("unexpected final message: %+v", final)
				}
			}
			if tc.more && feed.NextBeforeStep != 2 {
				t.Fatalf("cursor = %d, want 2", feed.NextBeforeStep)
			}
		})
	}
}
