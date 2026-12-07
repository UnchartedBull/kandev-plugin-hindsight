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
)

type syncRecord struct {
	Instance      string   `json:"instance"`
	Workspace     string   `json:"workspace"`
	Task          string   `json:"task"`
	Bank          string   `json:"bank"`
	Document      document `json:"document"`
	PendingHash   string   `json:"pending_hash"`
	CompletedHash string   `json:"completed_hash"`
	OperationID   string   `json:"operation_id"`
	Submitting    bool     `json:"submitting"`
}

type engine struct {
	cfg     config
	source  source
	cursors map[string]string
	memory  memory
	dir     string
	mu      sync.Mutex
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
	return &engine{cfg: cfg, source: src, memory: mem, dir: dir}, nil
}

func (e *engine) recordPath(workspace, task string) string {
	sum := sha256.Sum256([]byte(e.cfg.InstanceID + "\x00" + workspace + "\x00" + task))
	return filepath.Join(e.dir, hex.EncodeToString(sum[:])+".json")
}

func (e *engine) load(workspace, task string) (syncRecord, error) {
	path := e.recordPath(workspace, task)
	r := syncRecord{Instance: e.cfg.InstanceID, Workspace: workspace, Task: task, Bank: e.cfg.Banks[workspace]}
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
	if r.Instance != e.cfg.InstanceID || r.Workspace != workspace || r.Task != task || r.Bank != e.cfg.Banks[workspace] {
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
	f, err := os.CreateTemp(e.dir, ".pending-*")
	if err != nil {
		return errors.New("cannot create synchronization record")
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return errors.New("cannot write synchronization record")
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return errors.New("cannot sync synchronization record")
	}
	if err := f.Close(); err != nil {
		return errors.New("cannot close synchronization record")
	}
	if err := os.Rename(name, e.recordPath(r.Workspace, r.Task)); err != nil {
		return errors.New("cannot replace synchronization record")
	}
	dir, err := os.Open(e.dir)
	if err != nil {
		return errors.New("cannot open synchronization directory")
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return errors.New("cannot sync synchronization directory")
	}
	return nil
}

func (e *engine) ReconcileNext(ctx context.Context, workspace string) (bool, error) {
	/* ponytail: one task per live invocation; shard only if archive throughput requires it. */
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.Banks[workspace] == "" {
		return false, errors.New("workspace is not configured for export")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	tasks, err := e.source.Tasks(ctx, workspace)
	if err != nil {
		return false, err
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	if e.cursors == nil {
		e.cursors = make(map[string]string)
	}
	for _, task := range tasks {
		if task.ID <= e.cursors[workspace] {
			continue
		}
		r, err := e.load(workspace, task.ID)
		if err != nil {
			e.cursors[workspace] = task.ID
			return true, err
		}
		if !task.Archived && r.Document.ID == "" {
			continue
		}
		err = e.reconcileTask(ctx, r)
		e.cursors[workspace] = task.ID
		return true, err
	}
	e.cursors[workspace] = ""
	return false, nil
}

func (e *engine) reconcileTask(ctx context.Context, r syncRecord) error {
	if r.PendingHash != "" {
		if r.OperationID == "" {
			return errors.New("pending synchronization record has no operation identity")
		}
		if r.Submitting {
			if err := e.submit(ctx, &r); err != nil {
				return err
			}
		}
		op, err := e.memory.Operation(ctx, r.Bank, r.OperationID)
		if errors.Is(err, errOperationNotFound) {
			r.Submitting = true
			if err := e.save(r); err != nil {
				return err
			}
			return e.submit(ctx, &r)
		}
		if err != nil {
			return err
		}
		switch op.Status {
		case "completed":
			r.CompletedHash = r.PendingHash
			r.PendingHash, r.OperationID = "", ""
			r.Submitting = false
			if err := e.save(r); err != nil {
				return err
			}
		case "cancelled":
			return errors.New("cancelled ingestion requires operator recovery after confirming all work has stopped")
		case "failed":
			/* Failed retains can contain partial facts; a fresh replacement cleans them on the next pass. */
			r.PendingHash, r.OperationID = "", ""
			r.CompletedHash = ""
			r.Submitting = false
			if err := e.save(r); err != nil {
				return err
			}
			return errors.New("Hindsight ingestion failed; the source remains queued for replacement")
		case "pending", "processing":
			return nil
		default:
			return errors.New("unknown Hindsight operation status")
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
		return nil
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
	r.Document, r.PendingHash, r.OperationID, r.Submitting = doc, hash, opID, true
	if err := e.save(r); err != nil {
		return err
	}
	return e.submit(ctx, &r)
}

func (e *engine) submit(ctx context.Context, r *syncRecord) error {
	doc := r.Document
	doc.OperationID = r.OperationID
	opID, err := e.memory.Retain(ctx, r.Bank, doc)
	if err != nil {
		return err
	}
	if opID != r.OperationID {
		return errors.New("Hindsight did not honor the persisted operation identity")
	}
	r.Submitting = false
	return e.save(*r)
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
