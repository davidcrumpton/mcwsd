package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/gitpush"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// provisionStub is a runtime.Provisioner that hands back a localTransport
// rooted at a temp directory, so the provisioning pipeline can be exercised
// end to end without a container runtime.
type provisionStub struct {
	root      string
	isolation runtime.IsolationType
	// delay is slept inside Provision, so a test can make the pipeline
	// outlive its deadline deterministically.
	delay time.Duration
}

func (p *provisionStub) Name() string               { return "provision-stub" }
func (p *provisionStub) Init(context.Context) error { return nil }

func (p *provisionStub) Provision(_ context.Context, spec runtime.ProvisionSpec) (*runtime.RuntimeHandle, error) {
	if p.delay > 0 {
		time.Sleep(p.delay)
	}
	// Mimic every runtime plugin: when a base path is configured, one host
	// directory per instance, named after the instance ID and mounted into the
	// runtime as the workspace's repo.
	if spec.WorkspaceBasePath != "" {
		hostDir := filepath.Join(spec.WorkspaceBasePath, spec.InstanceID)
		if err := os.MkdirAll(hostDir, 0o755); err != nil {
			return nil, err
		}
	}
	workDir := filepath.Join(p.root, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	isolation := p.isolation
	if isolation == "" {
		isolation = runtime.IsolationContainer
	}
	return &runtime.RuntimeHandle{
		OS:        runtime.OSLinux,
		Isolation: isolation,
		WorkDir:   workDir,
		NativeID:  "stub-" + spec.WorkspaceID,
		Transport: &localTransport{root: p.root},
	}, nil
}

func (p *provisionStub) Destroy(context.Context, *runtime.RuntimeHandle) error { return nil }
func (p *provisionStub) DestroyByID(context.Context, string) error             { return nil }

func newProvisionTestBackend(t *testing.T) *Backend {
	t.Helper()
	root := t.TempDir()

	store, err := state.NewStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("state store: %v", err)
	}
	return &Backend{
		provisioner:   &provisionStub{root: root},
		workspaces:    make(map[string]*workspaceState),
		processes:     make(map[string]*managedProcess),
		provisionJobs: make(map[string]*provisionJob),
		provisionRuns: make(map[string]*provisionRun),
		stateStore:    store,
		// Forge auth set so a blank workspace is admitted regardless of URL.
		gitPushConfig: gitpush.Config{AuthMode: "token"},
		sessionID:     "test-session",
	}
}

func TestProvisionSyncReturnsWorkspace(t *testing.T) {
	b := newProvisionTestBackend(t)

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if res.JobID != "" {
		t.Fatalf("synchronous provision should not return a job id: %+v", res)
	}
	if res.Workspace == nil || res.Workspace.ID == "" {
		t.Fatalf("synchronous provision should return a workspace: %+v", res)
	}
	if _, err := b.ListFiles(context.Background(), res.Workspace, "."); err != nil {
		t.Fatalf("provisioned workspace not usable: %v", err)
	}
}

