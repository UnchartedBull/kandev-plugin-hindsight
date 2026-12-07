package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestReopenedFailedRevisionRemainsEligible(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	mem.statuses[mem.calls[0].OperationID] = "completed"
	reconcile(t, eng)
	src.refs[0].Archived, src.refs[0].Revision = false, "r2"
	src.doc.Content = "Reopened: the first fix failed."
	reconcile(t, eng)
	mem.statuses[mem.calls[1].OperationID] = "failed"
	if err := reconcileResult(eng); err == nil {
		t.Fatal("failed reopened revision was acknowledged")
	}
	if err := reconcileResult(eng); !errors.Is(err, errRetryScheduled) || len(mem.calls) != 2 {
		t.Fatal("unchanged failed revision was resubmitted without backoff")
	}
	src.refs[0].Revision = "r3"
	src.doc.Content = "A later correction fixes the failed approach."
	reconcile(t, eng)
	if len(mem.calls) != 3 || mem.calls[2].Content != src.doc.Content || mem.calls[2].ID != mem.calls[0].ID {
		t.Fatal("reopened task lost retry eligibility")
	}
}

func TestJSONOutcomeSurvivesSourcePersistenceAndDelivery(t *testing.T) {
	sdk, queries, _ := sourceFixture(t)
	queries.task.Task.Description = "password=example\nFAILED\n<thinking>private scratch</thinking>"
	doc, err := sdk.Document(t.Context(), "workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	check := func(text string) {
		t.Helper()
		var evidence taskEvidence
		if err := json.Unmarshal([]byte(text), &evidence); err != nil {
			t.Errorf("sanitization corrupted evidence JSON: %v", err)
			return
		}
		if !strings.Contains(evidence.Request, "FAILED") || strings.Contains(evidence.Request, "example") || strings.Contains(evidence.Request, "private scratch") {
			t.Error("sanitization lost outcome or retained secret/private text")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope retainEnvelope
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Error(err)
			return
		}
		if len(envelope.Items) != 1 {
			t.Error("missing task evidence")
			return
		}
		check(envelope.Items[0].Content)
		fmt.Fprintf(w, `{"success":true,"async":true,"operation_id":%q}`, envelope.OperationID)
	}))
	defer server.Close()
	eng, src, _ := engineFixture(t)
	src.doc = doc
	eng.memory = testHindsightClient(t, server)
	reconcile(t, eng)
	record, err := eng.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	check(record.Document.Content)
	clean := sanitizeDocumentSecrets(document{Content: `{"password":"example","outcome":"FAILED"}`})
	var value map[string]string
	if err := json.Unmarshal([]byte(clean.Content), &value); err != nil || value["password"] != redacted || value["outcome"] != "FAILED" {
		t.Fatal("JSON credential keys leaked or outcome was lost")
	}
}

func TestOversizedEnvelopeCanRecoverAfterSourceCorrection(t *testing.T) {
	eng, src, mem := engineFixture(t)
	/* Quotes double during envelope encoding: test the delivery limit, not just raw text length. */
	src.doc.Content = strings.Repeat(`"`, maxHindsightBody/2)
	if err := reconcileResult(eng); err == nil {
		t.Fatal("oversized delivery envelope was accepted")
	}
	if len(mem.calls) != 0 {
		t.Fatal("oversized envelope reached memory")
	}
	if _, err := os.Stat(eng.recordPath("workspace", "task")); !os.IsNotExist(err) {
		t.Fatal("unsent oversized snapshot became immutable pending state")
	}
	src.doc.Content = "Corrected, bounded source evidence."
	reconcile(t, eng)
	if len(mem.calls) != 1 || mem.calls[0].Content != src.doc.Content {
		t.Fatal("source correction could not recover oversized export")
	}
}

