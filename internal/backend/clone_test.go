package backend

import (
	"context"
	"errors"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal/gitpush"
)

// These tests drive real git against a repository served over the dumb HTTP
// protocol: the behaviour under test is git's own (an empty remote clones
// successfully; a missing ref on a populated remote fails with a specific
// message), so a fake exec would test nothing. A local path cannot be used
// because gitpush.GitEnv deliberately restricts GIT_ALLOW_PROTOCOL to the
// transports the daemon uses (no file://), and that restriction is part of what
// makes these tests meaningful.

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// The test creates its own repositories; keep the developer's git
	// configuration (hooks, templates, signing) out of it.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// serveBareRepo initialises a bare repository with the given branch and files
// (none = a repository with no commits) and serves it over HTTP. The returned
// URL is what a caller would pass as repo_url.
func serveBareRepo(t *testing.T, branch string, files map[string]string) string {
	t.Helper()
	work := t.TempDir()
	runGit(t, work, "init", "-q", "-b", branch)
	runGit(t, work, "config", "user.email", "test@example.com")
	runGit(t, work, "config", "user.name", "test")
	for name, content := range files {
		full := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if len(files) > 0 {
		runGit(t, work, "add", "-A")
		runGit(t, work, "commit", "-q", "-m", "initial")
	}

	bare := t.TempDir()
	runGit(t, bare, "clone", "-q", "--bare", work, "repo.git")

	// A smart-HTTP server, because the daemon clones with --depth 1 and the
	// dumb protocol refuses shallow fetches ("dumb http transport does not
	// support shallow capabilities"). git-http-backend ships with git.
	execPath := strings.TrimSpace(runGit(t, work, "--exec-path"))
	backend := filepath.Join(execPath, "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git-http-backend not available: %v", err)
	}
	srv := httptest.NewServer(&cgi.Handler{
		Path: backend,
		Env: []string{
			"GIT_PROJECT_ROOT=" + bare,
			"GIT_HTTP_EXPORT_ALL=1",
		},
	})
	t.Cleanup(srv.Close)
	return srv.URL + "/repo.git"
}

// cloneIntoURL clones url into a fresh directory the way runProvision does.
func cloneIntoURL(t *testing.T, url, ref string) (dir string, empty bool, err error) {
	t.Helper()
	dir, err = os.MkdirTemp("", "wsd-clone-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	empty, err = cloneInto(context.Background(), dir, url, ref, gitpush.Config{})
	return dir, empty, err
}

// TestCloneInto_EmptyRepositoryWithRefIsBlankRepo is the blank-repository
// regression: a client that always sends ref "main" (the OpenWebUI tool's
// default) used to fail provisioning outright with
// "fatal: Remote branch main not found in upstream origin" — because an empty
// remote has no branch at all, not because "main" was the wrong name. The
// workspace must be provisioned instead, as a clone with nothing in it.
func TestCloneInto_EmptyRepositoryWithRefIsBlankRepo(t *testing.T) {
	requireGit(t)
	url := serveBareRepo(t, "main", nil) // empty: no commits

	dir, empty, err := cloneIntoURL(t, url, "main")
	if err != nil {
		t.Fatalf("cloneInto: %v (want the empty repository to be provisioned)", err)
	}
	if !empty {
		t.Fatal("cloneInto did not report the empty repository")
	}
	// origin must be configured: that is what lets the agent commit and push
	// the first change, and it is why the working copy is not simply blanked.
	if out := runGit(t, dir, "remote", "-v"); !strings.Contains(out, "origin") {
		t.Fatalf("clone has no origin remote: %q", out)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != ".git" {
		t.Fatalf("want only .git in the working copy, got %d entries", len(entries))
	}
}

// TestCloneRepo_EmptyRefIsRejected covers the silent default-branch clone: with
// no ref, `git clone` checks out whatever the remote's default branch is called
// (here "trunk", elsewhere "main" or "master"), so the workspace would be based
// on a branch the request never named and could not report. The request is
// refused instead, and the error names the branch the caller can retry with.
func TestCloneRepo_EmptyRefIsRejected(t *testing.T) {
	requireGit(t)
	url := serveBareRepo(t, "trunk", map[string]string{"README.md": "hello\n"})

	dir := t.TempDir()
	empty, err := cloneRepo(context.Background(), dir, url, "", gitpush.Config{})
	if err == nil {
		t.Fatal("cloneRepo accepted a repository URL with no ref")
	}
	if !errors.Is(err, gitpush.ErrRefRequired) {
		t.Fatalf("error is not ErrRefRequired: %v", err)
	}
	if empty {
		t.Fatal("cloneRepo reported the repository as empty")
	}
	if !strings.Contains(err.Error(), `"trunk"`) {
		t.Fatalf("error does not name the remote's default branch: %v", err)
	}
	// Nothing was cloned: refusing must not leave a default-branch working copy
	// behind for the caller to find.
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("ReadDir: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("want an untouched directory, got %d entries", len(entries))
	}
}

// TestCloneRepo_RejectsUnsafeRefs guards the ref that reaches argv as the value
// of --branch.
func TestCloneRepo_RejectsUnsafeRefs(t *testing.T) {
	requireGit(t)
	url := serveBareRepo(t, "main", map[string]string{"README.md": "hello\n"})

	for _, ref := range []string{"   ", " main", "main ", "-upload-pack=/bin/sh", "ma\tin"} {
		if _, err := cloneRepo(context.Background(), t.TempDir(), url, ref, gitpush.Config{}); err == nil {
			t.Errorf("cloneRepo accepted ref %q", ref)
		}
	}
}

// TestCloneInto_MissingRefOnPopulatedRepoStillFails is the other half of the
// ambiguity: when the remote does have content, a ref git cannot find is a real
// error and must still be reported — with the ref named — rather than silently
// checking out the default branch.
func TestCloneInto_MissingRefOnPopulatedRepoStillFails(t *testing.T) {
	requireGit(t)
	url := serveBareRepo(t, "main", map[string]string{"README.md": "hello\n"})

	_, empty, err := cloneIntoURL(t, url, "no-such-branch")
	if err == nil {
		t.Fatal("cloneInto accepted a missing ref on a populated repository")
	}
	if empty {
		t.Fatal("cloneInto reported a populated repository as empty")
	}
	if !strings.Contains(err.Error(), "no-such-branch") {
		t.Fatalf("error does not name the missing ref: %v", err)
	}
}

// TestCloneInto_PopulatedRepoIsNotBlank is the happy path, and the guard against
// declaring a real repository empty.
func TestCloneInto_PopulatedRepoIsNotBlank(t *testing.T) {
	requireGit(t)
	url := serveBareRepo(t, "main", map[string]string{"go.mod": "module example.com/app\n"})

	dir, empty, err := cloneIntoURL(t, url, "main")
	if err != nil {
		t.Fatalf("cloneInto: %v", err)
	}
	if empty {
		t.Fatal("cloneInto reported a populated repository as empty")
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("cloned working copy is missing go.mod: %v", err)
	}
}

func TestMissingRemoteRef(t *testing.T) {
	tests := []struct {
		msg  string
		want bool
	}{
		{"fatal: Remote branch main not found in upstream origin", true},
		{"fatal: couldn't find remote ref refs/heads/main", true},
		{"fatal: could not read Username for 'https://example.com': terminal prompts disabled", false},
		{"fatal: repository 'https://example.com/x.git/' not found", false},
	}
	for _, tt := range tests {
		if got := missingRemoteRef(errString(tt.msg)); got != tt.want {
			t.Errorf("missingRemoteRef(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }
