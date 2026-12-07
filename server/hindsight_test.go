package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testOperationID = "ac0172a4-37d1-4a68-a5b3-0b7883d1aeca"

func testHindsightClient(t *testing.T, server *httptest.Server) *hindsightClient {
	t.Helper()
	client, err := newHindsightClient(config{HindsightURL: server.URL + "/gateway%2Ftenant/", APIKey: "opaque-operator-credential", KandevPAT: "opaque-viewer-credential", AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	client.replayVerified = true
	return client
}

func testDocument() document {
	return document{ID: "instance/workspace/task", OperationID: testOperationID, Content: "Decision: use PostgreSQL.\npassword=do-not-export\nopaque-operator-credential opaque-viewer-credential", Context: "Kandev source evidence", Metadata: map[string]string{"source_hash": "abc123", "title": "api_key=private-title", "summary": "opaque-viewer-credential"}, Tags: []string{"workspace:one"}, ObservationScopes: [][]string{{"workspace:one"}}}
}

func TestHindsightRetainAndReplayContract(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/gateway%2Ftenant/v1/default/banks/bank%2Fodd%3F%23/memories" {
			t.Errorf("wrong request route: %s %s", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("Authorization") != "Bearer opaque-operator-credential" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing documented authentication or content type")
		}
		if r.Header.Get("Idempotency-Key") != "" {
			t.Error("unsupported idempotency header")
		}
		var body struct {
			Async bool             `json:"async"`
			ID    string           `json:"operation_id"`
			Items []map[string]any `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if !body.Async || body.ID != testOperationID || len(body.Items) != 1 {
			t.Errorf("invalid async retain envelope: %#v", body)
		}
		if len(body.Items) == 1 {
			item := body.Items[0]
			if item["document_id"] != "instance/workspace/task" || item["operation_id"] != nil {
				t.Error("unstable document identity or leaked internal operation field")
			}
			encoded, _ := json.Marshal(item)
			for _, secret := range []string{"do-not-export", "private-title", "opaque-operator-credential", "opaque-viewer-credential"} {
				if strings.Contains(string(encoded), secret) {
					t.Error("credential escaped sanitization")
				}
			}
			if !strings.Contains(item["content"].(string), "Decision: use PostgreSQL.") || item["metadata"].(map[string]any)["source_hash"] != "abc123" {
				t.Error("lost evidence or source version")
			}
		}
		fmt.Fprintf(w, `{"success":true,"async":true,"bank_id":"bank","items_count":1,"operation_id":%q}`, testOperationID)
	}))
	defer server.Close()
	client := testHindsightClient(t, server)
	for range 2 {
		id, err := client.Retain(context.Background(), "bank/odd?#", testDocument())
		if err != nil || id != testOperationID {
			t.Fatalf("retain: %q %v", id, err)
		}
	}
	if requests.Load() != 2 {
		t.Fatal("replay must resubmit the same persisted UUID")
	}
}

func TestHindsightURLPolicy(t *testing.T) {
	for _, address := range []string{"http://example.org", "ftp://example.org", "https://user:secret@example.org", "https://example.org?key=secret", "https://example.org?", "https://example.org#", "https://example.org#secret", "//example.org", "https:///missing", "https://%"} {
		if _, err := newHindsightClient(config{HindsightURL: address}); err == nil {
			t.Errorf("accepted unsafe URL %q", address)
		}
	}
	if _, err := newHindsightClient(config{HindsightURL: "https://example.org/prefix"}); err != nil {
		t.Fatal(err)
	}
	if _, err := newHindsightClient(config{HindsightURL: "https://example.org", APIKey: "secret\r\nInjected: header"}); err == nil {
		t.Fatal("accepted header injection")
	}
}

func TestHindsightOperationStatusAndEscaping(t *testing.T) {
	for _, tc := range []struct{ status, children, want string }{
		{"pending", `[]`, "pending"}, {"completed", `[{"operation_id":"child","status":"failed","error_message":"server-secret"}]`, "failed"},
		{"completed", `[{"operation_id":"child","status":"cancelled"}]`, "cancelled"}, {"completed", `[{"operation_id":"child","status":"processing"}]`, "processing"},
		{"completed", `[{"operation_id":"child","status":"completed"}]`, "completed"},
		{"failed", `[{"operation_id":"old","status":"failed"},{"operation_id":"still-running","status":"processing"}]`, "processing"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.EscapedPath() != "/gateway%2Ftenant/v1/default/banks/bank%2Fa/operations/op%2Fa%3F%23" || r.Method != "GET" {
					t.Error("operation ID not escaped")
				}
				fmt.Fprintf(w, `{"operation_id":"op/a?#","status":%q,"child_operations":%s}`, tc.status, tc.children)
			}))
			defer server.Close()
			op, err := testHindsightClient(t, server).Operation(context.Background(), "bank/a", "op/a?#")
			if err != nil || op.Status != tc.want {
				t.Fatalf("status=%q err=%v", op.Status, err)
			}
		})
	}
}

func TestHindsightErrorsAreSafe(t *testing.T) {
	for _, tc := range []struct {
		code    int
		body    string
		missing bool
	}{
		{401, "server-secret", false}, {500, "server-secret", false}, {404, "server-secret", true},
		{200, `{"operation_id":"op","status":"not_found"}`, true}, {200, "server-secret", false},
		{200, `{"operation_id":"op","status":"server-secret"}`, false}, {200, `{"operation_id":"other","status":"completed"}`, false},
		{200, `{"operation_id":"op","status":"completed","child_operations":[{"status":"server-secret"}]}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code); fmt.Fprint(w, tc.body) }))
		_, err := testHindsightClient(t, server).Operation(context.Background(), "bank", "op")
		server.Close()
		if err == nil || strings.Contains(err.Error(), "server-secret") || strings.Contains(err.Error(), "opaque-operator-credential") {
			t.Fatalf("unsafe or missing error: %v", err)
		}
		if errors.Is(err, errOperationNotFound) != tc.missing {
			t.Fatalf("wrong missing-operation classification: %v", err)
		}
	}
}