func TestProvisionAsyncPollsToWorkspace(t *testing.T) {
	b := newProvisionTestBackend(t)
	ctx := context.Background()

	res, err := b.Provision(ctx, internal.ProvisionRequest{Async: true})
	if err != nil {
		t.Fatalf("Provision(async): %v", err)
	}
	if res.JobID == "" {
		t.Fatalf("async provision should return a job id: %+v", res)
	}
	if res.WorkspaceID == "" {
		t.Fatal("async provision should reserve a workspace id")
	}

	ws := &internal.Workspace{ID: res.WorkspaceID}
	var status *internal.ProcessStatusResult
	for i := 0; i < 250; i++ {
		status, err = b.GetProcessStatus(ctx, ws, res.JobID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if isTerminalProcessStatus(status.Status) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if status == nil || status.Status != internal.ProcessSucceeded {
		t.Fatalf("provision job did not succeed: %+v", status)
	}
	if status.Workspace == nil {
		t.Fatal("terminal provision status should carry the finished workspace")
	}
	if status.Workspace.ID != res.WorkspaceID {
		t.Fatalf("workspace id = %q, want %q", status.Workspace.ID, res.WorkspaceID)
	}
	if _, err := b.ListFiles(ctx, status.Workspace, "."); err != nil {
		t.Fatalf("provisioned workspace not usable: %v", err)
	}
}

// TestProvisionJobPersisted verifies a provision job is written to the
// host-side store with the provision kind so it can be told apart from shell
// jobs (and correctly interrupted on restart).
func TestProvisionJobPersisted(t *testing.T) {
	b := newProvisionTestBackend(t)
	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs store: %v", err)
	}
	b.jobStore = store

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{Async: true})
	if err != nil {
		t.Fatalf("Provision(async): %v", err)
	}

	// Wait for the job to finish so its goroutine stops touching the temp dir.
	ws := &internal.Workspace{ID: res.WorkspaceID}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := b.GetProcessStatus(context.Background(), ws, res.JobID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if isTerminalProcessStatus(status.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("provision job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}

	e, ok := store.Get(res.JobID)
	if !ok {
		t.Fatalf("provision job %s not persisted", res.JobID)
	}
	if e.Kind != jobs.KindProvision {
		t.Fatalf("job kind = %q, want %q", e.Kind, jobs.KindProvision)
	}
	if e.WorkspaceID != res.WorkspaceID {
		t.Fatalf("job workspace = %q, want %q", e.WorkspaceID, res.WorkspaceID)
	}
}

// A provision job's terminal status must not be published to observers until its
// record has been persisted.
//
// Both orders look the same from outside, which is why this needs pinning. A poll
// that sees a terminal status returns at once, so publishing first leaves a
// window where the job API says "cancelled" while jobs.json still says "running"
// — and where the record's tail file is created afterwards, inside a job-logs/
// directory the caller has already started removing. That window is what failed
// TestDestroyReportsConflictWhenProvisionWillNotStop on OpenBSD.
//
// Tested in three steps rather than end to end because the window is
// microseconds wide on a fast machine: repetition cannot be relied on to open it,
// but the ordering itself is deterministic and is what actually has to hold.
func TestProvisionJobTerminalStatusIsPersistedBeforePublished(t *testing.T) {
	b := newProvisionTestBackend(t)
	store, err := jobs.NewStore(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatalf("jobs store: %v", err)
	}
	b.jobStore = store

	job := &provisionJob{
		id:          "prov-order",
		workspaceID: "ws-order",
		status:      internal.ProcessRunning,
		startedAt:   time.Now(),
		maxLogBytes: 1024,
	}

	// Step 1: finish decides the terminal state but must not publish it.
	job.finish(nil, errors.New("pipeline exploded"), internal.ProcessFailed)
	if got := b.provisionJobStatus(job, ""); isTerminalProcessStatus(got.Status) {
		t.Fatalf("status %q published before the record was persisted", got.Status)
	}

	// Step 2: the record being written already carries the terminal state, so a
	// restart in this window does not recover the job as still running.
	b.saveProvisionEntry(job)
	e, ok := store.Get(job.id)
	if !ok {
		t.Fatalf("job %s was not persisted", job.id)
	}
	if e.Status != internal.ProcessFailed {
		t.Fatalf("persisted status = %q, want %q", e.Status, internal.ProcessFailed)
	}
	if e.ExitCode != 1 {
		t.Fatalf("persisted exit code = %d, want 1", e.ExitCode)
	}

	// Step 3: only now does an observer see it finished, with the matching code.
	job.publishTerminalStatus()
	got := b.provisionJobStatus(job, "")
	if got.Status != internal.ProcessFailed {
		t.Fatalf("status after publish = %q, want %q", got.Status, internal.ProcessFailed)
	}
	if got.ExitCode != 1 {
		t.Fatalf("exit code after publish = %d, want 1", got.ExitCode)
	}

	// finishProvisionJob is the only path the daemon takes, so it must be the
	// three steps above in that order — this is what stops them drifting apart.
	direct := &provisionJob{
		id:          "prov-direct",
		workspaceID: "ws-direct",
		status:      internal.ProcessRunning,
		startedAt:   time.Now(),
		maxLogBytes: 1024,
	}
	b.finishProvisionJob(direct, nil, errors.New("boom"), internal.ProcessFailed)
	if got := b.provisionJobStatus(direct, ""); got.Status != internal.ProcessFailed {
		t.Fatalf("status after finishProvisionJob = %q, want %q", got.Status, internal.ProcessFailed)
	}
	if e, ok := store.Get(direct.id); !ok || e.Status != internal.ProcessFailed {
		t.Fatalf("finishProvisionJob did not persist the terminal record: %+v (found=%v)", e, ok)
	}
}

func TestProvisionBlanksBaseImageForNonContainerRuntime(t *testing.T) {
	root := t.TempDir()

	store, err := state.NewStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("state store: %v", err)
	}
	b := &Backend{
		provisioner:   &provisionStub{root: root, isolation: runtime.IsolationJail},
		workspaces:    make(map[string]*workspaceState),
		processes:     make(map[string]*managedProcess),
		provisionJobs: make(map[string]*provisionJob),
		provisionRuns: make(map[string]*provisionRun),
		stateStore:    store,
		gitPushConfig: gitpush.Config{AuthMode: "token"},
		sessionID:     "test-session",
	}

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if res.Workspace == nil {
		t.Fatal("provision should return a workspace")
	}
	if res.Workspace.Profile == nil {
		t.Fatal("workspace should carry a profile")
	}
	if res.Workspace.Profile.BaseImage != "" {
		t.Fatalf("BaseImage = %q, want empty for a non-container runtime", res.Workspace.Profile.BaseImage)
	}
}

func TestMaxWorkspacesLimit(t *testing.T) {
	b := newProvisionTestBackend(t)
	b.WithMaxWorkspaces(1)

	first, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("first Provision: %v", err)
	}
	if first.Workspace == nil {
		t.Fatal("first provision should return a workspace")
	}

	if _, err := b.Provision(context.Background(), internal.ProvisionRequest{}); err == nil {
		t.Fatal("second Provision under limit of 1 = nil, want error")
	}

	if err := b.Destroy(context.Background(), first.Workspace); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	second, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision after destroy: %v", err)
	}
	if second.Workspace == nil {
		t.Fatal("provision after destroy should return a workspace")
	}
}

