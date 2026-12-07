package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

type syncRecord struct {
	Instance      string   `json:"instance"`
	Workspace     string   `json:"workspace"`
	Task          string   `json:"task"`
	Bank          string   `json:"bank"`
	Document      document `json:"document"`
	SourceKey     string   `json:"source_key"`
	PendingHash   string   `json:"pending_hash"`
	CompletedHash string   `json:"completed_hash"`
	OperationID   string   `json:"operation_id"`
	Submitting    bool     `json:"submitting"`
	Failures      int      `json:"failures"`
	RetryAfter    string   `json:"retry_after"`
	VerifiedAt    string   `json:"verified_at"`
}

const (
	/* Bump when rendering or sanitization changes so unchanged tasks are re-exported once. */
	exportFormat = "v2"
	/* Leaves headroom under the 25 s handler deadline for the task already in flight. */
	batchBudget = 15 * time.Second
	/* The task revision tracks only the task row; message edits don't touch it, so trust it for a bounded time. */
	revalidateAfter = 24 * time.Hour
)

var errRetryScheduled = errors.New("Hindsight ingestion failed; a retry is scheduled with backoff")

type engine struct {
	cfg      config
	source   source
	memory   memory
	dir      string
	budget   time.Duration
	mu       sync.Mutex
	cursors  map[string]string
	lock     *os.File
	bindings *bindingStore
	claimed  map[string]bool
	/* Separate from mu so status reads never wait behind a 15 s batch. */
	statusMu sync.Mutex
	problems map[string]map[string]string
	scanned  map[string]time.Time
	/* Latest workspace-level scan failure, cleared by the next full pass. */
	scanErrors map[string]string
}

func newEngine(cfg config, src source, mem memory, dir string) (*engine, error) {
	if dir == "" {
		return nil, errors.New("KANDEV_PLUGIN_DATA_DIR is required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errors.New("cannot create plugin state directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("plugin state directory must be a real directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, errors.New("cannot protect plugin state directory")
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errors.New("cannot open plugin state lock")
	}
	bindings, err := openBindings(dir, cfg.LegacyBanks)
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &engine{cfg: cfg, source: src, memory: mem, dir: dir, budget: batchBudget, lock: lock, bindings: bindings, claimed: make(map[string]bool)}, nil
}

/* bank is the workspace's bound bank even while disabled, so existing records keep validating. */
func (e *engine) bank(workspace string) string {
	b, _ := e.bindings.get(workspace)
	return b.Bank
}

func (e *engine) recordPath(workspace, task string) string {
	sum := sha256.Sum256([]byte(e.cfg.InstanceID + "\x00" + workspace + "\x00" + task))
	return filepath.Join(e.dir, hex.EncodeToString(sum[:])+".json")
}

func (e *engine) load(workspace, task string) (syncRecord, error) {
	path := e.recordPath(workspace, task)
	r := syncRecord{Instance: e.cfg.InstanceID, Workspace: workspace, Task: task, Bank: e.bank(workspace)}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return r, errors.New("unsafe synchronization record")
	}
	f, err := os.Open(path)
	if err != nil {
		return r, errors.New("cannot open synchronization record")
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 32<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return r, errors.New("invalid synchronization record")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return r, errors.New("invalid synchronization record trailer")
	}
	if r.Instance != e.cfg.InstanceID || r.Workspace != workspace || r.Task != task || r.Bank != e.bank(workspace) {
		return r, errors.New("synchronization identity or bank mapping changed")
	}
	return r, nil
}

func (e *engine) save(r syncRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return errors.New("cannot encode synchronization record")
	}
	if len(data) > 32<<20 {
		return errors.New("task export exceeds synchronization record limit; no content was truncated")
	}
	if !e.claimed[r.Workspace] {
		if err := e.bindings.claim(r.Workspace, r.Bank); err != nil {
			return err
		}
		e.claimed[r.Workspace] = true
	}
	return writeFileAtomic(e.recordPath(r.Workspace, r.Task), data)
}

