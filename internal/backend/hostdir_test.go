package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/gitpush"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// newHostDirTestBackend builds a backend whose --workspace-base-path is a real
// directory under a temp root, so the host-directory lifecycle can be exercised
// against the filesystem.
func newHostDirTestBackend(t *testing.T, provisioner runtime.Provisioner) (*Backend, string) {
	t.Helper()
	root := t.TempDir()
	base := filepath.Join(root, "wsd-workspaces")

	store, err := state.NewStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("state store: %v", err)
	}
	if provisioner == nil {
		provisioner = &provisionStub{root: root}
	}
	return &Backend{
		provisioner:       provisioner,
		workspaces:        make(map[string]*workspaceState),
		processes:         make(map[string]*managedProcess),
		provisionJobs:     make(map[string]*provisionJob),
		provisionRuns:     make(map[string]*provisionRun),
		stateStore:        store,
		workspaceBasePath: base,
		gitPushConfig:     gitpush.Config{AuthMode: "token"},
		sessionID:         "test-session",
	}, base
}

// failingDestroyProvisioner fails Destroy, so a test can check that a workspace
// which could not be torn down keeps its working copy.
type failingDestroyProvisioner struct {
	provisionStub
}

func (p *failingDestroyProvisioner) Destroy(context.Context, *runtime.RuntimeHandle) error {
	return errors.New("jail is still running")
}

func TestWorkspaceHostDir(t *testing.T) {
	const instance = "ac-0123456789ab"

	tests := []struct {
		name    string
		base    string
		want    string
		wantErr bool
	}{
		{name: "no base path configured", base: "", want: ""},
		{name: "relative base path", base: "relative/path", wantErr: true},
		{name: "root base path", base: "/", wantErr: true},
		{name: "absolute base path", base: "/home/wsd/wsd-workspaces", want: "/home/wsd/wsd-workspaces/" + instance},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := workspaceHostDir(tc.base, instance)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("workspaceHostDir(%q) = %q, want error", tc.base, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("workspaceHostDir(%q): %v", tc.base, err)
			}
			if got != tc.want {
				t.Fatalf("workspaceHostDir(%q) = %q, want %q", tc.base, got, tc.want)
			}
		})
	}
}

func TestValidWorkspaceHostDirGuards(t *testing.T) {
	base := "/home/wsd/wsd-workspaces"

	bad := []struct {
		name string
		base string
		dir  string
	}{
		{name: "no base path", base: "", dir: base + "/ac-0123456789ab"},
		{name: "relative base", base: "wsd-workspaces", dir: "wsd-workspaces/ac-0123456789ab"},
		{name: "root base", base: "/", dir: "/ac-0123456789ab"},
		{name: "empty dir", base: base, dir: ""},
		{name: "relative dir", base: base, dir: "ac-0123456789ab"},
		{name: "the base itself", base: base, dir: base},
		{name: "a parent of the base", base: base, dir: "/home/wsd"},
		{name: "a grandchild", base: base, dir: base + "/ac-0123456789ab/repo"},
		{name: "a sibling directory", base: base, dir: "/home/wsd/other/ac-0123456789ab"},
		{name: "traversal", base: base, dir: base + "/../ac-0123456789ab"},
		{name: "name that is not an instance id", base: base, dir: base + "/../etc"},
		{name: "instance id with path separator", base: base, dir: base + "/ac-0123456789ab/../.."},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := validWorkspaceHostDir(tc.base, tc.dir); err == nil {
				t.Fatalf("validWorkspaceHostDir(%q, %q) = nil, want error", tc.base, tc.dir)
			}
		})
	}

	if err := validWorkspaceHostDir(base, base+"/ac-0123456789ab"); err != nil {
		t.Fatalf("valid workspace host directory rejected: %v", err)
	}
}

// TestProvisionRecordsWorkspaceHostDir checks that core records the directory a
// plugin created, since the state entry is the only thing that still knows it
// exists after a daemon restart.
func TestProvisionRecordsWorkspaceHostDir(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	entry, ok := b.stateStore.Get(res.WorkspaceID)
	if !ok {
		t.Fatalf("no state entry for %s", res.WorkspaceID)
	}
	if entry.WorkspaceHostDir == "" {
		t.Fatal("state entry did not record the workspace host directory")
	}
	if filepath.Dir(entry.WorkspaceHostDir) != filepath.Clean(base) {
		t.Fatalf("host directory %q is not under the base path %q", entry.WorkspaceHostDir, base)
	}
	if !instanceIDRE.MatchString(filepath.Base(entry.WorkspaceHostDir)) {
		t.Fatalf("host directory %q is not named after an instance id", entry.WorkspaceHostDir)
	}
	if _, err := os.Stat(entry.WorkspaceHostDir); err != nil {
		t.Fatalf("plugin did not create the host directory: %v", err)
	}
}

