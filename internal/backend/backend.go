package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/capacity"
	"github.com/davidcrumpton/mcwsd/internal/detect"
	"github.com/davidcrumpton/mcwsd/internal/gitpush"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/secrets"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// logger keeps backend lifecycle messages behind --debug while preserving
// warnings in normal logs.
var logger = &backendLogger{}

type backendLogger struct{}

func (l *backendLogger) Info(msg string, keysAndValues ...interface{}) {
	internal.Log.Debug(msg, keysAndValues...)
}

func (l *backendLogger) Warn(msg string, keysAndValues ...interface{}) {
	internal.Log.Warn(msg, keysAndValues...)
}

// Backend implements internal.WorkspaceBackend by orchestrating a
// runtime.Provisioner (Docker, Podman, FreeBSD jail, OpenBSD VMD, illumos
// zones, or Kubernetes) together with caching, environment detection, secrets, and git push logic
// that apply regardless of which runtime provisioned the workspace.
//
// Extension point: every runtime-specific API call has been moved into the
// respective Provisioner (container/jail/VM lifecycle) or ExecTransport (exec
// and file I/O) implementations. A future backend for a different runtime
// follows this same shape, swapping only the concrete provisioner.
type Backend struct {
	provisioner       runtime.Provisioner
	secretBroker      *secrets.Broker
	workspaces        map[string]*workspaceState
	workspaceBasePath string
	// gitPushConfig holds the daemon-startup-time git auth configuration
	// used by CommitAndPR. It is set once, in NewBackend, from validated
	// config assembled by main.go — never read from per-request input and
	// never exposed to the container.
	gitPushConfig gitpush.Config
	// sessionID identifies this daemon run. It's generated once at
	// startup (see main.go) and stamped on every state-file entry this
	// backend creates, so entries from a previous, not-cleanly-shut-down
	// run can be told apart from the current one's.
	sessionID string
	// commitEmail and commitName are the git identity recorded on commits
	// created by CommitAndPR. They are daemon-startup-time config, set from
	// main.go, and never read from per-request input.
	commitEmail string
	commitName  string
	// stateStore persists a record of every container created, keyed by
	// workspace ID, independent of the in-memory workspaces map above.
	// It's what survives a killed/aborted process and makes leftover
	// containers findable and destroyable after a restart.
	stateStore *state.Store
	// processes tracks long-running background processes launched via
	// StartProcess, keyed by process ID. The key is workspace-scoped
	// ("<wsID>/<pid>") so the same short PID can be reused across
	// different workspaces without collision.
	processes map[string]*managedProcess
	procMu    sync.Mutex
	mu        sync.RWMutex
	// jobStore persists a record of every background job, keyed by job ID,
	// independent of the in-memory processes map. It is what lets jobs be
	// reconciled after a daemon restart and retained after their workspace
	// is destroyed. nil disables all job persistence (used by tests and any
	// embedding that does not want it).
	jobStore *jobs.Store
	// jobLimits bounds concurrent jobs and caps runtime/log size. The zero
	// value has no effect except where main.go supplies defaults.
	jobLimits jobs.Limits
	// execWaitSeconds is the daemon-wide default for how long Exec blocks
	// before promoting a command to a background job (--exec-wait-seconds).
	// 0 means never promote: Exec blocks as it always has unless the request
	// sets wait_seconds or async.
	execWaitSeconds int
	// provisionJobs tracks background provisioning pipelines, keyed by job
	// ID. They are daemon-side orchestration and share the host-side jobs
	// store and the GetProcessStatus API with in-runtime shell jobs.
	provisionJobs map[string]*provisionJob
	// provisionRuns tracks the same pipelines by workspace ID, which is what a
	// destroy addresses, plus any blocking Provision call (which has no job
	// record at all). It is how Destroy reaches a runtime that is still being
	// provisioned. Guarded by provMu.
	provisionRuns map[string]*provisionRun
	provMu        sync.Mutex
	// inflightSync counts blocking Provision calls that are running right
	// now. Backgrounded provisions are counted by provisionJobs; a blocking
	// one has no job record, so without this counter it is invisible to the
	// --max-jobs-total and --capacity-max-workspaces gates. Guarded by provMu.
	inflightSync int
	// provisionWaitSeconds is the daemon-wide default for how long Provision
	// blocks before promoting the whole pipeline to a background job
	// (--provision-wait-seconds). 0 means never promote.
	provisionWaitSeconds int
	// provisionTimeout, when > 0, bounds every provisioning pipeline
	// (--provision-timeout). 0 leaves it bounded only by per-step timeouts
	// (e.g. a VM's boot timeout).
	provisionTimeout time.Duration
	// destroyProvisionGrace bounds how long Destroy waits for an in-flight
	// provisioning pipeline to stop before answering 409 instead of 204. 0 uses
	// defaultDestroyProvisionGrace; it is a field rather than a constant so
	// tests can exercise both sides of the wait without sleeping for seconds.
	destroyProvisionGrace time.Duration
	// capacityChecker, when non-nil, gates provisioning on host resource
	// usage. It is consulted at the top of Provision; a failed check
	// refuses the workspace before any clone or container work begins. It
	// is set once via WithCapacityCheck, from daemon-startup-time config.
	capacityChecker *capacity.Checker
	// maxWorkspaces, when > 0, refuses provisioning once the number of live
	// workspaces reaches this count. It is set once via WithMaxWorkspaces,
	// from daemon-startup-time config. 0 disables the limit.
	maxWorkspaces int
	// provisioningHints is daemon-level, administrator-authored guidance
	// about the provisioned environment (privilege escalation policy,
	// preinstalled tooling, ...) that is handed to the agent on every
	// workspace via EnvironmentProfile.Notes. It is the same for every
	// runtime, so it is not provisioner-specific. Empty means no hints.
	provisioningHints string
	// editLocks serialises concurrent SafeEdits of the same path. See
	// lockEditPath: the table is striped rather than keyed by path so it
	// cannot grow for the life of the daemon.
	editLocks [editLockStripes]sync.Mutex
}

type workspaceState struct {
	workspace *internal.Workspace
	// handle is the normalized runtime.RuntimeHandle returned by the
	// provisioner at Provision time. All exec/file operations for this
	// workspace go through handle.Transport rather than any Docker-specific
	// state kept here.
	handle  *runtime.RuntimeHandle
	secrets map[string]int // granted secrets for this workspace, by grant count
	// secretsMu guards secrets. Concurrent secret-bearing Exec calls must not
	// write the map at the same time; a concurrent map write is a fatal
	// runtime error.
	secretsMu sync.Mutex
	// netMu serializes connect/disconnect calls for this workspace so two
	// concurrent network-requesting callers can't race each other into
	// leaving the container attached when it should end up disconnected.
	netMu sync.Mutex
	// netRefs counts the outstanding callers (sync Execs, background jobs,
	// CommitAndPR) that require the workspace network. The network is
	// attached on 0->1 and detached on 1->0, so overlapping users cannot
	// disconnect it out from under each other.
	netRefs int
}

// acquireNetwork attaches the workspace network if no other caller already
// holds it, then records one reference. Pair every call with releaseNetwork.
func (s *workspaceState) acquireNetwork(ctx context.Context, transport runtime.ExecTransport, wsID string) error {
	s.netMu.Lock()
	defer s.netMu.Unlock()
	if s.netRefs == 0 {
		if err := transport.SetNetwork(ctx, true); err != nil {
			return err
		}
	}
	s.netRefs++
	return nil
}

// adoptNetworkReference records that a recovered job already holds a network
// reference from the previous daemon process. The network is left attached
// across the restart, so we must account for it without calling SetNetwork
// (which could fail with "endpoint already exists"); releaseNetwork will
// detach it when the recovered job finishes.
func (s *workspaceState) adoptNetworkReference() {
	s.netMu.Lock()
	s.netRefs++
	s.netMu.Unlock()
}

// releaseNetwork drops one reference and detaches the network when the last
// caller is done. Cleanup is detached from the caller's cancellation so a
// dropped request still returns the workspace to its network-off resting
// state.
func (s *workspaceState) releaseNetwork(ctx context.Context, transport runtime.ExecTransport, wsID string) {
	s.netMu.Lock()
	defer s.netMu.Unlock()
	if s.netRefs == 0 {
		return
	}
	s.netRefs--
	if s.netRefs == 0 {
		detachNetwork(ctx, transport, wsID)
	}
}