/* ReconcileNext advances one bounded batch; the caller repeats while it reports more work. */
func (e *engine) ReconcileNext(ctx context.Context, workspace string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	/* Upgrades briefly overlap two plugin processes on one data directory; only one may touch the ledger. */
	if err := syscall.Flock(int(e.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, errors.New("another plugin process is reconciling; retrying on the next scan")
	}
	defer syscall.Flock(int(e.lock.Fd()), syscall.LOCK_UN)
	if e.bindings.enabledBank(workspace) == "" {
		return false, errors.New("workspace is not enabled for export")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	tasks, err := e.source.Tasks(ctx, workspace)
	if err != nil {
		e.noteScan(workspace, err)
		return false, err
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	if e.cursors == nil {
		e.cursors = make(map[string]string)
	}
	deadline := time.Now().Add(e.budget)
	var failures []error
	worked := false
	for _, task := range tasks {
		if task.ID <= e.cursors[workspace] {
			continue
		}
		if worked && (ctx.Err() != nil || time.Now().After(deadline)) {
			return true, errors.Join(failures...)
		}
		/* An admin may disable the workspace mid-batch; stop before reading or sending more of its tasks. */
		if e.bindings.enabledBank(workspace) == "" {
			return false, errors.Join(append(failures, errors.New("workspace was disabled during reconciliation"))...)
		}
		e.cursors[workspace] = task.ID
		r, err := e.load(workspace, task.ID)
		if err != nil {
			failures = append(failures, fmt.Errorf("task %s: %w", task.ID, err))
			e.note(workspace, task.ID, err)
			continue
		}
		if !task.Archived && r.Document.ID == "" {
			e.note(workspace, task.ID, nil)
			continue
		}
		key := fmt.Sprintf("%s|%s|%t", exportFormat, task.Revision, task.Archived)
		worked = true
		err = e.reconcileTask(ctx, r, key, task.Archived)
		if err != nil {
			failures = append(failures, fmt.Errorf("task %s: %w", task.ID, err))
		}
		e.note(workspace, task.ID, err)
	}
	e.cursors[workspace] = ""
	e.finishScan(workspace, tasks)
	return false, errors.Join(failures...)
}

func (e *engine) reconcileTask(ctx context.Context, r syncRecord, key string, archived bool) error {
	if r.PendingHash != "" && r.OperationID == "" {
		return errors.New("pending synchronization record has no operation identity")
	}
	if r.PendingHash != "" && r.Submitting {
		if err := e.submitOrBackoff(ctx, &r); err != nil {
			return err
		}
	}
	if r.PendingHash != "" {
		op, err := e.memory.Operation(ctx, r.Bank, r.OperationID)
		switch {
		case errors.Is(err, errOperationNotFound):
			r.Submitting = true
			if err := e.save(r); err != nil {
				return err
			}
			if err := e.submitOrBackoff(ctx, &r); err != nil || r.PendingHash != "" {
				return err
			}
		case err != nil:
			return err
		case op.Status == "completed":
			r.CompletedHash = r.PendingHash
			/* Hindsight keeps the source text; only the identity is needed to remember the task was exported. */
			r.Document = document{ID: r.Document.ID}
			r.PendingHash, r.OperationID, r.Submitting = "", "", false
			r.Failures, r.RetryAfter = 0, ""
			r.VerifiedAt = time.Now().UTC().Format(time.RFC3339)
			if err := e.save(r); err != nil {
				return err
			}
		case op.Status == "cancelled":
			return errors.New("cancelled ingestion requires operator recovery after confirming all work has stopped")
		case op.Status == "failed":
			/* Hindsight already retried internally; back off so a broken revision doesn't monopolise the memory LLM. */
			if err := e.backoff(&r); err != nil {
				return err
			}
		case op.Status == "pending", op.Status == "processing":
			return nil
		default:
			return errors.New("unknown Hindsight operation status")
		}
	}
	if key == r.SourceKey {
		/* Live (reopened) tasks can gain messages without a row change, so only archived ones may skip the read. */
		if verified, err := time.Parse(time.RFC3339, r.VerifiedAt); r.CompletedHash != "" && archived && err == nil && time.Since(verified) < revalidateAfter {
			return nil
		}
		if retryAfter, err := time.Parse(time.RFC3339, r.RetryAfter); err == nil && time.Now().Before(retryAfter) {
			return errRetryScheduled
		}
	}
	doc, err := e.source.Document(ctx, r.Workspace, r.Task)
	if err != nil {
		return err
	}
	if doc.ID == "" || doc.Metadata["workspace_id"] != r.Workspace || doc.Metadata["task_id"] != r.Task {
		return errors.New("source document identity does not match synchronization scope")
	}
	doc = sanitizeDocumentSecrets(doc, e.cfg.APIKey, e.cfg.KandevPAT)
	delete(doc.Metadata, "source_hash")
	data, err := json.Marshal(doc)
	if err != nil {
		return errors.New("cannot encode source document")
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	if hash == r.CompletedHash {
		r.SourceKey = key
		r.VerifiedAt = time.Now().UTC().Format(time.RFC3339)
		return e.save(r)
	}
	doc.Metadata["source_hash"] = hash
	opID, err := newOperationID()
	if err != nil {
		return err
	}
	doc.OperationID = opID
	if err := validateRetainSize(doc); err != nil {
		return err
	}
	r.Document, r.SourceKey, r.PendingHash, r.OperationID, r.Submitting = doc, key, hash, opID, true
	if err := e.save(r); err != nil {
		return err
	}
	if err := e.submitOrBackoff(ctx, &r); err != nil {
		return err
	}
	if r.PendingHash == "" {
		return errRetryScheduled
	}
	return nil
}

/*
submitOrBackoff replays the persisted operation. Only proven nonacceptance (4xx before queuing) abandons that snapshot
with backoff so a later revision can replace it; anything ambiguous keeps the UUID for replay. Returns nil after abandoning.
*/
func (e *engine) submitOrBackoff(ctx context.Context, r *syncRecord) error {
	err := e.submit(ctx, r)
	if !errors.Is(err, errRetainRejected) {
		return err
	}
	return e.backoff(r)
}

func (e *engine) submit(ctx context.Context, r *syncRecord) error {
	/* Re-checked at the last moment: a slow source read can outlive a disable. */
	if e.bindings.enabledBank(r.Workspace) != r.Bank {
		return errors.New("workspace is disabled or rebound; not sending to Hindsight")
	}
	doc := r.Document
	doc.OperationID = r.OperationID
	opID, err := e.memory.Retain(ctx, r.Bank, doc)
	if err != nil {
		return err
	}
	if opID != r.OperationID {
		return errors.New("Hindsight did not honor the persisted operation identity; replaying the same operation")
	}
	r.Submitting = false
	return e.save(*r)
}

func (e *engine) backoff(r *syncRecord) error {
	r.Failures++
	r.RetryAfter = time.Now().Add(min(15*time.Minute<<min(r.Failures-1, 7), 24*time.Hour)).UTC().Format(time.RFC3339)
	r.PendingHash, r.OperationID, r.Submitting = "", "", false
	r.CompletedHash = ""
	return e.save(*r)
}

func (e *engine) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lock.Close()
	e.bindings.close()
}

func newOperationID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", errors.New("cannot generate ingestion operation identity")
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}
