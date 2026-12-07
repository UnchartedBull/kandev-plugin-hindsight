package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
)

func TestPlainHTTPNeedsOptInOnlyOffLoopback(t *testing.T) {
	base := map[string]any{"instance_id": "home", "hindsight_url": "https://memory.example", "api_key": "key"}
	for url, ok := range map[string]bool{
		"http://127.0.0.1:8080":   true,
		"http://localhost:8080":   true,
		"http://[::1]:8080":       true,
		"http://192.168.1.5":      false,
		"http://127.0.0.1.nip.io": false,
	} {
		values := map[string]any{"kandev_url": url}
		for k, v := range base {
			values[k] = v
		}
		if _, err := parseConfig(values); (err == nil) != ok {
			t.Errorf("%s accepted=%t, want %t (%v)", url, err == nil, ok, err)
		}
	}
}

/* connectionFixture serves Hindsight and the plugin's own Kandev webhook from one server. */
func connectionFixture(t *testing.T, apiKey, webhookStatus int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/default/banks":
			w.WriteHeader(apiKey)
			fmt.Fprint(w, `{"banks":[],"total":0,"limit":1000,"offset":0}`)
		case "/openapi.json":
			fmt.Fprint(w, `{"paths":{"/v1/default/banks/{bank_id}/memories":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/RetainRequest"}}}}}}},"components":{"schemas":{"RetainRequest":{"properties":{"operation_id":{"type":"string"}}}}}}`)
		case "/api/plugins/" + pluginID + "/webhooks/reconcile":
			if body, _ := io.ReadAll(r.Body); r.Header.Get("Authorization") != "Bearer viewer-pat" || !strings.Contains(string(body), `"probe":true`) {
				t.Error("probe did not send the PAT and probe body")
			}
			w.WriteHeader(webhookStatus)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func testConnection(t *testing.T, values map[string]any) []any {
	t.Helper()
	p := &hindsightPlugin{}
	p.UnimplementedPlugin.SetHost(configHost{fakeSourceHost: &fakeSourceHost{}, values: values})
	status, out := invoke(t, p, "connection.test", "")
	if status != http.StatusOK {
		t.Fatalf("connection.test status %d", status)
	}
	return out["checks"].([]any)
}

func TestConnectionTestReportsEachLink(t *testing.T) {
	for _, tc := range []struct {
		name            string
		apiKey, webhook int
		want            string
	}{
		{"all good", 200, 204, "settings:true hindsight:true kandev:true"},
		{"bad key", 401, 204, "settings:true hindsight:false kandev:true"},
		{"bad PAT", 200, 401, "settings:true hindsight:true kandev:false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := connectionFixture(t, tc.apiKey, tc.webhook)
			checks := testConnection(t, map[string]any{"instance_id": "home", "kandev_url": server.URL, "kandev_pat": "viewer-pat", "hindsight_url": server.URL, "api_key": "key"})
			var got []string
			for _, c := range checks {
				check := c.(map[string]any)
				got = append(got, fmt.Sprintf("%s:%t", check["name"], check["ok"]))
				if check["ok"] == false && check["detail"] == "" {
					t.Errorf("failed check %s has no explanation", check["name"])
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("checks = %v", checks)
			}
		})
	}
	checks := testConnection(t, map[string]any{"instance_id": "home", "kandev_url": "http://192.168.1.5", "hindsight_url": "https://memory.example", "api_key": "key"})
	if len(checks) != 1 || checks[0].(map[string]any)["ok"] != false || !strings.Contains(checks[0].(map[string]any)["detail"].(string), "allow_insecure_http") {
		t.Fatalf("invalid settings were not explained: %v", checks)
	}
}

func TestWebhookProbeDoesNoWork(t *testing.T) {
	resp, err := (&hindsightPlugin{}).HandleWebhook(context.Background(), &pluginsdk.WebhookRequest{WebhookKey: "reconcile", Method: "POST", Body: []byte(`{"probe":true}`)})
	if err != nil || resp.Status != http.StatusNoContent {
		t.Fatalf("probe = %+v, %v", resp, err)
	}
}

func TestConcurrentBankCreationNeverTargetsAnExistingBank(t *testing.T) {
	eng, _, _ := engineFixture(t)
	var mu sync.Mutex
	puts := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			mu.Lock()
			puts[r.URL.EscapedPath()] = body["name"]
			mu.Unlock()
			fmt.Fprint(w, `{}`)
		case http.MethodGet:
			fmt.Fprint(w, `{"banks":[{"bank_id":"bank"}],"total":1,"limit":1000,"offset":0}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	}))
	defer server.Close()
	p := &hindsightPlugin{engine: eng, client: testHindsightClient(t, server)}
	for _, body := range []string{`{"name":""}`, `{"name":"tab\there"}`, `{"bank":"bank"}`} {
		if status, _ := invoke(t, p, "banks.create", body); status != http.StatusBadRequest {
			t.Fatalf("%s status %d", body, status)
		}
	}
	const n = 8
	created := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{ActionKey: "banks.create", Context: pluginsdk.VerifiedActionContext{WorkspaceID: "workspace"}, Body: []byte(`{"name":" Same name "}`)})
			var out struct{ Created string }
			if err != nil || json.Unmarshal(resp.Body, &out) != nil {
				t.Error(err)
			}
			created[i] = out.Created
		}()
	}
	wg.Wait()
	if len(puts) != n {
		t.Fatalf("concurrent creates collided or were lost: %v", puts)
	}
	idPattern := regexp.MustCompile(`^kandev-[0-9a-f]{16}$`)
	for _, id := range created {
		if !idPattern.MatchString(id) || puts["/gateway%2Ftenant/v1/default/banks/"+id] != "Same name" {
			t.Fatalf("created %q not written as its own bank: %v", id, puts)
		}
	}
}
