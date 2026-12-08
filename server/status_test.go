package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

func statusPlugin(t *testing.T) (*hindsightPlugin, *engine, *fakeSourceHost) {
	t.Helper()
	eng, _, _ := engineFixture(t)
	src, _, host := sourceFixture(t)
	src.bindings = eng.bindings
	return &hindsightPlugin{engine: eng, client: &hindsightClient{}, source: src, wake: make(chan struct{}, 1)}, eng, host
}

func act(t *testing.T, p *hindsightPlugin, key, task, body string) (int, map[string]any) {
	t.Helper()
	resp, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{ActionKey: key, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "workspace", TaskID: task}, Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	if resp.Status == 0 {
		resp.Status = http.StatusOK
	}
	return resp.Status, out
}

func TestWorkspaceStatusHidesTasksTheCallerCannotRead(t *testing.T) {
	p, eng, host := statusPlugin(t)
	if _, err := eng.ReconcileNext(context.Background(), "workspace"); err != nil {
		t.Fatal(err)
	}
	eng.note("workspace", "task", errors.New("HTTP 422 from Hindsight"))
	eng.note("workspace", "gone", errors.New("secret-free but private failure"))
	eng.note("workspace", "retry", errRetryScheduled)

	status, out := act(t, p, "status.workspace", "", "")
	counts := out["counts"].(map[string]any)
	if status != 200 || out["bank"] != "bank" || counts["exported"].(float64)+counts["processing"].(float64) != 1 || counts["attention"] != 2.0 {
		t.Fatalf("status = %d %v", status, out)
	}
	problems := out["problems"].([]any)
	if len(problems) != 1 || problems[0].(map[string]any)["title"] != "Original" || out["hidden"] != 1.0 {
		t.Fatalf("problem list leaked or lost a task: %v", out)
	}
	if strings.Contains(fmt.Sprint(out), "private failure") {
		t.Fatal("unreadable task's error was exposed")
	}

	host.deny = true
	_, out = act(t, p, "status.workspace", "", "")
	if len(out["problems"].([]any)) != 0 || out["hidden"] != 2.0 {
		t.Fatalf("caller without conversation grants saw tasks: %v", out)
	}

	eng.finishScan("workspace", []taskRef{{ID: "task"}})
	if _, problems, _, _ := eng.counts("workspace"); len(problems) != 1 {
		t.Fatalf("deleted task's problem survived a full scan: %v", problems)
	}
}

func TestTaskStatusChecksAccessAndFiltersRelatedMemories(t *testing.T) {
	p, _, host := statusPlugin(t)
	recalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recalls++
		var body recallRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Query != "Original\nRelevant task" {
			t.Errorf("recall query %q, %v", body.Query, err)
		}
		fact := func(task string) string {
			return fmt.Sprintf(`{"text":"fact from %s","metadata":{"instance_id":"instance","workspace_id":"workspace","task_id":%q}}`, task, task)
		}
		fmt.Fprintf(w, `{"results":[%s,%s,%s]}`, fact("task"), fact("gone"), `{"text":"foreign","metadata":{"instance_id":"other","workspace_id":"workspace","task_id":"task"}}`)
	}))
	defer server.Close()
	p.client = testHindsightClient(t, server)

	status, out := act(t, p, "status.task", "task", "")
	if status != 200 || out["task"].(map[string]any)["state"] == nil || recalls != 0 {
		t.Fatalf("plain status = %d %v (recalls %d)", status, out, recalls)
	}
	_, out = act(t, p, "status.task", "task", `{"related":true}`)
	if memories := out["memories"].([]any); len(memories) != 0 || out["withheld"] != 2.0 || recalls != 1 {
		t.Fatalf("related memories leaked the current task, a deleted task or another instance: %v", out)
	}
	if _, out := act(t, p, "status.task", "gone", `{"related":true}`); out["bound"] != false || recalls != 1 {
		t.Fatalf("unreadable task answered: %v", out)
	}
	host.deny = true
	if status, _ := act(t, p, "status.task", "task", `{"related":true}`); status != http.StatusForbidden || recalls != 1 {
		t.Fatalf("caller without conversation grants got memories: %d", status)
	}
}

