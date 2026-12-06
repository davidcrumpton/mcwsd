// Package jobs persists a record of every background job the daemon starts,
// independent of the in-memory process table, so jobs left behind by a killed
// or restarted daemon can be reconciled later.
//
// It is deliberately modeled on internal/state: a JSON-file-backed,
// mutex-guarded map with atomic (temp file + rename) writes, keyed by job ID
// and stamped with a per-daemon-run session ID. The state store answers
// "which containers exist"; this store answers "which jobs exist, how did they
// end, and what was the tail of their output".
//
// The index and the log tails are stored separately: the index is one small
// JSON file rewritten on every mutation, and each job's tail is its own file,
// so a daemon tracking many jobs does not re-serialise every tail on every
// state transition.
package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
)

// Entry is one tracked background job. It is both the on-disk record and the
// shape used for recovery.
type Entry struct {
	ID           string                 `json:"id"`
	WorkspaceID  string                 `json:"workspace_id"`
	Command      string                 `json:"command"`
	SessionID    string                 `json:"session_id"`
	Status       internal.ProcessStatus `json:"status"`
	ExitCode     int                    `json:"exit_code,omitempty"`
	AllowNetwork bool                   `json:"allow_network,omitempty"`
	// Kind distinguishes job types. Empty (or "exec") is a shell command run
	// inside a workspace runtime; KindProvision is a daemon-side provisioning
	// pipeline that is not backed by an in-runtime process and therefore
	// cannot be probed or recovered after a restart.
	Kind string `json:"kind,omitempty"`
	// Foreground marks a job promoted from a synchronous Exec; such jobs do
	// not count against the background job limits across a restart.
	Foreground     bool      `json:"foreground,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	EndedAt        time.Time `json:"ended_at,omitempty"`
	TimeoutSeconds int       `json:"timeout_seconds,omitempty"`
	// LogTail is a capped copy of the job's combined log, captured host-side
	// when the job reaches a terminal state (or when its workspace is torn
	// down) so the result survives the runtime being destroyed. It is stored
	// in its own file (see Store) and is only populated on read; the JSON
	// index never carries it.
	LogTail string `json:"log_tail,omitempty"`
}

// KindProvision marks a job that runs the daemon-side provisioning pipeline
// rather than a shell command inside a workspace runtime.
const KindProvision = "provision"

// Limits bounds background jobs daemon-wide. A zero value disables the
// corresponding bound except MaxPerWorkspace, whose default is applied by the
// caller (main.go) rather than here.
type Limits struct {
	// MaxPerWorkspace is the maximum number of concurrently active
	// (queued or running) jobs per workspace. 0 means unlimited.
	MaxPerWorkspace int
	// MaxTotal is the maximum number of concurrently active jobs across the
	// whole daemon. 0 means unlimited.
	MaxTotal int
	// MaxRuntime caps how long any job may run; 0 means no daemon-level cap
	// (a per-request timeout still applies).
	MaxRuntime time.Duration
	// MaxLogBytes caps each job's stdout and stderr streams inside the
	// runtime. 0 means unlimited.
	MaxLogBytes int64
	// Retention is how long a finished job's record and log tail are kept
	// after it ends. 0 means keep until the store is otherwise cleaned.
	Retention time.Duration
}

// Terminal reports whether a job status is final.
func Terminal(s internal.ProcessStatus) bool {
	switch s {
	case internal.ProcessSucceeded, internal.ProcessFailed,
		internal.ProcessCancelled, internal.ProcessTimedOut:
		return true
	}
	return false
}

// Store is a JSON-file-backed, mutex-guarded map of job ID -> Entry. Every
// mutation is persisted immediately via an atomic write, so a killed process
// never leaves the file mid-write or out of sync with what has happened.
//
// Log tails are deliberately *not* kept in the JSON index: each job's tail
// lives in its own file under logDir, so a Put rewrites one small tail file
// plus the index, not every tail of every job ever run. Entry.LogTail is
// loaded on read and is always empty in the persisted index.
type Store struct {
	path    string
	logDir  string
	mu      sync.Mutex
	entries map[string]Entry
}

// NewStore loads path if it exists, or starts empty otherwise. A corrupt or
// unreadable file is treated as empty rather than fatal — losing the job index
// must not stop the daemon from starting.
func NewStore(path string) (*Store, error) {
	dir := filepath.Dir(path)
	s := &Store{
		path:    path,
		logDir:  filepath.Join(dir, "job-logs"),
		entries: make(map[string]Entry),
	}

	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create jobs dir: %w", err)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("failed to read jobs file: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}

	var entries map[string]Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		internal.Log.Warn("jobs_file_corrupt", "path", path, "error", err)
		return s, nil
	}
	if entries == nil {
		// Valid JSON `null` unmarshals to a nil map, which would panic on the
		// first Put. Keep the empty map the constructor installed.
		return s, nil
	}
	s.entries = entries

	// Migrate tails written by an older version, where they lived inside the
	// index, into their per-job files. A failure keeps the tail in the entry
	// (and therefore in the index) rather than losing it.
	migrated := false
	for id, e := range s.entries {
		if e.LogTail == "" {
			continue
		}
		if err := s.writeTailLocked(id, e.LogTail); err != nil {
			internal.Log.Warn("jobs_tail_migrate_failed", "job_id", id, "error", err)
			continue
		}
		e.LogTail = ""
		s.entries[id] = e
		migrated = true
	}
	if migrated {
		if err := s.saveLocked(); err != nil {
			internal.Log.Warn("jobs_index_rewrite_failed", "path", path, "error", err)
		}
	}
	return s, nil
}

// Put records or replaces a job entry. A non-empty log tail is written to its
// own file and the entry stored in the index without it.
//
// Put never deletes a tail: callers commonly hold an entry that was read
// without one (ListForWorkspace, FinishedBefore) and would otherwise wipe a
// job's retained output by writing the status change back. Remove deletes it.
func (s *Store) Put(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tail := e.LogTail; tail != "" {
		if err := s.writeTailLocked(e.ID, tail); err != nil {
			// Keep the tail in the index rather than dropping it; the write
			// cost is the old behaviour, which is worse but not lossy.
			internal.Log.Warn("jobs_tail_write_failed", "job_id", e.ID, "error", err)
		} else {
			e.LogTail = ""
		}
	}
	s.entries[e.ID] = e
	return s.saveLocked()
}

// Remove deletes a job entry and its retained log tail. Removing a missing ID
// is a no-op.
func (s *Store) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return nil
	}
	delete(s.entries, id)
	if err := s.removeTailLocked(id); err != nil {
		internal.Log.Warn("jobs_tail_remove_failed", "job_id", id, "error", err)
	}
	return s.saveLocked()
}

// Get returns the entry for id, if tracked, with its log tail loaded.
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return e, false
	}
	if e.LogTail == "" {
		e.LogTail = s.readTailLocked(id)
	}
	return e, true
}

// ListForWorkspace returns every tracked job for a workspace. Log tails are
// not loaded; callers that need them use Get.
func (s *Store) ListForWorkspace(workspaceID string) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Entry{}
	for _, e := range s.entries {
		if e.WorkspaceID == workspaceID {
			out = append(out, e)
		}
	}
	return out
}

// All returns a snapshot of every tracked entry, with log tails loaded. It is
// the recovery path, so the (bounded, once-per-startup) tail reads are worth
// it; hot paths use ListForWorkspace or Get.
func (s *Store) All() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, 0, len(s.entries))
	for id, e := range s.entries {
		if e.LogTail == "" {
			e.LogTail = s.readTailLocked(id)
		}
		out = append(out, e)
	}
	return out
}

// FinishedBefore returns terminal entries whose end time (falling back to
// start time) is before cutoff — candidates for retention-based pruning.
func (s *Store) FinishedBefore(cutoff time.Time) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Entry
	for _, e := range s.entries {
		if !Terminal(e.Status) {
			continue
		}
		end := e.EndedAt
		if end.IsZero() {
			end = e.StartedAt
		}
		if end.Before(cutoff) {
			out = append(out, e)
		}
	}
	return out
}

// tailPath returns the file holding a job's retained log tail. Job IDs are
// generated by the daemon (never client-supplied), so they cannot contain a
// path separator.
func (s *Store) tailPath(id string) string {
	return filepath.Join(s.logDir, id+".log")
}

// writeTailLocked persists a job's log tail to its own file. An empty tail
// removes the file. Caller must hold s.mu.
func (s *Store) writeTailLocked(id, tail string) error {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("invalid job id %q", id)
	}
	p := s.tailPath(id)
	if tail == "" {
		return s.removeTailLocked(id)
	}
	if err := os.MkdirAll(s.logDir, 0o755); err != nil {
		return fmt.Errorf("failed to create job log dir: %w", err)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(tail), 0o600); err != nil {
		return fmt.Errorf("failed to write job log tail: %w", err)
	}
	// WriteFile keeps the mode of a pre-existing file, so force the
	// restrictive mode in case a stale temp file was left behind.
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("failed to secure job log tail: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("failed to rename job log tail: %w", err)
	}
	return nil
}

// removeTailLocked deletes a job's tail file. Caller must hold s.mu.
func (s *Store) removeTailLocked(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return nil
	}
	if err := os.Remove(s.tailPath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove job log tail: %w", err)
	}
	return nil
}

// readTailLocked returns a job's retained tail, or "" if there is none.
// Caller must hold s.mu.
func (s *Store) readTailLocked(id string) string {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return ""
	}
	data, err := os.ReadFile(s.tailPath(id))
	if err != nil {
		return ""
	}
	return string(data)
}

// saveLocked writes the current entries map to disk atomically. Caller must
// hold s.mu.
func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal jobs: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("failed to write temp jobs file: %w", err)
	}
	// WriteFile keeps the mode of a pre-existing file, so force the
	// restrictive mode in case a stale temp file was left behind.
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fmt.Errorf("failed to secure temp jobs file: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("failed to rename temp jobs file: %w", err)
	}
	return nil
}
