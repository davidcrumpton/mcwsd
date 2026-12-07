package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/detect"
	"github.com/davidcrumpton/mcwsd/internal/gitpush"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// provisionJob tracks one in-flight (or finished) background provisioning
// pipeline. Provisioning is daemon-side orchestration — host-side clone,
// environment detection, runtime boot, repo copy, install and post-create —
// rather than a single shell command inside a runtime, so it is not a
// managedProcess and cannot be probed from runtime state files. It reuses the
// host-side jobs.Store and the same GetProcessStatus API so clients poll a
// provision job exactly like any other background job.
type provisionJob struct {
	mu          sync.Mutex
	id          string
	workspaceID string
	repoURL     string
	status      internal.ProcessStatus
	startedAt   time.Time
	endedAt     time.Time
	workspace   *internal.Workspace
	errMsg      string
	// log is the combined progress log in the same JSON-lines shape shell
	// jobs use, so the same client parser reads it. It is a byte slice rather
	// than a string because it is appended to once per progress line: string
	// concatenation re-copied the whole retained window every time.
	log         []byte
	maxLogBytes int64
	finalized   bool
	// terminal is the state the job will report once its record is persisted.
	// It is set by finish and published into status by publishTerminalStatus;
	// until then observers keep seeing the pre-terminal status. See
	// finishProvisionJob for why the two are not the same instant.
	terminal internal.ProcessStatus
}

// provisionRun is the cancellation handle for a provisioning pipeline that is
// currently running, whatever started it: a background job or a blocking
// Provision call. Runs are registered by workspace ID — not by job ID — because
// that is what a destroy addresses, and a blocking provision has no job record
// for it to find. The registry is how Destroy reaches a pipeline's runtime.
type provisionRun struct {
	// job is the background job that owns this run, or nil for a blocking
	// provision. It only feeds the error a failed stop reports.
	job *provisionJob
	// cancel stops the pipeline. The pipeline then removes the runtime it
	// created on its way out (see the deferred teardown in runProvision).
	cancel context.CancelFunc
	// done is closed once the pipeline has returned, which is the moment its
	// runtime is gone. Destroy waits on it so that a 204 never covers a VM that
	// is still booting.
	done chan struct{}
}

// command renders the job's command field for display and the jobs store.
// repoURL is immutable after construction, so no lock is needed.
func (j *provisionJob) command() string {
	if strings.TrimSpace(j.repoURL) == "" {
		return "provision (blank workspace)"
	}
	return "provision " + gitpush.RedactRepoURL(j.repoURL)
}

// appendLog adds one progress line to the job's combined log.
func (j *provisionJob) appendLog(line string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.appendLogLocked(line)
}

// appendLogLocked adds one progress line. Caller must hold j.mu.
func (j *provisionJob) appendLogLocked(line string) {
	rec, err := json.Marshal(processLogRecord{
		TS:     time.Now().UTC().Format(time.RFC3339Nano),
		Stream: "stderr",
		Line:   line,
	})
	if err != nil {
		return
	}
	j.log = append(j.log, rec...)
	j.log = append(j.log, '\n')
	j.compactLogLocked()
}

// logCompactSlack is how far past maxLogBytes the buffer may grow before it is
// compacted. Compacting on every append once the cap is reached would copy the
// retained window per progress line — the same O(n^2) cost in a new costume.
// Growing to 2x and then trimming in place amortises the copy to O(1) per
// append, and the buffer still has a hard ceiling.
const logCompactSlack = 2

// compactLogLocked trims the log to the retained window once it has grown past
// the slack allowance. Caller must hold j.mu.
func (j *provisionJob) compactLogLocked() {
	if j.maxLogBytes <= 0 || int64(len(j.log)) <= logCompactSlack*j.maxLogBytes {
		return
	}
	cut := len(j.log) - int(j.maxLogBytes)
	if i := bytes.IndexByte(j.log[cut:], '\n'); i >= 0 {
		cut += i + 1
	}
	// Copy down in place: re-slicing alone would keep the discarded head
	// referenced and let the backing array grow without bound.
	n := copy(j.log, j.log[cut:])
	j.log = j.log[:n]
}

// finish records the job's terminal state exactly once. It does not publish it:
// the status an observer polls stays pre-terminal until publishTerminalStatus
// runs, which is what finishProvisionJob orders against the store write.
func (j *provisionJob) finish(ws *internal.Workspace, err error, status internal.ProcessStatus) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finalized || isTerminalProcessStatus(j.status) {
		return
	}
	j.finalized = true
	j.terminal = status
	j.endedAt = time.Now()
	j.workspace = ws
	if err != nil {
		j.errMsg = err.Error()
		j.appendLogLocked("error: " + err.Error())
		return
	}
	if ws != nil {
		j.appendLogLocked(fmt.Sprintf("workspace %s ready (%s, %s)", ws.ID, ws.OS, ws.WorkDir))
	}
}

// publishTerminalStatus makes the state finish recorded visible to observers.
// It must only be called once the record has been persisted.
func (j *provisionJob) publishTerminalStatus() {
	j.mu.Lock()
	if j.terminal != "" {
		j.status = j.terminal
	}
	j.mu.Unlock()
}

// effectiveStatusLocked is the state the job is in for the purposes of its
// persisted record: the terminal state as soon as it is decided, even though
// observers still see the pre-terminal status. Caller must hold j.mu.
func (j *provisionJob) effectiveStatusLocked() internal.ProcessStatus {
	if j.terminal != "" {
		return j.terminal
	}
	return j.status
}

