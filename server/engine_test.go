package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

type testSource struct {
	refs          []taskRef
	doc           document
	documents     map[string]document
	err           error
	documentErr   error
	requireCaller bool
	/* onDocument runs while the document is "being fetched", to simulate concurrent admin changes. */
	onDocument func()
}

type testCallerKey struct{}

func (s *testSource) Tasks(ctx context.Context, _ string) ([]taskRef, error) {
	if s.requireCaller && ctx.Value(testCallerKey{}) != "viewer" {
		return nil, errors.New("live caller context was lost")
	}
	return s.refs, s.err
}
func (s *testSource) Document(_ context.Context, _, task string) (document, error) {
	if s.onDocument != nil {
		s.onDocument()
	}
	d := s.doc
	if selected, ok := s.documents[task]; ok {
		d = selected
	}
	metadata := d.Metadata
	d.Metadata = make(map[string]string)
	for k, v := range metadata {
		d.Metadata[k] = v
	}
	return d, cmp.Or(s.err, s.documentErr)
}

type testMemory struct {
	calls        []document
	statuses     map[string]string
	loseResponse bool
}

func (m *testMemory) Retain(_ context.Context, _ string, d document) (string, error) {
	if m.statuses == nil {
		m.statuses = make(map[string]string)
	}
	if _, exists := m.statuses[d.OperationID]; !exists {
		m.calls = append(m.calls, d)
		m.statuses[d.OperationID] = "pending"
	}
	if m.loseResponse {
		m.loseResponse = false
		return "", errors.New("response lost after acceptance")
	}
	return d.OperationID, nil
}

func (m *testMemory) Operation(_ context.Context, _, id string) (operation, error) {
	status, ok := m.statuses[id]
	if !ok {
		return operation{}, errOperationNotFound
	}
	return operation{ID: id, Status: status}, nil
}

func engineFixture(t *testing.T) (*engine, *testSource, *testMemory) {
	t.Helper()
	cfg := config{InstanceID: "instance"}
	src := &testSource{refs: []taskRef{{ID: "task", Archived: true}}, doc: document{
		ID: "instance/workspace/task", Content: "The first approach failed; no deployment was performed.",
		Metadata: map[string]string{"workspace_id": "workspace", "task_id": "task"},
	}}
	mem := &testMemory{}
	return newBoundEngine(t, cfg, src, mem, t.TempDir()), src, mem
}

