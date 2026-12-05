package backend

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteFilePreservesExecutableBit is the L2 regression at the backend
// level: PUT /workspaces/{id}/file used to pass 0644 unconditionally, so
// overwriting an executable script made it non-executable.
func TestWriteFilePreservesExecutableBit(t *testing.T) {
	b, ws := newJobTestBackend(t)
	repo := b.workspaces[ws.ID].handle.WorkDir
	script := filepath.Join(repo, "deploy.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := b.WriteFile(context.Background(), ws, "deploy.sh", "#!/bin/sh\necho new\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode after WriteFile = %04o, want 0755", info.Mode().Perm())
	}
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(body), "echo new") {
		t.Fatalf("content = %q", body)
	}
}

// TestSafeEditRefusesAmbiguousPattern is the L3 regression: the edit is
// presented as one targeted change, so a pattern that occurs more than once
// must be refused rather than silently rewritten everywhere.
func TestSafeEditRefusesAmbiguousPattern(t *testing.T) {
	b, ws := newJobTestBackend(t)
	repo := b.workspaces[ws.ID].handle.WorkDir
	path := filepath.Join(repo, "config.txt")
	original := "port = 8080\nbackup_port = 8080\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	err := b.SafeEdit(context.Background(), ws, "config.txt", "8080", "9090")
	if err == nil {
		t.Fatal("SafeEdit accepted an ambiguous pattern")
	}
	if !strings.Contains(err.Error(), "2 times") {
		t.Fatalf("error should say how many matches there were, got: %v", err)
	}

	body, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read: %v", readErr)
	}
	if string(body) != original {
		t.Fatalf("a refused edit modified the file: %q", body)
	}
}

// TestSafeEditReplacesTheSingleMatch keeps the successful path honest: one
// match is still edited, and the surrounding text is untouched.
func TestSafeEditReplacesTheSingleMatch(t *testing.T) {
	b, ws := newJobTestBackend(t)
	repo := b.workspaces[ws.ID].handle.WorkDir
	path := filepath.Join(repo, "config.txt")
	if err := os.WriteFile(path, []byte("port = 8080\nhost = localhost\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := b.SafeEdit(context.Background(), ws, "config.txt", "port = 8080", "port = 9090"); err != nil {
		t.Fatalf("SafeEdit: %v", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := "port = 9090\nhost = localhost\n"; string(body) != want {
		t.Fatalf("content = %q, want %q", body, want)
	}
}

func TestSafeEditReportsMissingPattern(t *testing.T) {
	b, ws := newJobTestBackend(t)
	repo := b.workspaces[ws.ID].handle.WorkDir
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	err := b.SafeEdit(context.Background(), ws, "f.txt", "absent", "x")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want a not-found error, got: %v", err)
	}
}

// TestSafeEditSerialisesConcurrentEdits checks that two concurrent edits of the
// same file cannot lose one another: the read-modify-write is under a per-path
// lock, so the file ends up with both changes.
func TestSafeEditSerialisesConcurrentEdits(t *testing.T) {
	b, ws := newJobTestBackend(t)
	repo := b.workspaces[ws.ID].handle.WorkDir
	path := filepath.Join(repo, "both.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	errs := make(chan error, 2)
	go func() { errs <- b.SafeEdit(context.Background(), ws, "both.txt", "alpha", "ALPHA") }()
	go func() { errs <- b.SafeEdit(context.Background(), ws, "both.txt", "beta", "BETA") }()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("SafeEdit: %v", err)
		}
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(body) != "ALPHA\nBETA\n" {
		t.Fatalf("content = %q, want both edits applied", body)
	}
}