// exitCodeLocked reports the job's exit code by status. Caller must hold j.mu.
// A pipeline the daemon itself stopped reports the same conventional codes a
// shell job does (124 timed out, 137 cancelled), so a client cannot tell the
// two kinds of job apart by exit status alone.
func (j *provisionJob) exitCodeLocked() int {
	status := j.effectiveStatusLocked()
	switch status {
	case internal.ProcessSucceeded:
		return 0
	case internal.ProcessTimedOut, internal.ProcessCancelled:
		return exitCodeForTerminal(status)
	}
	if isTerminalProcessStatus(status) {
		return 1
	}
	return 0
}

// lookupProvisionJob returns the tracked provision job for id, if any.
func (b *Backend) lookupProvisionJob(jobID string) (*provisionJob, bool) {
	b.provMu.Lock()
	defer b.provMu.Unlock()
	job, ok := b.provisionJobs[jobID]
	return job, ok
}

// finishProvisionJob records the job's terminal state exactly once, persists it,
// and only then publishes it to observers.
//
// The order is the point. A poll that sees a terminal status returns at once —
// that is the job API's contract — so publishing before the store write leaves a
// window in which the daemon reports the job finished while its record on disk
// still says "running", and in which the record's tail file is created after the
// caller already believes the job is done. Both halves are real:
//
//   - The disk record lags. A restart inside that window recovers a cancelled
//     provision as failed, because RecoverJobs marks any non-terminal provision
//     job failed rather than probing it.
//   - The tail write lands late. jobs.Store.writeTailLocked creates job-logs/
//     and writes a file there, so a caller that cleaned up as soon as the poll
//     returned races it. That is what failed
//     TestDestroyReportsConflictWhenProvisionWillNotStop on OpenBSD with
//     "TempDir RemoveAll cleanup: unlinkat .../job-logs: directory not empty".
func (b *Backend) finishProvisionJob(job *provisionJob, ws *internal.Workspace, err error, status internal.ProcessStatus) {
	job.finish(ws, err, status)
	b.saveProvisionEntry(job)
	job.publishTerminalStatus()
}

// saveProvisionEntry persists a provision job to the host-side store.
func (b *Backend) saveProvisionEntry(job *provisionJob) {
	if b.jobStore == nil {
		return
	}
	command := job.command()
	job.mu.Lock()
	e := jobs.Entry{
		ID:          job.id,
		WorkspaceID: job.workspaceID,
		Command:     command,
		SessionID:   b.sessionID,
		// effectiveStatusLocked, not status: the terminal state is persisted
		// before it is published (see finishProvisionJob).
		Status:    job.effectiveStatusLocked(),
		ExitCode:  job.exitCodeLocked(),
		StartedAt: job.startedAt,
		EndedAt:   job.endedAt,
		// The in-memory log is bounded by --job-log-max-bytes; the persisted
		// tail is capped much lower, like every other retained job tail.
		LogTail: truncateLogTail(string(job.log)),
		Kind:    jobs.KindProvision,
	}
	job.mu.Unlock()
	if err := b.jobStore.Put(e); err != nil {
		logger.Warn("save_provision_job_failed", "job_id", e.ID, "error", err)
	}
}

// reserveSyncProvisionSlot counts a blocking Provision against the daemon-wide
// job limit and the max-workspaces ceiling, and returns the function that
// releases the slot.
//
// Only the backgrounded path used to check these: startProvisionJob enforces
// them, but a caller that never asked to be backgrounded never got that far, so
// N concurrent blocking provisions spawned N runtimes whatever --max-jobs-total
// said, and overshot --capacity-max-workspaces by the number of concurrent
// requests. The check and the increment happen under provMu so two concurrent
// requests cannot both slip past the same slot.
func (b *Backend) reserveSyncProvisionSlot() (func(), error) {
	// Read the live workspace count before taking provMu. Workspaces are only
	// added by a provision that already holds a slot, so live+inflight is
	// conserved and the check stays exact without nesting b.mu under provMu.
	b.mu.RLock()
	live := len(b.workspaces)
	b.mu.RUnlock()

	b.provMu.Lock()
	defer b.provMu.Unlock()

	if b.maxWorkspaces > 0 && live+b.inflightSync >= b.maxWorkspaces {
		logger.Warn("max_workspaces_reached", "live", live, "inflight", b.inflightSync, "limit", b.maxWorkspaces)
		return nil, fmt.Errorf("provisioning refused: %d live + %d in-flight workspaces >= %d limit",
			live, b.inflightSync, b.maxWorkspaces)
	}
	if b.jobLimits.MaxTotal > 0 {
		shellActive, _ := b.activeJobCounts()
		active := shellActive + b.activeProvisionJobsLocked() + b.inflightSync
		if active >= b.jobLimits.MaxTotal {
			return nil, fmt.Errorf("daemon already has %d active job(s); limit is %d", active, b.jobLimits.MaxTotal)
		}
	}

	b.inflightSync++
	var once sync.Once
	return func() {
		once.Do(func() {
			b.provMu.Lock()
			b.inflightSync--
			b.provMu.Unlock()
		})
	}, nil
}

