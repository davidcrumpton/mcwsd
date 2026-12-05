package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
)

func entry(id, ws, session string, status internal.ProcessStatus) Entry {
	return Entry{
		ID:          id,
		WorkspaceID: ws,
		Command:     "echo hi",
		SessionID:   session,
		Status:      status,
		StartedAt:   time.Now().Truncate(time.Second),
	}
}

func TestStoreRoundTripPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "jobs.json")

	s1, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	e := entry("proc-1", "ws-1", "sess", internal.ProcessRunning)
	if err := s1.Put(e); err != nil {
		t.Fatalf("Put: %v", err)
	}

	s2, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}
	got, ok := s2.Get("proc-1")
	if !ok {
		t.Fatal("entry missing after reload")
	}
	if got.WorkspaceID != "ws-1" || got.Status != internal.ProcessRunning {
		t.Fatalf("entry mismatch after reload: %+v", got)
	}
}

func TestStoreCorruptIsNotFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := os.WriteFile(path, []byte("not json{{{"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("corrupt file should not be fatal: %v", err)
	}
	if len(s.All()) != 0 {
		t.Fatalf("expected empty store, got %d", len(s.All()))
	}
}

func TestListForWorkspace(t *testing.T) {
	s, _ := NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	_ = s.Put(entry("proc-1", "ws-1", "s", internal.ProcessRunning))
	_ = s.Put(entry("proc-2", "ws-1", "s", internal.ProcessSucceeded))
	_ = s.Put(entry("proc-3", "ws-2", "s", internal.ProcessRunning))

	if got := len(s.ListForWorkspace("ws-1")); got != 2 {
		t.Fatalf("ListForWorkspace(ws-1) = %d, want 2", got)
	}
	if got := len(s.ListForWorkspace("ws-none")); got != 0 {
		t.Fatalf("ListForWorkspace(missing) = %d, want 0", got)
	}
}

func TestFinishedBeforeOnlyTerminalAndOld(t *testing.T) {
	s, _ := NewStore(filepath.Join(t.TempDir(), "jobs.json"))

	old := time.Now().Add(-48 * time.Hour)

	done := entry("proc-done", "ws", "s", internal.ProcessSucceeded)
	done.EndedAt = old
	_ = s.Put(done)

	running := entry("proc-running", "ws", "s", internal.ProcessRunning)
	running.StartedAt = old
	_ = s.Put(running)

	recent := entry("proc-recent", "ws", "s", internal.ProcessSucceeded)
	recent.EndedAt = time.Now().Add(-time.Minute)
	_ = s.Put(recent)

	got := s.FinishedBefore(time.Now().Add(-24 * time.Hour))
	if len(got) != 1 || got[0].ID != "proc-done" {
		t.Fatalf("FinishedBefore = %+v, want only proc-done", got)
	}
}

func TestRemoveMissingIsNoop(t *testing.T) {
	s, _ := NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err := s.Remove("nope"); err != nil {
		t.Fatalf("Remove missing: %v", err)
	}
}

func TestTerminal(t *testing.T) {
	for _, s := range []internal.ProcessStatus{
		internal.ProcessSucceeded, internal.ProcessFailed,
		internal.ProcessCancelled, internal.ProcessTimedOut,
	} {
		if !Terminal(s) {
			t.Errorf("Terminal(%q) = false, want true", s)
		}
	}
	for _, s := range []internal.ProcessStatus{internal.ProcessQueued, internal.ProcessRunning} {
		if Terminal(s) {
			t.Errorf("Terminal(%q) = true, want false", s)
		}
	}
}

// TestTailIsStoredOutsideTheIndex verifies a job's log tail lives in its own
// file: the JSON index must stay small no matter how many jobs (or how large a
// tail) the daemon tracks, and reads must still see the tail.
func TestTailIsStoredOutsideTheIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	const tail = "{\"line\":\"hello from the tail\"}\n"
	e := entry("proc-tail", "ws-1", "s", internal.ProcessSucceeded)
	e.LogTail = tail
	if err := s.Put(e); err != nil {
		t.Fatalf("Put: %v", err)
	}

	index, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if strings.Contains(string(index), "hello from the tail") {
		t.Fatalf("log tail leaked into the job index: %s", index)
	}

	tailFile := filepath.Join(dir, "job-logs", "proc-tail.log")
	if _, err := os.Stat(tailFile); err != nil {
		t.Fatalf("expected tail file %s: %v", tailFile, err)
	}

	got, ok := s.Get("proc-tail")
	if !ok || got.LogTail != tail {
		t.Fatalf("Get().LogTail = %q (ok=%v), want %q", got.LogTail, ok, tail)
	}

	// A reload reads the tail back from its file.
	s2, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}
	if got, _ := s2.Get("proc-tail"); got.LogTail != tail {
		t.Fatalf("reloaded LogTail = %q, want %q", got.LogTail, tail)
	}
	all := s2.All()
	if len(all) != 1 || all[0].LogTail != tail {
		t.Fatalf("All() did not load the tail: %+v", all)
	}

	// Removing the entry removes its tail file.
	if err := s2.Remove("proc-tail"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(tailFile); !os.IsNotExist(err) {
		t.Fatalf("tail file still present after Remove: %v", err)
	}
}

// TestLegacyIndexTailIsMigrated verifies an index written by an older version
// (tails inside jobs.json) is migrated to per-job files on load.
func TestLegacyIndexTailIsMigrated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	legacy := `{"proc-legacy":{"id":"proc-legacy","workspace_id":"ws","status":"succeeded","log_tail":"{\"line\":\"old\"}\n"}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	got, ok := s.Get("proc-legacy")
	if !ok {
		t.Fatal("legacy entry missing")
	}
	if got.LogTail != "{\"line\":\"old\"}\n" {
		t.Fatalf("migrated tail = %q", got.LogTail)
	}

	index, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if strings.Contains(string(index), "log_tail") {
		t.Fatalf("index still carries the tail after migration: %s", index)
	}
}

// TestPutWithoutTailKeepsExistingTail guards the interrupt/prune path: an
// entry read without its tail (ListForWorkspace) must be writable back without
// destroying the retained output.
func TestPutWithoutTailKeepsExistingTail(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(filepath.Join(dir, "jobs.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	const tail = "{\"line\":\"keep me\"}\n"
	e := entry("proc-k", "ws-1", "s", internal.ProcessRunning)
	e.LogTail = tail
	if err := s.Put(e); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Status change written back from an entry that was listed without a tail.
	listed := s.ListForWorkspace("ws-1")
	if len(listed) != 1 || listed[0].LogTail != "" {
		t.Fatalf("ListForWorkspace should not load tails: %+v", listed)
	}
	listed[0].Status = internal.ProcessFailed
	if err := s.Put(listed[0]); err != nil {
		t.Fatalf("Put status: %v", err)
	}

	got, _ := s.Get("proc-k")
	if got.LogTail != tail {
		t.Fatalf("tail lost by a status-only Put: %q", got.LogTail)
	}
	if got.Status != internal.ProcessFailed {
		t.Fatalf("status not updated: %q", got.Status)
	}
}
