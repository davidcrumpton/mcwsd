package backend

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// repoOwnerTransport answers the two commands ensureRepoUsable runs, and records
// them in order so a test can see that the repair happened between the two git
// checks rather than instead of them.
type repoOwnerTransport struct {
	runtime.ExecTransport // embedded nil: only Exec is exercised

	events []string
	// gitResults is consumed one entry per `git` call; the last one repeats.
	gitResults []struct {
		stdout string
		stderr string
		exit   int
	}
	chownErr error
}

func (t *repoOwnerTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	joined := strings.Join(cmd, " ")
	t.events = append(t.events, joined)
	if cmd[0] == "chown" {
		if t.chownErr != nil {
			return &internal.ExecResult{ExitCode: 1, Stderr: t.chownErr.Error()}, nil
		}
		return &internal.ExecResult{ExitCode: 0}, nil
	}
	idx := 0
	for i, e := range t.events {
		if strings.HasPrefix(e, "git ") && i < len(t.events)-1 {
			idx++
		}
	}
	if idx >= len(t.gitResults) {
		idx = len(t.gitResults) - 1
	}
	r := t.gitResults[idx]
	return &internal.ExecResult{Stdout: r.stdout, Stderr: r.stderr, ExitCode: r.exit}, nil
}

func repoHandle(tr runtime.ExecTransport, user string) *runtime.RuntimeHandle {
	return &runtime.RuntimeHandle{WorkDir: "/workspace/repo", Username: user, Transport: tr}
}

const dubious = "fatal: detected dubious ownership in repository at '/workspace/repo'\n" +
	"To add an exception for this directory, call:\n\n\tgit config --global --add safe.directory /workspace/repo\n"

// TestEnsureRepoUsableAcceptsAHealthyRepo: nothing to repair, nothing run beyond
// the check.
func TestEnsureRepoUsableAcceptsAHealthyRepo(t *testing.T) {
	tr := &repoOwnerTransport{gitResults: []struct {
		stdout string
		stderr string
		exit   int
	}{{"true\n", "", 0}}}
	if err := ensureRepoUsable(t.Context(), repoHandle(tr, "root"), "ws-1"); err != nil {
		t.Fatalf("ensureRepoUsable: %v", err)
	}
	if len(tr.events) != 1 || !strings.HasPrefix(tr.events[0], "git ") {
		t.Fatalf("unexpected commands: %v", tr.events)
	}
}

// TestEnsureRepoUsableRepairsADubiousOwner is the reported failure: git refuses
// the working copy, provisioning says the workspace is ready, and the agent's
// first git command fails. Hand the tree to the user that runs commands there.
func TestEnsureRepoUsableRepairsADubiousOwner(t *testing.T) {
	tr := &repoOwnerTransport{gitResults: []struct {
		stdout string
		stderr string
		exit   int
	}{
		{"", dubious, 128},
		{"true\n", "", 0},
	}}
	if err := ensureRepoUsable(t.Context(), repoHandle(tr, "root"), "ws-1"); err != nil {
		t.Fatalf("ensureRepoUsable: %v", err)
	}
	if len(tr.events) != 3 {
		t.Fatalf("want check, chown, recheck; got %v", tr.events)
	}
	if tr.events[1] != "chown -R root /workspace/repo" {
		t.Fatalf("chown argv = %q", tr.events[1])
	}
	if !strings.HasPrefix(tr.events[2], "git ") {
		t.Fatalf("third command is not the recheck: %v", tr.events)
	}
}

// TestEnsureRepoUsableUsesTheExecUser: the tree has to belong to whoever runs
// commands in the workspace, not to root by assumption.
func TestEnsureRepoUsableUsesTheExecUser(t *testing.T) {
	tr := &repoOwnerTransport{gitResults: []struct {
		stdout string
		stderr string
		exit   int
	}{
		{"", dubious, 128},
		{"true\n", "", 0},
	}}
	if err := ensureRepoUsable(t.Context(), repoHandle(tr, "account"), "ws-1"); err != nil {
		t.Fatalf("ensureRepoUsable: %v", err)
	}
	if tr.events[1] != "chown -R account /workspace/repo" {
		t.Fatalf("chown argv = %q", tr.events[1])
	}
}

// TestEnsureRepoUsableReportsAnUnrepairableMismatch: provisioning must not
// report a workspace as ready when git still refuses it.
func TestEnsureRepoUsableReportsAnUnrepairableMismatch(t *testing.T) {
	tr := &repoOwnerTransport{gitResults: []struct {
		stdout string
		stderr string
		exit   int
	}{{"", dubious, 128}}}
	err := ensureRepoUsable(t.Context(), repoHandle(tr, "root"), "ws-1")
	if err == nil {
		t.Fatal("ensureRepoUsable accepted a repository git still refuses")
	}
	if !strings.Contains(err.Error(), "still refuses") || !strings.Contains(err.Error(), "dubious ownership") {
		t.Fatalf("error does not explain the mismatch: %v", err)
	}
}

// TestEnsureRepoUsableReportsAFailedChown: a repair that cannot run is not a
// repair, and the caller has to hear about it.
func TestEnsureRepoUsableReportsAFailedChown(t *testing.T) {
	tr := &repoOwnerTransport{
		gitResults: []struct {
			stdout string
			stderr string
			exit   int
		}{{"", dubious, 128}},
		chownErr: fmt.Errorf("chown: /workspace/repo: Operation not permitted"),
	}
	err := ensureRepoUsable(t.Context(), repoHandle(tr, "root"), "ws-1")
	if err == nil {
		t.Fatal("ensureRepoUsable ignored a failed chown")
	}
	if !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("error does not carry the chown failure: %v", err)
	}
}

// TestEnsureRepoUsableIgnoresNonOwnershipFailures: a runtime that does not have
// git (yet) is not an ownership problem, and must not fail provisioning.
func TestEnsureRepoUsableIgnoresNonOwnershipFailures(t *testing.T) {
	for _, tc := range []struct{ stderr string }{
		{"jexec: execvp: git: not found\n"},
		{"fatal: not a git repository (or any of the parent directories): .git\n"},
	} {
		tr := &repoOwnerTransport{gitResults: []struct {
			stdout string
			stderr string
			exit   int
		}{{"", tc.stderr, 127}}}
		if err := ensureRepoUsable(t.Context(), repoHandle(tr, "root"), "ws-1"); err != nil {
			t.Fatalf("%q: ensureRepoUsable = %v, want nil", tc.stderr, err)
		}
		if len(tr.events) != 1 {
			t.Fatalf("%q: unexpected repair attempt: %v", tc.stderr, tr.events)
		}
	}
}