// startProvisionJob generates the workspace ID up front, registers a tracked
// provision job, and runs the whole pipeline in a detached goroutine so it
// survives the calling request being cancelled or the client disconnecting.
// timeout, when > 0, bounds the pipeline and marks it timed_out if exceeded.
func (b *Backend) startProvisionJob(ctx context.Context, spec internal.WorkspaceSpec, timeout time.Duration) (*provisionJob, error) {
	wsID, err := generateWorkspaceID()
	if err != nil {
		return nil, err
	}
	jobID, err := generateID("prov")
	if err != nil {
		return nil, err
	}

	// The pipeline's context is created before the job is published, so a
	// destroy that finds the job in the map always has a cancel function to
	// call. WithoutCancel because a provision deliberately outlives the request
	// that started it: only a timeout or an explicit destroy may stop it.
	base := context.WithoutCancel(ctx)
	var jobCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		jobCtx, cancel = context.WithTimeout(base, timeout)
	} else {
		jobCtx, cancel = context.WithCancel(base)
	}

	job := &provisionJob{
		id:          jobID,
		workspaceID: wsID,
		repoURL:     spec.RepoURL,
		status:      internal.ProcessQueued,
		startedAt:   time.Now(),
		maxLogBytes: b.jobLimits.MaxLogBytes,
	}
	run := &provisionRun{job: job, cancel: cancel, done: make(chan struct{})}

	// Provisioning pipelines count against the daemon-wide job limit (they did
	// not before, so async provisions could spawn unbounded runtimes). Check
	// and insert under provMu so two concurrent provisions cannot both slip
	// past the same slot. activeJobCounts only nests procMu under provMu;
	// no path takes them in the opposite order.
	b.provMu.Lock()
	if b.jobLimits.MaxTotal > 0 {
		shellActive, _ := b.activeJobCounts()
		provActive := b.activeProvisionJobsLocked()
		active := shellActive + provActive + b.inflightSync
		if active >= b.jobLimits.MaxTotal {
			b.provMu.Unlock()
			// The job never started, so nothing else will ever cancel it.
			cancel()
			return nil, fmt.Errorf("daemon already has %d active job(s); limit is %d", active, b.jobLimits.MaxTotal)
		}
	}
	if b.provisionJobs == nil {
		b.provisionJobs = make(map[string]*provisionJob)
	}
	b.provisionJobs[jobID] = job
	// Published under the same lock as the job, so a destroy cannot slip into
	// the gap and find the job without its cancellation handle.
	b.registerProvisionRunLocked(wsID, run)
	b.provMu.Unlock()

	b.saveProvisionEntry(job)

	go func() {
		// Declared first so it runs last: done must not close until the
		// terminal status has been recorded (the panic handler below is one of
		// the recorders), because a destroy that waits on it then reports the
		// workspace gone. Unregistering can come earlier: by the time any of
		// these run, runProvision has returned and the runtime is already gone.
		defer close(run.done)
		defer b.unregisterProvisionRun(wsID, run)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				logger.Warn("provision_panicked", "workspace_id", job.workspaceID, "panic", r)
				b.finishProvisionJob(job, nil, fmt.Errorf("provisioning panicked: %v", r), internal.ProcessFailed)
			}
		}()
		job.mu.Lock()
		job.status = internal.ProcessRunning
		job.mu.Unlock()
		b.saveProvisionEntry(job)

		ws, err := b.runProvision(jobCtx, wsID, spec, job.appendLog)
		// Check the context before trusting a nil error: the pipeline's
		// install and post-create steps tolerate ordinary failures, so a
		// deadline that fires mid-install surfaces as a warning and a nil
		// return. A provision that ran out of time is a timeout, not a
		// success, whatever runProvision reported.
		switch {
		case errors.Is(jobCtx.Err(), context.DeadlineExceeded):
			logger.Warn("provision_timed_out", "workspace_id", job.workspaceID, "timeout", timeout)
			b.finishProvisionJob(job, nil, fmt.Errorf("provisioning timed out after %s", timeout), internal.ProcessTimedOut)
		case errors.Is(jobCtx.Err(), context.Canceled):
			// Cancelled, not failed: a destroy (or a shutdown) asked for this,
			// and a client must be able to tell the two apart. The exit code
			// reported for it is the conventional 137 (see exitCodeLocked).
			logger.Warn("provision_cancelled", "workspace_id", job.workspaceID)
			b.finishProvisionJob(job, nil, fmt.Errorf("provisioning cancelled: %w", jobCtx.Err()), internal.ProcessCancelled)
		case err != nil:
			logger.Warn("provision_failed", "workspace_id", job.workspaceID, "error", err)
			b.finishProvisionJob(job, nil, err, internal.ProcessFailed)
		default:
			b.finishProvisionJob(job, ws, nil, internal.ProcessSucceeded)
		}
	}()

	return job, nil
}

// activeProvisionJobsLocked counts provision pipelines that have not reached a
// terminal state. Caller must hold provMu.
func (b *Backend) activeProvisionJobsLocked() int {
	n := 0
	for _, job := range b.provisionJobs {
		job.mu.Lock()
		active := !isTerminalProcessStatus(job.status)
		job.mu.Unlock()
		if active {
			n++
		}
	}
	return n
}

// registerProvisionRunLocked publishes a running pipeline under its workspace
// ID. Caller must hold provMu.
func (b *Backend) registerProvisionRunLocked(workspaceID string, run *provisionRun) {
	if b.provisionRuns == nil {
		b.provisionRuns = make(map[string]*provisionRun)
	}
	b.provisionRuns[workspaceID] = run
}

// unregisterProvisionRun withdraws a pipeline's cancellation handle. It only
// removes the entry if it is still this run's, so a later run for the same
// workspace ID cannot be unregistered by an earlier one.
func (b *Backend) unregisterProvisionRun(workspaceID string, run *provisionRun) {
	b.provMu.Lock()
	if current, ok := b.provisionRuns[workspaceID]; ok && current == run {
		delete(b.provisionRuns, workspaceID)
	}
	b.provMu.Unlock()
}

// activeProvisionRun returns the pipeline currently provisioning a workspace,
// if any. A workspace whose pipeline is in flight is not in b.workspaces yet,
// so this is the only handle anything has on its runtime.
func (b *Backend) activeProvisionRun(workspaceID string) (*provisionRun, bool) {
	b.provMu.Lock()
	defer b.provMu.Unlock()
	run, ok := b.provisionRuns[workspaceID]
	return run, ok
}

