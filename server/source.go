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
	"slices"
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
	/* Assigned once the engine opens the store; reads stay denied until then. */
	bindings *bindingStore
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
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && plainHTTPAllowed(u, cfg))) || cfg.InstanceID == "" {
		return nil, errors.New("configure an instance ID and an absolute credential-free Kandev URL (HTTPS unless loopback or insecure HTTP is explicitly allowed)")
	}
	return &sdkSource{queries: queries, exact: exact, cfg: cfg, sourceURL: strings.TrimRight(u.String(), "/")}, nil
}

func (s *sdkSource) authorized(workspace string) bool {
	return s.bindings != nil && s.bindings.enabledBank(workspace) != ""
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
			tasks = append(tasks, taskRef{ID: task.ID, Archived: task.ArchivedAt != nil, Revision: row.ResourceVersion})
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
	/* Only fields that help fact extraction: opaque IDs, resource versions and boilerplate would become junk memories. */
	evidence := taskEvidence{
		Title: task.Task.Title, Request: task.Task.Description, State: task.Task.State,
		Created: task.Task.CreatedAt, Started: sourceDate(task.Task.StartedAt),
		Completed: sourceDate(task.Task.CompletedAt), Archived: sourceDate(task.Task.ArchivedAt),
	}
	for _, repo := range task.Task.Repositories {
		if repo.CheckoutBranch != "" || repo.BaseBranch != "" {
			evidence.Branches = append(evidence.Branches, branchEvidence{Branch: repo.CheckoutBranch, Base: repo.BaseBranch})
		}
	}
	for _, pr := range task.Task.PullRequests {
		evidence.PullRequests = append(evidence.PullRequests, pullRequestEvidence{URL: pr.URL, Title: pr.Title, State: pr.State, Merged: sourceDate(pr.MergedAt), Closed: sourceDate(pr.ClosedAt)})
	}
	sort.Slice(evidence.Branches, func(i, j int) bool {
		a, b := evidence.Branches[i], evidence.Branches[j]
		return cmp.Or(cmp.Compare(a.Branch, b.Branch), cmp.Compare(a.Base, b.Base)) < 0
	})
	sort.Slice(evidence.PullRequests, func(i, j int) bool { return evidence.PullRequests[i].URL < evidence.PullRequests[j].URL })
	seenSessions := make(map[string]bool)
	seenMessages := make(map[string]bool)
	type datedMessage struct {
		date time.Time
		id   string
		msg  messageEvidence
	}
	var chronological []datedMessage
	for _, session := range sessions {
		if session.Session.ID == "" || session.Session.TaskID != id || session.ResourceVersion == "" || seenSessions[session.Session.ID] {
			return document{}, errSourceRead
		}
		seenSessions[session.Session.ID] = true
		agent := cmp.Or(session.Session.AgentDisplayName, session.Session.AgentProfileName, "agent")
		if session.Session.Model != "" {
			agent += " (" + session.Session.Model + ")"
		}
		messages, err := sourcePages(ctx, workspace, func(request string, page pluginsdk.ExactReadPage) ([]pluginsdk.ExactMessageObservation, pluginsdk.ExactReadPageInfo, error) {
			/* Filtering host-side keeps tool chatter out of the 5,000-row/8 MiB snapshot budget. */
			result, err := s.queries.ListSanitizedMessages(ctx, pluginsdk.ExactMessageQuery{RequestID: request, WorkspaceID: workspace, Filter: pluginsdk.MessageFilter{TaskIDs: []string{id}, SessionIDs: []string{session.Session.ID}, Types: conversationTypes}, Page: page})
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
			if !slices.Contains(conversationTypes, cmp.Or(m.Type, "message")) || (m.AuthorType != "user" && m.AuthorType != "agent") || strings.TrimSpace(m.Content) == "" {
				continue
			}
			date, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
			if err != nil {
				return document{}, errSourceRead
			}
			from := "user"
			if m.AuthorType == "agent" {
				from = agent
			}
			chronological = append(chronological, datedMessage{date: date, id: m.ID, msg: messageEvidence{At: m.CreatedAt, From: from, Kind: strings.TrimPrefix(cmp.Or(m.Type, "message"), "message"), Text: m.Content}})
		}
	}
	sort.Slice(chronological, func(i, j int) bool {
		if chronological[i].date.Equal(chronological[j].date) {
			return chronological[i].id < chronological[j].id
		}
		return chronological[i].date.Before(chronological[j].date)
	})
	for _, message := range chronological {
		evidence.Conversation = append(evidence.Conversation, message.msg)
	}
	/* A task that changed mid-read must be re-read whole, never mixed across revisions. */
	current, err := s.task(ctx, workspace, id)
	if err != nil {
		return document{}, err
	}
	if current.ResourceVersion != task.ResourceVersion {
		return document{}, errSourceRead
	}
	if _, err := time.Parse(time.RFC3339Nano, task.Task.UpdatedAt); err != nil {
		return document{}, errSourceRead
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return document{}, errSourceRead
	}
	identity, _ := json.Marshal([]string{s.cfg.InstanceID, workspace, id})
	hash := sha256.Sum256(identity)
	return document{ID: "kandev-" + hex.EncodeToString(hash[:]), Content: string(data), Timestamp: task.Task.UpdatedAt,
		Context:  "Archived Kandev task: the original request and its user/agent conversation. Agent messages are claims made during the work. Workflow state, archival and pull-request state do not prove success or production deployment.",
		Metadata: map[string]string{"instance_id": s.cfg.InstanceID, "workspace_id": workspace, "task_id": id, "source_url": s.sourceURL, "source_revision": task.ResourceVersion},
		Tags:     []string{"source:kandev"}}, nil
}

/* Readable for the extraction LLM; JSON keeps per-value sanitization exact in sanitizeDocumentSecrets. */
var conversationTypes = []string{"message", "clarification_request", "agent_plan"}

type taskEvidence struct {
	Title        string                `json:"title"`
	Request      string                `json:"request,omitempty"`
	State        string                `json:"state"`
	Created      string                `json:"created,omitempty"`
	Started      string                `json:"started,omitempty"`
	Completed    string                `json:"completed,omitempty"`
	Archived     string                `json:"archived,omitempty"`
	Branches     []branchEvidence      `json:"branches,omitempty"`
	PullRequests []pullRequestEvidence `json:"pull_requests,omitempty"`
	Conversation []messageEvidence     `json:"conversation,omitempty"`
}

type branchEvidence struct {
	Branch string `json:"branch,omitempty"`
	Base   string `json:"base,omitempty"`
}

type pullRequestEvidence struct {
	URL    string `json:"url"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state,omitempty"`
	Merged string `json:"merged,omitempty"`
	Closed string `json:"closed,omitempty"`
}

type messageEvidence struct {
	At   string `json:"at"`
	From string `json:"from"`
	Kind string `json:"kind,omitempty"`
	Text string `json:"text"`
}

func sourceDate(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
