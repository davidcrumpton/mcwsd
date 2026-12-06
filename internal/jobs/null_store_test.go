package jobs

import (
	"os"
	"path/filepath"
	"testing"
)

// A jobs file containing the JSON literal `null` is valid JSON and used to
// unmarshal to a nil map, so the next Put panicked on a nil-map write. The
// store must treat it as empty instead.
func TestNewStoreToleratesJSONNull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	if err := os.WriteFile(path, []byte("null"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// This write used to panic: assignment to entry in nil map.
	if err := s.Put(Entry{ID: "job-1", WorkspaceID: "ws-1", Command: "true"}); err != nil {
		t.Fatalf("Put after null jobs file: %v", err)
	}
	if _, ok := s.Get("job-1"); !ok {
		t.Fatal("entry put after null jobs file is not retrievable")
	}
}
