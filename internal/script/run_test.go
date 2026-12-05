package script

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRunHostCommandKillsProcessGroup is the regression test for M7: a plugin
// command is normally a wrapper (sh -c, su -c, zlogin) whose grandchild inherits
// stdout/stderr. exec.CommandContext's default cancel kills only the direct
// child, so the grandchild keeps running and — if it holds the pipes — blocks
// Wait indefinitely. The grandchild here touches a marker one second in; if it
// survives the cancellation, the marker appears.
func TestRunHostCommandKillsProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "grandchild-survived")
	script := "sh -c " + quoteArg("sleep 1; : > "+marker) + " & wait"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := runHostCommand(ctx, []string{"sh", "-c", script}, nil, nil)
		done <- err
	}()

	// Let the whole tree start before cancelling.
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a cancellation error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runHostCommand did not return after cancellation: a grandchild holding the pipes was not killed")
	}
	t.Logf("cancellation returned in %s", time.Since(start).Round(time.Millisecond))

	// Give the grandchild time to run its marker write if it is still alive.
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("grandchild survived cancellation: the process group was not killed")
	}
}

// TestRunHostCommandCapsOutput covers the third part of M7: stdout and stderr
// are handed to plugin JS, so an uncapped Builder lets a chatty command grow the
// daemon heap without limit.
func TestRunHostCommandCapsOutput(t *testing.T) {
	// Emit twice the cap on both streams.
	over := hostMaxOutputBytes * 2
	count := strconv.Itoa(over / 1024)
	script := "dd if=/dev/zero bs=1024 count=" + count + " 2>/dev/null; " +
		"dd if=/dev/zero bs=1024 count=" + count + " 1>&2 2>/dev/null"

	res, err := runHostCommand(context.Background(), []string{"sh", "-c", script}, nil, nil)
	if err != nil {
		t.Fatalf("runHostCommand: %v", err)
	}
	if !res.Truncated {
		t.Fatal("expected Truncated for output far beyond the cap")
	}
	if len(res.Stdout) > hostMaxOutputBytes+128 {
		t.Errorf("stdout is %d bytes, want it capped near %d", len(res.Stdout), hostMaxOutputBytes)
	}
	if len(res.Stderr) > hostMaxOutputBytes+128 {
		t.Errorf("stderr is %d bytes, want it capped near %d", len(res.Stderr), hostMaxOutputBytes)
	}
	if !strings.Contains(res.Stdout, "output truncated") {
		t.Error("stdout should carry a truncation marker so a plugin cannot mistake it for the whole stream")
	}
}

// TestRunHostCommandNonZeroExitStillReported guards the ordinary path against
// the new cancellation plumbing: a failing command is a result, not an error.
func TestRunHostCommandNonZeroExitStillReported(t *testing.T) {
	res, err := runHostCommand(context.Background(), []string{"sh", "-c", "echo out; echo err 1>&2; exit 7"}, nil, nil)
	if err != nil {
		t.Fatalf("runHostCommand: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("ExitCode = %d, want 7", res.ExitCode)
	}
	if strings.TrimSpace(res.Stdout) != "out" || strings.TrimSpace(res.Stderr) != "err" {
		t.Errorf("stdout/stderr = %q/%q, want out/err", res.Stdout, res.Stderr)
	}
	if res.Truncated {
		t.Error("small output must not be reported as truncated")
	}
}