// networkedTransport keeps the workspace network attached for the duration of
// every transport operation, for a runtime whose transport reaches the
// workspace over the network (openbsd-vmd drives its VMs over ssh(1)).
//
// Such a runtime cannot be isolated and still be administered: detaching the
// network also detaches the daemon's own control channel, so the first ReadFile
// after a workspace went idle would fail. Core therefore treats "network off"
// as "no traffic except ours": every operation attaches, runs, and detaches
// again, so the workspace is unreachable between calls — the resting state that
// matters — while the daemon keeps its access. The reference count is shared
// with callers that hold the network open deliberately (an exec with
// AllowNetwork, a background job), so an operation here can never cut a
// connection another caller is still using.
type networkedTransport struct {
	inner runtime.ExecTransport
	ws    *workspaceState
	wsID  string
}

// wrapTransportForNetwork installs the wrapper when the runtime needs it and
// returns the transport to store on the handle. Bootstrap is deliberately not
// wrapped: it runs during provisioning, before the workspace state exists, and
// while the network is still attached.
func wrapTransportForNetwork(ws *workspaceState, wsID string) runtime.ExecTransport {
	if ws.handle == nil || !ws.handle.TransportNeedsNetwork {
		return ws.handle.Transport
	}
	return &networkedTransport{inner: ws.handle.Transport, ws: ws, wsID: wsID}
}

func (t *networkedTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	if err := t.ws.acquireNetwork(ctx, t.inner, t.wsID); err != nil {
		return nil, err
	}
	defer t.ws.releaseNetwork(ctx, t.inner, t.wsID)
	return t.inner.Exec(ctx, cmd, workDir, env)
}

func (t *networkedTransport) CopyDirIn(ctx context.Context, hostSrcDir string, destPath string) error {
	if err := t.ws.acquireNetwork(ctx, t.inner, t.wsID); err != nil {
		return err
	}
	defer t.ws.releaseNetwork(ctx, t.inner, t.wsID)
	return t.inner.CopyDirIn(ctx, hostSrcDir, destPath)
}

func (t *networkedTransport) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := t.ws.acquireNetwork(ctx, t.inner, t.wsID); err != nil {
		return nil, err
	}
	defer t.ws.releaseNetwork(ctx, t.inner, t.wsID)
	return t.inner.ReadFile(ctx, path)
}

func (t *networkedTransport) WriteFile(ctx context.Context, path string, content []byte, mode int64) error {
	if err := t.ws.acquireNetwork(ctx, t.inner, t.wsID); err != nil {
		return err
	}
	defer t.ws.releaseNetwork(ctx, t.inner, t.wsID)
	return t.inner.WriteFile(ctx, path, content, mode)
}

// SetNetwork passes through untouched: acquireNetwork and releaseNetwork call
// it, so acquiring a reference here would recurse.
func (t *networkedTransport) SetNetwork(ctx context.Context, enabled bool) error {
	return t.inner.SetNetwork(ctx, enabled)
}

// recordSecret remembers that a secret is currently granted to this workspace,
// so Destroy can revoke it if the workspace goes away while the exec is still
// running. Guarded because concurrent Execs can grant at the same time, and
// counted because they can grant the same ref: the record must survive until
// the last holder releases it, or Destroy's cleanup would miss a live grant.
func (s *workspaceState) recordSecret(ref string) {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.secrets == nil {
		s.secrets = make(map[string]int)
	}
	s.secrets[ref]++
}

// forgetSecret drops one grant of a secret this workspace has revoked.
func (s *workspaceState) forgetSecret(ref string) {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.secrets[ref] <= 1 {
		delete(s.secrets, ref)
		return
	}
	s.secrets[ref]--
}

// secretRefs returns a snapshot of the secrets currently recorded for the
// workspace.
func (s *workspaceState) secretRefs() []string {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	refs := make([]string, 0, len(s.secrets))
	for ref := range s.secrets {
		refs = append(refs, ref)
	}
	return refs
}

// NewBackend creates a new backend. gitCfg is the daemon-startup-time
// git auth configuration used for CommitAndPR — assembled and validated by
// main.go, not read from the environment here, so there's exactly one place
// that decides how the daemon authenticates to the remote. commitEmail and
// commitName are the git identity recorded on those commits; empty values
// fall back to the built-in defaults.
func NewBackend(provisioner runtime.Provisioner, gitCfg gitpush.Config, sessionID string, stateFilePath string, workspaceBasePath string, commitEmail string, commitName string) (*Backend, error) {
	secretBroker := secrets.NewBroker("")

	stateStore, err := state.NewStore(stateFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open state store: %w", err)
	}

	if commitEmail == "" {
		commitEmail = "mcwsd-agent@localhost"
	}
	if commitName == "" {
		commitName = "mcwsd-agent"
	}

	return &Backend{
		provisioner:       provisioner,
		secretBroker:      secretBroker,
		workspaces:        make(map[string]*workspaceState),
		workspaceBasePath: workspaceBasePath,
		gitPushConfig:     gitCfg,
		sessionID:         sessionID,
		commitEmail:       commitEmail,
		commitName:        commitName,
		stateStore:        stateStore,
		processes:         make(map[string]*managedProcess),
		provisionJobs:     make(map[string]*provisionJob),
		provisionRuns:     make(map[string]*provisionRun),
	}, nil
}

// WithCapacityCheck attaches a capacity checker that gates every future
// Provision call. It is a no-op when cfg has no thresholds configured.
// Returns the receiver so it can be chained after NewBackend.
func (b *Backend) WithCapacityCheck(cfg capacity.Config) *Backend {
	if cfg.Enabled() {
		b.capacityChecker = capacity.NewChecker(cfg)
	}
	return b
}

// WithMaxWorkspaces sets the maximum number of live workspaces the daemon
// will provision. 0 (the default) disables the limit; negative values are
// clamped to 0. Returns the receiver so it can be chained after NewBackend.
func (b *Backend) WithMaxWorkspaces(n int) *Backend {
	if n < 0 {
		n = 0
	}
	b.maxWorkspaces = n
	return b
}

// WithProvisioningHints attaches administrator-authored guidance that is
// appended to every workspace's EnvironmentProfile.Notes, so the agent learns
// environment-specific facts it could not detect on its own (how to escalate
// privileges, which tools are preinstalled, ...). hints is the raw text loaded
// from the provisioning-hints file; empty disables it. Returns the receiver so
// it can be chained after NewBackend.
func (b *Backend) WithProvisioningHints(hints string) *Backend {
	b.provisioningHints = strings.TrimSpace(hints)
	return b
}

// WithExecWait sets the daemon-wide default for Exec's wait-then-promote
// behavior. 0 (the default) disables auto-promotion, preserving the original
// blocking behavior unless a request opts in with wait_seconds or async.
// Returns the receiver so it can be chained after NewBackend.
func (b *Backend) WithExecWait(seconds int) *Backend {
	if seconds < 0 {
		seconds = 0
	}
	b.execWaitSeconds = seconds
	return b
}

// WithProvisionWait sets the daemon-wide default for Provision's
// wait-then-promote behavior (--provision-wait-seconds). 0 (the default)
// disables auto-promotion: Provision blocks unless the request opts in with
// wait_seconds or async. Returns the receiver so it can be chained.
func (b *Backend) WithProvisionWait(seconds int) *Backend {
	if seconds < 0 {
		seconds = 0
	}
	b.provisionWaitSeconds = seconds
	return b
}

// WithProvisionTimeout bounds every provisioning pipeline
// (--provision-timeout). 0 (the default) leaves provisioning bounded only by
// per-step timeouts. Returns the receiver so it can be chained.
func (b *Backend) WithProvisionTimeout(d time.Duration) *Backend {
	if d < 0 {
		d = 0
	}
	b.provisionTimeout = d
	return b
}

// WithDestroyProvisionGrace sets how long Destroy waits for an in-flight
// provisioning pipeline to stop before answering 409
// (--destroy-provision-grace). 0 (the default) uses
// defaultDestroyProvisionGrace. It should exceed the time the plugin needs to
// unwind, which is host-specific: proxmox bounds its stop and delete task waits
// by a 5-minute boot timeout, so a proxmox host needs a larger value than the
// default. Returns the receiver so it can be chained.
func (b *Backend) WithDestroyProvisionGrace(d time.Duration) *Backend {
	if d < 0 {
		d = 0
	}
	b.destroyProvisionGrace = d
	return b
}

// WithSecretEnvPrefix sets the daemon-environment prefix the secret broker
// resolves references under (--secret-env-prefix). A request for reference
// "FOO" resolves the variable <prefix>FOO; anything without the prefix is
// refused, so an agent can never request one of the daemon's own credentials
// by name. An empty prefix keeps the built-in default. Returns the receiver so
// it can be chained after NewBackend.
func (b *Backend) WithSecretEnvPrefix(prefix string) *Backend {
	b.secretBroker = secrets.NewBroker(prefix)
	return b
}

