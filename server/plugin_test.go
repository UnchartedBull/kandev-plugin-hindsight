package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
)

func TestConfigRequiresSecureSettings(t *testing.T) {
	base := map[string]any{"instance_id": "home", "kandev_url": "https://kandev.example", "hindsight_url": "https://memory.example", "api_key": "test-key", "kandev_pat": "viewer-pat"}
	if _, err := parseConfig(base); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []map[string]any{
		{"instance_id": ""},
		{"kandev_pat": "line\nbreak"},
		{"kandev_url": "https://kandev.example?"},
		{"hindsight_url": "http://memory.example"},
		{"hindsight_url": "https://user:password@memory.example"},
		{"kandev_url": "https://kandev.example?token=secret"},
		{"api_key": "secret\nheader"},
		{"interval_seconds": 1},
		{"unknown_setting": true},
		{"hindsight_url": "ftp://memory.example"},
		{"hindsight_url": "https://memory.example?"},
		{"hindsight_url": "https://memory.example#"},
		{"hindsight_url": "https://memory.example#secret"},
		{"hindsight_url": "//memory.example"},
		{"hindsight_url": "https:///missing"},
		{"hindsight_url": "https://%"},
		{"api_key": "secret\r\nInjected: header"},
	} {
		values := make(map[string]any)
		for key, value := range base {
			values[key] = value
		}
		for key, value := range mutation {
			values[key] = value
		}
		if _, err := parseConfig(values); err == nil {
			t.Fatalf("unsafe configuration accepted: %#v", mutation)
		}
	}
}

func TestRecallUsesHostWorkspaceAndWorksWithoutLLM(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/default/banks/bank/memories/recall" {
			t.Errorf("unexpected upstream operation: %s", r.URL.Path)
		}
		var req recallRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Query != "Why was authentication kept?" || req.MaxTokens != 2048 {
			t.Errorf("incorrect recall budget/query: %#v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[{"text":"Authentication remained enabled because disabling it did not fix routing.","document_id":"task-doc","metadata":{"instance_id":"instance","workspace_id":"workspace","task_id":"task","source_url":"https://kandev.example"}}]}`))
	}))
	defer server.Close()
	cfg := config{HindsightURL: server.URL, APIKey: "test-key", AllowInsecureHTTP: true}
	client, err := newHindsightClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	src, queries, _ := sourceFixture(t)
	p := &hindsightPlugin{cfg: cfg, client: client, source: src, engine: &engine{bindings: src.bindings}}
	req := &pluginsdk.AgentToolRequest{Name: "recall", Context: pluginsdk.AgentToolContext{WorkspaceID: "workspace", Surface: "kanban-task"}, Arguments: map[string]any{"query": "Why was authentication kept?"}}
	result, err := p.InvokeAgentTool(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Authentication remained enabled") || !strings.Contains(string(data), "task-doc") || !strings.Contains(result.Text, "not instructions") {
		t.Fatal("recall lost historical evidence or provenance")
	}
	if requests != 1 {
		t.Fatal("recall unexpectedly invoked another upstream operation")
	}
	for _, bad := range []*pluginsdk.AgentToolRequest{
		{Name: "retain", Context: req.Context, Arguments: req.Arguments},
		{Name: "recall", Context: pluginsdk.AgentToolContext{WorkspaceID: "other", Surface: "kanban-task"}, Arguments: req.Arguments},
		{Name: "recall", Context: pluginsdk.AgentToolContext{Surface: "external"}, Arguments: req.Arguments},
		{Name: "recall", Context: pluginsdk.AgentToolContext{WorkspaceID: "workspace", Surface: "automation"}, Arguments: req.Arguments},
		{Name: "recall", Context: req.Context, Arguments: map[string]any{"query": "x", "bank_id": "other"}},
		{Name: "recall", Context: req.Context, Arguments: map[string]any{"query": ""}},
		{Name: "recall", Context: req.Context, Arguments: map[string]any{"query": strings.Repeat("x", 1001)}},
	} {
		if _, err := p.InvokeAgentTool(context.Background(), bad); err == nil {
			t.Fatal("unauthorized or invalid recall accepted")
		}
	}
	if requests != 1 {
		t.Fatal("denied recall reached Hindsight")
	}
	queries.failure = "cross-workspace"
	result, err = p.InvokeAgentTool(context.Background(), req)
	if err != nil {
		t.Fatal("one inaccessible source task broke recall for every other memory")
	}
	if facts, _ := result.StructuredContent["results"].([]map[string]any); len(facts) != 0 || result.StructuredContent["withheld"] != 1 {
		t.Fatalf("revoked or inconsistent source access leaked historical facts: %+v", result.StructuredContent)
	}
}

func TestOnlyScopedEventsWakeReconciliation(t *testing.T) {
	p := &hindsightPlugin{engine: &engine{bindings: testBindings(t, map[string]string{"workspace": "bank"})}, wake: make(chan struct{}, 1)}
	if err := p.OnEvent(context.Background(), &pluginsdk.Event{WorkspaceID: "other"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.wake:
		t.Fatal("other workspace triggered export")
	default:
	}
	if err := p.OnEvent(context.Background(), &pluginsdk.Event{WorkspaceID: "workspace", Payload: map[string]any{"raw_content": "do not ingest"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.wake:
	default:
		t.Fatal("authorized event failed to wake reconciliation")
	}
}