func TestHindsightRejectsBadAcknowledgements(t *testing.T) {
	for _, body := range []string{`{"success":true,"async":true,"operation_id":""}`, `{"success":true,"async":true,"operation_id":"wrong"}`, `{"success":false,"async":true}`, `{"success":true,"async":false}`, `{"success":true,"async":true,"operation_id":"` + testOperationID + `","operation_ids":["one","two"]}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		_, err := testHindsightClient(t, server).Retain(context.Background(), "bank", testDocument())
		server.Close()
		if err == nil {
			t.Fatal("accepted incomplete/mismatched acknowledgement")
		}
	}
}

func TestHindsightRejectsRedirects(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	if _, err := testHindsightClient(t, server).Retain(context.Background(), "bank", testDocument()); err == nil {
		t.Fatal("followed credential-bearing redirect")
	}
	if leaked.Load() != 0 {
		t.Fatal("redirect reached another server")
	}
}

func TestHindsightBoundsBodiesAndTime(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, strings.Repeat("x", maxHindsightBody+1))
	}))
	defer server.Close()
	client := testHindsightClient(t, server)
	doc := testDocument()
	doc.Content = strings.Repeat("x", maxHindsightBody+1)
	if _, err := client.Retain(context.Background(), "bank", doc); err == nil || requests.Load() != 0 {
		t.Fatal("oversized document was submitted/truncated")
	}
	if _, err := client.Operation(context.Background(), "bank", "op"); err == nil {
		t.Fatal("accepted unbounded response")
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	client = testHindsightClient(t, slow)
	client.http.Timeout = 20 * time.Millisecond
	if _, err := client.Operation(context.Background(), "bank", "op"); err == nil {
		t.Fatal("ignored HTTP timeout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Operation(ctx, "bank", "op"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost caller cancellation: %v", err)
	}
}

func TestHindsightRecallContractAndTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/default/banks/workspace/memories/recall" {
			t.Error("wrong recall route")
		}
		var req recallRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Query != "Which database was chosen? [REDACTED] [REDACTED]" || req.Budget != "mid" || req.MaxTokens != 1024 || req.PreferObservations || strings.Join(req.Types, ",") != "world,experience" {
			t.Error("lost recall options or leaked query credentials")
		}
		fmt.Fprint(w, `{"results":[{"id":"fact","text":"PostgreSQL","metadata":{"source_hash":"abc123"}}]}`)
	}))
	defer server.Close()
	client, err := newHindsightClient(config{HindsightURL: server.URL, APIKey: "opaque-operator-credential", KandevPAT: "opaque-viewer-credential"})
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = server.Client().Transport
	response, err := client.Recall(context.Background(), "workspace", recallRequest{Query: "Which database was chosen? opaque-operator-credential opaque-viewer-credential", MaxTokens: 1024, Types: []string{"world", "experience"}})
	if err != nil || len(response.Results) != 1 || response.Results[0]["text"] != "PostgreSQL" {
		t.Fatalf("recall=%#v err=%v", response, err)
	}
}