// provisionRollbackBudget is how long a rolling-back pipeline may spend tearing
// its runtime down (see rollbackProvision). It is the inner bound, not the
// outer one: a destroy that waits for the pipeline must outlast it.
const provisionRollbackBudget = 60 * time.Second

// defaultDestroyProvisionGrace bounds how long a destroy waits for an in-flight
// provisioning pipeline to stop.
//
// It must exceed the pipeline's own teardown budget, not the runtime's boot
// time. Cancelling a pipeline does not stop it instantly: the interrupt has to
// propagate into the plugin, the plugin has to unwind, and rollbackProvision
// gives that unwind provisionRollbackBudget to complete. A grace shorter than
// that would return 409 during an ordinary, healthy rollback — the destroy
// would report "would not stop" about a pipeline that was stopping exactly as
// designed. The margin covers delivering the interrupt and the final bookkeeping.
//
// The plugins make this concrete: openbsd-vmd's destroy polls for up to its
// openbsd-vm-stop-timeout (30s default), and proxmox-lxc bounds its stop and
// delete task waits by its boot timeout (300s default). An operator on such a
// host should raise --destroy-provision-grace accordingly; exceeding it yields a
// 409 that names the job, not a false success.
const defaultDestroyProvisionGrace = provisionRollbackBudget + 30*time.Second

// provisionCancelGrace reports the destroy grace period, defaulting when the
// backend was built without one.
func (b *Backend) provisionCancelGrace() time.Duration {
	if b.destroyProvisionGrace > 0 {
		return b.destroyProvisionGrace
	}
	return defaultDestroyProvisionGrace
}

// stopProvisionForDestroy cancels the workspace's in-flight provisioning
// pipeline and waits for it to finish, so that by the time Destroy returns the
// runtime that pipeline created is gone.
//
// This is the destroy-during-provision case. Such a workspace has no entry in
// b.workspaces — the pipeline only registers it once it is fully provisioned —
// and its runtime is owned by the pipeline, which tears the runtime down itself
// when it observes the cancellation (the deferred teardown in runProvision).
// So the only correct destroy is: stop the pipeline, then wait for that
// teardown. Reporting success without waiting is how a VM used to be left
// running behind a 204.
//
// The wait is bounded. A plugin that ignores the interrupt must not hold the
// DELETE open, so after the grace period the caller gets a
// *internal.ProvisionStopTimeoutError — a 409 naming the job to poll — rather
// than a success that is not yet true.
func (b *Backend) stopProvisionForDestroy(ctx context.Context, workspaceID string) error {
	run, ok := b.activeProvisionRun(workspaceID)
	if !ok {
		return nil
	}

	jobID := ""
	if run.job != nil {
		jobID = run.job.id
	}

	grace := b.provisionCancelGrace()
	logger.Info("destroy_cancels_provision", "workspace_id", workspaceID, "job_id", jobID, "grace", grace)
	run.cancel()

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-run.done:
	case <-timer.C:
		logger.Warn("destroy_provision_stop_timeout", "workspace_id", workspaceID, "job_id", jobID, "grace", grace)
		return &internal.ProvisionStopTimeoutError{WorkspaceID: workspaceID, JobID: jobID, Grace: grace}
	case <-ctx.Done():
		// The caller gave up. The cancellation has been delivered and the
		// pipeline will finish on its own, but nobody waited to see it, so
		// reporting a successful destroy would be a claim this call cannot
		// make.
		logger.Warn("destroy_provision_stop_abandoned", "workspace_id", workspaceID, "job_id", jobID, "error", ctx.Err())
		return &internal.ProvisionStopTimeoutError{WorkspaceID: workspaceID, JobID: jobID, Grace: grace}
	}

	logger.Info("destroy_provision_stopped", "workspace_id", workspaceID, "job_id", jobID)
	// The pipeline removed its own state entry and host directory while rolling
	// back; drop the in-memory job record so it does not outlive the workspace.
	// The persisted record follows the same retention rule as any other job.
	b.forgetProvisionJobsForWorkspace(workspaceID)
	return nil
}

// awaitProvisionJob blocks until a provision job finishes or waitSeconds
// elapses. If it finishes inline it returns the workspace; otherwise it
// returns the job_id so the caller can poll.
func (b *Backend) awaitProvisionJob(ctx context.Context, job *provisionJob, waitSeconds int) (*internal.ProvisionResult, error) {
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	for {
		job.mu.Lock()
		status := job.status
		ws := job.workspace
		errMsg := job.errMsg
		job.mu.Unlock()

		if isTerminalProcessStatus(status) {
			if status == internal.ProcessSucceeded && ws != nil {
				return &internal.ProvisionResult{WorkspaceID: ws.ID, Workspace: ws, Status: status}, nil
			}
			if errMsg == "" {
				errMsg = string(status)
			}
			return nil, fmt.Errorf("provisioning failed: %s", errMsg)
		}

		if !time.Now().Before(deadline) {
			logger.Info("provision_promoted", "workspace_id", job.workspaceID, "job_id", job.id, "wait_seconds", waitSeconds)
			return &internal.ProvisionResult{WorkspaceID: job.workspaceID, JobID: job.id, Status: status}, nil
		}

		select {
		case <-ctx.Done():
			// The provision survives client cancellation by design
			// (WithoutCancel). Return the reserved workspace and job IDs so a
			// caller that still receives this result can poll instead of
			// retrying and provisioning a duplicate.
			logger.Info("provision_client_cancelled", "workspace_id", job.workspaceID,
				"job_id", job.id, "error", ctx.Err())
			return &internal.ProvisionResult{WorkspaceID: job.workspaceID, JobID: job.id, Status: status}, nil
		case <-time.After(execPromotePollInterval):
		}
	}
}

