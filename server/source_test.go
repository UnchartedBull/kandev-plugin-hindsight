package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
)

type fakeSourceHost struct {
	pluginsdk.ExactHost
	queries *fakeSourceQueries
	deny    bool
}

func (h *fakeSourceHost) ExactQueries() pluginsdk.ExactQueryManager { return h.queries }
func (h *fakeSourceHost) GetCapabilityContext(ctx context.Context, workspace string) (*pluginsdk.CapabilityContext, error) {
	result := &pluginsdk.CapabilityContext{WorkspaceID: workspace, InstallationID: "installation"}
	for _, method := range []string{"ListWorkflowsExact", "ListTasksExact", "GetTaskExact", "ListSessionsExact", "ListSanitizedMessagesExact"} {
		result.Operations = append(result.Operations, pluginsdk.CapabilityOperation{Method: method, Supported: true, Authorized: !h.deny})
	}
	return result, nil
}

type fakeSourceQueries struct {
	pluginsdk.ExactQueryManager
	task         pluginsdk.ExactTaskObservation
	failure      string
	messageReads int
	getReads     int
}

func sourceTestReceipt(workspace, request string) pluginsdk.HostReadReceipt {
	return pluginsdk.HostReadReceipt{WorkspaceID: workspace, RequestID: request, InstallationID: "installation", CapabilityRevision: 1, SnapshotVersion: "snapshot", ObservedAt: "volatile"}
}
func sourceTestPage(workspace, request string, page pluginsdk.ExactReadPage, more bool) pluginsdk.ExactReadPageInfo {
	result := pluginsdk.ExactReadPageInfo{SnapshotVersion: "snapshot", Receipt: sourceTestReceipt(workspace, request), HasMore: more}
	if more {
		result.NextCursor = "next"
	}
	return result
}
func (q *fakeSourceQueries) ListWorkflows(ctx context.Context, query pluginsdk.ExactWorkflowQuery) (pluginsdk.ExactWorkflowPage, error) {
	return pluginsdk.ExactWorkflowPage{Items: []pluginsdk.ExactWorkflowObservation{{Workflow: pluginsdk.Workflow{ID: "workflow", WorkspaceID: query.WorkspaceID}}}, PageInfo: sourceTestPage(query.WorkspaceID, query.RequestID, query.Page, false)}, nil
}
func (q *fakeSourceQueries) ListTasks(ctx context.Context, query pluginsdk.ExactTaskQuery) (pluginsdk.ExactTaskPage, error) {
	if !query.Filter.IncludeArchived || query.Filter.IncludeEphemeral || !reflect.DeepEqual(query.Filter.WorkflowIDs, []string{"workflow"}) || !reflect.DeepEqual(query.Filter.WorkspaceIDs, []string{"workspace"}) {
		return pluginsdk.ExactTaskPage{}, errors.New("incorrect audience")
	}
	rows := []pluginsdk.ExactTaskObservation{q.task}
	if query.Page.Cursor != "" {
		rows = []pluginsdk.ExactTaskObservation{{Task: pluginsdk.Task{ID: "private", WorkspaceID: "workspace", IsEphemeral: true}}, {Task: pluginsdk.Task{ID: "live", WorkspaceID: "workspace", WorkflowID: "workflow", State: "failed"}}}
	}
	return pluginsdk.ExactTaskPage{Items: rows, PageInfo: sourceTestPage(query.WorkspaceID, query.RequestID, query.Page, query.Page.Cursor == "")}, nil
}
func (q *fakeSourceQueries) GetTask(ctx context.Context, query pluginsdk.ExactTaskGetQuery) (pluginsdk.ExactTaskObservation, pluginsdk.HostReadReceipt, error) {
	q.getReads++
	row := q.task
	if q.failure == "cross-workspace" {
		row.Task.WorkspaceID = "other"
	}
	if q.failure == "changed" && q.getReads%2 == 0 {
		row.ResourceVersion = "new-revision"
	}
	return row, sourceTestReceipt(query.WorkspaceID, query.RequestID), nil
}
func (q *fakeSourceQueries) ListSessions(ctx context.Context, query pluginsdk.ExactSessionQuery) (pluginsdk.ExactSessionPage, error) {
	if !reflect.DeepEqual(query.Filter.TaskIDs, []string{"task"}) || !reflect.DeepEqual(query.Filter.WorkspaceIDs, []string{"workspace"}) {
		return pluginsdk.ExactSessionPage{}, errors.New("incorrect session filter")
	}
	id := "attempt-old"
	if query.Page.Cursor != "" {
		id = "attempt-new"
	}
	return pluginsdk.ExactSessionPage{Items: []pluginsdk.ExactSessionObservation{{Session: pluginsdk.Session{ID: id, TaskID: "task", State: "failed", AgentDisplayName: "Agent", StartedAt: "2026-01-01T00:00:00Z"}, ResourceVersion: "session-revision"}}, PageInfo: sourceTestPage(query.WorkspaceID, query.RequestID, query.Page, query.Page.Cursor == "")}, nil
}
func (q *fakeSourceQueries) ListSanitizedMessages(ctx context.Context, query pluginsdk.ExactMessageQuery) (pluginsdk.ExactMessagePage, error) {
	q.messageReads++
	if q.failure == "oversized" {
		return pluginsdk.ExactMessagePage{}, errors.New("secret-bearing host error ResourceExhausted")
	}
	if !reflect.DeepEqual(query.Filter.TaskIDs, []string{"task"}) || len(query.Filter.SessionIDs) != 1 || !reflect.DeepEqual(query.Filter.Types, conversationTypes) {
		return pluginsdk.ExactMessagePage{}, errors.New("incorrect message filter")
	}
	session := query.Filter.SessionIDs[0]
	id, text, author, date := "-first", "User request", "user", "2026-01-01T00:00:00Z"
	if query.Page.Cursor != "" {
		id, text, author, date = "-last", "Agent claim (not proven deployment)", "agent", "2026-01-01T00:00:02Z"
	}
	if session == "attempt-new" {
		date = "2026-01-01T00:00:01Z"
	}
	rows := []pluginsdk.ExactMessageObservation{{Message: pluginsdk.Message{ID: session + id, TaskID: "task", SessionID: session, AuthorType: author, Type: "message", Content: text, CreatedAt: date}, ResourceVersion: "message-revision"}}
	if query.Page.Cursor == "" {
		rows = append(rows, pluginsdk.ExactMessageObservation{Message: pluginsdk.Message{ID: session + "-private", TaskID: "task", SessionID: session, AuthorType: "agent", Type: "thinking", Content: "private reasoning must never export"}, ResourceVersion: "private-revision"})
	}
	info := sourceTestPage(query.WorkspaceID, query.RequestID, query.Page, query.Page.Cursor == "")
	if q.failure == "incomplete" && query.Page.Cursor == "" {
		info.NextCursor = ""
	}
	if q.failure == "stale" && query.Page.Cursor != "" {
		info.SnapshotVersion = "stale"
	}
	if q.failure == "wrong-message-task" {
		rows[0].Message.TaskID = "other"
	}
	return pluginsdk.ExactMessagePage{Items: rows, PageInfo: info}, nil
}
func sourceFixture(t *testing.T) (*sdkSource, *fakeSourceQueries, *fakeSourceHost) {
	t.Helper()
	archived := "2026-01-02T00:00:00Z"
	q := &fakeSourceQueries{task: pluginsdk.ExactTaskObservation{Task: pluginsdk.Task{ID: "task", WorkspaceID: "workspace", WorkflowID: "workflow", Title: "Original", Description: "Relevant task", State: "cancelled", UpdatedAt: archived, ArchivedAt: &archived, Repositories: []pluginsdk.TaskRepository{{RepositoryID: "repository", BaseBranch: "main", CheckoutBranch: "attempt"}}, PullRequests: []pluginsdk.TaskPullRequest{{URL: "https://github.com/example/repo/pull/1", Number: 1, State: "closed"}}, Metadata: map[string]any{"private": "arbitrary secret metadata"}}, ResourceVersion: "revision-1", CanonicalStatus: "cancelled", StatusKnown: true}}
	host := &fakeSourceHost{queries: q}
	s, err := newSDKSource(host, config{InstanceID: "instance", KandevURL: "https://kandev.example"})
	if err != nil {
		t.Fatal(err)
	}
	s.bindings = testBindings(t, map[string]string{"workspace": "bank"})
	return s, q, host
}

