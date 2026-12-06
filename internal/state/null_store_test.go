package state

import (
	"os"
	"path/filepath"
	"testing"
)

// A state file containing the JSON literal `null` is valid JSON and used to
// unmarshal to a nil map, so the next Add panicked on a nil-map write. The
// store must treat it as empty instead.
func TestNewStoreToleratesJSONNull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("null"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// This write used to panic: assignment to entry in nil map.
	if err := s.Add(makeEntry("ws-1", "ctr-1", "sess")); err != nil {
		t.Fatalf("Add after null state file: %v", err)
	}
	if _, ok := s.Get("ws-1"); !ok {
		t.Fatal("entry added after null state file is not retrievable")
	}
}
