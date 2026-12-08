package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

/* note records the latest per-task outcome; scheduled retries show as "retrying" from the ledger, not as problems. */
func (e *engine) note(workspace, task string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	if e.problems == nil {
		e.problems = make(map[string]map[string]string)
	}
	if err == nil || errors.Is(err, errRetryScheduled) {
		delete(e.problems[workspace], task)
		return
	}
	if e.problems[workspace] == nil {
		e.problems[workspace] = make(map[string]string)
	}
	e.problems[workspace][task] = err.Error()
}

/* finishScan drops problems of tasks that no longer exist and stamps the pass. */
func (e *engine) finishScan(workspace string, tasks []taskRef) {
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	live := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		live[t.ID] = true
	}
	for id := range e.problems[workspace] {
		if !live[id] {
			delete(e.problems[workspace], id)
		}
	}
	if e.scanned == nil {
		e.scanned = make(map[string]time.Time)
	}
	e.scanned[workspace] = time.Now().UTC()
	delete(e.scanErrors, workspace)
}

/* noteScan records a failure before any task was reached (e.g. expired PAT), which per-task problems can't show. */
func (e *engine) noteScan(workspace string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	if e.scanErrors == nil {
		e.scanErrors = make(map[string]string)
	}
	e.scanErrors[workspace] = err.Error()
}

func (e *engine) scanError(workspace string) string {
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	return e.scanErrors[workspace]
}

/* A workspace disabled mid-pass makes its webhook answer 403; that is not a PAT failure, so only enabled ones record errors. */
func (e *engine) noteScanIfEnabled(workspace string, err error) {
	if e.bindings.enabledBank(workspace) != "" {
		e.noteScan(workspace, err)
	}
}

type taskState struct {
	State      string `json:"state"` // exported | processing | retrying | not_exported
	RetryAfter string `json:"retry_after,omitempty"`
}

func recordState(r syncRecord) taskState {
	switch {
	case r.PendingHash != "":
		return taskState{State: "processing"}
	case r.Failures > 0 && r.RetryAfter != "":
		return taskState{State: "retrying", RetryAfter: r.RetryAfter}
	case r.CompletedHash != "":
		return taskState{State: "exported"}
	}
	return taskState{State: "not_exported"}
}

type workspaceCounts struct {
	Exported   int `json:"exported"`
	Processing int `json:"processing"`
	Retrying   int `json:"retrying"`
	Attention  int `json:"attention"`
}

/*
counts walks the ledger for one workspace.
ponytail: reads every record per call; fine for hundreds of tasks, keep running counters if it gets slow.
*/
func (e *engine) counts(workspace string) (workspaceCounts, map[string]string, string, error) {
	var c workspaceCounts
	paths, err := filepath.Glob(filepath.Join(e.dir, "*.json"))
	if err != nil {
		return c, nil, "", errors.New("cannot list synchronization records")
	}
	for _, path := range paths {
		if filepath.Base(path) == "bindings.json" {
			continue
		}
		r, ok := readRecord(path)
		if !ok || r.Instance != e.cfg.InstanceID || r.Workspace != workspace {
			continue
		}
		switch recordState(r).State {
		case "exported":
			c.Exported++
		case "processing":
			c.Processing++
		case "retrying":
			c.Retrying++
		}
	}
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	problems := make(map[string]string, len(e.problems[workspace]))
	for id, msg := range e.problems[workspace] {
		problems[id] = msg
	}
	c.Attention = len(problems)
	scanned := ""
	if t, ok := e.scanned[workspace]; ok {
		scanned = t.Format(time.RFC3339)
	}
	return c, problems, scanned, nil
}

/* readRecord is a lenient read-only decode; the engine's strict load stays the authority for writes. */
func readRecord(path string) (syncRecord, bool) {
	var r syncRecord
	f, err := os.Open(path)
	if err != nil {
		return r, false
	}
	defer f.Close()
	return r, json.NewDecoder(io.LimitReader(f, 32<<20)).Decode(&r) == nil
}

func (e *engine) taskStatus(workspace, task string) (taskState, string) {
	state := taskState{State: "not_exported"}
	if r, ok := readRecord(e.recordPath(workspace, task)); ok && r.Instance == e.cfg.InstanceID && r.Workspace == workspace && r.Task == task {
		state = recordState(r)
	}
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	return state, e.problems[workspace][task]
}

/*
taskAccess decides what the current caller may see. Recall and the status popups share it so a popup can never
show a task, title or memory that recall would withhold: the caller needs conversation-read grants, and every source
task is rechecked against the caller's current access.
*/
type taskAccess struct {
	src       *sdkSource
	workspace string
	seen      map[string]*pluginsdk.ExactTaskObservation
}

func newTaskAccess(ctx context.Context, src *sdkSource, workspace string) (*taskAccess, error) {
	if err := src.capabilities(ctx, workspace, "GetTaskExact", "ListSessionsExact", "ListSanitizedMessagesExact"); err != nil {
		return nil, err
	}
	return &taskAccess{src: src, workspace: workspace, seen: make(map[string]*pluginsdk.ExactTaskObservation)}, nil
}

/* task returns nil for deleted or inaccessible tasks; an error only when the request itself was cancelled. */
func (a *taskAccess) task(ctx context.Context, id string) (*pluginsdk.ExactTaskObservation, error) {
	if id == "" {
		return nil, nil
	}
	if t, ok := a.seen[id]; ok {
		return t, nil
	}
	row, err := a.src.task(ctx, a.workspace, id)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var t *pluginsdk.ExactTaskObservation
	if err == nil {
		t = &row
	}
	a.seen[id] = t
	return t, nil
}