// WithJobs attaches a host-side jobs store and the daemon's job limits. It
// opens (or creates) the store at path and returns the receiver, so it can be
// chained after NewBackend. An empty path disables job persistence entirely.
func (b *Backend) WithJobs(path string, limits jobs.Limits) (*Backend, error) {
	if strings.TrimSpace(path) == "" {
		return b, nil
	}
	store, err := jobs.NewStore(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open jobs store: %w", err)
	}
	b.jobStore = store
	b.jobLimits = limits
	return b, nil
}

// CleanupOrphanResources removes resources no live workspace owns: first what
// the provisioner created and no longer tracks (e.g. a VM disk whose start
// crashed before a state entry was written), then the per-workspace host
// directories under --workspace-base-path that no tracked entry claims. Call it
// after DestroyLeftover has cleared the state entries of removed leftovers, so
// the keep-sets contain only genuinely live workspaces. The provisioner half is
// a no-op for provisioners that do not implement runtime.OrphanCleaner; the
// host-directory half runs for every provisioner, since core is what created
// those directories.
func (b *Backend) CleanupOrphanResources(ctx context.Context) (int, error) {
	removed := 0
	var firstErr error

	if cleaner, ok := b.provisioner.(runtime.OrphanCleaner); ok {
		keep := make(map[string]bool)
		for _, e := range b.stateStore.List() {
			keep[e.ContainerID] = true
		}
		n, err := cleaner.CleanupOrphans(ctx, keep)
		if err != nil {
			firstErr = err
		} else {
			removed += n
		}
	}

	n, err := b.cleanupOrphanHostDirs()
	if err != nil && firstErr == nil {
		firstErr = err
	}
	removed += n

	return removed, firstErr
}

// Leftovers returns state-file entries whose session_id doesn't match this
// backend's current session — i.e. containers created by a previous daemon
// run that were never destroyed. Call this right after NewBackend, before
// any new workspaces are provisioned, to report or clean up what an
// aborted previous run left behind.
func (b *Backend) Leftovers() []state.Entry {
	entries := b.stateStore.Orphans(b.sessionID)
	for i := range entries {
		entries[i].RepoURL = gitpush.RedactRepoURL(entries[i].RepoURL)
	}
	return entries
}

// WorkspaceStatus reports what the daemon can vouch for about workspaceID.
//
// The old behaviour — "known to the map or the state file, therefore alive" —
// could not tell a live workspace from one whose runtime stopped outside the
// daemon. This distinguishes the two and, for a live workspace, asks the
// provisioner whether the runtime is still running when it can answer. A
// probe failure leaves Running nil (unknown) rather than declaring the
// workspace dead: a transient docker-daemon hiccup must not look like a
// destroyed workspace.
func (b *Backend) WorkspaceStatus(ctx context.Context, workspaceID string) internal.WorkspaceStatus {
	b.mu.RLock()
	ws, live := b.workspaces[workspaceID]
	b.mu.RUnlock()

	if live {
		st := internal.WorkspaceStatus{Known: true, Live: true}
		if checker, ok := b.provisioner.(runtime.LivenessChecker); ok && ws != nil && ws.handle != nil {
			running, err := checker.IsRunning(ctx, ws.handle)
			if err != nil {
				logger.Info("workspace_liveness_unknown", "workspace_id", workspaceID, "reason", err.Error())
			} else {
				st.Running = &running
			}
		}
		return st
	}

	if b.stateStore != nil {
		if _, tracked := b.stateStore.Get(workspaceID); tracked {
			return internal.WorkspaceStatus{Known: true}
		}
	}
	return internal.WorkspaceStatus{}
}

// WorkspaceExists reports whether a workspace is known to this daemon, either
// as a live in-memory workspace or as a tracked leftover that has not been
// destroyed yet. It is used by the status endpoint so a nonexistent or already
// destroyed workspace is not reported as alive.
func (b *Backend) WorkspaceExists(workspaceID string) bool {
	b.mu.RLock()
	_, live := b.workspaces[workspaceID]
	b.mu.RUnlock()
	if live {
		return true
	}
	if b.stateStore != nil {
		_, tracked := b.stateStore.Get(workspaceID)
		return tracked
	}
	return false
}

// DestroyLeftover force-removes a container tracked in the state file by
// container ID and clears its entry, without requiring the workspace to be
// registered in this process's in-memory map. This is what makes cleanup
// possible across a daemon restart: normal Destroy only knows about
// workspaces provisioned by the currently running process, but a leftover
// from a previous, killed run was never in this process's memory at all.
func (b *Backend) DestroyLeftover(ctx context.Context, workspaceID string) error {
	entry, ok := b.stateStore.Get(workspaceID)
	if !ok {
		return fmt.Errorf("no tracked entry for workspace %s", workspaceID)
	}

	// The leftover's runtime is usually still running, so its host directory
	// can still be re-owned before it is torn down. Not every provisioner can
	// rebuild a handle from a native ID; when it cannot, the removal below is
	// attempted anyway and reports what it could not remove.
	var previousOwner string
	var recovered *runtime.RuntimeHandle
	if entry.WorkspaceHostDir != "" {
		if recoverer, ok := b.provisioner.(runtime.WorkspaceRecoverer); ok {
			if h, err := recoverer.RecoverHandle(ctx, entry.ContainerID, entry.WorkDir); err == nil {
				recovered = h
				previousOwner = b.adoptWorkspaceHostDir(ctx, h, entry.WorkspaceHostDir, workspaceID)
			}
		}
	}

	if err := b.provisioner.DestroyByID(ctx, entry.ContainerID); err != nil {
		b.restoreWorkspaceHostDirOwner(ctx, recovered, previousOwner, workspaceID)
		return fmt.Errorf("failed to remove leftover container %s: %w", entry.ContainerName, err)
	}

	// The runtime is confirmed gone: remove its working copy before dropping
	// the entry, so a crash in between leaves the entry behind for a later
	// sweep to finish.
	b.removeWorkspaceHostDir(entry.WorkspaceHostDir, workspaceID)

	// Any job record for this workspace can no longer be running; mark the
	// non-terminal ones interrupted so they are not reported as live.
	b.interruptJobsForWorkspace(workspaceID, time.Now())
	b.forgetProvisionJobsForWorkspace(workspaceID)

	return b.stateStore.Remove(workspaceID)
}

// touch records that a workspace was used, bumping its last-accessed time
// in the state file so the pruner doesn't reap a workspace that's still in
// use. Called at the top of every workspace accessor; a failed write is
// non-fatal (the workspace just looks a little older than it is).
func (b *Backend) touch(workspaceID string) {
	if err := b.stateStore.Touch(workspaceID); err != nil {
		logger.Warn("state_store_touch_failed", "workspace_id", workspaceID, "error", err)
	}
}

// pruneDestroyTimeout bounds one workspace removal during a prune. It is a
// backstop against a wedged runtime call, not a service-level deadline: the
// destroy is detached from the prune loop's context so a shutdown cannot abort
// it half-way.
const pruneDestroyTimeout = 2 * time.Minute

// Prune destroys and untracks every workspace that hasn't been accessed
// within ttl. It's the daemon's garbage collector for workspaces the agent
// forgot to destroy: containers are force-removed (via DestroyLeftover, so
// it works across a daemon restart too) and their state-file entries are
// cleared. Returns the number removed and the number that failed to remove.
func (b *Backend) Prune(ctx context.Context, ttl time.Duration) (removed, failed int) {
	// A zero or negative TTL would make every entry look stale and destroy
	// every workspace. Callers validate the flag; this is defense in depth.
	if ttl <= 0 {
		logger.Warn("prune_skipped_invalid_ttl", "ttl", ttl)
		return 0, 0
	}
	cutoff := time.Now().Add(-ttl)
	entries := b.stateStore.Stale(cutoff)
	for _, snapshot := range entries {
		// The prune loop's context is cancelled when the daemon shuts down.
		// Stop starting new destructions at that point — but do not abandon
		// one already under way (below), which would leave a container
		// half-removed with its state entry already dropped.
		if ctx.Err() != nil {
			logger.Info("prune_stopped", "reason", "context cancelled")
			return removed, failed
		}
		// The staleness snapshot can be arbitrarily old by the time we get
		// here. Re-read the entry and re-check immediately before destroying;
		// an agent that touched the workspace in between must win.
		e, ok := b.stateStore.Get(snapshot.WorkspaceID)
		if !ok {
			continue
		}
		lastUsed := e.LastAccessedAt
		if lastUsed.IsZero() {
			lastUsed = e.CreatedAt
		}
		if !lastUsed.Before(cutoff) {
			continue
		}

		// Capture job results while the runtime still exists. Do not drop the
		// in-memory workspace until the container has actually been removed:
		// if removal fails, the workspace must remain usable/tracked rather
		// than vanishing from memory while the container still runs.
		b.mu.RLock()
		wsState, hadWs := b.workspaces[e.WorkspaceID]
		b.mu.RUnlock()
		if hadWs {
			b.finalizeJobsForWorkspace(ctx, wsState)
		}

		// Destroy on a detached context with its own deadline. The caller's
		// context is the prune loop's, which shutdown cancels immediately
		// before httpServer.Shutdown: a destroy that inherited it would abort
		// mid-removal, leaving the runtime alive with its state entry gone —
		// exactly the leftover the prune exists to prevent. The rollback path
		// in provision.go detaches for the same reason.
		destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pruneDestroyTimeout)
		err := b.DestroyLeftover(destroyCtx, e.WorkspaceID)
		cancel()
		if err != nil {
			logger.Warn("prune_failed", "workspace_id", e.WorkspaceID, "container_name", e.ContainerName, "error", err)
			failed++
			continue
		}

		b.mu.Lock()
		delete(b.workspaces, e.WorkspaceID)
		b.mu.Unlock()
		b.removeProcessesForWorkspace(e.WorkspaceID)
		removed++
		logger.Info("pruned_workspace", "workspace_id", e.WorkspaceID, "container_name", e.ContainerName,
			"created_at", e.CreatedAt.Format(time.RFC3339), "last_accessed_at", lastUsed.Format(time.RFC3339))
	}
	return removed, failed
}

