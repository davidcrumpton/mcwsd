package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/gitpush"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// bootingProvisionStub provisions a runtime whose repository copy blocks until
// the pipeline's context is cancelled. That is where a destroy always finds a
// provision that has already created its runtime: the pipeline is past the
// point of no return (the runtime exists) but has not registered the workspace
// yet, which is exactly the window the destroy-during-provision bug lived in.
type bootingProvisionStub struct {
	root string
	// ignoreCancel makes the copy step outlive cancellation, standing in for a
	// plugin that does not observe the interrupt. release unblocks it.
	ignoreCancel bool
	release      chan struct{}
	// copying is closed when the copy step is entered, so a test can destroy at
	// a known moment instead of guessing with sleeps.
	copying chan struct{}
	copyOne sync.Once

	mu        sync.Mutex
	destroyed []string
}

func (p *bootingProvisionStub) Name() string               { return "booting-provision-stub" }
func (p *bootingProvisionStub) Init(context.Context) error { return nil }

func (p *bootingProvisionStub) Provision(_ context.Context, spec runtime.ProvisionSpec) (*runtime.RuntimeHandle, error) {
	workDir := filepath.Join(p.root, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	nativeID := "stub-" + spec.WorkspaceID
	return &runtime.RuntimeHandle{
		OS:        runtime.OSLinux,
		Isolation: runtime.IsolationContainer,
		WorkDir:   workDir,
		NativeID:  nativeID,
		Transport: &bootingTransport{stub: p},
	}, nil
}

func (p *bootingProvisionStub) Destroy(_ context.Context, handle *runtime.RuntimeHandle) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.destroyed = append(p.destroyed, handle.NativeID)
	return nil
}

func (p *bootingProvisionStub) DestroyByID(context.Context, string) error { return nil }

func (p *bootingProvisionStub) destroyedIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.destroyed...)
}

// bootingTransport blocks in CopyDirIn until the pipeline is cancelled (or, for
// the ignoreCancel variant, until the test releases it).
type bootingTransport struct{ stub *bootingProvisionStub }

func (t *bootingTransport) Exec(context.Context, []string, string, []string) (*internal.ExecResult, error) {
	return &internal.ExecResult{}, nil
}

func (t *bootingTransport) SetNetwork(context.Context, bool) error { return nil }