/* filterFacts keeps facts from this workspace and instance whose source task the caller can still read. */
func (a *taskAccess) filterFacts(ctx context.Context, facts []map[string]any, exclude string) ([]map[string]any, int, error) {
	kept := make([]map[string]any, 0, len(facts))
	withheld := 0
	for _, fact := range facts {
		metadata, _ := fact["metadata"].(map[string]any)
		taskID, _ := metadata["task_id"].(string)
		if metadata["workspace_id"] != a.workspace || metadata["instance_id"] != a.src.cfg.InstanceID || taskID == "" {
			withheld++
			continue
		}
		if taskID == exclude {
			continue
		}
		t, err := a.task(ctx, taskID)
		if err != nil {
			return nil, 0, err
		}
		if t == nil {
			withheld++
			continue
		}
		kept = append(kept, fact)
	}
	return kept, withheld, nil
}

type problemTask struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Error string `json:"error"`
}

/* One popup request lists at most 20 problems and checks at most 50 tasks, so unreadable ones can't starve the list. */
const (
	maxListedProblems = 20
	maxProblemChecks  = 50
)

/*
workspaceStatus lists one page of problems starting at offset in the sorted problem list. The cursor is a plain position:
it reveals nothing beyond counts.attention, unlike a task ID, and is ignored for callers who may see no titles at all.
*/
func (p *hindsightPlugin) workspaceStatus(ctx context.Context, eng *engine, workspace string, offset int) (*pluginsdk.PluginActionResponse, error) {
	b, bound := eng.bindings.get(workspace)
	if !bound {
		return jsonAction(map[string]any{"bound": false}), nil
	}
	counts, problems, scanned, err := eng.counts(workspace)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"bound": true, "bank": b.Bank, "enabled": b.Enabled, "counts": counts, "last_scan": scanned, "scan_error": eng.scanError(workspace)}
	ids := make([]string, 0, len(problems))
	for id := range problems {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	listed, hidden, more, next := []problemTask{}, 0, 0, 0
	if len(ids) > 0 {
		p.mu.RLock()
		src := p.source
		p.mu.RUnlock()
		var access *taskAccess
		if src != nil {
			if access, err = newTaskAccess(ctx, src, workspace); err != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		switch {
		case access == nil:
			/* No conversation grants: one aggregate count, whatever cursor was sent. */
			hidden = len(ids)
		default:
			offset = min(max(offset, 0), len(ids))
			checks := 0
			for i := offset; i < len(ids); i++ {
				if len(listed) >= maxListedProblems || checks >= maxProblemChecks {
					/* Not checked yet: reachable through the next page, so not counted as hidden. */
					more, next = len(ids)-i, i
					break
				}
				checks++
				t, err := access.task(ctx, ids[i])
				if err != nil {
					return nil, err
				}
				if t == nil {
					hidden++
					continue
				}
				listed = append(listed, problemTask{ID: ids[i], Title: t.Task.Title, Error: problems[ids[i]]})
			}
		}
	}
	out["problems"], out["hidden"], out["more"], out["next"] = listed, hidden, more, next
	return jsonAction(out), nil
}

func (p *hindsightPlugin) taskStatusAction(ctx context.Context, eng *engine, workspace, task string, related bool) (*pluginsdk.PluginActionResponse, error) {
	p.mu.RLock()
	src, client := p.source, p.client
	p.mu.RUnlock()
	if src == nil || client == nil {
		return actionError(503, "memory is not configured"), nil
	}
	/* Unbound workspaces answer without any Host reads, so idle task tabs cost nothing. */
	b, bound := eng.bindings.get(workspace)
	if !bound {
		return jsonAction(map[string]any{"bound": false}), nil
	}
	access, err := newTaskAccess(ctx, src, workspace)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return actionError(403, "you cannot read task conversations in this workspace"), nil
	}
	t, err := access.task(ctx, task)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return jsonAction(map[string]any{"bound": false}), nil
	}
	state, problem := eng.taskStatus(workspace, task)
	out := map[string]any{"bound": true, "bank": b.Bank, "enabled": b.Enabled, "task": state, "error": problem}
	if !related {
		return jsonAction(out), nil
	}
	/* The query leaves Kandev like an export does, so it gets the same redaction before truncation. */
	query := strings.TrimSpace(sanitizeTextSecrets(t.Task.Title+"\n"+t.Task.Description, src.cfg.APIKey, src.cfg.KandevPAT))
	if runes := []rune(query); len(runes) > 1000 {
		query = string(runes[:1000])
	}
	if !b.Enabled || query == "" {
		out["memories"], out["withheld"] = []map[string]any{}, 0
		return jsonAction(out), nil
	}
	response, err := client.Recall(ctx, b.Bank, recallRequest{Query: query, Budget: "low", MaxTokens: 2048, Types: []string{"world", "experience"}})
	if err != nil {
		/* The local task state is still worth showing when only the search failed. */
		out["memories"], out["withheld"], out["recall_error"] = []map[string]any{}, 0, true
		return jsonAction(out), nil
	}
	memories, withheld, err := access.filterFacts(ctx, response.Results, task)
	if err != nil {
		return nil, err
	}
	out["memories"], out["withheld"] = memories, withheld
	return jsonAction(out), nil
}

func jsonAction(value any) *pluginsdk.PluginActionResponse {
	body, _ := json.Marshal(value)
	return &pluginsdk.PluginActionResponse{Body: body, Headers: map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"}}
}
