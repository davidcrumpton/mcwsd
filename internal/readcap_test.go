package internal

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapReadCommandUsesDdBlocks(t *testing.T) {
	cmd := CapReadCommand(256 * 1024)
	if !strings.HasPrefix(cmd, "dd ") {
		t.Fatalf("CapReadCommand = %q, want a dd invocation", cmd)
	}
	if strings.Contains(cmd, "head") {
		t.Fatalf("CapReadCommand = %q, must not depend on head(1) extensions", cmd)
	}
	if !strings.Contains(cmd, "count=4") {
		t.Fatalf("CapReadCommand(256 KiB) = %q, want count=4 at a 64 KiB block size", cmd)
	}
	// A non-positive limit means "no cap": no count argument at all.
	if got := CapReadCommand(0); strings.Contains(got, "count=") {
		t.Fatalf("CapReadCommand(0) = %q, want an uncapped dd", got)
	}
}

// TestCapReadCommandActuallyCaps runs the rendered command, so a change to the
// block arithmetic cannot pass review and then read the wrong number of bytes.
func TestCapReadCommandActuallyCaps(t *testing.T) {
	const limit = 100
	script := CapReadCommand(limit) + " < /dev/zero"
	out, err := exec.Command("sh", "-c", script).Output()
	if err != nil {
		t.Fatalf("run %q: %v", script, err)
	}
	// The cap is rounded up to whole blocks, never below the limit and never
	// by more than one block.
	if len(out) < limit || len(out) > limit+readCapBlockSize {
		t.Fatalf("cap of %d bytes produced %d bytes", limit, len(out))
	}
}

// TestReadCapHasOneDefinition is the L13 reconciliation. The transport's
// whole-file read used `head -c` while the job-stream tail used `dd`, each
// with a comment asserting the other was not portable. There is now one
// definition, internal.CapReadCommand, and this test fails if a second one
// grows back in either caller.
func TestReadCapHasOneDefinition(t *testing.T) {
	banned := []string{"head -c", "dd bs="}
	for _, dir := range []string{"script", "backend", "api"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			for _, needle := range banned {
				if strings.Contains(string(body), needle) {
					t.Errorf("%s contains %q; cap reads through internal.CapReadCommand instead", path, needle)
				}
			}
		}
	}
}
