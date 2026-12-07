package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
)

/*
binding maps one workspace to its Hindsight bank. It lives beside the sync ledger, not in Host state,
because ledger records are bound to the bank and fail closed if the two ever disagree.
*/
type binding struct {
	Bank    string `json:"bank"`
	Enabled bool   `json:"enabled"`
	/* Set before the first record is written; from then on the bank can no longer change. */
	Exported bool `json:"exported"`
}

var (
	errBindingLocked = errors.New("this workspace already exported to its bank; remapping requires a deliberate migration")
	errBankInUse     = errors.New("that bank is already bound to another workspace")
	errBindingMoved  = errors.New("workspace bank binding changed before export")
)

type bindingStore struct {
	mu       sync.Mutex
	path     string
	lock     *os.File
	snapshot atomic.Pointer[map[string]binding]
}

/* openBindings loads the store, importing pre-0.2 config banks once as already exported. */
func openBindings(dir string, legacy map[string]string) (*bindingStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errors.New("cannot create plugin state directory")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "bindings.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errors.New("cannot open bank binding lock")
	}
	s := &bindingStore{path: filepath.Join(dir, "bindings.json"), lock: lock}
	err = s.update(func(m map[string]binding, exists bool) error {
		if exists {
			return nil
		}
		for workspace, bank := range legacy {
			m[workspace] = binding{Bank: bank, Enabled: true, Exported: true}
		}
		return nil
	})
	if err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

func (s *bindingStore) get(workspace string) (binding, bool) {
	b, ok := (*s.snapshot.Load())[workspace]
	return b, ok
}

/* enabledBank is the bank to export to and recall from, or "" when the workspace is unbound or disabled. */
func (s *bindingStore) enabledBank(workspace string) string {
	if b, ok := s.get(workspace); ok && b.Enabled && workspace != "" {
		return b.Bank
	}
	return ""
}

func (s *bindingStore) enabledWorkspaces() []string {
	var out []string
	for workspace, b := range *s.snapshot.Load() {
		if b.Enabled {
			out = append(out, workspace)
		}
	}
	sort.Strings(out)
	return out
}

func (s *bindingStore) set(workspace, bank string, enabled bool) error {
	return s.update(func(m map[string]binding, _ bool) error {
		current, bound := m[workspace]
		if bound && current.Exported && current.Bank != bank {
			return errBindingLocked
		}
		for other, b := range m {
			if other != workspace && b.Bank == bank {
				return errBankInUse
			}
		}
		m[workspace] = binding{Bank: bank, Enabled: enabled, Exported: bound && current.Exported}
		return nil
	})
}

/* claim makes the binding sticky, refusing if it moved since the engine read it. */
func (s *bindingStore) claim(workspace, bank string) error {
	if b, ok := s.get(workspace); ok && b.Exported && b.Enabled && b.Bank == bank {
		return nil
	}
	return s.update(func(m map[string]binding, _ bool) error {
		b, ok := m[workspace]
		if !ok || b.Bank != bank || !b.Enabled {
			return errBindingMoved
		}
		b.Exported = true
		m[workspace] = b
		return nil
	})
}

/* update re-reads the file under a cross-process lock so overlapping plugin processes never lose a claim. */
func (s *bindingStore) update(change func(map[string]binding, bool) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX); err != nil {
		return errors.New("cannot lock bank bindings")
	}
	defer syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
	m, exists, err := s.read()
	if err != nil {
		return err
	}
	if err := change(m, exists); err != nil {
		s.snapshot.Store(&m)
		return err
	}
	if err := validBindings(m); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return errors.New("cannot encode bank bindings")
	}
	if err := writeFileAtomic(s.path, data); err != nil {
		return err
	}
	s.snapshot.Store(&m)
	return nil
}

func (s *bindingStore) read() (map[string]binding, bool, error) {
	m := make(map[string]binding)
	f, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return m, false, nil
	}
	if err != nil {
		return nil, false, errors.New("cannot open bank bindings")
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil || validBindings(m) != nil {
		return nil, false, errors.New("invalid bank bindings file")
	}
	return m, true, nil
}

func validBindings(m map[string]binding) error {
	seen := make(map[string]bool)
	for workspace, b := range m {
		if !identityPattern.MatchString(workspace) || !identityPattern.MatchString(b.Bank) {
			return errors.New("workspace and bank IDs must be non-secret identifiers")
		}
		if seen[b.Bank] {
			return errBankInUse
		}
		seen[b.Bank] = true
	}
	return nil
}

func (s *bindingStore) close() { s.lock.Close() }

func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return errors.New("cannot create plugin state file")
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return errors.New("cannot write plugin state file")
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return errors.New("cannot sync plugin state file")
	}
	if err := f.Close(); err != nil {
		return errors.New("cannot close plugin state file")
	}
	if err := os.Rename(name, path); err != nil {
		return errors.New("cannot replace plugin state file")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return errors.New("cannot open plugin state directory")
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return errors.New("cannot sync plugin state directory")
	}
	return nil
}