// RecoverWorkspaces recovers workspaces from a previous daemon session that still
// have their containers/workspaces running. These workspaces are added to the
// in-memory workspaces map and their state file entries are updated with the
// current session ID so they won't be treated as leftovers in the future.
func (b *Backend) RecoverWorkspaces(ctx context.Context) {
	// Get all entries from the state file
	entries := b.stateStore.List()

	for _, e := range entries {
		// Skip entries that already belong to this session
		if e.SessionID == b.sessionID {
			continue
		}

		// Try to recover the workspace using the provisioner
		recoverer, ok := b.provisioner.(runtime.WorkspaceRecoverer)
		if !ok {
			logger.Warn("workspace_recovery_not_supported", "workspace_id", e.WorkspaceID, "provisioner", b.provisioner.Name())
			continue
		}

		handle, err := recoverer.RecoverHandle(ctx, e.ContainerID, e.WorkDir)
		if err != nil {
			// Workspace no longer exists, skip it
			logger.Info("workspace_recovery_skipped", "workspace_id", e.WorkspaceID, "container_id", e.ContainerID, "reason", err.Error())
			continue
		}
		// The rebuilt handle never went through the provisioning pipeline, so
		// carry the host directory over from the entry it was recovered from.
		handle.WorkspaceHostDir = e.WorkspaceHostDir

		// Create a minimal Workspace object from the state entry
		ws := &internal.Workspace{
			ID: e.WorkspaceID,
			Spec: internal.WorkspaceSpec{
				RepoURL:      e.RepoURL,
				Ref:          e.Ref,
				EnvOverrides: e.EnvOverrides,
				Interface:    e.Interface,
				IP4Address:   e.IP4Address,
			},
			OS:        e.OS,
			WorkDir:   e.WorkDir,
			Profile:   e.Profile,
			CacheHit:  e.CacheHit,
			CreatedAt: e.CreatedAt,
		}

		// Create workspaceState and add to the map
		wsState := &workspaceState{
			workspace: ws,
			handle:    handle,
			secrets:   make(map[string]int),
		}
		// The recovered handle's transport reaches the VM over the network, so
		// it needs the same per-operation reattach as a freshly provisioned one.
		handle.Transport = wrapTransportForNetwork(wsState, e.WorkspaceID)

		b.mu.Lock()
		b.workspaces[e.WorkspaceID] = wsState
		b.mu.Unlock()

		// Update the state file entry with the current session ID
		// We need to update it to mark it as adopted
		newEntry := e
		newEntry.SessionID = b.sessionID
		if err := b.stateStore.Add(newEntry); err != nil {
			logger.Warn("workspace_recovery_state_update_failed", "workspace_id", e.WorkspaceID, "error", err)
			// Workspace is in memory but state file wasn't updated.
			// It will be lost on next restart but works for this session.
		}

		logger.Info("workspace_recovered", "workspace_id", e.WorkspaceID, "container_id", e.ContainerID, "os", e.OS)
	}
}

func isPublicRepo(repoURL string) bool {
	// Check repoURL for http or HTTPS instead of list of known public hosts
	// AFAIK, you can't grab a repo with the SSH login without authentication
	return strings.HasPrefix(repoURL, "https://") || strings.HasPrefix(repoURL, "http://")
}

// detachNetwork disconnects a workspace's network using a context that is
// not tied to the caller's request. Network teardown is cleanup: it must
// still run when the triggering request was cancelled (client timeout or
// disconnect). Reusing the request context here used to skip the disconnect
// entirely on cancellation, leaving the container attached to the bridge so
// every later SetNetwork(true) failed with "endpoint ... already exists".
func detachNetwork(ctx context.Context, transport runtime.ExecTransport, wsID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := transport.SetNetwork(cleanupCtx, false); err != nil {
		logger.Warn("network_disconnect_failed", "workspace_id", wsID, "error", err)
	}
}

// Exec runs a command in the workspace.
func (b *Backend) Exec(ctx context.Context, ws *internal.Workspace, req internal.ExecRequest) (*internal.ExecResult, error) {
	logger.Info("exec_start", "workspace_id", ws.ID, "command", fmt.Sprintf("%q", req.Command),
		"allow_network", req.AllowNetwork, "timeout_seconds", req.TimeoutSeconds)

	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	// Decide whether to run this command as a background job.
	//   - async: explicit background start; returns a job_id immediately and
	//     counts against the background limits (rejected before launch if
	//     full).
	//   - wait_seconds (or --exec-wait-seconds) > 0: run as a foreground job,
	//     wait that long, and return inline output if it finishes; otherwise
	//     return the job_id. Foreground jobs are exempt from the limits, so a
	//     full background queue can never strand one.
	// Secrets are synchronous-only: their lifetime is tied to the call, so a
	// request carrying secrets always blocks. Async with secrets is rejected.
	if len(req.Secrets) > 0 {
		if req.Async {
			return nil, fmt.Errorf("async exec is not supported for secret-bearing commands")
		}
	} else {
		if req.Async {
			return b.execAsJob(ctx, wsState, ws, req, 0)
		}
		wait := req.WaitSeconds
		if wait <= 0 {
			wait = b.execWaitSeconds
		}
		if wait > 0 {
			return b.execAsJob(ctx, wsState, ws, req, wait)
		}
	}

	// Grant secrets, tracking this call's grants in a local slice so exactly
	// they (and no other call's secrets) are revoked. The defer is registered
	// before the first grant so a partial failure still revokes what was
	// granted.
	var granted []string
	defer func() {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, secretRef := range granted {
			if err := b.secretBroker.Revoke(revokeCtx, ws.ID, secretRef); err != nil {
				logger.Warn("secret_revoke_failed", "workspace_id", ws.ID, "secret", secretRef, "error", err)
			}
			wsState.forgetSecret(secretRef)
		}
	}()
	// A non-positive timeout means the secret lives for the duration of this
	// call and is revoked by the defer above; pass the TTL through unchanged
	// so the broker does not auto-revoke it immediately.
	var secretEnv []string
	for _, secretRef := range req.Secrets {
		if err := b.secretBroker.Grant(ctx, ws.ID, secretRef, time.Duration(req.TimeoutSeconds)*time.Second); err != nil {
			return nil, fmt.Errorf("failed to grant secret %s: %w", secretRef, err)
		}
		granted = append(granted, secretRef)
		wsState.recordSecret(secretRef)
		// Inject the granted value as an environment variable for exactly this
		// command. The value is never written to disk.
		if value, ok := b.secretBroker.GetValue(ws.ID, secretRef); ok {
			secretEnv = append(secretEnv, secretRef+"="+value)
		}
	}

	// Network is off by default (disconnected at the end of Provision).
	// Only reattach for the duration of this exec call if explicitly
	// requested, and always disconnect again afterward so the workspace
	// returns to its network-off resting state. Reference counting keeps a
	// concurrent background job's network attached until it too finishes.
	if req.AllowNetwork {
		if err := wsState.acquireNetwork(ctx, wsState.handle.Transport, ws.ID); err != nil {
			return nil, fmt.Errorf("failed to attach network for exec: %w", err)
		}
		defer wsState.releaseNetwork(ctx, wsState.handle.Transport, ws.ID)
	}

	// Bound the command with a deadline when the caller supplied one. Without
	// this the command runs until the HTTP client gives up and drops the
	// connection; enforcing it here kills the process at the intended time and
	// lets us return a real error instead of a client-side read timeout.
	execCtx := ctx
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	startTime := time.Now()
	result, err := wsState.handle.Transport.Exec(execCtx, []string{"sh", "-c", req.Command}, wsState.handle.WorkDir, secretEnv)
	durationMs := time.Since(startTime).Milliseconds()

	if err != nil {
		logger.Info("exec_complete", "workspace_id", ws.ID, "success", false, "duration_ms", durationMs)
		return nil, err
	}

	// Scrub any granted secret value that the command echoed back.
	result.Stdout = b.scrubSecrets(ws.ID, result.Stdout, req.Secrets)
	result.Stderr = b.scrubSecrets(ws.ID, result.Stderr, req.Secrets)

	result.DurationMs = durationMs
	logger.Info("exec_complete", "workspace_id", ws.ID, "exit_code", result.ExitCode, "duration_ms", durationMs)
	return result, nil
}