// TestDestroyRemovesWorkspaceHostDir is the regression this whole file exists
// for: destroying a workspace must remove the host directory holding its
// working copy.
func TestDestroyRemovesWorkspaceHostDir(t *testing.T) {
	b, _ := newHostDirTestBackend(t, nil)
	ctx := context.Background()

	res, err := b.Provision(ctx, internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	entry, _ := b.stateStore.Get(res.WorkspaceID)
	if err := os.WriteFile(filepath.Join(entry.WorkspaceHostDir, "untracked.txt"), []byte("agent work"), 0o644); err != nil {
		t.Fatalf("write workspace file: %v", err)
	}

	if err := b.Destroy(ctx, res.Workspace); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, err := os.Stat(entry.WorkspaceHostDir); !os.IsNotExist(err) {
		t.Fatalf("host directory %q survived destroy (stat err %v)", entry.WorkspaceHostDir, err)
	}
	if _, ok := b.stateStore.Get(res.WorkspaceID); ok {
		t.Fatal("state entry survived destroy")
	}
}

// TestDestroyKeepsHostDirWhenRuntimeSurvives checks the ordering rule: the
// working copy is only removed once the runtime is confirmed gone, so a failed
// destroy still leaves the tenant's files for debugging.
func TestDestroyKeepsHostDirWhenRuntimeSurvives(t *testing.T) {
	root := t.TempDir()
	b, _ := newHostDirTestBackend(t, &failingDestroyProvisioner{provisionStub: provisionStub{root: root}})
	ctx := context.Background()

	res, err := b.Provision(ctx, internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	entry, _ := b.stateStore.Get(res.WorkspaceID)

	if err := b.Destroy(ctx, res.Workspace); err == nil {
		t.Fatal("Destroy succeeded, want failure")
	}

	if _, err := os.Stat(entry.WorkspaceHostDir); err != nil {
		t.Fatalf("host directory removed even though the runtime survived: %v", err)
	}
	if _, ok := b.stateStore.Get(res.WorkspaceID); !ok {
		t.Fatal("state entry dropped even though the runtime survived")
	}
}

// TestDestroyLeftoverRemovesWorkspaceHostDir covers the cross-restart path: the
// entry is the only record of the directory, and there is no in-memory handle.
func TestDestroyLeftoverRemovesWorkspaceHostDir(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)
	ctx := context.Background()

	hostDir := filepath.Join(base, "ac-0123456789ab")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatalf("create host dir: %v", err)
	}
	if err := b.stateStore.Add(state.Entry{
		WorkspaceID:      "ws-leftover",
		ContainerID:      "wsd-ac-0123456789ab",
		ContainerName:    "wsd-ac-0123456789ab",
		SessionID:        "previous-session",
		CreatedAt:        time.Now(),
		LastAccessedAt:   time.Now(),
		WorkDir:          "/workspace/repo",
		WorkspaceHostDir: hostDir,
	}); err != nil {
		t.Fatalf("add state entry: %v", err)
	}

	if err := b.DestroyLeftover(ctx, "ws-leftover"); err != nil {
		t.Fatalf("DestroyLeftover: %v", err)
	}

	if _, err := os.Stat(hostDir); !os.IsNotExist(err) {
		t.Fatalf("host directory %q survived DestroyLeftover (stat err %v)", hostDir, err)
	}
	if _, ok := b.stateStore.Get("ws-leftover"); ok {
		t.Fatal("state entry survived DestroyLeftover")
	}
}

// TestDestroyLeftoverRefusesUnsafeHostDir makes sure a poisoned or corrupted
// state entry cannot point the removal outside the configured base path.
func TestDestroyLeftoverRefusesUnsafeHostDir(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)
	ctx := context.Background()

	victim := filepath.Join(filepath.Dir(base), "not-ours")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatalf("create victim dir: %v", err)
	}
	if err := b.stateStore.Add(state.Entry{
		WorkspaceID:      "ws-poisoned",
		ContainerID:      "wsd-ac-0123456789ab",
		SessionID:        "previous-session",
		CreatedAt:        time.Now(),
		WorkspaceHostDir: victim,
	}); err != nil {
		t.Fatalf("add state entry: %v", err)
	}

	if err := b.DestroyLeftover(ctx, "ws-poisoned"); err != nil {
		t.Fatalf("DestroyLeftover: %v", err)
	}

	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("removal followed a host directory outside the base path: %v", err)
	}
}

func TestCleanupOrphanHostDirs(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)

	live := filepath.Join(base, "ac-aaaaaaaaaaaa")
	orphan := filepath.Join(base, "ac-bbbbbbbbbbbb")
	unrelated := filepath.Join(base, "not-a-workspace")
	for _, dir := range []string{live, orphan, unrelated} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	// A symlink named like an instance directory must be skipped, not followed.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("create outside dir: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "ac-cccccccccccc")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := b.stateStore.Add(state.Entry{
		WorkspaceID:      "ws-live",
		ContainerID:      "wsd-ac-aaaaaaaaaaaa",
		SessionID:        b.sessionID,
		CreatedAt:        time.Now(),
		WorkspaceHostDir: live,
	}); err != nil {
		t.Fatalf("add state entry: %v", err)
	}

	removed, err := b.cleanupOrphanHostDirs()
	if err != nil {
		t.Fatalf("cleanupOrphanHostDirs: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d directories, want 1", removed)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan directory survived the sweep (stat err %v)", err)
	}
	for _, dir := range []string{live, unrelated} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%s was removed but should have been kept: %v", dir, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target was removed: %v", err)
	}
}