// provisionJobStatus renders a provision job's status for the job API, in the
// same shape as a shell job. The workspace is attached once the job succeeds.
func (b *Backend) provisionJobStatus(job *provisionJob, cursor string) *internal.ProcessStatusResult {
	cur := parseProcessCursor(cursor)

	// The tail is copied while the lock is held. j.log is a byte slice that
	// compactLogLocked rewrites in place, so handing the slice to a reader and
	// copying it afterwards would read bytes another goroutine is moving.
	job.mu.Lock()
	status := job.status
	ws := job.workspace
	exitCode := job.exitCodeLocked()
	command := job.command()
	var tail string
	if !cur.done && cur.outOffset < int64(len(job.log)) {
		tail = string(job.log[cur.outOffset:])
		cur.outOffset = int64(len(job.log))
	}
	job.mu.Unlock()

	var output string
	if !cur.done {
		output = tail
		if isTerminalProcessStatus(status) {
			output += exitLogRecord(exitCode)
			cur = processCursor{done: true}
		}
	}

	result := &internal.ProcessStatusResult{
		ProcessInfo: internal.ProcessInfo{
			ID:       job.id,
			Command:  command,
			Status:   status,
			ExitCode: exitCode,
		},
		Output: output,
		Cursor: cur.String(),
	}
	if status == internal.ProcessSucceeded {
		result.Workspace = ws
	}
	return result
}

// effectiveProvisionTimeout combines a per-request timeout with the daemon
// default, returning the request's value when set, otherwise the daemon's. It
// also applies --job-max-runtime, which is documented as a daemon-wide cap on
// any background job (including provisioning pipelines).
func (b *Backend) effectiveProvisionTimeout(requested int) time.Duration {
	d := b.provisionTimeout
	if requested > 0 {
		d = time.Duration(requested) * time.Second
	}
	if b.jobLimits.MaxRuntime > 0 && (d <= 0 || b.jobLimits.MaxRuntime < d) {
		d = b.jobLimits.MaxRuntime
	}
	return d
}

// Provision creates a new workspace from the given request.
//
// With no backgrounding requested it blocks and returns the finished
// workspace, exactly as before. With wait_seconds (or --provision-wait-seconds)
// it blocks for that long and, if the pipeline is still running, returns a
// job_id. With async it returns a job_id immediately. In both backgrounded
// cases the caller polls GetProcessStatus (the job API), whose terminal
// response carries the finished workspace.
//
// Whatever the shape, the pipeline is registered as a run for its workspace ID,
// so Destroy can cancel it and wait for the runtime to be removed (see
// stopProvisionForDestroy). A provision that loses that race fails here and
// returns no workspace.
func (b *Backend) Provision(ctx context.Context, req internal.ProvisionRequest) (*internal.ProvisionResult, error) {
	if err := b.validateProvision(req.WorkspaceSpec); err != nil {
		return nil, err
	}

	wait := req.WaitSeconds
	if wait <= 0 {
		wait = b.provisionWaitSeconds
	}

	// No backgrounding requested: preserve the original blocking behavior,
	// but take a slot first so it counts against the same limits as a
	// backgrounded provision.
	if !req.Async && wait <= 0 {
		release, err := b.reserveSyncProvisionSlot()
		if err != nil {
			return nil, err
		}
		defer release()
		wsID, err := generateWorkspaceID()
		if err != nil {
			return nil, err
		}
		// A blocking provision owns its runtime just as a background job does,
		// but it has no job record for a destroy to find, so register the run
		// before the pipeline starts. The context stays derived from the
		// request's: a caller that hangs up still abandons the provision (and
		// now gets the runtime rolled back rather than leaked), and a destroy
		// can stop it early.
		provCtx, cancel := context.WithCancel(ctx)
		run := &provisionRun{cancel: cancel, done: make(chan struct{})}
		b.provMu.Lock()
		b.registerProvisionRunLocked(wsID, run)
		b.provMu.Unlock()
		defer b.unregisterProvisionRun(wsID, run)
		defer close(run.done)
		defer cancel()

		ws, err := b.runProvision(provCtx, wsID, req.WorkspaceSpec, nil)
		if err != nil {
			return nil, err
		}
		return &internal.ProvisionResult{WorkspaceID: ws.ID, Workspace: ws, Status: internal.ProcessSucceeded}, nil
	}

	job, err := b.startProvisionJob(ctx, req.WorkspaceSpec, b.effectiveProvisionTimeout(req.TimeoutSeconds))
	if err != nil {
		return nil, err
	}
	if req.Async {
		logger.Info("provision_async", "workspace_id", job.workspaceID, "job_id", job.id)
		job.mu.Lock()
		status := job.status
		job.mu.Unlock()
		return &internal.ProvisionResult{WorkspaceID: job.workspaceID, JobID: job.id, Status: status}, nil
	}
	return b.awaitProvisionJob(ctx, job, wait)
}

// rollbackProvision tears down a runtime that was created but never became a
// usable workspace, so a failed or timed-out pipeline does not leave a running
// container behind. The destroy runs on a context detached from the caller's
// (which is usually already cancelled). If the destroy fails, the state entry
// is kept so the runtime stays discoverable as a leftover rather than leaking
// untracked, and the workspace's files are handed back to their original owner.
//
// The returned error is the destroy failure, if any; the caller decides whether
// to report it alongside its own.
func (b *Backend) rollbackProvision(ctx context.Context, handle *runtime.RuntimeHandle, wsID string) error {
	destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), provisionRollbackBudget)
	defer cancel()
	// Re-own the working copy while the runtime is still alive so the host
	// directory can be removed below.
	previousOwner := b.adoptWorkspaceHostDir(destroyCtx, handle, handle.WorkspaceHostDir, wsID)
	if err := b.provisioner.Destroy(destroyCtx, handle); err != nil {
		logger.Warn("provision_rollback_destroy_failed", "workspace_id", wsID, "error", err)
		b.restoreWorkspaceHostDirOwner(destroyCtx, handle, previousOwner, wsID)
		return err
	}
	b.removeWorkspaceHostDir(handle.WorkspaceHostDir, wsID)
	if err := b.stateStore.Remove(wsID); err != nil {
		logger.Warn("state_store_remove_failed", "workspace_id", wsID, "error", err)
	}
	return nil
}