const (
	// maxArtifactFileBytes and maxArtifactsTotalBytes bound the artifacts
	// response. Without them a single huge generated file (or a huge diff)
	// can exhaust the daemon's memory and the client's response buffer.
	maxArtifactFileBytes   = 10 << 20
	maxArtifactsTotalBytes = 32 << 20
)

// Artifacts returns diffs and new files from the workspace.
func (b *Backend) Artifacts(ctx context.Context, ws *internal.Workspace, paths []string) ([]internal.Artifact, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	var artifacts []internal.Artifact
	totalBytes := 0
	addArtifact := func(name string, content []byte, typ string) {
		if len(content) > maxArtifactFileBytes || totalBytes+len(content) > maxArtifactsTotalBytes {
			logger.Warn("artifact_skipped_too_large", "workspace_id", ws.ID, "name", name,
				"bytes", len(content), "total_bytes", totalBytes)
			return
		}
		artifacts = append(artifacts, internal.Artifact{Name: name, Content: content, Type: typ})
		totalBytes += len(content)
	}

	// Get unstaged diff. "--" keeps an agent-supplied path from being parsed
	// as a git option (e.g. --output=/some/host/path).
	diffArgs := []string{"git", "diff", "--"}
	diffArgs = append(diffArgs, paths...)
	diffResult, err := wsState.handle.Transport.Exec(ctx, diffArgs, wsState.handle.WorkDir, nil)
	if err == nil && diffResult.ExitCode == 0 && diffResult.Stdout != "" {
		addArtifact("changes.patch", []byte(diffResult.Stdout), "patch")
	}

	// Get staged diff
	stagedResult, err := wsState.handle.Transport.Exec(ctx, []string{"git", "diff", "--staged"}, wsState.handle.WorkDir, nil)
	if err == nil && stagedResult.ExitCode == 0 && stagedResult.Stdout != "" {
		addArtifact("staged.patch", []byte(stagedResult.Stdout), "patch")
	}

	// Get untracked files. -z preserves arbitrary filenames (spaces, quotes,
	// newlines) without git quoting them.
	untrackedResult, err := wsState.handle.Transport.Exec(ctx, []string{"git", "ls-files", "--others", "--exclude-standard", "-z"}, wsState.handle.WorkDir, nil)
	if err == nil && untrackedResult.ExitCode == 0 && untrackedResult.Stdout != "" {
		files := strings.Split(untrackedResult.Stdout, "\x00")
		for _, file := range files {
			if file == "" {
				continue
			}
			content, err := wsState.handle.Transport.ReadFile(ctx, filepath.Join(wsState.handle.WorkDir, file))
			if err == nil {
				addArtifact(file, content, "file")
			}
		}
	}

	return artifacts, nil
}

// safeDirectoryCmd returns the git command that marks one workspace checkout as
// a safe directory.
//
// It deliberately names that directory (never "*") and writes to --global,
// never --system: a "*" entry in the system config switches git's
// dubious-ownership protection (the CVE-2022-24765 mitigation) off for every
// repository in the runtime, and for a jail or zone whose
// /usr/local/etc/gitconfig is the host's, for the host too. --replace-all keeps
// the entry idempotent instead of accumulating a duplicate per call, and
// --global is used rather than --local because git refuses to open the repo at
// all — including to write local config — while it considers the ownership
// dubious.
func safeDirectoryCmd(workDir string) []string {
	return []string{"git", "config", "--global", "--replace-all", "safe.directory", workDir}
}

// CommitAndPR commits the working tree inside the container to a
// server-chosen branch, bundles that branch, and hands the bundle off to
// the host-side gitpush package to push and open a merge request. The
// container never gets network access or credentials for this operation —
// everything it does here is local git object manipulation.
func (b *Backend) CommitAndPR(ctx context.Context, ws *internal.Workspace, req internal.CommitAndPRRequest) (*internal.CommitAndPRResult, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	if req.CommitMessage == "" {
		return nil, fmt.Errorf("commit_message is required")
	}
	if req.PRTitle == "" {
		return nil, fmt.Errorf("pr_title is required")
	}
	if b.gitPushConfig.AuthMode == "" {
		return nil, fmt.Errorf("commit_and_pr is unavailable: no forge authentication is configured")
	}

	// The branch name is generated here, server-side. The agent has no way
	// to influence it beyond a short slug derived from the title, so it
	// can never target an existing branch (including main/master) or
	// collide with another workspace.
	branch := fmt.Sprintf("agent/%s/%s", ws.ID, slugify(req.PRTitle))

	// Mark the workspace repo as a safe git directory before touching it.
	//
	// On Docker the repo is a bind mount of a host directory owned by the
	// daemon's unprivileged user, while git runs as root inside the
	// container, so git refuses with "detected dubious ownership" (its
	// CVE-2022-24765 check). Docker workspaces get this from the transport's
	// Bootstrap at provision time, but a workspace recovered after a daemon
	// restart — or one provisioned before that bootstrap existed — never runs
	// it. Setting it here makes CommitAndPR work regardless. Failure is
	// non-fatal: on runtimes where the check does not apply (for example a
	// checkout owned by the invoking user) this is unnecessary and may be
	// unwritable, and the git steps below will still work.
	//
	// The entry names this one workspace's directory and is written to the
	// runtime's global config (--global, not --system). A "*" value in the
	// system config would switch git's dubious-ownership protection off for
	// every repository in that runtime — and, for a jail/zone whose
	// /usr/local/etc/gitconfig is the host's, for the host as well.
	// --replace-all keeps it idempotent instead of accumulating one duplicate
	// entry per CommitAndPR call. --global is used rather than --local because
	// git refuses to open the repo at all (including to write --local config)
	// while it considers the ownership dubious.
	if res, err := wsState.handle.Transport.Exec(ctx,
		safeDirectoryCmd(wsState.handle.WorkDir), wsState.handle.WorkDir, nil); err != nil {
		logger.Warn("safe_directory_config_failed", "workspace_id", ws.ID, "error", err)
	} else if res != nil && res.ExitCode != 0 {
		logger.Warn("safe_directory_config_failed", "workspace_id", ws.ID, "exit_code", res.ExitCode, "stderr", strings.TrimSpace(res.Stderr))
	}

	// Give commits a fixed, non-spoofable identity rather than trusting
	// whatever (if anything) is configured inside the container. The
	// identity is daemon-startup-time config, not per-request input.
	identityCmds := [][]string{
		{"git", "config", "user.email", b.commitEmail},
		{"git", "config", "user.name", b.commitName},
	}
	for _, c := range identityCmds {
		if _, err := wsState.handle.Transport.Exec(ctx, c, wsState.handle.WorkDir, nil); err != nil {
			return nil, fmt.Errorf("failed to set git identity: %w", err)
		}
	}

	// All git operations below use argv form (no "sh -c"), so a commit
	// message or title containing shell metacharacters can't do anything
	// beyond being a literal argument to git.
	if _, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "checkout", "-b", branch}, wsState.handle.WorkDir, nil); err != nil {
		return nil, fmt.Errorf("failed to create branch: %w", err)
	}

	if _, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "add", "-A"}, wsState.handle.WorkDir, nil); err != nil {
		return nil, fmt.Errorf("failed to stage changes: %w", err)
	}

	statusResult, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "status", "--porcelain"}, wsState.handle.WorkDir, nil)
	if err == nil && statusResult.ExitCode == 0 && statusResult.Stdout == "" {
		// Don't fail hard here, just return an error message that can be displayed in the UI.
		// We have to do something to indicate that the PR couldn't be created
		// without blowing up the whole request. Accompany it with a factual
		// snapshot of the working tree (including ignored files) so the caller
		// can see *why* nothing was staged — most often a newly created file
		// that .gitignore excludes — and decide what to do, rather than the
		// daemon force-adding files on their behalf.
		pushResult := internal.CommitAndPRResult{
			MRURL:           "",
			Branch:          "",
			Error:           "no changes to commit",
			NoChangesDetail: b.gitStatusDetail(ctx, wsState),
		}
		return &pushResult, nil
	}

	commitResult, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "commit", "-m", req.CommitMessage}, wsState.handle.WorkDir, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to commit: %w", err)
	}
	if commitResult.ExitCode != 0 {
		return nil, fmt.Errorf("git commit failed (exit %d): %s", commitResult.ExitCode, commitResult.Stderr)
	}

	const bundlePath = "/tmp/wsd-out.bundle"
	bundleResult, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "bundle", "create", bundlePath, branch}, wsState.handle.WorkDir, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create bundle: %w", err)
	}
	if bundleResult.ExitCode != 0 {
		return nil, fmt.Errorf("git bundle create failed (exit %d): %s", bundleResult.ExitCode, bundleResult.Stderr)
	}

	bundleBytes, err := wsState.handle.Transport.ReadFile(ctx, bundlePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read bundle from container: %w", err)
	}

	// Host-side from here on. No container involvement, no container
	// credentials. Config was assembled and validated once, at daemon
	// startup, by main.go — sourced from GKM there.
	//
	// The host-side clone/ls-remote/push below run in the daemon process and
	// need working name resolution and outbound network. On the non-VNET
	// FreeBSD jail model the workspace shares the host's network stack, and a
	// workspace left network-disabled (Provision/Exec end with
	// SetNetwork(false)) can leave the host unable to resolve until the
	// jail's IPv4 is re-enabled. Reattach it for the duration of the push,
	// then return the workspace to its network-off resting state. Containers
	// are isolated from the host, so their network state has no bearing on
	// the daemon's own push and is left untouched.
	if wsState.handle.Isolation == runtime.IsolationJail {
		if err := wsState.acquireNetwork(ctx, wsState.handle.Transport, ws.ID); err != nil {
			return nil, fmt.Errorf("failed to attach network for commit and PR: %w", err)
		}
		defer wsState.releaseNetwork(ctx, wsState.handle.Transport, ws.ID)
	}

	// The push target is pinned to the repository the workspace was
	// provisioned from (persisted in the state file and reconstructed on
	// recovery). A request may echo that URL for compatibility, but it can
	// never override it: a mismatch is rejected rather than silently pushing
	// somewhere else with the daemon's forge credentials.
	repoURL, err := pinnedRepoURL(wsState.workspace.Spec.RepoURL, req.RepoURL)
	if err != nil {
		return nil, err
	}

	// ProjectPath is likewise a daemon-level setting. Per-request project
	// paths are deliberately ignored so an agent cannot open the MR against a
	// different project than the one the branch was pushed to; the forge
	// falls back to the configured path and then derives it from repoURL.
	pushResult, err := gitpush.PushAndOpenMR(ctx, b.gitPushConfig, gitpush.Request{
		RepoURL:     repoURL,
		BaseBranch:  wsState.workspace.Spec.Ref,
		Branch:      branch,
		Bundle:      bundleBytes,
		Title:       req.PRTitle,
		Description: req.PRDescription,
	})
	if err != nil {
		return nil, err
	}

	return &internal.CommitAndPRResult{
		Branch: pushResult.Branch,
		MRURL:  pushResult.MRURL,
	}, nil
}