func (t *bootingTransport) CopyDirIn(ctx context.Context, _, _ string) error {
	if t.stub.copying != nil {
		t.stub.copyOne.Do(func() { close(t.stub.copying) })
	}
	if t.stub.ignoreCancel {
		<-t.stub.release
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (t *bootingTransport) ReadFile(context.Context, string) ([]byte, error) { return nil, nil }
func (t *bootingTransport) WriteFile(context.Context, string, []byte, int64) error {
	return nil
}

func newBootingBackend(t *testing.T, stub *bootingProvisionStub, grace time.Duration) *Backend {
	t.Helper()
	root := t.TempDir()

	store, err := state.NewStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("state store: %v", err)
	}
	// Retention is on so the provision job's final status survives the destroy
	// and can still be read back through the job API — that is the record a
	// client polls, and the one the 409 tells it to poll.
	jobStore, err := jobs.NewStore(filepath.Join(root, "jobs.json"))
	if err != nil {
		t.Fatalf("jobs store: %v", err)
	}
	return &Backend{
		provisioner:           stub,
		workspaces:            make(map[string]*workspaceState),
		processes:             make(map[string]*managedProcess),
		provisionJobs:         make(map[string]*provisionJob),
		provisionRuns:         make(map[string]*provisionRun),
		stateStore:            store,
		jobStore:              jobStore,
		jobLimits:             jobs.Limits{Retention: time.Hour},
		gitPushConfig:         gitpush.Config{AuthMode: "token"},
		sessionID:             "test-session",
		destroyProvisionGrace: grace,
	}
}

// waitForJob returns once the provision job reaches a terminal state.
func waitForJob(t *testing.T, b *Backend, workspaceID, jobID string) *internal.ProcessStatusResult {
	t.Helper()
	ws := &internal.Workspace{ID: workspaceID}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, err := b.GetProcessStatus(context.Background(), ws, jobID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if isTerminalProcessStatus(status.Status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatal("provision job did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDestroyStopsInFlightProvision is the contract the destroy-during-provision
// fix establishes: DELETE during a provision does not return success until the
// runtime that provision created has been torn down.
func TestDestroyStopsInFlightProvision(t *testing.T) {
	stub := &bootingProvisionStub{copying: make(chan struct{})}
	b := newBootingBackend(t, stub, 5*time.Second)

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{Async: true})
	if err != nil {
		t.Fatalf("Provision(async): %v", err)
	}

	// Wait until the pipeline has created the runtime and is copying into it,
	// so the destroy really lands mid-provision.
	select {
	case <-stub.copying:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline never reached the repository copy step")
	}

	if err := b.Destroy(context.Background(), &internal.Workspace{ID: res.WorkspaceID}); err != nil {
		t.Fatalf("Destroy during provision: %v", err)
	}

	// The runtime must be gone by the time Destroy returned.
	destroyed := stub.destroyedIDs()
	if len(destroyed) != 1 {
		t.Fatalf("runtime destroys = %v, want exactly one", destroyed)
	}
	if want := "stub-" + res.WorkspaceID; destroyed[0] != want {
		t.Fatalf("destroyed runtime = %q, want %q", destroyed[0], want)
	}

	// And the workspace must not be addressable afterwards.
	b.mu.RLock()
	_, live := b.workspaces[res.WorkspaceID]
	b.mu.RUnlock()
	if live {
		t.Fatal("workspace still registered after destroy")
	}
	if _, tracked := b.stateStore.Get(res.WorkspaceID); tracked {
		t.Fatal("state entry survived the destroy")
	}

	// The job is cancelled, not failed: the daemon stopped it on request, and a
	// client must be able to tell that apart from a broken pipeline.
	status := waitForJob(t, b, res.WorkspaceID, res.JobID)
	if status.Status != internal.ProcessCancelled {
		t.Fatalf("job status = %q, want %q", status.Status, internal.ProcessCancelled)
	}
	if status.ExitCode != exitCodeCancelled {
		t.Fatalf("job exit code = %d, want %d", status.ExitCode, exitCodeCancelled)
	}
}

// TestDestroyReportsConflictWhenProvisionWillNotStop covers the bounded half of
// the contract: a pipeline that ignores the cancellation must not hold the
// DELETE open, and must not be reported as destroyed either.
func TestDestroyReportsConflictWhenProvisionWillNotStop(t *testing.T) {
	stub := &bootingProvisionStub{
		copying:      make(chan struct{}),
		ignoreCancel: true,
		release:      make(chan struct{}),
	}
	b := newBootingBackend(t, stub, 100*time.Millisecond)

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{Async: true})
	if err != nil {
		t.Fatalf("Provision(async): %v", err)
	}
	select {
	case <-stub.copying:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline never reached the repository copy step")
	}

	// Let the pipeline finish so its goroutine stops touching the temp dirs
	// before the test returns. It still has to roll back on its own: the
	// context is cancelled, so the pipeline's final check tears the runtime down.
	release := func() {
		select {
		case <-stub.release:
		default:
			close(stub.release)
		}
	}
	defer release()

	err = b.Destroy(context.Background(), &internal.Workspace{ID: res.WorkspaceID})
	var stopErr *internal.ProvisionStopTimeoutError
	if !errors.As(err, &stopErr) {
		t.Fatalf("Destroy error = %v, want *internal.ProvisionStopTimeoutError", err)
	}
	if stopErr.JobID != res.JobID {
		t.Fatalf("conflict names job %q, want %q", stopErr.JobID, res.JobID)
	}
	if stopErr.WorkspaceID != res.WorkspaceID {
		t.Fatalf("conflict names workspace %q, want %q", stopErr.WorkspaceID, res.WorkspaceID)
	}

	// Nothing was torn down behind the caller's back while the wait expired.
	if destroyed := stub.destroyedIDs(); len(destroyed) != 0 {
		t.Fatalf("runtime destroyed before the pipeline stopped: %v", destroyed)
	}

	// The job is still pollable, which is what the conflict tells the caller to
	// do — and it is still running, so the client can keep waiting on it.
	status, err := b.GetProcessStatus(context.Background(), &internal.Workspace{ID: res.WorkspaceID}, res.JobID, "")
	if err != nil {
		t.Fatalf("GetProcessStatus: %v", err)
	}
	if isTerminalProcessStatus(status.Status) {
		t.Fatalf("job finished (%q) even though the pipeline ignored cancellation", status.Status)
	}

	// Once released, the pipeline does finish — and rolls back its runtime,
	// because it observes the cancellation it was sent.
	release()
	final := waitForJob(t, b, res.WorkspaceID, res.JobID)
	if final.Status != internal.ProcessCancelled {
		t.Fatalf("job status = %q, want %q", final.Status, internal.ProcessCancelled)
	}
	if destroyed := stub.destroyedIDs(); len(destroyed) != 1 {
		t.Fatalf("runtime destroys after release = %v, want exactly one", destroyed)
	}

	// The record must already be on disk by the time a poll reports the job
	// finished. Publishing the terminal status first would leave the tail write
	// to land after this point — after the caller has begun cleaning up, which
	// is exactly what raced t.TempDir()'s RemoveAll on OpenBSD and produced
	// "unlinkat .../job-logs: directory not empty".
	if e, ok := b.jobStore.Get(res.JobID); !ok || e.Status != final.Status {
		t.Fatalf("persisted record = %+v (found=%v), want status %q: "+
			"the terminal status was published before the record was written",
			e, ok, final.Status)
	}
}

// TestDestroyStopsBlockingProvision covers the same contract for a blocking
// Provision call. It has no job record at all, so before the run registry it
// was invisible to Destroy: the pipeline kept booting a VM for a workspace the
// caller had already been told was destroyed.
func TestDestroyStopsBlockingProvision(t *testing.T) {
	stub := &bootingProvisionStub{copying: make(chan struct{})}
	b := newBootingBackend(t, stub, 5*time.Second)

	// The blocking call needs a workspace ID before it starts, so read it from
	// the registry once the pipeline is up rather than guessing.
	provisioned := make(chan error, 1)
	go func() {
		_, err := b.Provision(context.Background(), internal.ProvisionRequest{})
		provisioned <- err
	}()

	select {
	case <-stub.copying:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline never reached the repository copy step")
	}

	b.provMu.Lock()
	var wsID string
	for id := range b.provisionRuns {
		wsID = id
	}
	b.provMu.Unlock()
	if wsID == "" {
		t.Fatal("blocking provision did not register a run")
	}

	if err := b.Destroy(context.Background(), &internal.Workspace{ID: wsID}); err != nil {
		t.Fatalf("Destroy during blocking provision: %v", err)
	}

	// The blocking call must observe the cancellation, and the runtime it had
	// already created must be gone.
	select {
	case err := <-provisioned:
		if err == nil {
			t.Fatal("blocking provision succeeded even though it was destroyed mid-flight")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocking provision did not return after the destroy")
	}
	if destroyed := stub.destroyedIDs(); len(destroyed) != 1 {
		t.Fatalf("runtime destroys = %v, want exactly one", destroyed)
	}
	if _, tracked := b.stateStore.Get(wsID); tracked {
		t.Fatal("state entry survived the destroy")
	}
	b.mu.RLock()
	_, live := b.workspaces[wsID]
	b.mu.RUnlock()
	if live {
		t.Fatal("workspace registered despite being destroyed mid-provision")
	}
}

// TestDestroyWithNoProvisionInFlightIsUnaffected guards the common case: the
// cancel-and-wait step must not interfere with an ordinary destroy.
func TestDestroyWithNoProvisionInFlightIsUnaffected(t *testing.T) {
	b := newProvisionTestBackend(t)

	res, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := b.Destroy(context.Background(), res.Workspace); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.workspaces) != 0 {
		t.Fatalf("workspaces left after destroy: %d", len(b.workspaces))
	}
}

// TestDestroyProvisionGraceOutlastsRollback pins the sizing rule for the
// destroy grace period. Cancelling a pipeline does not stop it instantly: the
// interrupt has to reach the plugin and the plugin has to unwind, which
// rollbackProvision budgets provisionRollbackBudget for. A grace shorter than
// that budget would answer 409 during an ordinary, healthy rollback, so the
// default must leave room beyond it. The original value (30s) violated this.
func TestDestroyProvisionGraceOutlastsRollback(t *testing.T) {
	if defaultDestroyProvisionGrace <= provisionRollbackBudget {
		t.Fatalf("default destroy grace %v does not exceed the rollback budget %v: "+
			"an ordinary rollback would be reported as a stop timeout",
			defaultDestroyProvisionGrace, provisionRollbackBudget)
	}
	// The plugins set the real unwind cost: openbsd-vmd polls for up to 30s in
	// destroy, so the default has to cover that too, not just the core budget.
	if defaultDestroyProvisionGrace <= 30*time.Second {
		t.Fatalf("default destroy grace %v does not exceed openbsd-vmd's 30s vm-stop timeout",
			defaultDestroyProvisionGrace)
	}
}

// TestDestroyProvisionGraceIsConfigurable checks that the operator override is
// honoured and that a zero value falls back to the default rather than
// disabling the bound.
func TestDestroyProvisionGraceIsConfigurable(t *testing.T) {
	b := &Backend{}
	if got := b.provisionCancelGrace(); got != defaultDestroyProvisionGrace {
		t.Fatalf("unset grace = %v, want default %v", got, defaultDestroyProvisionGrace)
	}
	b.WithDestroyProvisionGrace(4 * time.Minute)
	if got := b.provisionCancelGrace(); got != 4*time.Minute {
		t.Fatalf("configured grace = %v, want 4m", got)
	}
	// A negative value must not produce a negative (instantly expiring) wait.
	b.WithDestroyProvisionGrace(-time.Second)
	if got := b.provisionCancelGrace(); got != defaultDestroyProvisionGrace {
		t.Fatalf("negative grace = %v, want fallback to default %v", got, defaultDestroyProvisionGrace)
	}
}