func TestRecallChecksGrantsBeforeQueryingHindsight(t *testing.T) {
	p, _, host := statusPlugin(t)
	recalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { recalls++; fmt.Fprint(w, `{"results":[]}`) }))
	defer server.Close()
	p.client = testHindsightClient(t, server)
	host.deny = true
	req := &pluginsdk.AgentToolRequest{Name: "recall", Context: pluginsdk.AgentToolContext{WorkspaceID: "workspace", Surface: "kanban-task"}, Arguments: map[string]any{"query": "why"}}
	if _, err := p.InvokeAgentTool(context.Background(), req); err == nil || recalls != 0 {
		t.Fatalf("recall without grants reached Hindsight: %v, %d", err, recalls)
	}
}

func TestRelatedMemoryQueryIsRedactedBeforeLeavingKandev(t *testing.T) {
	eng, _, _ := engineFixture(t)
	src, queries, _ := sourceFixture(t)
	src.bindings = eng.bindings
	src.cfg.APIKey, src.cfg.KandevPAT = "configured-writer-key", "configured-viewer-pat"
	queries.task.Task.Description = "Use configured-writer-key and configured-viewer-pat.\n<thinking>private-reasoning</thinking>\n-----BEGIN RSA PRIVATE KEY-----\nkey-material\n-----END RSA PRIVATE KEY-----\nKeep the hallway sensor."
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body recallRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		sent = body.Query
		fmt.Fprint(w, `{"results":[]}`)
	}))
	defer server.Close()
	p := &hindsightPlugin{engine: eng, client: testHindsightClient(t, server), source: src}
	if status, _ := act(t, p, "status.task", "task", `{"related":true}`); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	for _, secret := range []string{"configured-writer-key", "configured-viewer-pat", "private-reasoning", "key-material"} {
		if strings.Contains(sent, secret) {
			t.Fatalf("recall query leaked %q: %q", secret, sent)
		}
	}
	if !strings.Contains(sent, "Keep the hallway sensor.") {
		t.Fatalf("redaction dropped the visible text: %q", sent)
	}
}

func TestProblemListPagesPastTheCheckBudget(t *testing.T) {
	p, eng, _ := statusPlugin(t)
	for i := range 60 {
		eng.note("workspace", fmt.Sprintf("a%02d", i), errors.New("unreadable failure"))
	}
	eng.note("workspace", "task", errors.New("readable failure"))
	_, out := act(t, p, "status.workspace", "", "")
	if out["hidden"] != 50.0 || out["more"] != 11.0 || len(out["problems"].([]any)) != 0 || out["next"] != 50.0 {
		t.Fatalf("first page: hidden=%v more=%v next=%v", out["hidden"], out["more"], out["next"])
	}
	if strings.Contains(fmt.Sprint(out), "a49") {
		t.Fatal("cursor disclosed an unreadable task ID")
	}
	_, out = act(t, p, "status.workspace", "", `{"offset":50}`)
	problems := out["problems"].([]any)
	if len(problems) != 1 || problems[0].(map[string]any)["title"] != "Original" || out["hidden"] != 10.0 || out["more"] != 0.0 || out["next"] != 0.0 {
		t.Fatalf("readable failure past the budget unreachable: %v", out)
	}
}

func TestCursorIsIgnoredWithoutConversationGrants(t *testing.T) {
	p, eng, host := statusPlugin(t)
	for i := range 5 {
		eng.note("workspace", fmt.Sprintf("a%02d", i), errors.New("failure"))
	}
	host.deny = true
	for _, body := range []string{"", `{"offset":3}`, `{"offset":-7}`, `{"offset":99}`} {
		if _, out := act(t, p, "status.workspace", "", body); out["hidden"] != 5.0 || out["next"] != 0.0 || out["more"] != 0.0 {
			t.Fatalf("cursor %q changed what a caller without grants learns: %v", body, out)
		}
	}
}

func TestDisabledWorkspaceWebhook403IsNotAPATFailure(t *testing.T) {
	_, eng, _ := statusPlugin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := eng.bindings.set("workspace", "bank", false); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	cfg := eng.cfg
	cfg.KandevURL = server.URL
	_ = scheduleReconciliation(context.Background(), cfg, []string{"workspace"}, eng.noteScanIfEnabled)
	if msg := eng.scanError("workspace"); msg != "" {
		t.Fatalf("disabling mid-pass recorded %q", msg)
	}
}