// gitStatusDetail returns a short factual snapshot of the working tree to
// accompany a "no changes to commit" result. It includes ignored files (via
// --ignored) because those are the most common reason a change appears to be
// missing: a newly created file that the repo's .gitignore excludes is
// invisible to `git add -A` and therefore to this commit. An empty string is
// returned when git can't produce a status (the caller still gets the plain
// "no changes to commit" error).
func (b *Backend) gitStatusDetail(ctx context.Context, wsState *workspaceState) string {
	res, err := wsState.handle.Transport.Exec(ctx,
		[]string{"git", "status", "--porcelain", "--ignored"}, wsState.handle.WorkDir, nil)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// Destroy tears down a workspace.
func (b *Backend) Destroy(ctx context.Context, ws *internal.Workspace) error {
	logger.Info("destroy", "workspace_id", ws.ID)

	// A workspace that is still being provisioned is not in b.workspaces yet:
	// its runtime belongs to the provision pipeline. Destroying it therefore
	// means stopping that pipeline and waiting for the runtime it created to be
	// gone, which is what this does — and why a destroy during a provision is
	// neither a no-op nor a 204 over a VM that is still booting.
	if err := b.stopProvisionForDestroy(ctx, ws.ID); err != nil {
		return err
	}

	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()

	// Capture job results and mark still-active jobs interrupted before the
	// container is torn down. The workspace stays in memory until removal
	// succeeds: if it fails, the container is still running and must remain
	// addressable rather than disappearing from the in-memory map.
	if ok {
		b.finalizeJobsForWorkspace(ctx, wsState)
	}

	if !ok {
		// Not in this process's memory. Either it was already destroyed,
		// it never existed, or — the case this matters for — it's a
		// leftover from a previous daemon run that this process never
		// provisioned itself. Check the state file before giving up, so
		// destroy calls against a leftover workspace ID (e.g. from a
		// stale agent session, or manual cleanup after a restart) still
		// actually remove the container instead of silently no-oping.
		if _, tracked := b.stateStore.Get(ws.ID); tracked {
			return b.DestroyLeftover(ctx, ws.ID)
		}
		if destroyer, ok := b.provisioner.(runtime.WorkspaceIDDestroyer); ok {
			return destroyer.DestroyWorkspaceByID(ctx, ws.ID)
		}
		return nil // Already destroyed or never existed
	}

	// Revoke all secrets. Take a snapshot under the workspace's secret lock
	// because a concurrent Exec may still be granting or revoking.
	if b.secretBroker != nil {
		for _, secretRef := range wsState.secretRefs() {
			if err := b.secretBroker.Revoke(ctx, ws.ID, secretRef); err != nil {
				logger.Warn("secret_revoke_failed", "workspace_id", ws.ID, "secret", secretRef, "error", err)
			}
		}
	}

	// Remove container. Only clear the state-file entry once this
	// actually succeeds — if it fails, the entry stays behind as a
	// record of a container that still needs cleanup.
	//
	// Re-own the workspace's host directory first, while the runtime is still
	// alive: everything written through the mount belongs to the runtime's
	// user, and the unprivileged daemon cannot remove it. A destroy that fails
	// hands the tree back untouched.
	hostDir := b.hostDirFor(wsState.handle, ws.ID)
	previousOwner := b.adoptWorkspaceHostDir(ctx, wsState.handle, hostDir, ws.ID)
	// The job directory lives in the runtime's /tmp, which is the host's /tmp
	// on a process runtime. Drop it while the runtime can still run commands;
	// a failure here is housekeeping, not a reason to keep the workspace.
	b.removeWorkspaceJobDir(ctx, wsState.handle, ws.ID)
	if err := b.provisioner.Destroy(ctx, wsState.handle); err != nil {
		b.restoreWorkspaceHostDirOwner(ctx, wsState.handle, previousOwner, ws.ID)
		return fmt.Errorf("failed to remove container: %w", err)
	}

	// Removal succeeded: now drop the in-memory workspace and its processes.
	b.mu.Lock()
	delete(b.workspaces, ws.ID)
	b.mu.Unlock()
	b.removeProcessesForWorkspace(ws.ID)

	// The runtime is confirmed gone, so its host directory can go too. Do this
	// before the state entry is dropped: a crash in between leaves the entry
	// behind, and a later sweep can still find and finish the removal.
	b.removeWorkspaceHostDir(hostDir, ws.ID)

	if err := b.stateStore.Remove(ws.ID); err != nil {
		logger.Warn("state_store_remove_failed", "workspace_id", ws.ID, "error", err)
	}
	// Drop any remaining per-workspace secret entries (and their timers) so
	// the broker does not retain them after the workspace is gone.
	if b.secretBroker != nil {
		b.secretBroker.RevokeAll(ws.ID)
	}
	b.forgetProvisionJobsForWorkspace(ws.ID)

	logger.Info("destroy_complete", "workspace_id", ws.ID)
	return nil
}

// SafeEdit performs a literal string replacement of pattern with replacement
// inside filePath within the workspace's runtime. The operation is done
// entirely in Go memory via the runtime's ExecTransport — no sed, no shell,
// no escaping hazards.
//
// The edit is deliberately narrow: the pattern must occur exactly once. An
// ambiguous pattern is an error rather than a ReplaceAll, because "edit this
// line" and "change every occurrence in the file" are different operations
// and silently doing the second when the caller asked for the first is how a
// targeted fix turns into a whole-file rewrite.
//
// Concurrent SafeEdits of the same path are serialised, so the read-modify-
// write cannot lose an update to a sibling call. A concurrent agent Exec
// inside the runtime is still outside that guarantee — the runtime has no
// file lock the daemon can take — so an agent editing the same file at the
// same moment remains last-writer-wins.
//
// Returns an error if the pattern is not found in the file (so the caller
// always knows whether the edit actually took effect).
func (b *Backend) SafeEdit(ctx context.Context, ws *internal.Workspace, filePath, pattern, replacement string) error {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	resolved, err := resolveWorkspacePath(wsState.handle.WorkDir, filePath)
	if err != nil {
		return err
	}

	unlock := b.lockEditPath(ws.ID + "\x00" + resolved)
	defer unlock()

	// 1. Pull the file out of the runtime.
	original, err := wsState.handle.Transport.ReadFile(ctx, resolved)
	if err != nil {
		return fmt.Errorf("SafeEdit: read %s: %w", resolved, err)
	}

	// 2. Perform the replacement in Go — handles any bytes including newlines,
	//    forward slashes, quotes, or special regex characters without escaping.
	originalStr := string(original)
	switch count := strings.Count(originalStr, pattern); {
	case count == 0:
		return fmt.Errorf("SafeEdit: pattern not found in %s", resolved)
	case count > 1:
		return fmt.Errorf("SafeEdit: pattern occurs %d times in %s; make it unique (no change made)", count, resolved)
	}
	modified := strings.Replace(originalStr, pattern, replacement, 1)

	// 3. Write the modified content back, preserving the existing file mode
	//    (mode 0 means "do not chmod"). SafeEdit must not turn an executable
	//    script into a plain 0644 file.
	if err := wsState.handle.Transport.WriteFile(ctx, resolved, []byte(modified), 0); err != nil {
		return fmt.Errorf("SafeEdit: write %s: %w", resolved, err)
	}

	return nil
}

// editLockStripes is the number of mutexes guarding concurrent SafeEdits.
// Striping keeps the lock table a fixed size — a map keyed by path would grow
// for the life of the daemon — at the cost of an occasional false sharing
// between two unrelated files, which only matters if both are edited at once.
const editLockStripes = 64

// lockEditPath serialises read-modify-write edits of one path and returns the
// release function.
func (b *Backend) lockEditPath(key string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	m := &b.editLocks[h.Sum32()%editLockStripes]
	m.Lock()
	return m.Unlock
}

// Helper functions

// pinnedRepoURL returns the repository the workspace was provisioned from — the
// only target commit_and_pr may push to — and rejects a request that tries to
// substitute a different repository. The pinned URL is persisted in the state
// file at provision time and restored when a workspace is recovered.
func pinnedRepoURL(workspaceRepoURL, requested string) (string, error) {
	pinned := strings.TrimSpace(workspaceRepoURL)
	if pinned == "" {
		return "", fmt.Errorf("workspace was not provisioned from a repository; commit_and_pr requires one")
	}
	if requested != "" && strings.TrimSpace(requested) != pinned {
		return "", fmt.Errorf("commit_and_pr target %q does not match the workspace's repository %q", requested, pinned)
	}
	return pinned, nil
}

// generateID returns a cryptographically random, prefixed identifier. IDs are
// not authorization tokens, but time-derived values are guessable and
// collision-prone, so use crypto/rand for workspace, job, and process IDs.
func generateID(prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

func generateWorkspaceID() (string, error) {
	return generateID("ws")
}

// slugify produces a short, filesystem/branch-name-safe slug from
// arbitrary agent-supplied text. It is deliberately lossy: anything not
// alphanumeric becomes a dash, and the result is capped in length so a
// pathological title can't be used to build an oversized or malformed ref.
func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "change"
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

// cloneRepo clones url into dir. The bool result reports that the remote has no
// commits at all — an empty repository — in which case the clone still succeeds
// and leaves a working copy with origin configured but no files in it.
//
// ref must name what to check out. An empty ref is rejected rather than passed
// to git, because `git clone` without --branch takes whatever the remote's
// default branch is called: the workspace would be based on a branch the
// request never named, and nothing in the result would say which one it was.
func cloneRepo(ctx context.Context, dir, url, ref string, gitCfg gitpush.Config) (bool, error) {
	if err := gitpush.ValidateRepoURL(url); err != nil {
		return false, err
	}
	if err := gitpush.ValidateRef(ref); err != nil {
		return false, withDefaultBranchHint(ctx, url, gitCfg, err)
	}
	return cloneInto(ctx, dir, url, ref, gitCfg)
}

// withDefaultBranchHint names the remote's default branch in a rejected-ref
// error so a caller that sent no ref can retry with the right one instead of
// guessing between main, master and trunk. The lookup is best-effort: an
// unreachable or unauthenticated remote leaves the original error untouched.
func withDefaultBranchHint(ctx context.Context, url string, gitCfg gitpush.Config, err error) error {
	if !errors.Is(err, gitpush.ErrRefRequired) {
		return err
	}
	branch := remoteDefaultBranch(ctx, url, gitCfg)
	if branch == "" {
		return err
	}
	return fmt.Errorf("%w; %s has default branch %q", err, gitpush.RedactRepoURL(url), branch)
}

// remoteDefaultBranch asks the remote which branch its HEAD points at. It
// returns "" when the remote cannot be reached or advertises no symref (an
// empty repository has none).
func remoteDefaultBranch(ctx context.Context, url string, gitCfg gitpush.Config) string {
	// "--" terminates option parsing, as in gitClone: the URL is never read as
	// a flag however it was validated upstream.
	cmd := execCommandContext(ctx, "git", "ls-remote", "--symref", "--", url, "HEAD")
	cmd.Env = gitpush.GitAuthEnv(gitCfg, url, gitpush.GitEnv(gitCfg))
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	for _, line := range strings.Split(out.String(), "\n") {
		// "ref: refs/heads/master\tHEAD"
		rest, ok := strings.CutPrefix(line, "ref: ")
		if !ok {
			continue
		}
		name, _, ok := strings.Cut(rest, "\t")
		if !ok {
			continue
		}
		if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok && branch != "" {
			return branch
		}
	}
	return ""
}

// cloneInto is cloneRepo without the URL validation, so the retry behaviour below
// can be tested against a repository served by a test HTTP server (gitpush's
// GIT_ALLOW_PROTOCOL deliberately excludes file://, so a local path is not an
// option even in tests).
//
// A requested ref that git cannot find on the remote is ambiguous: it means
// either "wrong ref on a populated repository" (an error worth reporting) or
// "any ref at all on an empty one" (a valid empty workspace). git reports both
// as "Remote branch <ref> not found in upstream origin". The second case is
// resolved by retrying without --branch: that clone succeeds on an empty remote
// and yields a working copy with nothing in it, while on a populated remote it
// brings down the default branch — which proves the ref really was missing, so
// the original, ref-naming error is the one reported.
func cloneInto(ctx context.Context, dir, url, ref string, gitCfg gitpush.Config) (bool, error) {
	empty, err := gitClone(ctx, dir, url, ref, gitCfg)
	// ref is never empty here (cloneRepo rejects that), and the guard keeps the
	// retry from turning a rejected request into a silent default-branch clone
	// if that ever changes: the retry below passes "" deliberately, but only as
	// a probe whose result is discarded when the remote turns out to have
	// content.
	if err == nil || ref == "" || !missingRemoteRef(err) {
		return empty, err
	}

	// The retry needs an empty target: the failed clone may have left a partial
	// directory behind.
	if resetErr := resetDir(dir); resetErr != nil {
		return false, err
	}
	empty, retryErr := gitClone(ctx, dir, url, "", gitCfg)
	if retryErr != nil {
		return false, err
	}
	if !empty {
		return false, err
	}
	return true, nil
}

// gitClone runs git clone once and reports whether the result is an empty
// repository (no files beyond .git).
func gitClone(ctx context.Context, dir, url, ref string, gitCfg gitpush.Config) (bool, error) {
	args := []string{"clone", "--depth", "1"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	// "--" terminates option parsing so a URL can never be interpreted as a
	// git flag (e.g. --upload-pack=...).
	args = append(args, "--", url, dir)

	cmd := execCommandContext(ctx, "git", args...)
	// The forge credential is delivered through git's environment-based config,
	// so it never appears in argv (see gitpush.GitAuthEnv).
	cmd.Env = gitpush.GitAuthEnv(gitCfg, url, gitpush.GitEnv(gitCfg))
	// Capture stdout and stderr so a failed clone reports git's own
	// diagnostics (auth failure, bad ref, unreachable host, ...) instead of a
	// bare "exit status 128". The argv is echoed too, with any token-mode
	// Authorization header redacted, so the failing command is reproducible.
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		output := strings.TrimSpace(out.String())
		if output == "" {
			return false, fmt.Errorf("git %s failed: %w", strings.Join(gitpush.RedactArgs(args), " "), err)
		}
		return false, fmt.Errorf("git %s failed: %w: %s", strings.Join(gitpush.RedactArgs(args), " "), err, output)
	}
	// Cloning an empty remote is a success with a warning on stderr, not a
	// failure, so the empty case is detected from the result rather than from
	// the exit status.
	return !detect.HasRepoFiles(dir), nil
}

// missingRemoteRef reports whether a clone failed because the requested ref is
// not on the remote, which is also what git says when the remote has no commits
// at all.
func missingRemoteRef(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "not found in upstream origin") ||
		strings.Contains(msg, "couldn't find remote ref")
}

// resetDir empties dir so a clone can be retried into it.
func resetDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

// systemPackageCommands maps a runtime OS (and, for Linux, its base image)
// to the package manager and install-command prefix used to add system-level
// tools. This is what tells an agent that "package_manager: none" does not
// mean "nothing can be installed": a FreeBSD jail still has pkg(8), a Debian
// container still has apt, and so on.
func systemPackageCommands(os runtime.OS, baseImage string) (manager, install string) {
	switch os {
	case runtime.OSFreeBSD:
		return "pkg", "pkg install -y"
	case runtime.OSIllumos, runtime.OSOpenIndiana:
		// OpenIndiana and Illumos use pkg(5) but the install command is just "pkg install" without "-y"
		return "pkg", "pkg install"
	case runtime.OSOpenBSD:
		return "pkg_add", "pkg_add"
	case runtime.OSNetBSD:
		// pkg_add(1) is in NetBSD base; pkgin(1) is a pkgsrc add-on.
		return "pkg_add", "pkg_add"
	case runtime.OSMinix:
		return "pkgin", "pkgin -y install"
	case runtime.OSDarwin:
		return "brew", "brew install"
	case runtime.OSLinux:
		if strings.Contains(strings.ToLower(baseImage), "alpine") {
			return "apk", "apk add"
		}
		return "apt", "apt-get install -y"
	default:
		return "", ""
	}
}

// scrubSecrets replaces any granted secret value that appears in command
// output with a redaction marker. Values are read from the broker while the
// call's grants are still live (the caller revokes them on return).
func (b *Backend) scrubSecrets(workspaceID, output string, secretRefs []string) string {
	for _, secretRef := range secretRefs {
		if value, ok := b.secretBroker.GetValue(workspaceID, secretRef); ok && value != "" {
			output = strings.ReplaceAll(output, value, "[REDACTED]")
		}
	}
	return output
}

// execCommandContext is a helper to run commands with context.
func execCommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = "/"
	return cmd
}