// TestProvisionDeadlineReportsTimedOut verifies a pipeline that outlives its
// deadline is reported as timed_out (exit code 124), not as a success. The
// steps after the runtime is up tolerate ordinary failures, so the job must
// check the context itself rather than trusting a nil error.
func TestProvisionDeadlineReportsTimedOut(t *testing.T) {
	b := newProvisionTestBackend(t)
	b.provisioner.(*provisionStub).delay = 400 * time.Millisecond

	job, err := b.startProvisionJob(context.Background(), internal.WorkspaceSpec{}, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("startProvisionJob: %v", err)
	}

	ws := &internal.Workspace{ID: job.workspaceID}
	var status *internal.ProcessStatusResult
	deadline := time.Now().Add(15 * time.Second)
	for {
		status, err = b.GetProcessStatus(context.Background(), ws, job.id, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if isTerminalProcessStatus(status.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("provision job did not finish: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if status.Status != internal.ProcessTimedOut {
		t.Fatalf("status = %q, want timed out", status.Status)
	}
	if status.ExitCode != exitCodeTimedOut {
		t.Fatalf("exit code = %d, want %d", status.ExitCode, exitCodeTimedOut)
	}
	if status.Workspace != nil {
		t.Fatalf("timed-out provision must not report a workspace: %+v", status.Workspace)
	}

	// The half-built workspace must not be registered as usable.
	b.mu.RLock()
	_, registered := b.workspaces[job.workspaceID]
	b.mu.RUnlock()
	if registered {
		t.Fatal("timed-out provision registered a workspace")
	}
}