func TestCancelledScanRecordsNoError(t *testing.T) {
	_, eng, _ := statusPlugin(t)
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		/* Bounded so server.Close never waits on a disconnect the server hasn't noticed yet. */
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer server.Close()
	cfg := eng.cfg
	cfg.KandevURL = server.URL
	if err := scheduleReconciliation(ctx, cfg, []string{"workspace"}, eng.noteScanIfEnabled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation became %v", err)
	}
	if msg := eng.scanError("workspace"); msg != "" {
		t.Fatalf("cancelled scan recorded %q", msg)
	}
}

func TestRejectedViewerPATShowsAsScanError(t *testing.T) {
	p, eng, _ := statusPlugin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer server.Close()
	cfg := eng.cfg
	cfg.KandevURL, cfg.KandevPAT = server.URL, "expired-pat"
	if err := scheduleReconciliation(context.Background(), cfg, []string{"workspace"}, eng.noteScan); err == nil {
		t.Fatal("rejected PAT reported success")
	}
	if _, out := act(t, p, "status.workspace", "", ""); !strings.Contains(fmt.Sprint(out["scan_error"]), "rejected the viewer PAT") {
		t.Fatalf("expired PAT never reached the status popup: %v", out)
	}
}

func TestTaskStatusSurvivesRecallOutage(t *testing.T) {
	p, eng, _ := statusPlugin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer server.Close()
	p.client = testHindsightClient(t, server)
	eng.note("workspace", "task", errors.New("HTTP 422 from Hindsight"))
	status, out := act(t, p, "status.task", "task", `{"related":true}`)
	if status != http.StatusOK || out["recall_error"] != true || out["error"] != "HTTP 422 from Hindsight" || out["task"] == nil {
		t.Fatalf("recall outage hid the local task status: %d %v", status, out)
	}
}

func TestWorkspaceScanFailureIsShownAndClearedAfterRecovery(t *testing.T) {
	p, eng, _ := statusPlugin(t)
	src := eng.source.(*testSource)
	src.err = errors.New("viewer PAT expired")
	if _, err := eng.ReconcileNext(context.Background(), "workspace"); err == nil {
		t.Fatal("inventory failure was swallowed")
	}
	if _, out := act(t, p, "status.workspace", "", ""); out["scan_error"] != "viewer PAT expired" {
		t.Fatalf("workspace-level failure invisible: %v", out)
	}
	src.err = nil
	if _, err := eng.ReconcileNext(context.Background(), "workspace"); err != nil {
		t.Fatal(err)
	}
	if _, out := act(t, p, "status.workspace", "", ""); out["scan_error"] != "" {
		t.Fatalf("recovered scan still reports failure: %v", out)
	}
}

func TestUnboundTaskStatusSkipsHostReadsAndCancellationPropagates(t *testing.T) {
	p, _, host := statusPlugin(t)
	host.deny = true
	resp, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{ActionKey: "status.task", Context: pluginsdk.VerifiedActionContext{WorkspaceID: "unbound", TaskID: "task"}})
	if err != nil || resp.Status != 0 || !strings.Contains(string(resp.Body), `"bound":false`) {
		t.Fatalf("unbound workspace needed grants: %+v %v", resp, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.HandleAction(ctx, &pluginsdk.PluginActionRequest{ActionKey: "status.task", Context: pluginsdk.VerifiedActionContext{WorkspaceID: "workspace", TaskID: "task"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation reported as access denial: %v", err)
	}
}

func TestReopenedTaskWithoutRecordClearsItsProblem(t *testing.T) {
	_, eng, _ := statusPlugin(t)
	eng.source.(*testSource).refs = []taskRef{{ID: "task", Archived: false}}
	eng.note("workspace", "task", errors.New("old record was broken"))
	if _, err := eng.ReconcileNext(context.Background(), "workspace"); err != nil {
		t.Fatal(err)
	}
	if _, problems, _, _ := eng.counts("workspace"); len(problems) != 0 {
		t.Fatalf("stale problem survived: %v", problems)
	}
}
