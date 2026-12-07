package main

import (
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
