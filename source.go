package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

type sdkSource struct {
	queries   pluginsdk.ExactQueryManager
	exact     pluginsdk.ExactHost
	cfg       config
	sourceURL string
}

// Inventory and transcript reads deliberately fail closed: no partial archive is retained.
var errSourceRead = errors.New("Kandev exact evidence read failed or is incomplete; check workspace read grants and host snapshot limits, then restart reconciliation (oversized workflows or sessions require narrower supported host queries)")

func newSDKSource(host pluginsdk.Host, cfg config) (*sdkSource, error) {
	queries, ok := pluginsdk.HostExactQueries(host)
	exact, exactOK := pluginsdk.HostV2(host)
	if !ok || !exactOK {
		return nil, errors.New("Kandev host does not support exact workspace queries and capability discovery; upgrade the host and grant exact workspace reads")
	}
	u, err := url.Parse(cfg.KandevURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && cfg.AllowInsecureHTTP)) || cfg.InstanceID == "" {
		return nil, errors.New("configure an instance ID and an absolute credential-free Kandev URL (HTTPS unless insecure HTTP is explicitly allowed)")
	}
	return &sdkSource{queries: queries, exact: exact, cfg: cfg, sourceURL: strings.TrimRight(u.String(), "/")}, nil
}

func (s *sdkSource) authorized(workspace string) bool {
	return workspace != "" && s.cfg.Banks[workspace] != ""
}

func (s *sdkSource) capabilities(ctx context.Context, workspace string, methods ...string) error {
	capabilities, err := s.exact.GetCapabilityContext(ctx, workspace)
	if err != nil || capabilities == nil || capabilities.WorkspaceID != workspace {
		return errors.New("Kandev exact workspace capability discovery failed; check host support and workspace authorization")
	}
	for _, method := range methods {
		allowed := false
		for _, operation := range capabilities.Operations {
			if operation.Method == method && operation.Supported && operation.Authorized {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("required Kandev exact evidence reads are unsupported or unauthorized; enable workspace read grants and invoke from a supported live handler context")
		}
	}
	return nil
}
func sourceRequestID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", errSourceRead
	}
	return hex.EncodeToString(value[:]), nil
}

func sourceReadError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errSourceRead
}

// Exact pages are immutable only within a single method/filter snapshot.
func sourcePages[T any](ctx context.Context, workspace string, fetch func(string, pluginsdk.ExactReadPage) ([]T, pluginsdk.ExactReadPageInfo, error)) ([]T, error) {
	var items []T
	page := pluginsdk.ExactReadPage{Limit: 200}
	var receipt pluginsdk.HostReadReceipt
	seen := make(map[string]bool)
	for {
		request, err := sourceRequestID()
		if err != nil {
			return nil, err
		}
		rows, info, err := fetch(request, page)
		if err != nil {
			return nil, sourceReadError(ctx)
		}
		if info.SnapshotVersion == "" || info.Receipt.WorkspaceID != workspace || info.Receipt.SnapshotVersion != info.SnapshotVersion || info.Receipt.RequestID != request || info.Receipt.InstallationID == "" || len(rows) > 200 || len(items)+len(rows) > 5000 {
			return nil, errSourceRead
		}
		if page.SnapshotVersion != "" && (info.SnapshotVersion != page.SnapshotVersion || receipt.InstallationID != info.Receipt.InstallationID || receipt.CapabilityRevision != info.Receipt.CapabilityRevision) {
			return nil, errSourceRead
		}
		items = append(items, rows...)
		if !info.HasMore {
			if info.NextCursor != "" {
				return nil, errSourceRead
			}
			return items, nil
		}
		if info.NextCursor == "" || len(rows) == 0 || seen[info.NextCursor] {
			return nil, errSourceRead
		}
		seen[info.NextCursor] = true
		page.Cursor, page.SnapshotVersion = info.NextCursor, info.SnapshotVersion
		receipt = info.Receipt
	}
}

func (s *sdkSource) workflows(ctx context.Context, workspace string) (map[string]bool, error) {
	rows, err := sourcePages(ctx, workspace, func(request string, page pluginsdk.ExactReadPage) ([]pluginsdk.ExactWorkflowObservation, pluginsdk.ExactReadPageInfo, error) {
		result, err := s.queries.ListWorkflows(ctx, pluginsdk.ExactWorkflowQuery{RequestID: request, WorkspaceID: workspace, Page: page})
		return result.Items, result.PageInfo, err
	})
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Workflow.ID == "" || row.Workflow.WorkspaceID != workspace || ids[row.Workflow.ID] {
			return nil, errSourceRead
		}
		ids[row.Workflow.ID] = true
	}
	return ids, nil
}

