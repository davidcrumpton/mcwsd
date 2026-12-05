package script

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runWriteFileScript runs the real WriteFile shell program against path, the
// same way ExecTransport does: the content arrives on stdin, the path and the
// mode arrive as $1 and $2.
func runWriteFileScript(t *testing.T, path string, mode int64, content string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", writeFileScript, "sh", path, itoaMode(mode))
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("writeFileScript %s: %v: %s", path, err, out)
	}
}

func itoaMode(mode int64) string {
	if mode == 0 {
		return "0"
	}
	const digits = "01234567"
	var out []byte
	for mode > 0 {
		out = append([]byte{digits[mode&7]}, out...)
		mode >>= 3
	}
	return string(out)
}

// TestWriteFileScriptPreservesMode is the L2 regression: overwriting an
// executable script must not strip its exec bit. The old implementation
// redirected `cat > "$1"` and then chmod-ed 0644 unconditionally.
func TestWriteFileScriptPreservesMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "deploy.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}

	runWriteFileScript(t, path, 0, "#!/bin/sh\necho new\n")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode after overwrite = %04o, want 0755 (the exec bit was dropped)", info.Mode().Perm())
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(body) != "#!/bin/sh\necho new\n" {
		t.Fatalf("content = %q", body)
	}
}

// TestWriteFileScriptExplicitMode pins that a non-zero mode is still applied —
// "preserve" must not have become "ignore".
func TestWriteFileScriptExplicitMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tool")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	runWriteFileScript(t, path, 0o755, "x")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %04o, want 0755", info.Mode().Perm())
	}
}

// TestWriteFileScriptLeavesNoTempFile checks the rename really happened: a
// crash mid-write must not leave debris next to the target.
func TestWriteFileScriptLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")

	runWriteFileScript(t, path, 0, "hello")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "file.txt" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory contains %v, want only file.txt", names)
	}
}

// TestWriteFileScriptWritesThroughSymlink pins that a symlinked target stays a
// symlink: replacing it with a regular file would silently change what the
// path means (e.g. a link into a mounted configuration directory).
func TestWriteFileScriptWritesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.conf")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	link := filepath.Join(dir, "link.conf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	runWriteFileScript(t, link, 0, "new")

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced by a regular file")
	}
	body, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(body) != "new" {
		t.Fatalf("target content = %q, want %q", body, "new")
	}
}
