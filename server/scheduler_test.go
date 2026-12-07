package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
)

func TestSchedulerUsesViewerPATAndScopedBatches(t *testing.T) {
	eng, _, mem := engineFixture(t)
	p := &hindsightPlugin{cfg: eng.cfg, engine: eng}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer viewer-pat" || r.URL.Path != "/api/plugins/kandev-plugin-hindsight/webhooks/reconcile" {
			t.Error("scheduler lost authenticated plugin route")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 1 || body["workspace_id"] != "workspace" {
			t.Error("scheduler submitted unscoped input")
		}
		data, _ := json.Marshal(body)
		response, err := p.HandleWebhook(r.Context(), &pluginsdk.WebhookRequest{WebhookKey: "reconcile", Method: "POST", Body: data})
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(int(response.Status))
		w.Write(response.Body)
	}))
	defer server.Close()
	cfg := eng.cfg
	cfg.KandevURL, cfg.KandevPAT = server.URL, "viewer-pat"
	if err := scheduleReconciliation(context.Background(), cfg, eng.bindings.enabledWorkspaces(), eng.noteScan); err != nil {
		t.Fatal(err)
	}
	if len(mem.calls) != 1 || calls != 1 {
		t.Fatal("scheduler did not visit exactly one task and terminate its scan")
	}
}

func TestWebhookRejectsUntrustedPayloadAndPreservesCallerContext(t *testing.T) {
	eng, src, mem := engineFixture(t)
	p := &hindsightPlugin{cfg: eng.cfg, engine: eng}
	for _, req := range []*pluginsdk.WebhookRequest{
		{WebhookKey: "other", Method: "POST", Body: []byte(`{"workspace_id":"workspace"}`)},
		{WebhookKey: "reconcile", Method: "GET", Body: []byte(`{"workspace_id":"workspace"}`)},
		{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"workspace_id":"other"}`)},
		{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"workspace_id":"workspace","bank":"other"}`)},
		{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"workspace_id":"workspace"} {}`)},
	} {
		response, err := p.HandleWebhook(context.Background(), req)
		if err != nil || response.Status < 400 {
			t.Fatal("untrusted webhook accepted")
		}
	}
	if len(mem.calls) != 0 {
		t.Fatal("denied webhook reached memory")
	}
	src.err = context.Canceled
	response, err := p.HandleWebhook(context.Background(), &pluginsdk.WebhookRequest{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"workspace_id":"workspace"}`)})
	if err != nil {
		t.Fatal(err)
	}
	var reply reconcileReply
	if err := json.Unmarshal(response.Body, &reply); err != nil || !reply.Retry {
		t.Fatal("source denial was reported as successful synchronization")
	}
	if len(mem.calls) != 0 {
		t.Fatal("source denial wrote memory")
	}
	src.err = nil
	src.requireCaller = true
	caller := context.WithValue(context.Background(), testCallerKey{}, "viewer")
	response, err = p.HandleWebhook(caller, &pluginsdk.WebhookRequest{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"workspace_id":"workspace"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(response.Body, &reply); err != nil || reply.Retry || len(mem.calls) != 1 {
		t.Fatal("webhook detached its caller before source reads")
	}
}

func TestSchedulerDoesNotFollowCredentialRedirects(t *testing.T) {
	leaked := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = true
		w.Write([]byte(`{"more":false,"retry":false}`))
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer server.Close()
	cfg := config{KandevURL: server.URL, KandevPAT: "viewer-pat", LegacyBanks: map[string]string{"workspace": "bank"}}
	if err := scheduleReconciliation(context.Background(), cfg, []string{"workspace"}, func(string, error) {}); err == nil || leaked {
		t.Fatal("scheduler followed a credential-bearing redirect")
	}
}