func testBindings(t *testing.T, banks map[string]string) *bindingStore {
	t.Helper()
	b, err := openBindings(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	for workspace, bank := range banks {
		if err := b.set(workspace, bank, true); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestSourcePaginatedHistoricalEvidence(t *testing.T) {
	s, q, _ := sourceFixture(t)
	tasks, err := s.Tasks(context.Background(), "workspace")
	if err != nil || !reflect.DeepEqual(tasks, []taskRef{{ID: "live"}, {ID: "task", Archived: true, Revision: "revision-1"}}) {
		t.Fatalf("inventory: %v %v", tasks, err)
	}
	doc, err := s.Document(context.Background(), "workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	var evidence taskEvidence
	if err := json.Unmarshal([]byte(doc.Content), &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence.Conversation) != 4 || q.messageReads != 4 {
		t.Fatalf("missing paginated attempts: %+v", evidence)
	}
	first, last := evidence.Conversation[0], evidence.Conversation[3]
	if first.From != "user" || first.Text != "User request" || last.From != "Agent" || !strings.Contains(last.Text, "Agent claim") {
		t.Fatalf("messages not chronological or attributed: %+v", evidence.Conversation)
	}
	for _, noise := range []string{"revision-1", "message-revision", "session-revision", "attempt-old", "repository\""} {
		if strings.Contains(doc.Content, noise) {
			t.Fatalf("extraction noise %q exported: %s", noise, doc.Content)
		}
	}
	if strings.Contains(doc.Content, "private reasoning must never export") || strings.Contains(doc.Content, "arbitrary secret metadata") {
		t.Fatal("private content exported")
	}
	if evidence.State != "cancelled" || len(evidence.Branches) != 1 || evidence.Branches[0].Branch != "attempt" || len(evidence.PullRequests) != 1 {
		t.Fatalf("historical state lost: %+v", evidence)
	}
	if doc.Metadata["source_revision"] != "revision-1" || doc.Metadata["source_url"] != "https://kandev.example" || doc.Metadata["task_id"] != "task" {
		t.Fatalf("incorrect provenance: %+v", doc)
	}
}

func TestSourceCorrectionAndReopenDeterministic(t *testing.T) {
	s, q, _ := sourceFixture(t)
	before, err := s.Document(context.Background(), "workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Document(context.Background(), "workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, again) {
		t.Fatal("same evidence changed with new snapshot requests")
	}
	q.task.Task.Title, q.task.Task.State, q.task.Task.ArchivedAt, q.task.ResourceVersion = "Corrected", "running", nil, "revision-2"
	after, err := s.Document(context.Background(), "workspace", "task")
	if err != nil {
		t.Fatal(err)
	}
	if before.ID != after.ID || before.Content == after.Content || after.Metadata["source_revision"] != "revision-2" {
		t.Fatal("correction/reopen did not replace stable task document")
	}
}

func TestSourceFailsClosed(t *testing.T) {
	for _, failure := range []string{"incomplete", "stale", "oversized", "cross-workspace", "wrong-message-task", "changed"} {
		t.Run(failure, func(t *testing.T) {
			s, q, _ := sourceFixture(t)
			q.failure = failure
			doc, err := s.Document(context.Background(), "workspace", "task")
			if err == nil || doc.ID != "" || strings.Contains(err.Error(), "secret-bearing") {
				t.Fatalf("incomplete evidence accepted: %+v %v", doc, err)
			}
		})
	}
	s, q, host := sourceFixture(t)
	if _, err := s.Tasks(context.Background(), "other"); err == nil {
		t.Fatal("unauthorized workspace accepted")
	}
	if _, err := s.Document(context.Background(), "other", "task"); err == nil || q.getReads != 0 {
		t.Fatal("unauthorized task read attempted")
	}
	host.deny = true
	if _, err := s.Tasks(context.Background(), "workspace"); err == nil {
		t.Fatal("missing exact grants accepted")
	}
	host.deny = false
	q.task.Task.IsEphemeral = true
	if _, err := s.Document(context.Background(), "workspace", "task"); err == nil {
		t.Fatal("private ephemeral task accepted")
	}
	q.task.Task.IsEphemeral = false
	q.task.Task.WorkflowID = ""
	if _, err := s.Document(context.Background(), "workspace", "task"); err == nil {
		t.Fatal("workflowless private task accepted")
	}
	q.task.Task.WorkflowID, q.task.Task.WorkspaceID = "workflow", "other"
	if _, err := s.Tasks(context.Background(), "workspace"); err == nil {
		t.Fatal("foreign workspace inventory accepted")
	}
}