// validateProvision performs the cheap, request-time gates that must fail
// fast — before a job is started — rather than surfacing inside the
// background pipeline.
func (b *Backend) validateProvision(spec internal.WorkspaceSpec) error {
	// Max-workspaces gate: refuse once the number of live workspaces hits
	// the configured ceiling. This applies to every provision — blank or
	// otherwise — so it runs before the blank-repo early return below.
	// Best-effort like the host-resource checks: it is sampled at the top of
	// Provision, before any work is done, so a burst of concurrent requests
	// can briefly overshoot by the number of in-flight provisions.
	if b.maxWorkspaces > 0 {
		b.mu.RLock()
		live := len(b.workspaces)
		b.mu.RUnlock()
		// Count provisions already in flight: they will each add a workspace,
		// and without them a burst of concurrent requests all see the same
		// pre-burst count and all pass. The authoritative check is the slot
		// reservation, which is atomic with the increment; this one exists to
		// fail fast before any work is done.
		b.provMu.Lock()
		inflight := b.inflightSync
		b.provMu.Unlock()
		if live+inflight >= b.maxWorkspaces {
			logger.Warn("max_workspaces_reached", "live", live, "inflight", inflight, "limit", b.maxWorkspaces)
			return fmt.Errorf("provisioning refused: %d live + %d in-flight workspaces >= %d limit", live, inflight, b.maxWorkspaces)
		}
	}

	// Capacity gate: refuse before cloning or touching any runtime so a
	// host under pressure does not accumulate more work. This is the single
	// choke point every provisioner (container, jail, VM, directory) goes
	// through, so it must run before the blank-repo early return below —
	// otherwise a blank workspace bypasses every capacity threshold.
	if b.capacityChecker != nil {
		if err := b.capacityChecker.Check(); err != nil {
			logger.Warn("capacity_check_failed", "ref", spec.Ref, "error", err)
			return err
		}
	}

	// A blank repo means there is nothing to clone, so no forge auth is needed.
	if strings.TrimSpace(spec.RepoURL) == "" {
		return nil
	}
	// Validate the URL before starting a provision job, so an unsafe or
	// credential-bearing URL is rejected before it can be written into the
	// jobs store or any log.
	if err := gitpush.ValidateRepoURL(spec.RepoURL); err != nil {
		return err
	}
	// Public repositories can be pulled without forge auth; anything else
	// (including an SSH URL) needs forge authentication to clone.
	// We should be able to provision a blank workspace without any forge auth,
	// so only check the repo URL.
	if b.gitPushConfig.AuthMode == "" && spec.RepoURL != "" && !isPublicRepo(spec.RepoURL) {
		return fmt.Errorf("repository provisioning is unavailable: no forge authentication is configured")
	}

	// Do not reject a read-only provision just because the URL's transport
	// differs from the push auth mode: an anonymous HTTPS clone is valid even
	// when the daemon pushes over SSH. Surface the eventual push mismatch now
	// so it is not discovered only after the workspace is prepared.
	if b.gitPushConfig.AuthMode != "" {
		if resolved, err := gitpush.ResolvePushRepoURL(b.gitPushConfig, spec.RepoURL); err != nil {
			logger.Warn("push_url_mismatch",
				"repo_url", gitpush.RedactRepoURL(spec.RepoURL),
				"auth_mode", string(b.gitPushConfig.AuthMode),
				"policy", string(b.gitPushConfig.PushURLPolicy),
				"error", err)
		} else if resolved != spec.RepoURL {
			logger.Info("push_url_will_convert",
				"repo_url", gitpush.RedactRepoURL(spec.RepoURL),
				"push_url", gitpush.RedactRepoURL(resolved),
				"auth_mode", string(b.gitPushConfig.AuthMode))
		}
	}

	return nil
}