// --- File System Tools ---

// resolveWorkspacePath anchors an agent-supplied path to the workspace's
// repo directory. Relative paths are resolved against workDir — the same
// directory the Exec tool uses as its shell working directory — so a bare
// "test_run.sh" names the same file to both the file tools and the shell.
//
// Absolute paths are accepted if they stay inside workDir. Models frequently
// assume the repo root is the workspace base directory ("/workspace") rather
// than "/workspace/repo", so an absolute path that sits at or under workDir's
// parent is re-rooted inside the workspace instead of failing. Anything else
// that escapes is rejected rather than silently landing outside the repo
// (e.g. a stray "../../test_run.sh" at the runtime root).
func resolveWorkspacePath(workDir, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("path is required")
	}
	root := filepath.Clean(workDir)

	if !filepath.IsAbs(path) {
		resolved := filepath.Clean(filepath.Join(root, path))
		if withinDir(root, resolved) {
			return resolved, nil
		}
		return "", outsideWorkspaceErr(path, root)
	}

	resolved := filepath.Clean(path)
	if withinDir(root, resolved) {
		return resolved, nil
	}

	parent := filepath.Dir(root)
	if resolved == parent {
		return root, nil
	}
	if rel, err := filepath.Rel(parent, resolved); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		candidate := filepath.Clean(filepath.Join(root, rel))
		if withinDir(root, candidate) {
			return candidate, nil
		}
	}

	return "", outsideWorkspaceErr(path, root)
}