func (s *sdkSource) Tasks(ctx context.Context, workspace string) ([]taskRef, error) {
	if !s.authorized(workspace) {
		return nil, errors.New("workspace is not explicitly authorized for Hindsight export")
	}
	if err := s.capabilities(ctx, workspace, "ListWorkflowsExact", "ListTasksExact"); err != nil {
		return nil, err
	}
	workflows, err := s.workflows(ctx, workspace)
	if err != nil {
		return nil, err
	}
	// Partition the complete normal-workflow audience, not an oversized all-task snapshot.
	ids := make([]string, 0, len(workflows))
	for id := range workflows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var tasks []taskRef
	seen := make(map[string]bool)
	for _, workflow := range ids {
		rows, err := sourcePages(ctx, workspace, func(request string, page pluginsdk.ExactReadPage) ([]pluginsdk.ExactTaskObservation, pluginsdk.ExactReadPageInfo, error) {
			result, err := s.queries.ListTasks(ctx, pluginsdk.ExactTaskQuery{RequestID: request, WorkspaceID: workspace, Filter: pluginsdk.TaskFilter{WorkspaceIDs: []string{workspace}, WorkflowIDs: []string{workflow}, IncludeArchived: true}, Page: page})
			return result.Items, result.PageInfo, err
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			task := row.Task
			if task.ID == "" || task.WorkspaceID != workspace {
				return nil, errSourceRead
			}
			if task.IsEphemeral || task.WorkflowID == "" {
				continue
			}
			if task.WorkflowID != workflow || seen[task.ID] {
				return nil, errSourceRead
			}
			seen[task.ID] = true
			tasks = append(tasks, taskRef{ID: task.ID, Archived: task.ArchivedAt != nil})
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks, nil
}

func (s *sdkSource) task(ctx context.Context, workspace, id string) (pluginsdk.ExactTaskObservation, error) {
	request, err := sourceRequestID()
	if err != nil {
		return pluginsdk.ExactTaskObservation{}, err
	}
	row, receipt, err := s.queries.GetTask(ctx, pluginsdk.ExactTaskGetQuery{RequestID: request, WorkspaceID: workspace, TaskID: id})
	if err != nil {
		return row, sourceReadError(ctx)
	}
	if row.Task.ID != id || row.Task.WorkspaceID != workspace || row.Task.IsEphemeral || row.Task.WorkflowID == "" || row.ResourceVersion == "" || receipt.WorkspaceID != workspace || receipt.RequestID != request || receipt.InstallationID == "" || (row.Task.ResourceVersion != "" && row.Task.ResourceVersion != row.ResourceVersion) {
		return row, errSourceRead
	}
	return row, nil
}

func (s *sdkSource) Document(ctx context.Context, workspace, id string) (document, error) {
	if !s.authorized(workspace) || id == "" {
		return document{}, errors.New("task workspace is not explicitly authorized for Hindsight export")
	}
	if err := s.capabilities(ctx, workspace, "ListWorkflowsExact", "GetTaskExact", "ListSessionsExact", "ListSanitizedMessagesExact"); err != nil {
		return document{}, err
	}
	task, err := s.task(ctx, workspace, id)
	if err != nil {
		return document{}, err
	}
	workflows, err := s.workflows(ctx, workspace)
	if err != nil {
		return document{}, err
	}
	if !workflows[task.Task.WorkflowID] {
		return document{}, errSourceRead
	}
	sessions, err := sourcePages(ctx, workspace, func(request string, page pluginsdk.ExactReadPage) ([]pluginsdk.ExactSessionObservation, pluginsdk.ExactReadPageInfo, error) {
		result, err := s.queries.ListSessions(ctx, pluginsdk.ExactSessionQuery{RequestID: request, WorkspaceID: workspace, Filter: pluginsdk.SessionFilter{WorkspaceIDs: []string{workspace}, TaskIDs: []string{id}}, Page: page})
		return result.Items, result.PageInfo, err
	})
	if err != nil {
		return document{}, err
	}
	evidence := taskEvidence{
		TaskID: id, WorkspaceID: workspace, Title: task.Task.Title, Description: task.Task.Description,
		WorkflowID: task.Task.WorkflowID, WorkflowStepID: task.Task.WorkflowStepID,
		StoredTaskState: task.Task.State, CanonicalStatus: task.CanonicalStatus, StatusKnown: task.StatusKnown,
		ExecutionState: task.ExecutionState, DeploymentStatus: "not evidenced; task/workflow/PR state does not establish deployment or success",
		CreatedAt: task.Task.CreatedAt, UpdatedAt: task.Task.UpdatedAt, StartedAt: task.Task.StartedAt,
		CompletedAt: task.Task.CompletedAt, ArchivedAt: task.Task.ArchivedAt, ResourceVersion: task.ResourceVersion,
		EvidenceGaps: []string{"SDK provides no task-plan or artifact reader; these sources are not exported", "Only stored user/agent conversational messages are evidence; system, private reasoning, and tool-event payloads are excluded", "Separate exact resource snapshots are not a transactional task-wide snapshot"},
	}
	for _, repo := range task.Task.Repositories {
		evidence.Repositories = append(evidence.Repositories, repositoryEvidence{RepositoryID: repo.RepositoryID, BaseBranch: repo.BaseBranch, CheckoutBranch: repo.CheckoutBranch})
	}
	for _, pr := range task.Task.PullRequests {
		evidence.PullRequests = append(evidence.PullRequests, pullRequestEvidence{Number: pr.Number, URL: pr.URL, Title: pr.Title, State: pr.State, HeadBranch: pr.HeadBranch, BaseBranch: pr.BaseBranch, Provider: pr.Provider, MergedAt: pr.MergedAt, ClosedAt: pr.ClosedAt})
	}
	sort.Slice(evidence.Repositories, func(i, j int) bool {
		a, b := evidence.Repositories[i], evidence.Repositories[j]
		return cmp.Or(cmp.Compare(a.RepositoryID, b.RepositoryID), cmp.Compare(a.BaseBranch, b.BaseBranch), cmp.Compare(a.CheckoutBranch, b.CheckoutBranch)) < 0
	})
	sort.Slice(evidence.PullRequests, func(i, j int) bool {
		a, b := evidence.PullRequests[i], evidence.PullRequests[j]
		return cmp.Or(cmp.Compare(a.URL, b.URL), cmp.Compare(a.Number, b.Number), cmp.Compare(a.Title, b.Title), cmp.Compare(a.State, b.State), cmp.Compare(a.HeadBranch, b.HeadBranch), cmp.Compare(a.BaseBranch, b.BaseBranch), cmp.Compare(a.Provider, b.Provider), cmp.Compare(sourceDate(a.MergedAt), sourceDate(b.MergedAt)), cmp.Compare(sourceDate(a.ClosedAt), sourceDate(b.ClosedAt))) < 0
	})
	seenSessions := make(map[string]bool)
	seenMessages := make(map[string]bool)
	var chronological []datedMessage
	for _, session := range sessions {
		if session.Session.ID == "" || session.Session.TaskID != id || session.ResourceVersion == "" || seenSessions[session.Session.ID] {
			return document{}, errSourceRead
		}
		seenSessions[session.Session.ID] = true
		evidence.Sessions = append(evidence.Sessions, sessionEvidence{ID: session.Session.ID, Agent: session.Session.AgentDisplayName, Profile: session.Session.AgentProfileName, Model: session.Session.Model, State: session.Session.State, ExecutionState: session.ExecutionState, StartedAt: session.Session.StartedAt, EndedAt: session.Session.EndedAt, ResourceVersion: session.ResourceVersion})
		messages, err := sourcePages(ctx, workspace, func(request string, page pluginsdk.ExactReadPage) ([]pluginsdk.ExactMessageObservation, pluginsdk.ExactReadPageInfo, error) {
			result, err := s.queries.ListSanitizedMessages(ctx, pluginsdk.ExactMessageQuery{RequestID: request, WorkspaceID: workspace, Filter: pluginsdk.MessageFilter{TaskIDs: []string{id}, SessionIDs: []string{session.Session.ID}}, Page: page})
			return result.Items, result.PageInfo, err
		})
		if err != nil {
			return document{}, err
		}
		for _, row := range messages {
			m := row.Message
			if m.ID == "" || m.TaskID != id || m.SessionID != session.Session.ID || row.ResourceVersion == "" || seenMessages[m.ID] {
				return document{}, errSourceRead
			}
			seenMessages[m.ID] = true
			if (m.Type != "" && m.Type != "message") || (m.AuthorType != "user" && m.AuthorType != "agent") {
				continue
			}
			date, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
			if err != nil {
				return document{}, errSourceRead
			}
			chronological = append(chronological, datedMessage{date: date, evidence: messageEvidence{ID: m.ID, SessionID: m.SessionID, Author: m.AuthorType, Agent: session.Session.AgentDisplayName, CreatedAt: m.CreatedAt, Content: m.Content, ResourceVersion: row.ResourceVersion}})
		}
	}
	sort.Slice(evidence.Sessions, func(i, j int) bool { return evidence.Sessions[i].ID < evidence.Sessions[j].ID })
	sort.Slice(chronological, func(i, j int) bool {
		if chronological[i].date.Equal(chronological[j].date) {
			return chronological[i].evidence.ID < chronological[j].evidence.ID
		}
		return chronological[i].date.Before(chronological[j].date)
	})
	for _, message := range chronological {
		evidence.Messages = append(evidence.Messages, message.evidence)
	}
	// A reopened/corrected task must restart, never combine its old title/state with new attempts.
	current, err := s.task(ctx, workspace, id)
	if err != nil {
		return document{}, err
	}
	if current.ResourceVersion != task.ResourceVersion {
		return document{}, errSourceRead
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return document{}, errSourceRead
	}
	data, err = sanitizeEvidenceJSON(data, s.cfg.APIKey, s.cfg.KandevPAT)
	if err != nil {
		return document{}, errSourceRead
	}
	identity, _ := json.Marshal([]string{s.cfg.InstanceID, workspace, id})
	hash := sha256.Sum256(identity)
	tags := []string{"source:kandev", "evidence:historical-task"}
	var scopes [][]string
	seenRepos := make(map[string]bool)
	for _, repo := range evidence.Repositories {
		if repo.RepositoryID == "" || seenRepos[repo.RepositoryID] {
			continue
		}
		seenRepos[repo.RepositoryID] = true
		key, _ := json.Marshal([]string{s.cfg.InstanceID, repo.RepositoryID})
		repoHash := sha256.Sum256(key)
		tag := "repository:" + hex.EncodeToString(repoHash[:])
		tags = append(tags, tag)
		scopes = append(scopes, []string{tag})
	}
	if _, err := time.Parse(time.RFC3339Nano, task.Task.UpdatedAt); err != nil {
		return document{}, errSourceRead
	}
	return sanitizeDocument(document{ID: "kandev-" + hex.EncodeToString(hash[:]), Content: string(data), Timestamp: task.Task.UpdatedAt,
		Context:  "Historical Kandev task source evidence. Messages are attributed claims, not autonomous agent facts; workflow completion, archival, PR merge, and deployment are distinct. Do not infer success or deployment.",
		Metadata: map[string]string{"instance_id": s.cfg.InstanceID, "workspace_id": workspace, "task_id": id, "source_url": s.sourceURL, "source_revision": task.ResourceVersion}, Tags: tags, ObservationScopes: scopes}), nil
}

// Explicit allowlists keep arbitrary task metadata, raw event bodies, and internal IDs out.
type taskEvidence struct {
	TaskID, WorkspaceID, Title, Description                      string
	WorkflowID, WorkflowStepID, StoredTaskState, CanonicalStatus string
	StatusKnown                                                  bool
	ExecutionState, DeploymentStatus                             string
	CreatedAt, UpdatedAt, ResourceVersion                        string
	StartedAt, CompletedAt, ArchivedAt                           *string
	Repositories                                                 []repositoryEvidence
	PullRequests                                                 []pullRequestEvidence
	Sessions                                                     []sessionEvidence
	Messages                                                     []messageEvidence
	EvidenceGaps                                                 []string
}

type repositoryEvidence struct{ RepositoryID, BaseBranch, CheckoutBranch string }
type pullRequestEvidence struct {
	Number                                              int64
	URL, Title, State, HeadBranch, BaseBranch, Provider string
	MergedAt, ClosedAt                                  *string
}
type sessionEvidence struct {
	ID, Agent, Profile, Model, State, ExecutionState, StartedAt, ResourceVersion string
	EndedAt                                                                      *string
}
type messageEvidence struct{ ID, SessionID, Author, Agent, CreatedAt, Content, ResourceVersion string }
type datedMessage struct {
	date     time.Time
	evidence messageEvidence
}

func sourceDate(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