// runProvision is the provisioning pipeline itself. wsID is chosen by the
// caller so a background job can report the eventual workspace ID before the
// pipeline finishes. progress, when non-nil, receives human-readable stage
// updates for a background job's log.
func (b *Backend) runProvision(ctx context.Context, wsID string, spec internal.WorkspaceSpec, progress func(string)) (ws *internal.Workspace, err error) {
	emit := func(stage, format string, args ...interface{}) {
		msg := fmt.Sprintf(format, args...)
		logger.Info("provision_progress", "workspace_id", wsID, "stage", stage)
		if progress != nil {
			progress(msg)
		}
	}

	logger.Info("provision_start", "workspace_id", wsID, "repo_configured", spec.RepoURL != "", "ref", spec.Ref)
	emit("start", "provisioning workspace %s", wsID)

	// Clone repo to temp directory for detection
	tmpDir, err := os.MkdirTemp("", "wsd-repo-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// Clone only when a repository was requested. An empty directory is a
	// supported blank workspace and is detected as such below.
	blankRepo := false
	if strings.TrimSpace(spec.RepoURL) != "" {
		emit("clone", "cloning %s (ref %q)", gitpush.RedactRepoURL(spec.RepoURL), spec.Ref)
		empty, err := cloneRepo(ctx, tmpDir, spec.RepoURL, spec.Ref, b.gitPushConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to clone repo: %w", err)
		}
		blankRepo = empty
		if empty {
			// A repository with no commits is not a provisioning failure: the
			// clone succeeded and origin is configured, so the agent can create
			// the first commit and push it. Report the emptiness instead of
			// erroring, and let the caller tell the agent (see blank_repo in
			// the prepare response).
			emit("blank_repo", "repository %s is empty (no commits); provisioned an empty working copy", gitpush.RedactRepoURL(spec.RepoURL))
		} else {
			emit("clone_complete", "clone complete")
		}
	} else {
		emit("blank_workspace", "blank workspace requested (no repository)")
	}

	// Detect environment
	detector := detect.NewDetector()
	profile, err := detector.Detect(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("environment detection failed: %w", err)
	}

	// Caller-supplied overrides win over detection. This is the escape hatch
	// for repos that cannot be auto-detected (or should not be): the caller
	// pins the image/language/install command explicitly.
	if len(spec.EnvOverrides) > 0 {
		profile = detect.ApplyOverrides(profile, spec.EnvOverrides)
		logger.Info("env_overrides_applied", "workspace_id", wsID, "language", profile.Language)
	}

	// Append administrator-authored hints last, so the agent sees the
	// environment-specific facts (escalation policy, preinstalled tools, ...)
	// that detection cannot know.
	if b.provisioningHints != "" && profile != nil {
		if profile.Notes != "" {
			profile.Notes += "\n"
		}
		profile.Notes += b.provisioningHints
		logger.Info("provisioning_hints_applied", "workspace_id", wsID)
	}

	// Dependency caching is intentionally not used here: the cache manager
	// operates on host paths, while install commands run inside the runtime,
	// so there is no safe way to copy the installed artifacts into it with the
	// current transport. Reporting a cache hit here would skip installs
	// against an empty directory and leave workspaces missing dependencies.
	const cacheHit = false
	var cacheMount string

	logger.Info("pulling_base_image", "image", profile.BaseImage)
	emit("provisioner_start", "detected environment %q; provisioning %s runtime", profile.Language, b.provisioner.Name())

	// Provision the runtime. This is lifecycle-only: create+start the
	// container and hand back a normalized handle. Everything after this
	// (copying the repo in, running install/post-create, cutting network
	// access) is generic orchestration done through the handle's Transport.
	// The backing runtime gets its own random identity, distinct from the
	// public workspace ID. Process/jail/zone runtimes name host-visible
	// resources after it, so a workspace cannot discover another workspace's
	// public ID by enumerating local accounts or resources.
	instanceID, err := generateID("ac")
	if err != nil {
		return nil, err
	}

	// The host directory the plugin will create for this instance, if any. Core
	// computes it here because core is what has to remove it after the runtime
	// is gone (see hostdir.go); a bad base path disables the removal rather
	// than failing the provision, since the workspace itself is still usable.
	hostDir, err := workspaceHostDir(b.workspaceBasePath, instanceID)
	if err != nil {
		logger.Warn("workspace_host_dir_invalid", "workspace_id", wsID, "base_path", b.workspaceBasePath, "error", err)
		hostDir = ""
	}

	repoPath := "/workspace/repo"
	handle, err := b.provisioner.Provision(ctx, runtime.ProvisionSpec{
		WorkspaceID:       wsID,
		InstanceID:        instanceID,
		Image:             profile.BaseImage,
		WorkDir:           repoPath,
		CacheMountPath:    cacheMount,
		WorkspaceBasePath: b.workspaceBasePath,
		Interface:         spec.Interface,
		IP4Address:        spec.IP4Address,
	})
	if err != nil {
		return nil, err
	}
	handle.WorkspaceHostDir = hostDir
	emit("runtime_ready", "runtime %s ready", handle.OS)

	// From here on the runtime exists, so every return that does not end in a
	// registered workspace must tear it down. Doing it in one place rather than
	// at each failure site is what makes the guarantee unconditional: a
	// cancelled pipeline, a deadline, a copy error and a panic all leave by the
	// same door. Destroy relies on exactly this — it cancels the pipeline and
	// waits for this function to return, then reports the workspace gone — so a
	// failure path that skipped the teardown would make that report a lie.
	//
	// The teardown itself runs on a context detached from ctx
	// (rollbackProvision), because cancellation is the case it has to work in.
	registered := false
	defer func() {
		if registered {
			return
		}
		// A destroy failure is reported alongside the pipeline's own error: the
		// state entry is kept in that case, so the runtime stays discoverable as
		// a leftover instead of leaking untracked.
		if destroyErr := b.rollbackProvision(ctx, handle, wsID); destroyErr != nil {
			if err != nil {
				err = fmt.Errorf("%w (rollback destroy also failed: %v)", err, destroyErr)
			} else {
				err = fmt.Errorf("rollback destroy failed: %w", destroyErr)
			}
		}
	}()

	// The base image only means something to container runtimes. A jail,
	// zone, VM, or process runtime populates its environment from its own
	// source (release, template, disk image, or the host OS) and ignores
	// Image, so blank it rather than leak a container image reference to the
	// agent (which misleads it into thinking it runs in that image).
	if profile != nil && handle.Isolation != runtime.IsolationContainer {
		profile.BaseImage = ""
	}

	// The runtime OS is only known once we've provisioned it. Fill in the
	// system-level package manager now so the profile handed back to the
	// agent distinguishes "no project package manager" (PackageManager
	// "none") from "no way to install anything" (which is never true).
	if profile != nil && profile.SystemPackageManager == "" {
		profile.SystemPackageManager, profile.SystemInstallCommand = systemPackageCommands(handle.OS, profile.BaseImage)
	}

	// Record this container in the state file now, before any of the
	// slower steps below run. If this process gets killed or aborted
	// partway through provisioning, the container still ends up tracked
	// as a leftover on the next startup instead of vanishing into
	// `docker ps -a` with no link back to why it exists.
	containerName := fmt.Sprintf("wsd-%s", wsID)
	if err := b.stateStore.Add(state.Entry{
		WorkspaceID:    wsID,
		ContainerID:    handle.NativeID,
		ContainerName:  containerName,
		SessionID:      b.sessionID,
		RepoURL:        spec.RepoURL,
		Ref:            spec.Ref,
		EnvOverrides:   spec.EnvOverrides,
		Interface:      spec.Interface,
		IP4Address:     spec.IP4Address,
		Profile:        profile,
		CacheHit:       cacheHit,
		CreatedAt:      time.Now(),
		LastAccessedAt: time.Now(),
		WorkDir:        handle.WorkDir,
		OS:             string(handle.OS),
		// Recorded so the host directory can still be found and removed for a
		// leftover from a previous daemon run, whose handle is gone.
		WorkspaceHostDir: handle.WorkspaceHostDir,
	}); err != nil {
		logger.Warn("state_store_add_failed", "workspace_id", wsID, "error", err)
	}

	// Copy repo into the runtime
	emit("repository_copy", "copying repository into %s", handle.WorkDir)
	if err := handle.Transport.CopyDirIn(ctx, tmpDir, handle.WorkDir); err != nil {
		return nil, fmt.Errorf("failed to copy repo: %w", err)
	}

	// Give runtimes whose base environment lacks a package manager or common
	// tooling a chance to prepare themselves (e.g. a FreeBSD jail bootstraps
	// pkg and installs git). Runs while the network is still attached; a
	// failure is non-fatal.
	if bs, ok := handle.Transport.(runtime.Bootstrapper); ok {
		emit("runtime_bootstrap", "bootstrapping runtime")
		if err := bs.Bootstrap(ctx, handle.WorkDir); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("runtime bootstrap interrupted: %w", ctxErr)
			}
			logger.Warn("runtime_bootstrap_failed", "workspace_id", wsID, "error", err)
		} else {
			logger.Info("runtime_bootstrap_complete", "workspace_id", wsID)
		}
	}

	// A working copy owned by the daemon's host uid is one git refuses to touch
	// inside the runtime, and the failure only shows up on the agent's first git
	// command. Checked after bootstrap, which is where a runtime that does not
	// ship git installs it, and only when there is a repository to check.
	if strings.TrimSpace(spec.RepoURL) != "" {
		emit("repo_ownership", "checking that git accepts the working copy")
		if err := ensureRepoUsable(ctx, handle, wsID); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("repository ownership check interrupted: %w", ctxErr)
			}
			return nil, err
		}
	}

	// Run install command if not cache hit
	if !cacheHit && profile.InstallCommand != "" {
		emit("dependency_install", "installing dependencies: %s", profile.InstallCommand)
		if _, err := handle.Transport.Exec(ctx, []string{"sh", "-c", profile.InstallCommand}, handle.WorkDir, nil); err != nil {
			// A genuine non-zero exit is tolerated: the agent can install what
			// the project needs itself. A cancelled or expired context is not
			// — the install never ran to completion, so reporting the
			// workspace as ready would be a lie.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("dependency install interrupted: %w", ctxErr)
			}
			logger.Warn("install_failed", "workspace_id", wsID, "error", err)
			// Continue anyway - agent can handle install failures
		} else {
			logger.Info("install_complete", "workspace_id", wsID)
		}
	}

	// Run post-create command if specified
	if profile.PostCreateCommand != "" {
		emit("post_create", "running post-create: %s", profile.PostCreateCommand)
		if _, err := handle.Transport.Exec(ctx, []string{"sh", "-c", profile.PostCreateCommand}, handle.WorkDir, nil); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("post-create interrupted: %w", ctxErr)
			}
			logger.Warn("post_create_failed", "workspace_id", wsID, "error", err)
		}
	}

	// The pipeline's remaining steps use non-cancellable contexts, so a
	// deadline that fired during install/post-create would otherwise be
	// swallowed here. Stop before registering a workspace that was never
	// fully provisioned, and tear down the runtime so a timed-out provision
	// does not leave a running container behind.
	if err := ctx.Err(); err != nil {
		// The deferred teardown above removes the runtime; the deadline is the
		// error worth reporting to the caller.
		return nil, fmt.Errorf("provisioning did not complete: %w", err)
	}

	// Provisioning (clone was done on the host; install/post-create ran
	// above with network attached) is complete, so cut network access now.
	// From this point on the workspace is network-off by default; Exec()
	// reattaches only for the duration of a call that explicitly sets
	// AllowNetwork.
	detachNetwork(ctx, handle.Transport, wsID)

	ws = &internal.Workspace{
		ID:        wsID,
		Spec:      spec,
		Profile:   profile,
		CacheHit:  cacheHit,
		BlankRepo: blankRepo,
		OS:        string(handle.OS),
		WorkDir:   handle.WorkDir,
		CreatedAt: time.Now(),
	}

	b.mu.Lock()
	wsState := &workspaceState{
		workspace: ws,
		handle:    handle,
		secrets:   make(map[string]int),
	}
	// A runtime reached over the network (openbsd-vmd) cannot stay isolated and
	// still be administered; from here on every transport operation reattaches
	// the network for its own duration.
	handle.Transport = wrapTransportForNetwork(wsState, wsID)
	b.workspaces[wsID] = wsState
	b.mu.Unlock()
	registered = true

	logger.Info("provision_complete", "workspace_id", wsID, "cache_hit", cacheHit)
	return ws, nil
}