// withinDir reports whether path is root itself or lives beneath it.
func withinDir(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

func outsideWorkspaceErr(path, root string) error {
	return fmt.Errorf("path %q is outside the workspace; the workspace root is %s (use a path relative to it, or an absolute path under it)", path, root)
}

// shellQuote wraps s in single quotes for safe interpolation into an
// sh -c command, escaping any embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildListFilesCommand returns the shell command ListFiles runs to enumerate
// the immediate children of dir. It deliberately avoids GNU find's -printf
// (absent on OpenBSD, incomplete on FreeBSD) and uses the portable
// `-exec ... {} +` form with a POSIX sh snippet instead. Output is one
// tab-separated line per entry: <type>\t<size>\t<name>, where type is "d" for
// a directory and "f" for a regular file. Non-regular entries (FIFOs, sockets,
// devices) are reported with size 0 and are never opened, so a named pipe left
// in the repo cannot block the listing forever.
func buildListFilesCommand(dir string) string {
	return fmt.Sprintf(
		`find %s -maxdepth 1 -mindepth 1 -exec sh -c 'for f do if [ -d "$f" ]; then t=d; sz=0; elif [ -f "$f" ]; then t=f; sz=$(wc -c < "$f" 2>/dev/null | tr -d "[:space:]"); else t=f; sz=0; fi; printf "%%s\t%%s\t%%s\n" "$t" "${sz:-0}" "${f##*/}"; done' sh {} +`,
		shellQuote(dir),
	)
}

// ListFiles returns a structured listing of files and directories at path
// inside the workspace. It runs `find` with -maxdepth 1 to list only the
// immediate children, then stat-queries size for files.
func (b *Backend) ListFiles(ctx context.Context, ws *internal.Workspace, path string) (*internal.ListFilesResult, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	resolved, err := resolveWorkspacePath(wsState.handle.WorkDir, path)
	if err != nil {
		return nil, fmt.Errorf("ListFiles: %w", err)
	}

	// Use find(1) to enumerate immediate children, but not GNU's -printf:
	// OpenBSD's find(1) has no -printf at all, and FreeBSD's does not
	// implement every directive. Instead, hand each match to a tiny POSIX sh
	// snippet via `-exec ... {} +`, which GNU, FreeBSD and OpenBSD find(1)
	// all support, and let that print a portable tab-separated line:
	//   <type>\t<size>\t<name>
	// where type is 'd' for directory and 'f' for file. The basename is taken
	// with ${f##*/} (not basename(1), and not GNU's %f) so one command works
	// on every target OS.
	findCmd := buildListFilesCommand(resolved)
	result, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c", findCmd}, wsState.handle.WorkDir, nil)
	if err != nil {
		return nil, fmt.Errorf("ListFiles: exec failed: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("ListFiles: find failed (exit %d): %s", result.ExitCode, result.Stderr)
	}

	var entries []internal.FileEntry
	for _, line := range strings.Split(strings.TrimSpace(result.Stdout), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		fType, sizeStr, name := parts[0], parts[1], parts[2]
		size, _ := strconv.ParseInt(sizeStr, 10, 64)
		entries = append(entries, internal.FileEntry{
			Name:  name,
			Path:  filepath.Join(resolved, name),
			IsDir: fType == "d",
			Size:  size,
		})
	}

	return &internal.ListFilesResult{Entries: entries}, nil
}

// ReadFile reads the contents of a specific file inside the workspace.
func (b *Backend) ReadFile(ctx context.Context, ws *internal.Workspace, path string) (*internal.ReadFileResult, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	resolved, err := resolveWorkspacePath(wsState.handle.WorkDir, path)
	if err != nil {
		return nil, fmt.Errorf("ReadFile: %w", err)
	}

	content, err := wsState.handle.Transport.ReadFile(ctx, resolved)
	if err != nil {
		return nil, fmt.Errorf("ReadFile: %w", err)
	}
	return &internal.ReadFileResult{Content: string(content)}, nil
}

// WriteFile writes text content to a file inside the workspace, creating
// or overwriting it. Uses a sensible default mode of 0644.
func (b *Backend) WriteFile(ctx context.Context, ws *internal.Workspace, path string, content string) error {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	resolved, err := resolveWorkspacePath(wsState.handle.WorkDir, path)
	if err != nil {
		return fmt.Errorf("WriteFile: %w", err)
	}

	// Mode 0 means "keep what is there": an overwrite of a 0755 script must
	// stay executable, and a new file gets the runtime's umask default. The
	// transport writes through a temp file and renames, so the mode is carried
	// across the replacement rather than being re-applied afterwards.
	if err := wsState.handle.Transport.WriteFile(ctx, resolved, []byte(content), 0); err != nil {
		return fmt.Errorf("WriteFile: %w", err)
	}
	return nil
}