func TestCorruptRecordDoesNotStarveOtherTasks(t *testing.T) {
	eng, src, mem := engineFixture(t)
	src.refs = append(src.refs, taskRef{ID: "task-next", Archived: true})
	src.documents = map[string]document{"task-next": {ID: "instance/workspace/task-next", Content: "Useful later task evidence.", Metadata: map[string]string{"workspace_id": "workspace", "task_id": "task-next"}}}
	path := eng.recordPath("workspace", "task")
	if err := os.WriteFile(path, []byte(`{"broken":`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reconcileResult(eng); err == nil {
		t.Fatal("corrupt record was hidden")
	}
	if len(mem.calls) != 1 || mem.calls[0].ID != "instance/workspace/task-next" {
		t.Fatal("corrupt record starved unrelated task")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"broken":` {
		t.Fatal("corrupt evidence record was overwritten")
	}
}

func TestMissingBankIsNotMistakenForLostOperation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer server.Close()
	client := testHindsightClient(t, server)
	if _, err := client.Retain(t.Context(), "missing", testDocument()); err == nil || errors.Is(err, errOperationNotFound) {
		t.Fatalf("retain 404 was treated as an unknown operation: %v", err)
	}
	if _, err := client.Operation(t.Context(), "bank", testOperationID); !errors.Is(err, errOperationNotFound) {
		t.Fatalf("operation lookup 404 must allow replay: %v", err)
	}
}

type rejectingMemory struct {
	testMemory
	reject bool
}

func (m *rejectingMemory) Retain(ctx context.Context, bank string, d document) (string, error) {
	if m.reject {
		m.calls = append(m.calls, d)
		return "", fmt.Errorf("%w: %v", errRetainRejected, statusError(422))
	}
	return m.testMemory.Retain(ctx, bank, d)
}

func TestDefinitiveRejectionBacksOffAndAcceptsLaterRevision(t *testing.T) {
	eng, src, _ := engineFixture(t)
	mem := &rejectingMemory{reject: true}
	eng.memory = mem
	if err := reconcileResult(eng); !errors.Is(err, errRetryScheduled) {
		t.Fatalf("rejected snapshot was not abandoned with backoff: %v", err)
	}
	if err := reconcileResult(eng); !errors.Is(err, errRetryScheduled) || len(mem.calls) != 1 {
		t.Fatal("rejected snapshot was replayed instead of waiting for backoff")
	}
	r, err := eng.load("workspace", "task")
	if err != nil || r.PendingHash != "" || r.Submitting || r.Failures != 1 {
		t.Fatalf("rejected snapshot stayed pinned: %+v %v", r, err)
	}
	mem.reject = false
	src.refs[0].Revision = "corrected"
	src.doc.Content = "Shortened, corrected evidence."
	reconcile(t, eng)
	if len(mem.calls) != 2 || mem.calls[1].Content != src.doc.Content {
		t.Fatal("corrected revision was not submitted after a definitive rejection")
	}
}

func TestRetainClassifiesOnlyDefinitiveRejections(t *testing.T) {
	for _, tc := range []struct {
		code     int
		rejected bool
	}{{400, true}, {413, true}, {422, true}, {401, false}, {404, false}, {429, false}, {500, false}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code) }))
		_, err := testHindsightClient(t, server).Retain(t.Context(), "bank", testDocument())
		server.Close()
		if err == nil || errors.Is(err, errRetainRejected) != tc.rejected {
			t.Errorf("HTTP %d: rejected=%v, want %v (%v)", tc.code, errors.Is(err, errRetainRejected), tc.rejected, err)
		}
	}
}

type configHost struct {
	*fakeSourceHost
	values map[string]any
}

func (h configHost) GetConfig(context.Context) (map[string]any, error) { return h.values, nil }

func TestRepeatedSetHostReplacesLoopAndEngine(t *testing.T) {
	t.Setenv("KANDEV_PLUGIN_DATA_DIR", t.TempDir())
	_, _, source := sourceFixture(t)
	host := configHost{fakeSourceHost: source, values: map[string]any{"instance_id": "instance", "kandev_url": "http://127.0.0.1:1", "hindsight_url": "http://127.0.0.1:1", "api_key": "key", "banks": map[string]any{"workspace": "bank"}, "allow_insecure_http": true, "interval_seconds": 3600}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &hindsightPlugin{ctx: ctx, wake: make(chan struct{}, 1)}
	p.SetHost(host)
	first, firstStop := p.engine, p.stop
	if first == nil || firstStop == nil {
		t.Fatal("first SetHost did not configure the plugin")
	}
	p.SetHost(host)
	if p.engine == first {
		t.Fatal("second SetHost kept the old engine")
	}
	if first.lock.Fd() != ^uintptr(0) {
		t.Fatal("previous engine's lock file was leaked")
	}
	if _, err := first.ReconcileNext(ctx, "workspace"); err == nil {
		t.Fatal("previous engine can still reconcile after replacement")
	}
}

func TestAmbiguousAcknowledgementKeepsReplayingOriginalOperation(t *testing.T) {
	var posts []retainEnvelope
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"operation_id":%q,"status":"processing"}`, posts[0].OperationID)
			return
		}
		var envelope retainEnvelope
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Error(err)
		}
		posts = append(posts, envelope)
		if len(posts) == 1 {
			fmt.Fprint(w, `{"success":true,"async":false}`) // accepted but malformed acknowledgement
			return
		}
		fmt.Fprintf(w, `{"success":true,"async":true,"operation_id":%q}`, envelope.OperationID)
	}))
	defer server.Close()
	eng, src, _ := engineFixture(t)
	eng.memory = testHindsightClient(t, server)
	if err := reconcileResult(eng); err == nil || errors.Is(err, errRetryScheduled) {
		t.Fatalf("ambiguous acknowledgement was hidden or treated as rejection: %v", err)
	}
	original := posts[0]
	src.refs[0].Revision = "corrected"
	src.doc.Content = "Corrected evidence that must wait for the original operation."
	reconcile(t, eng)
	reconcile(t, eng)
	if len(posts) != 2 || posts[1].OperationID != original.OperationID || posts[1].Items[0].Content != original.Items[0].Content {
		t.Fatalf("correction overlapped a possibly queued operation: %+v", posts)
	}
}