// TestCleanupOrphanHostDirsRefusesWithoutRecordedDirs covers the upgrade case: a
// tracked entry written before the host directory was recorded makes the
// keep-set unknowable, so the sweep must not run at all rather than delete a
// live workspace's working copy.
func TestCleanupOrphanHostDirsRefusesWithoutRecordedDirs(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)

	live := filepath.Join(base, "ac-aaaaaaaaaaaa")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatalf("create live dir: %v", err)
	}
	if err := b.stateStore.Add(state.Entry{
		WorkspaceID: "ws-legacy",
		ContainerID: "wsd-ac-aaaaaaaaaaaa",
		SessionID:   b.sessionID,
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("add state entry: %v", err)
	}

	removed, err := b.cleanupOrphanHostDirs()
	if err != nil {
		t.Fatalf("cleanupOrphanHostDirs: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed %d directories, want 0", removed)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live workspace directory removed: %v", err)
	}
}

// TestCleanupOrphanResourcesIncludesHostDirs checks that the operator-facing
// entry point sweeps host directories even for a provisioner that does not
// implement runtime.OrphanCleaner.
func TestCleanupOrphanResourcesIncludesHostDirs(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)

	orphan := filepath.Join(base, "ac-bbbbbbbbbbbb")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatalf("create orphan dir: %v", err)
	}

	removed, err := b.CleanupOrphanResources(context.Background())
	if err != nil {
		t.Fatalf("CleanupOrphanResources: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d, want 1", removed)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan directory survived (stat err %v)", err)
	}
}

// TestRemoveWorkspaceHostDirIgnoresFiles checks the Lstat guard: a plain file
// where the directory should be is reported, not removed.
func TestRemoveWorkspaceHostDirIgnoresFiles(t *testing.T) {
	b, base := newHostDirTestBackend(t, nil)

	file := filepath.Join(base, "ac-0123456789ab")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("create base: %v", err)
	}
	if err := os.WriteFile(file, []byte("not a workspace"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	b.removeWorkspaceHostDir(file, "ws-file")

	if _, err := os.Stat(file); err != nil {
		t.Fatalf("file removed where only a directory should be: %v", err)
	}
}

// TestDestroyWithoutHostDir covers runtimes that keep the workspace entirely
// inside themselves (a VM disk, a process runtime) and never create the
// per-instance host directory core computes for them: the destroy must still
// work, and must not try to re-own or remove anything.
func TestDestroyWithoutHostDir(t *testing.T) {
	root := t.TempDir()
	b, base := newHostDirTestBackend(t, &noHostDirProvisioner{provisionStub: provisionStub{root: root}})
	ctx := context.Background()

	res, err := b.Provision(ctx, internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("base path created by a runtime that ignores it (stat err %v)", err)
	}
	if err := b.Destroy(ctx, res.Workspace); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, ok := b.stateStore.Get(res.WorkspaceID); ok {
		t.Fatal("state entry survived destroy")
	}
}

// noHostDirProvisioner models a provisioner that ignores the base path.
type noHostDirProvisioner struct {
	provisionStub
}

func (p *noHostDirProvisioner) Provision(ctx context.Context, spec runtime.ProvisionSpec) (*runtime.RuntimeHandle, error) {
	spec.WorkspaceBasePath = ""
	return p.provisionStub.Provision(ctx, spec)
}

// TestFileOwnerParsesListing pins the ls -lnd parsing the ownership restore
// depends on.
func TestFileOwnerParsesListing(t *testing.T) {
	handle := &runtime.RuntimeHandle{
		WorkDir: "/workspace/repo",
		Transport: &scriptedTransport{outputs: map[string]string{
			"ls -lnd /workspace/repo": "drwxr-xr-x  12 1001  1002  512 Oct 17 09:00 /workspace/repo\n",
		}},
	}
	if got := fileOwner(context.Background(), handle, "/workspace/repo"); got != "1001:1002" {
		t.Fatalf("fileOwner = %q, want 1001:1002", got)
	}
}

// scriptedTransport answers Exec with canned stdout keyed by the joined argv,
// so helpers that parse command output can be tested without a runtime.
type scriptedTransport struct {
	outputs map[string]string
}

func (s *scriptedTransport) Exec(_ context.Context, cmd []string, _ string, _ []string) (*internal.ExecResult, error) {
	return &internal.ExecResult{Stdout: s.outputs[strings.Join(cmd, " ")]}, nil
}

func (s *scriptedTransport) SetNetwork(context.Context, bool) error { return nil }
func (s *scriptedTransport) CopyDirIn(context.Context, string, string) error {
	return nil
}
func (s *scriptedTransport) ReadFile(context.Context, string) ([]byte, error) { return nil, nil }
func (s *scriptedTransport) WriteFile(context.Context, string, []byte, int64) error {
	return nil
}