/* newBoundEngine opens an engine on dir with "workspace" bound to "bank" and already exported, so the bank is fixed. */
func newBoundEngine(t *testing.T, cfg config, src source, mem memory, dir string) *engine {
	t.Helper()
	eng, err := newEngine(cfg, src, mem, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.bindings.set("workspace", "bank", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.bindings.claim("workspace", "bank"); err != nil {
		t.Fatal(err)
	}
	return eng
}

func reconcile(t *testing.T, eng *engine) {
	t.Helper()
	if err := reconcileResult(eng); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveRetentionSurvivesRestartWithoutDuplicates(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	if len(mem.calls) != 1 || mem.calls[0].Content != src.doc.Content {
		t.Fatalf("source evidence not retained: %#v", mem.calls)
	}
	r, err := eng.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if r.CompletedHash != "" || r.OperationID == "" {
		t.Fatal("accepted operation was incorrectly marked complete")
	}
	restarted, err := newEngine(eng.cfg, src, mem, eng.dir)
	if err != nil {
		t.Fatal(err)
	}
	reconcile(t, restarted)
	if len(mem.calls) != 1 {
		t.Fatal("restart duplicated pending ingestion")
	}
	mem.statuses[r.OperationID] = "completed"
	reconcile(t, restarted)
	reconcile(t, restarted)
	r, err = restarted.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if r.CompletedHash == "" || r.PendingHash != "" || len(mem.calls) != 1 {
		t.Fatal("completed source was not durably deduplicated")
	}
}

func TestLostAcceptanceResponseReplaysPersistedOperation(t *testing.T) {
	eng, src, mem := engineFixture(t)
	mem.loseResponse = true
	if err := reconcileResult(eng); err == nil {
		t.Fatal("lost response was hidden")
	}
	first, err := eng.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if !first.Submitting {
		t.Fatal("uncertain submission was discarded")
	}
	restarted, err := newEngine(eng.cfg, src, mem, eng.dir)
	if err != nil {
		t.Fatal(err)
	}
	reconcile(t, restarted)
	second, err := restarted.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if len(mem.calls) != 1 || first.OperationID != second.OperationID || second.Submitting {
		t.Fatal("uncertain submission created another operation")
	}
}

func TestCorrectionWaitsForPreviousRevision(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	first := mem.calls[0]
	src.doc.Content = "The task was reopened; the old approach remains rejected."
	src.refs[0].Archived = false
	reconcile(t, eng)
	if len(mem.calls) != 1 {
		t.Fatal("new revision raced unfinished ingestion")
	}
	mem.statuses[first.OperationID] = "completed"
	reconcile(t, eng)
	if len(mem.calls) != 2 || mem.calls[1].ID != first.ID || mem.calls[1].Content != src.doc.Content || mem.calls[1].OperationID == first.OperationID {
		t.Fatal("reopening was not a serialized replacement")
	}
}

func TestFailedIngestionIsNotAcknowledged(t *testing.T) {
	eng, _, mem := engineFixture(t)
	reconcile(t, eng)
	mem.statuses[mem.calls[0].OperationID] = "failed"
	if err := reconcileResult(eng); err == nil {
		t.Fatal("ingestion failure was hidden")
	}
	r, err := eng.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if r.CompletedHash != "" || r.Failures != 1 || r.RetryAfter == "" {
		t.Fatal("failed ingestion acknowledged source revision or skipped backoff")
	}
	if err := reconcileResult(eng); !errors.Is(err, errRetryScheduled) || len(mem.calls) != 1 {
		t.Fatal("unchanged failed revision was resubmitted before its backoff elapsed")
	}
	r.RetryAfter = "2000-01-01T00:00:00Z"
	if err := eng.save(r); err != nil {
		t.Fatal(err)
	}
	reconcile(t, eng)
	if len(mem.calls) != 2 || mem.calls[0].OperationID == mem.calls[1].OperationID {
		t.Fatal("failed source did not receive a fresh replacement after backoff")
	}
	mem.statuses[mem.calls[1].OperationID] = "completed"
	reconcile(t, eng)
	if r, _ = eng.load("workspace", "task"); r.Failures != 0 || r.RetryAfter != "" || r.CompletedHash == "" {
		t.Fatal("successful retry did not clear failure backoff")
	}
}

func TestUnchangedTaskSkipsTranscriptReads(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	mem.statuses[mem.calls[0].OperationID] = "completed"
	reconcile(t, eng)
	src.documentErr = errors.New("transcript must not be re-read for an unchanged revision")
	reconcile(t, eng)
	src.documentErr = nil
	src.refs[0].Revision = "changed"
	src.doc.Content = "A later correction."
	reconcile(t, eng)
	if len(mem.calls) != 2 || mem.calls[1].Content != src.doc.Content {
		t.Fatal("changed revision was not re-exported")
	}
}

func TestConversationEditWithoutTaskRevisionIsRevalidated(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	mem.statuses[mem.calls[0].OperationID] = "completed"
	reconcile(t, eng)
	src.doc.Content = "A message was edited; the task row did not change."
	reconcile(t, eng)
	if len(mem.calls) != 1 {
		t.Fatal("recently verified archived task was re-read")
	}
	r, err := eng.load("workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	r.VerifiedAt = time.Now().Add(-revalidateAfter - time.Minute).UTC().Format(time.RFC3339)
	if err := eng.save(r); err != nil {
		t.Fatal(err)
	}
	reconcile(t, eng)
	if len(mem.calls) != 2 || mem.calls[1].Content != src.doc.Content {
		t.Fatal("conversation change hidden behind an unchanged task revision stayed stale")
	}
	mem.statuses[mem.calls[1].OperationID] = "completed"
	reconcile(t, eng)
	src.refs[0].Archived = false
	src.doc.Content = "Reopened task."
	reconcile(t, eng)
	mem.statuses[mem.calls[2].OperationID] = "completed"
	reconcile(t, eng)
	src.doc.Content = "Reopened task gained a message without a row change."
	reconcile(t, eng)
	if len(mem.calls) != 4 || mem.calls[3].Content != src.doc.Content {
		t.Fatal("live reopened task skipped transcript revalidation")
	}
}

func TestUnauthorizedSourceDoesNotWriteMemory(t *testing.T) {
	eng, src, mem := engineFixture(t)
	src.err = errors.New("permission denied")
	if err := reconcileResult(eng); err == nil || len(mem.calls) != 0 {
		t.Fatal("unauthorized source was retained")
	}
}

func TestUnarchivedNewTaskDoesNotEnterMemory(t *testing.T) {
	eng, src, mem := engineFixture(t)
	src.refs[0].Archived = false
	reconcile(t, eng)
	if len(mem.calls) != 0 {
		t.Fatal("unfinished working conversation entered memory")
	}
}

func TestSecretsAreSanitizedBeforePersistence(t *testing.T) {
	eng, src, mem := engineFixture(t)
	src.doc.Content = "Authorization: Bearer sensitive-example-token\nThe experiment failed."
	reconcile(t, eng)
	data, err := os.ReadFile(eng.recordPath("workspace", "task"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{data, []byte(mem.calls[0].Content)} {
		if bytes.Contains(b, []byte("sensitive-example-token")) {
			t.Fatal("secret reached persistent export or memory")
		}
	}
	info, err := os.Stat(eng.recordPath("workspace", "task"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("export is not private")
	}
}

func reconcileResult(eng *engine) error {
	var failures []error
	for {
		more, err := eng.ReconcileNext(context.Background(), "workspace")
		if err != nil {
			failures = append(failures, err)
		}
		if !more {
			return errors.Join(failures...)
		}
	}
}
