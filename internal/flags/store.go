package flags

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var (
	ErrExists   = errors.New("flag already exists")
	ErrNotFound = errors.New("flag not found")
)

// AuditEntry records one mutation. Before is nil on create, After is
// nil on delete. Entries are append-only and persisted with the
// flags, so the log survives restarts.
type AuditEntry struct {
	ID        int64     `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Actor     string    `json:"actor"`
	Action    string    `json:"action"` // "create", "update", or "delete"
	FlagKey   string    `json:"flag_key"`
	Before    *Flag     `json:"before,omitempty"`
	After     *Flag     `json:"after,omitempty"`
}

// Metrics is a snapshot of evaluation counters since process start.
// Counters are deliberately not persisted: they describe this
// process, not the flag state.
type Metrics struct {
	EvaluationsTotal int64            `json:"evaluations_total"`
	ByFlag           map[string]int64 `json:"evaluations_by_flag"`
	ByReason         map[string]int64 `json:"evaluations_by_reason"`
	FlagsTotal       int              `json:"flags_total"`
}

// diskState is the on-disk JSON shape.
type diskState struct {
	Flags []Flag       `json:"flags"`
	Audit []AuditEntry `json:"audit"`
}

// Store is a concurrency-safe in-memory flag store with optional
// JSON-file persistence.
//
// Locking: one RWMutex guards flags+audit. Evaluations take the
// read lock only long enough to copy the flag out, then evaluate
// unlocked — evaluation is pure, so holding a lock through it would
// needlessly serialize the hot path. Metrics counters have their
// own mutex so counting an evaluation never contends with writers
// of flag state beyond that short critical section.
type Store struct {
	mu    sync.RWMutex
	flags map[string]Flag
	audit []AuditEntry
	path  string // "" means in-memory only

	metricsMu sync.Mutex
	evalTotal int64
	byFlag    map[string]int64
	byReason  map[string]int64
}

// NewStore creates an empty in-memory store (no persistence).
func NewStore() *Store {
	return &Store{
		flags:    make(map[string]Flag),
		byFlag:   make(map[string]int64),
		byReason: make(map[string]int64),
	}
}

// OpenStore loads state from path (or starts empty if the file does
// not exist yet) and persists every later mutation back to it.
func OpenStore(path string) (*Store, error) {
	s := NewStore()
	s.path = path

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read flag store: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}
	var state diskState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse flag store %s: %w", path, err)
	}
	for _, f := range state.Flags {
		if err := f.Validate(); err != nil {
			return nil, fmt.Errorf("flag store %s contains %w", path, err)
		}
		s.flags[f.Key] = f.clone()
	}
	s.audit = state.Audit
	return s, nil
}

// saveLocked persists state atomically: write a temp file in the
// same directory, fsync, then rename over the target. A crash
// mid-write leaves either the old file or the new file, never a
// torn one. Caller must hold s.mu (write).
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	state := diskState{Flags: s.listLocked(), Audit: s.audit}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode flag store: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".switchyard-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp store file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp store file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp store file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp store file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("rename store file: %w", err)
	}
	return nil
}

func (s *Store) listLocked() []Flag {
	out := make([]Flag, 0, len(s.flags))
	for _, f := range s.flags {
		out = append(out, f.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// appendAuditLocked records a mutation. Caller must hold s.mu (write).
func (s *Store) appendAuditLocked(actor, action string, before, after *Flag) {
	if actor == "" {
		actor = "api"
	}
	key := ""
	if after != nil {
		key = after.Key
	} else if before != nil {
		key = before.Key
	}
	s.audit = append(s.audit, AuditEntry{
		ID:        int64(len(s.audit)) + 1,
		Timestamp: time.Now().UTC(),
		Actor:     actor,
		Action:    action,
		FlagKey:   key,
		Before:    before,
		After:     after,
	})
}

// Create inserts a new flag. It returns ErrExists if the key is
// taken and ErrInvalid (wrapped) if the flag is malformed.
func (s *Store) Create(f Flag, actor string) (Flag, error) {
	if err := f.Validate(); err != nil {
		return Flag{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.flags[f.Key]; ok {
		return Flag{}, fmt.Errorf("%w: %s", ErrExists, f.Key)
	}
	now := time.Now().UTC()
	f.CreatedAt = now
	f.UpdatedAt = now
	s.flags[f.Key] = f.clone()
	after := f.clone()
	s.appendAuditLocked(actor, "create", nil, &after)
	if err := s.saveLocked(); err != nil {
		return Flag{}, err
	}
	return f.clone(), nil
}

// Get returns one flag by key.
func (s *Store) Get(key string) (Flag, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.flags[key]
	if !ok {
		return Flag{}, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return f.clone(), nil
}

// List returns all flags sorted by key.
func (s *Store) List() []Flag {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listLocked()
}

// Update replaces an existing flag wholesale (PUT semantics),
// preserving CreatedAt. ErrNotFound if the key does not exist.
func (s *Store) Update(key string, f Flag, actor string) (Flag, error) {
	f.Key = key
	if err := f.Validate(); err != nil {
		return Flag{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.flags[key]
	if !ok {
		return Flag{}, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	f.CreatedAt = old.CreatedAt
	f.UpdatedAt = time.Now().UTC()
	s.flags[key] = f.clone()
	before := old.clone()
	after := f.clone()
	s.appendAuditLocked(actor, "update", &before, &after)
	if err := s.saveLocked(); err != nil {
		return Flag{}, err
	}
	return f.clone(), nil
}

// Delete removes a flag. ErrNotFound if the key does not exist.
func (s *Store) Delete(key, actor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.flags[key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	delete(s.flags, key)
	before := old.clone()
	s.appendAuditLocked(actor, "delete", &before, nil)
	return s.saveLocked()
}

// Evaluate looks the flag up and evaluates it, counting the
// evaluation in metrics. An unknown flag is a safe "off" result
// with ReasonFlagNotFound, not an error.
func (s *Store) Evaluate(req Request) Result {
	s.mu.RLock()
	f, ok := s.flags[req.FlagKey]
	if ok {
		f = f.clone()
	}
	s.mu.RUnlock()

	var res Result
	if !ok {
		res = notFoundResult(req)
	} else {
		res = EvaluateFlag(f, req)
	}

	s.metricsMu.Lock()
	s.evalTotal++
	s.byFlag[req.FlagKey]++
	s.byReason[string(res.Reason)]++
	s.metricsMu.Unlock()

	return res
}

// Audit returns a copy of the audit log, oldest first.
func (s *Store) Audit() []AuditEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AuditEntry, len(s.audit))
	copy(out, s.audit)
	return out
}

// Metrics returns a snapshot of the evaluation counters.
func (s *Store) Metrics() Metrics {
	s.metricsMu.Lock()
	m := Metrics{
		EvaluationsTotal: s.evalTotal,
		ByFlag:           make(map[string]int64, len(s.byFlag)),
		ByReason:         make(map[string]int64, len(s.byReason)),
	}
	for k, v := range s.byFlag {
		m.ByFlag[k] = v
	}
	for k, v := range s.byReason {
		m.ByReason[k] = v
	}
	s.metricsMu.Unlock()

	s.mu.RLock()
	m.FlagsTotal = len(s.flags)
	s.mu.RUnlock()
	return m
}
