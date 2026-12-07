package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// jobRuntimeDir prefixes the directory that holds one workspace's
// background-job state: the supervisor script plus one directory per job. /tmp
// is writable on every supported runtime (Linux containers, FreeBSD jails,
// OpenBSD VMs) and sits outside the repo, so job files never appear in git
// status.
const jobRuntimeDir = "/tmp/.wsd-jobs"

// workspaceJobDir returns the job directory for one workspace:
// /tmp/.wsd-jobs-<workspace-id>.
//
// The workspace id is part of the path, not just the job id, because on a
// runtime whose workspaces are separate Unix accounts (netbsd-account) /tmp is
// shared between them while each one has its own uid. A single shared directory
// is created by whichever workspace runs a job first, owned 0755 by that
// account; the next workspace cannot write into it, and its first background
// job fails with "permission denied" writing the supervisor script. Keeping one
// directory per workspace means each is created and owned by the account that
// uses it, and nothing is renamed over a file another account owns.
func workspaceJobDir(workspaceID string) string {
	return jobRuntimeDir + "-" + workspaceID
}

// supervisorPath returns the absolute path of the supervisor script for a job.
//
// It lives inside the job's own directory rather than in a path shared by every
// job in the workspace: a shared script has to be rewritten on each launch, and
// replacing a file owned by another account fails even in a world-writable
// sticky directory. Per-job copies also make the launch's temp-file-then-rename
// unnecessary, since no other process ever reads this one.
func supervisorPath(jobDir string) string {
	return jobDir + "/supervisor.sh"
}

// jobStartTimeout is how long a job may sit with no pid file before it is
// treated as failed to start (e.g. the shim could not exec).
const jobStartTimeout = 15 * time.Second

// jobKillGrace is how long KillProcess waits after SIGTERM before sending
// SIGKILL to the job's process group.
const jobKillGrace = 3 * time.Second

// Conventional exit codes reported for jobs that the daemon terminated itself
// rather than one that exited on its own (see signal(7) and timeout(1)).
const (
	exitCodeTimedOut  = 124
	exitCodeCancelled = 137
)

// exitCodeForTerminal returns the exit code to record when the daemon forces a
// job into the given terminal status.
func exitCodeForTerminal(status internal.ProcessStatus) int {
	switch status {
	case internal.ProcessTimedOut:
		return exitCodeTimedOut
	case internal.ProcessCancelled:
		return exitCodeCancelled
	default:
		return 1
	}
}

// maxProcessReadBytes caps how much output a single status read pulls out of
// the runtime, so one poll cannot return an unbounded amount. Polling
// continues from the returned cursor.
const maxProcessReadBytes = 256 * 1024

// maxRetainedLogTailBytes hard-caps the log tail the daemon keeps for a
// finished job. The per-stream runtime cap (--job-log-max-bytes) bounds what a
// job may write inside its runtime; this bounds what the daemon holds in
// memory and rewrites to the host-side store. It is deliberately far smaller
// than the runtime cap: a retained tail is a diagnostic sample, not a copy of
// the job's output.
const maxRetainedLogTailBytes = 64 * 1024

// jobSupervisorScript runs a background command detached, capturing its
// stdout/stderr to files and recording its pid, exit code and terminal
// status. It is deliberately POSIX sh so it runs unmodified on Linux (busybox
// or GNU userland), FreeBSD and OpenBSD.
//
// Usage: supervisor.sh JOB_DIR COMMAND DETACHED LOG_LIMIT
//
// DETACHED is "1" when the caller started this script in its own session via
// setsid(1), in which case the script's own PID is its process-group ID and is
// recorded in "pgid" so the whole group can be signalled at once. When
// setsid(1) is unavailable the script enables job control so the command leads
// its own process group and records that group in "pgid" too; if the shell
// cannot do that it records no pgid and cancellation falls back to signalling
// the recorded pid.
//
// LOG_LIMIT is the maximum bytes written per stream (0 = unlimited). Output is
// passed through a tiny reader that keeps draining the pipe after the limit so
// a runaway job can neither fill the filesystem nor block on a full pipe. The
// limit is a byte budget for the whole stream, not a line count: a line that
// would cross it is truncated to the room left, so one very long line cannot
// carry the file past the cap.
const jobSupervisorScript = `#!/bin/sh
# mcwsd background job supervisor. Runs COMMAND detached, capturing its stdout
# and stderr, then records the exit code and terminal status. POSIX sh only.
jobdir=$1
cmd=$2
detached=$3
limit=${4:-0}

mkdir -p "$jobdir" 2>/dev/null
: > "$jobdir/stdout"
: > "$jobdir/stderr"
rm -f "$jobdir/exit_code" "$jobdir/status" "$jobdir/pid" "$jobdir/pgid" "$jobdir/shim" "$jobdir/out.fifo" "$jobdir/err.fifo" "$jobdir"/.*.tmp 2>/dev/null

# put writes a state file atomically. A probe may read these files at any
# moment, and a plain "> file" truncates first: a reader landing in that
# window sees an empty file, which for the pid files means "no process" and
# for exit_code means "exit code 0". Writing to a temp file and renaming
# makes each file appear only once it is complete.
put () {
    printf '%s\n' "$2" > "$jobdir/.$1.tmp" && mv -f "$jobdir/.$1.tmp" "$jobdir/$1"
}

# The supervisor's own PID is written first so a probe can tell "still
# supervising" from "supervisor died without recording an exit code". Using
# the supervisor (not the child) for liveness closes the race where the child
# is momentarily dead before the exit code is written.
put shim "$$"

outfifo="$jobdir/out.fifo"
errfifo="$jobdir/err.fifo"
mkfifo "$outfifo" "$errfifo" 2>/dev/null

# cap copies one stream to DEST, writing at most $limit bytes, and keeps
# reading until EOF so the writer never blocks on a full pipe. A line that fits
# is written whole; the line that would cross the limit is truncated to the room
# left and recording stops. Truncating rather than dropping that line matters
# when the job's only output is a single line larger than the limit: the file
# keeps a prefix of it instead of being empty. The file therefore always begins
# at a line boundary (so a later tail read never starts mid-line) and may end
# mid-line, which is what the final-fragment handling in tailToLog expects.
cap () {
    dest=$1
    # The cap runs in awk rather than in the shell for one portability reason: a
    # shell variable cannot hold a very long line and then print part of it. On
    # OpenBSD, printf with an argument of roughly a megabyte fails with
    # "Argument list too long" and writes nothing, so a job whose single line
    # reached that size lost its entire stream -- verified on OpenBSD 7.9 with
    # both the original whole-line printf and a precision-limited truncating
    # printf. awk keeps the line in its own buffer, where no argv limit
    # applies, and LC_ALL=C makes length()/substr() count bytes, not characters.
    #
    # Whole lines are written while they fit; the line that would cross the
    # limit is truncated to the room left, so a job whose only output is one
    # enormous line still keeps a readable prefix. Every record is read even
    # after the cap, so a runaway job never blocks on a full pipe.
    if [ "$limit" -le 0 ]; then
        cat > "$dest"
        return
    fi
    LC_ALL=C awk -v lim="$limit" '
    {
        if (n >= lim) next
        need = lim - n
        if (length($0) + 1 <= need) { print; n += length($0) + 1 }
        else { printf "%s", substr($0, 1, need); n = lim }
    }' > "$dest"
}

cap "$jobdir/stdout" < "$outfifo" &
outreader=$!
cap "$jobdir/stderr" < "$errfifo" &
errreader=$!

# On runtimes without setsid(1) (OpenBSD has only the setsid(2) syscall) the
# launcher falls back to nohup, so no process group is set up for us. Enable
# job control so the command is placed in its own process group; without it,
# "sh -c CMD" forks a wrapper (OpenBSD sh does not exec a sole command) and
# cancelling by PID would kill only the wrapper, leaving the real command
# running as an orphan. This only runs on the no-setsid path; when we were
# started with setsid we are already a session/group leader.
if [ "$detached" != "1" ]; then
    set -m 2>/dev/null
fi

sh -c "$cmd" </dev/null > "$outfifo" 2> "$errfifo" &
child=$!
put pid "$child"
if [ "$detached" = "1" ]; then
    # The supervisor is the session leader, so its own PID is the group ID.
    put pgid "$$"
else
    # Record the child's group only if job control actually made it a group
    # leader. If it shares our group, record nothing and fall back to a plain
    # pid kill rather than risk signalling an unrelated process group.
    childpgid=$(ps -o pgid= -p "$child" 2>/dev/null | tr -d ' ')
    if [ -n "$childpgid" ] && [ "$childpgid" = "$child" ]; then
        put pgid "$childpgid"
    fi
fi

wait "$child"
rc=$?
# The stream readers exit only on EOF. A descendant that inherited a pipe and
# outlives the direct child (typical on runtimes without setsid(1), e.g.
# OpenBSD) keeps the write end open, so a bare wait would block forever and
# the job would look like it is still running. Bound the drain with a
# watchdog that kills the readers after a short grace period, so recording
# the terminal state never depends on every descendant closing its fds.
( sleep 2; kill "$outreader" "$errreader" 2>/dev/null ) &
watchdog=$!
wait "$outreader" "$errreader" 2>/dev/null
kill "$watchdog" 2>/dev/null
wait "$watchdog" 2>/dev/null
rm -f "$outfifo" "$errfifo"

put exit_code "$rc"
if [ "$rc" -eq 0 ]; then
    put status succeeded
else
    put status failed
fi
`

// managedProcess holds the in-memory state for a background job. The job's
// actual output lives inside the runtime (see jobRuntimeDir) and is read back
// incrementally via a cursor; nothing here buffers unbounded output.
type managedProcess struct {
	mu          sync.Mutex
	id          string
	workspaceID string
	jobDir      string
	command     string
	status      internal.ProcessStatus
	exitCode    int
	startedAt   time.Time
	endedAt     time.Time
	allowNet    bool
	// netAcquired records that this job actually took a network reference.
	// allowNet only says the request asked for one: a start can fail before the
	// attach happens, and releasing a reference it never took would detach the
	// network from under another caller that still holds one.
	netAcquired    bool
	timeoutSeconds int
	// foreground marks a job promoted from a synchronous Exec. Foreground
	// jobs are tracked and pollable like any other, but do not count against
	// the background job limits.
	foreground bool
	timer      *time.Timer
	// finalized guards one-time teardown (stopping the timeout timer and
	// detaching network) so it happens exactly once per job.
	finalized bool
	// logTail is the capped final output captured host-side for retention,
	// and tailCaptured guards capturing it exactly once.
	logTail      string
	tailCaptured bool
}

// processKey returns the map key used to store a process for a given workspace.
func processKey(workspaceID, processID string) string {
	return workspaceID + "/" + processID
}

// removeProcessesForWorkspace drops every tracked background process for a
// workspace. Called when a workspace is destroyed or pruned — the runtime is
// going away, so any jobs inside it die with it and there is nothing left to
// poll. Timeout timers are stopped so they cannot fire for a dead workspace.
func (b *Backend) removeProcessesForWorkspace(workspaceID string) {
	prefix := workspaceID + "/"
	b.procMu.Lock()
	defer b.procMu.Unlock()
	for key, proc := range b.processes {
		if strings.HasPrefix(key, prefix) {
			proc.mu.Lock()
			if proc.timer != nil {
				proc.timer.Stop()
			}
			proc.mu.Unlock()
			delete(b.processes, key)
		}
	}
}

// isTerminalProcessStatus reports whether a status is final.
func isTerminalProcessStatus(s internal.ProcessStatus) bool {
	switch s {
	case internal.ProcessSucceeded, internal.ProcessFailed,
		internal.ProcessCancelled, internal.ProcessTimedOut:
		return true
	}
	return false
}

// buildJobLaunchCommand returns the shell snippet that starts the supervisor
// script, detached, and returns immediately. All standard descriptors are
// redirected so the surrounding exec (docker exec / jexec / ssh) sees EOF and
// returns at once instead of waiting for the job. logLimit is the per-stream
// byte cap handed to the supervisor (0 = unlimited).
func buildJobLaunchCommand(jobDir, command string, logLimit int64) string {
	base := fmt.Sprintf("sh %s %s %s", shellQuote(supervisorPath(jobDir)), shellQuote(jobDir), shellQuote(command))
	return fmt.Sprintf(`mkdir -p %s
: > %s
if command -v setsid >/dev/null 2>&1; then
  setsid %s 1 %d </dev/null >/dev/null 2>&1 &
else
  nohup %s 0 %d </dev/null >/dev/null 2>&1 &
fi
exit 0`, shellQuote(jobDir), shellQuote(jobDir+"/"+jobLaunchedMarker), base, logLimit, base, logLimit)
}

// jobLaunchedMarker is written by the launch command before it backgrounds the
// supervisor. It is the only evidence that a launch whose reply was lost
// actually ran: the supervisor identifies itself a moment later, so waiting for
// its pid/pgid alone cannot tell "not started yet" from "never started".
const jobLaunchedMarker = "launched"

// buildKillCommand returns the shell snippet that terminates a job's process
// group: SIGTERM, a bounded grace period, then SIGKILL. It is best-effort and
// always exits 0.
func buildKillCommand(jobDir string) string {
	return fmt.Sprintf(`d=%s
pid=$(cat "$d/pid" 2>/dev/null)
pgid=$(cat "$d/pgid" 2>/dev/null)
if [ -n "$pgid" ]; then kill -TERM -"$pgid" 2>/dev/null; fi
if [ -n "$pid" ]; then kill -TERM "$pid" 2>/dev/null; fi
i=0
while [ $i -lt %d ]; do
  if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then break; fi
  sleep 1
  i=$((i+1))
done
if [ -n "$pgid" ]; then kill -KILL -"$pgid" 2>/dev/null; fi
if [ -n "$pid" ]; then kill -KILL "$pid" 2>/dev/null; fi
exit 0`, shellQuote(jobDir), int(jobKillGrace/time.Second))
}

// processCursor is the decoded form of the opaque cursor handed back to
// callers. It tracks how many bytes of each raw stream have already been
// consumed, plus a terminal marker.
type processCursor struct {
	outOffset int64
	errOffset int64
	done      bool
}

// parseProcessCursor decodes a cursor. Anything malformed is treated as the
// beginning so a bad client value degrades to "replay everything" rather than
// failing.
func parseProcessCursor(s string) processCursor {
	s = strings.TrimSpace(s)
	if s == "" {
		return processCursor{}
	}
	if s == "done" {
		return processCursor{done: true}
	}
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return processCursor{}
	}
	out, err1 := strconv.ParseInt(parts[0], 10, 64)
	errBytes, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || out < 0 || errBytes < 0 {
		return processCursor{}
	}
	return processCursor{outOffset: out, errOffset: errBytes}
}

// String encodes the cursor for the wire. "done" is a sentinel meaning the
// terminal record has already been delivered.
func (c processCursor) String() string {
	if c.done {
		return "done"
	}
	return fmt.Sprintf("%d:%d", c.outOffset, c.errOffset)
}

// processLogRecord is one line of a job's combined JSON log.
type processLogRecord struct {
	// TS is when the daemon read the line out of the runtime, not when the job
	// wrote it: the raw stream carries no timing information. While polling,
	// that is close to the write time. In a retained tail (captured once, after
	// the job ended) every record is stamped as it is encoded, so records land
	// microseconds apart however far apart the lines were actually written.
	// Job timing must come from the record's started_at/ended_at, not from ts.
	TS       string `json:"ts"`
	Stream   string `json:"stream,omitempty"`
	Line     string `json:"line,omitempty"`
	Event    string `json:"event,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

// streamToLog converts a chunk of raw stdout/stderr into JSON-lines records,
// stopping at the last complete line. It returns the encoded records and the
// number of bytes consumed, so a trailing partial line is re-read on the next
// poll instead of being lost or split.
func streamToLog(stream string, chunk []byte) (string, int64) {
	idx := bytes.LastIndexByte(chunk, '\n')
	if idx < 0 {
		return "", 0
	}
	complete := chunk[:idx]
	var b strings.Builder
	for _, ln := range bytes.Split(complete, []byte{'\n'}) {
		ln = bytes.TrimSuffix(ln, []byte{'\r'})
		rec := processLogRecord{
			TS:     time.Now().UTC().Format(time.RFC3339Nano),
			Stream: stream,
			Line:   string(ln),
		}
		if j, err := json.Marshal(rec); err == nil {
			b.Write(j)
			b.WriteByte('\n')
		}
	}
	return b.String(), int64(idx + 1)
}

// streamToLogForced is streamToLog for a chunk that contains no newline at
// all. Keeping such a partial line would mean the cursor never advances (the
// same bytes are re-read forever), so the whole chunk is consumed and emitted
// as one record. A line longer than the read cap is delivered in successive
// records rather than blocking the stream.
func streamToLogForced(stream string, chunk []byte) (string, int64) {
	if bytes.IndexByte(chunk, '\n') >= 0 {
		return streamToLog(stream, chunk)
	}
	line := bytes.TrimSuffix(chunk, []byte{'\r'})
	rec := processLogRecord{
		TS:     time.Now().UTC().Format(time.RFC3339Nano),
		Stream: stream,
		Line:   string(line),
	}
	j, err := json.Marshal(rec)
	if err != nil {
		return "", 0
	}
	return string(j) + "\n", int64(len(chunk))
}

// exitLogRecord renders the terminal record appended to a job's JSON log.
func exitLogRecord(code int) string {
	c := code
	rec := processLogRecord{
		TS:       time.Now().UTC().Format(time.RFC3339Nano),
		Event:    "exit",
		ExitCode: &c,
	}
	j, err := json.Marshal(rec)
	if err != nil {
		return ""
	}
	return string(j) + "\n"
}

// processState is the coarse state a runtime probe reports.
type processState int

const (
	processStateStarting processState = iota
	processStateRunning
	processStateDone
	processStateGone
)

// probeProcess inspects a job's state files inside the runtime. It is the
// source of truth for completion: the presence of "exit_code" means the job is
// done; otherwise a live pid means running, a dead pid means gone, and the
// absence of a pid file means the job has not started yet.
//
// "unknown" is reported when the shim pid cannot be parsed. That happens if the
// probe lands in the window where the supervisor is creating the pid file, and
// it must not be read as "gone": concluding a healthy job died is a false
// failure, while waiting one more poll costs nothing.
func (b *Backend) probeProcess(ctx context.Context, wsState *workspaceState, jobDir string) (processState, int, error) {
	script := fmt.Sprintf(
		`d=%s
if [ -f "$d/exit_code" ]; then
  printf 'done %%s\n' "$(cat "$d/exit_code" 2>/dev/null)"
elif [ -f "$d/shim" ]; then
  spid=$(cat "$d/shim" 2>/dev/null)
  case "$spid" in
  ''|*[!0-9]*)
    printf 'unknown\n' ;;
  *)
    # kill -0 fails for both "no such process" and "not permitted to signal
    # it" (a probe may run as a different user than the supervisor), so fall
    # back to ps to tell a live process from a dead one.
    if kill -0 "$spid" 2>/dev/null || ps -p "$spid" >/dev/null 2>&1; then
      printf 'running\n'
    else
      printf 'gone\n'
    fi ;;
  esac
else
  printf 'starting\n'
fi`, shellQuote(jobDir))

	res, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c", script}, wsState.handle.WorkDir, nil)
	if err != nil {
		return processStateStarting, 0, err
	}
	if res == nil {
		return processStateStarting, 0, fmt.Errorf("probe returned no result")
	}
	// A non-zero probe exit is a probe failure, not evidence about the job.
	// Treating it as "starting" would regress a running job to queued and then
	// fail it after jobStartTimeout while it is actually still running.
	if res.ExitCode != 0 {
		return processStateStarting, 0, fmt.Errorf("probe failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) == 0 {
		return processStateStarting, 0, nil
	}
	switch fields[0] {
	case "done":
		code := 0
		if len(fields) > 1 {
			code, _ = strconv.Atoi(fields[1])
		}
		return processStateDone, code, nil
	case "running":
		return processStateRunning, 0, nil
	case "unknown":
		// Pid file exists but is not readable yet; treat as running rather
		// than gone so a mid-write probe cannot fail a healthy job.
		return processStateRunning, 0, nil
	case "gone":
		return processStateGone, 0, nil
	default:
		return processStateStarting, 0, nil
	}
}

// reconcileProcess probes the runtime and folds the result into proc. It
// returns true once the job is terminal.
func (b *Backend) reconcileProcess(ctx context.Context, wsState *workspaceState, proc *managedProcess) (bool, error) {
	proc.mu.Lock()
	if isTerminalProcessStatus(proc.status) {
		proc.mu.Unlock()
		return true, nil
	}
	startedAt := proc.startedAt
	jobDir := proc.jobDir
	proc.mu.Unlock()

	state, code, err := b.probeProcess(ctx, wsState, jobDir)
	if err != nil {
		return false, err
	}

	proc.mu.Lock()
	// A cancel may have won the race between the probe and this lock.
	if isTerminalProcessStatus(proc.status) {
		proc.mu.Unlock()
		return true, nil
	}
	terminal := false
	switch state {
	case processStateDone:
		switch proc.status {
		case internal.ProcessCancelled, internal.ProcessTimedOut:
			// Keep the explicit terminal reason and the conventional exit
			// code set by cancelProcess rather than overwriting them with the
			// shell's signal-derived rc.
		default:
			proc.exitCode = code
			if code == 0 {
				proc.status = internal.ProcessSucceeded
			} else {
				proc.status = internal.ProcessFailed
			}
		}
		terminal = true
	case processStateGone:
		switch proc.status {
		case internal.ProcessCancelled, internal.ProcessTimedOut:
		default:
			proc.status = internal.ProcessFailed
			// The supervisor died without recording an exit code. Report a
			// failure code rather than the zero value (which means success).
			proc.exitCode = exitCodeForTerminal(internal.ProcessFailed)
		}
		terminal = true
	case processStateStarting:
		if time.Since(startedAt) > jobStartTimeout {
			proc.status = internal.ProcessFailed
			proc.exitCode = exitCodeForTerminal(internal.ProcessFailed)
			terminal = true
		} else {
			proc.status = internal.ProcessQueued
		}
	case processStateRunning:
		proc.status = internal.ProcessRunning
	}

	needDetach := false
	if terminal {
		proc.endedAt = time.Now()
		needDetach = proc.markFinalizedLocked()
	}
	proc.mu.Unlock()

	if terminal && state == processStateGone {
		// The job's supervisor died without writing exit_code (SIGKILL, OOM,
		// runtime restart). The child process group may still be alive; signal
		// it best-effort before finalizing so it is not orphaned unmanaged.
		b.killJobProcessGroup(wsState, jobDir, proc.id)
	}
	if terminal {
		b.finalizeJobRecord(ctx, wsState, proc)
		if needDetach {
			detachProcessNetwork(ctx, wsState, proc)
		}
	}
	return terminal, nil
}

// jobIdentityWait bounds how long the daemon waits for a just-launched job's
// supervisor to record its pid/pgid before signalling it.
const jobIdentityWait = 2 * time.Second

// jobLaunchConfirm bounds how long the daemon waits for a launch whose reply
// was lost to show that it ran at all. It only has to cover the launcher
// reaching its first line, so it is short: the alternative is stalling every
// cancelled start for the full identity wait.
const jobLaunchConfirm = 500 * time.Millisecond

// jobStateFileExists reports whether a job's state file is present in the
// runtime.
func (b *Backend) jobStateFileExists(ctx context.Context, wsState *workspaceState, jobDir, name string) bool {
	res, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c",
		"test -f " + shellQuote(jobDir+"/"+name)}, wsState.handle.WorkDir, nil)
	return err == nil && res != nil && res.ExitCode == 0
}

// waitForJobStateFile polls for any of the named state files, giving up after
// timeout or when the context ends.
func (b *Backend) waitForJobStateFile(ctx context.Context, wsState *workspaceState, jobDir string, timeout time.Duration, names ...string) bool {
	deadline := time.Now().Add(timeout)
	for {
		for _, name := range names {
			if b.jobStateFileExists(ctx, wsState, jobDir, name) {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// jobSupervisorExitWait bounds how long a cancel waits for the job's supervisor
// to exit once the job has been signalled. The supervisor's own drain is bounded
// by the two-second watchdog it starts after its child exits, so this only has to
// cover that plus scheduling.
const jobSupervisorExitWait = jobKillGrace

// jobSupervisorState reports whether the process that recorded itself in the
// job's "shim" file is still running. "absent" means the supervisor never got as
// far as writing it, so there is nothing to wait for.
//
// The liveness test is the same one probeProcess uses, and for the same reason:
// kill -0 fails for both "no such process" and "not permitted to signal it" (a
// probe may run as a different user than the supervisor), so ps is the fallback.
func (b *Backend) jobSupervisorState(ctx context.Context, wsState *workspaceState, jobDir string) (string, error) {
	script := fmt.Sprintf(
		`d=%s
if [ ! -f "$d/shim" ]; then
  printf 'absent\n'
  exit 0
fi
spid=$(cat "$d/shim" 2>/dev/null)
case "$spid" in
''|*[!0-9]*)
  printf 'absent\n' ;;
*)
  if kill -0 "$spid" 2>/dev/null || ps -p "$spid" >/dev/null 2>&1; then
    printf 'alive\n'
  else
    printf 'dead\n'
  fi ;;
esac`, shellQuote(jobDir))

	res, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c", script}, wsState.handle.WorkDir, nil)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", fmt.Errorf("supervisor probe returned no result")
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("supervisor probe failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	state := strings.TrimSpace(res.Stdout)
	if state != "alive" && state != "dead" && state != "absent" {
		return "", fmt.Errorf("supervisor probe returned %q", state)
	}
	return state, nil
}

// waitForJobSupervisorExit blocks until the job's supervisor is no longer
// running, giving up after timeout or when the context ends. It returns true
// when the supervisor is confirmed gone.
//
// This exists because the supervisor does not always die with the job. The
// launch uses setsid(1) where it exists, which makes the supervisor its own
// session leader and therefore the leader of the group the kill signals — but
// OpenBSD and macOS have only the setsid(2) syscall, so the launcher falls back
// to nohup and the supervisor enables job control instead, recording the
// *child's* group in "pgid". Signalling that group then leaves the supervisor
// alive in its own group, draining the stream readers, removing the fifos and
// writing exit_code/status into the job directory. Verified by hand on the
// no-setsid path: shim=19693, pid=19703, pgid=19703.
func (b *Backend) waitForJobSupervisorExit(ctx context.Context, wsState *workspaceState, jobDir string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		state, err := b.jobSupervisorState(ctx, wsState, jobDir)
		if err == nil && (state == "dead" || state == "absent") {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// killJobProcessGroupAfterLaunch signals a job whose launch reply was lost, so
// the daemon does not know whether the runtime started the supervisor.
//
// buildKillCommand signals whatever pid/pgid the job directory records, and the
// launcher backgrounds the supervisor and exits at once — so at the moment the
// reply is lost those files usually do not exist yet. Killing immediately reads
// an empty directory, succeeds at nothing, and leaves the job running untracked
// (holding the workspace network, if it asked for it). Waiting for the
// supervisor to identify itself first is what makes the kill land.
//
// The launch marker separates "the supervisor has not written its pid yet" from
// "the launch never ran", which matters because the two need opposite
// responses: wait and then kill, versus give up at once.
//
// The pid/pgid files live in a directory created fresh for this job, so they
// cannot be inherited from another one; the residual risk is a supervisor that
// dies and whose group id is recycled before it is signalled, which is the same
// exposure every other cancel in the daemon already has.
func (b *Backend) killJobProcessGroupAfterLaunch(ctx context.Context, wsState *workspaceState, jobDir, processID string) {
	if !b.waitForJobStateFile(ctx, wsState, jobDir, jobLaunchConfirm, jobLaunchedMarker) {
		// The launch never took effect: nothing was started, so there is
		// nothing to signal.
		logger.Warn("process_launch_never_ran", "process_id", processID)
		return
	}
	if !b.waitForJobStateFile(ctx, wsState, jobDir, jobIdentityWait, "shim", "pid", "pgid") {
		logger.Warn("process_launch_identity_missing", "process_id", processID)
		return
	}
	b.killJobProcessGroup(wsState, jobDir, processID)
}

// killJobProcessGroup signals a job's recorded process group (best-effort) on
// a context detached from the caller, so cancellation of the triggering
// request cannot skip it.
func (b *Backend) killJobProcessGroup(wsState *workspaceState, jobDir, processID string) {
	killCtx, cancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
	defer cancel()
	if _, err := wsState.handle.Transport.Exec(killCtx, []string{"sh", "-c", buildKillCommand(jobDir)}, wsState.handle.WorkDir, nil); err != nil {
		logger.Warn("process_orphan_kill_failed", "process_id", processID, "error", err)
	}
}

// finalizeJobRecord captures the job's capped output tail and persists its
// terminal state to the host-side store, so the result survives the runtime
// being destroyed.
func (b *Backend) finalizeJobRecord(ctx context.Context, wsState *workspaceState, proc *managedProcess) {
	if b.jobStore == nil {
		return
	}
	b.captureJobTail(ctx, wsState, proc)
	b.saveJob(proc)
}

// captureJobTail reads the last MaxLogBytes of each raw stream and stores it
// host-side as combined JSON lines. It runs at most once per job.
func (b *Backend) captureJobTail(ctx context.Context, wsState *workspaceState, proc *managedProcess) {
	proc.mu.Lock()
	if proc.tailCaptured {
		proc.mu.Unlock()
		return
	}
	proc.tailCaptured = true
	jobDir := proc.jobDir
	proc.mu.Unlock()

	// Retained tails are capped well below the runtime cap: this is what the
	// daemon keeps and rewrites, so it must not scale with job output.
	// Half the budget per stream keeps the combined tail within the cap.
	limit := b.jobLimits.MaxLogBytes
	perStream := int64(maxRetainedLogTailBytes / 2)
	if limit <= 0 || limit > perStream {
		limit = perStream
	}
	// Tail capture is cleanup: it must still run if the triggering request was
	// cancelled (client disconnect, timeout, workspace teardown).
	tailCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	outTail, outCut := b.readStreamTail(tailCtx, wsState, jobDir, "stdout", limit)
	errTail, errCut := b.readStreamTail(tailCtx, wsState, jobDir, "stderr", limit)
	tail := tailToLog("stdout", outTail, outCut) + tailToLog("stderr", errTail, errCut)

	proc.mu.Lock()
	proc.logTail = tail
	proc.mu.Unlock()
}

// readStreamTail returns up to limit bytes from the end of a raw job stream, and
// reports whether the read was cut off at the start. A caller needs that to know
// whether the first line it received is a whole line or the tail of one.
func (b *Backend) readStreamTail(ctx context.Context, wsState *workspaceState, jobDir, name string, limit int64) ([]byte, bool) {
	if limit <= 0 {
		limit = maxProcessReadBytes
	}
	path := jobDir + "/" + name
	// A positive -c count selects the last N bytes on both GNU and BSD tail.
	// The size is read in the same round trip so the caller can tell a
	// whole-file read from a truncated one.
	script := fmt.Sprintf("wc -c < %s 2>/dev/null; tail -c %d %s 2>/dev/null",
		shellQuote(path), limit, shellQuote(path))
	res, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c", script}, wsState.handle.WorkDir, nil)
	if err != nil || res == nil {
		return nil, false
	}
	// wc writes the size on its own line; everything after the first newline is
	// the tail itself.
	sizeField, data, _ := strings.Cut(res.Stdout, "\n")
	size, _ := strconv.ParseInt(strings.TrimSpace(sizeField), 10, 64)
	return []byte(data), size > limit
}

// tailToLog encodes a byte tail of a job stream as JSON records.
//
// truncated says the read began part-way through the file, which is the only
// case in which the first line received is a fragment. When the whole file was
// read, its first line is a complete line like any other and must be kept: the
// supervisor writes whole lines and only ever cuts a line at the *end* of the
// file (see jobSupervisorScript's cap function), so a stream file never begins
// mid-line.
func tailToLog(stream string, chunk []byte, truncated bool) string {
	if truncated {
		// Drop the leading fragment. With no newline at all the fragment is the
		// entire read; it is emitted below rather than discarded, since a
		// partial last line is still more than nothing.
		if i := bytes.IndexByte(chunk, '\n'); i >= 0 {
			chunk = chunk[i+1:]
		}
	}
	if len(chunk) == 0 {
		return ""
	}
	out, consumed := streamToLog(stream, chunk)
	// The job is terminal when this runs, so whatever follows the last newline
	// is the final output there will ever be — a stream that ended without a
	// trailing newline would otherwise lose its last line.
	if rest := chunk[consumed:]; len(rest) > 0 {
		forced, _ := streamToLogForced(stream, rest)
		out += forced
	}
	return out
}

// truncateLogTail returns the last maxRetainedLogTailBytes of an already
// encoded JSON log, starting at a line boundary so a retained record is never
// half a line. Used for logs the daemon accumulates itself (provision jobs),
// which have no runtime-side cap.
func truncateLogTail(s string) string {
	if len(s) <= maxRetainedLogTailBytes {
		return s
	}
	cut := len(s) - maxRetainedLogTailBytes
	if i := strings.IndexByte(s[cut:], '\n'); i >= 0 {
		cut += i + 1
	} else {
		cut = len(s)
	}
	return s[cut:]
}

// saveJob writes a job's current state to the host-side store.
func (b *Backend) saveJob(proc *managedProcess) {
	if b.jobStore == nil {
		return
	}
	proc.mu.Lock()
	e := jobs.Entry{
		ID:             proc.id,
		WorkspaceID:    proc.workspaceID,
		Command:        proc.command,
		SessionID:      b.sessionID,
		Status:         proc.status,
		ExitCode:       proc.exitCode,
		AllowNetwork:   proc.allowNet,
		Foreground:     proc.foreground,
		StartedAt:      proc.startedAt,
		EndedAt:        proc.endedAt,
		TimeoutSeconds: proc.timeoutSeconds,
		LogTail:        proc.logTail,
	}
	proc.mu.Unlock()
	if err := b.jobStore.Put(e); err != nil {
		logger.Warn("save_job_failed", "job_id", e.ID, "error", err)
	}
}

// markFinalizedLocked performs one-time teardown for a terminal job and
// reports whether the caller should detach the workspace network. Caller must
// hold proc.mu.
func (p *managedProcess) markFinalizedLocked() bool {
	if p.finalized {
		return false
	}
	p.finalized = true
	if p.timer != nil {
		p.timer.Stop()
	}
	return p.allowNet && p.netAcquired
}

// detachProcessNetwork returns a network-enabled workspace to its network-off
// resting state after a job finishes.
func detachProcessNetwork(ctx context.Context, wsState *workspaceState, proc *managedProcess) {
	proc.mu.Lock()
	allow := proc.allowNet
	proc.mu.Unlock()
	if !allow {
		return
	}
	wsState.releaseNetwork(ctx, wsState.handle.Transport, wsState.workspace.ID)
}

// StartProcess launches a command inside the workspace as a tracked background
// job and returns immediately. Output is captured inside the runtime and read
// back incrementally via GetProcessStatus.
func (b *Backend) StartProcess(ctx context.Context, ws *internal.Workspace, req internal.StartProcessRequest) (*internal.ProcessInfo, error) {
	return b.startJob(ctx, ws, req, false)
}

// terminalStatusForCause decides how a job is recorded when the error that
// ended the call decides its fate. The cause decides, not the mere fact that a
// context is done: the transport returns ctx.Err() unwrapped when it gives up
// because the caller's context ended (see runHostCommand), so a cancellation is
// identifiable from the cause alone and a genuine runtime failure is never
// relabeled as one just because a cancellation happened to be in flight at the
// same time.
//
// A deadline is not a cancellation: it is recorded as timed_out, which is what
// the status means everywhere else in the daemon.
func terminalStatusForCause(cause error) internal.ProcessStatus {
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		return internal.ProcessTimedOut
	case errors.Is(cause, context.Canceled):
		return internal.ProcessCancelled
	default:
		return internal.ProcessFailed
	}
}

// startJob is the shared implementation behind StartProcess and Exec's
// wait-then-promote path. foreground jobs (promoted from a synchronous Exec)
// are tracked but exempt from the background job limits, so a full background
// queue can never strand a running foreground command.
func (b *Backend) startJob(ctx context.Context, ws *internal.Workspace, req internal.StartProcessRequest, foreground bool) (*internal.ProcessInfo, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	pid, err := generateID("proc")
	if err != nil {
		return nil, err
	}
	jobDir := workspaceJobDir(ws.ID) + "/" + pid
	key := processKey(ws.ID, pid)
	transport := wsState.handle.Transport

	proc := &managedProcess{
		id:             pid,
		workspaceID:    ws.ID,
		jobDir:         jobDir,
		command:        req.Command,
		status:         internal.ProcessQueued,
		startedAt:      time.Now(),
		allowNet:       req.AllowNetwork,
		timeoutSeconds: b.effectiveTimeoutSeconds(req.TimeoutSeconds),
		foreground:     foreground,
	}

	// Reserve the slot and register the job atomically. Checking the limits
	// and inserting under the same procMu hold is what stops two concurrent
	// starts from both observing a free slot and both launching. Foreground
	// execs are exempt.
	b.procMu.Lock()
	if !foreground {
		if err := b.checkJobLimitsLocked(ws.ID); err != nil {
			b.procMu.Unlock()
			return nil, err
		}
	}
	b.processes[key] = proc
	b.procMu.Unlock()

	// abort finalizes a start that failed before the job was running. The id
	// is already visible once the job is registered — ListProcesses enumerates
	// the registry and a concurrent poll or cancel can reach it — so the
	// record is marked terminal and kept rather than deleted. A deleted record
	// answers "not found", which is indistinguishable from a bug to a client
	// that has already seen the job; a terminal one reports what happened.
	// Terminal records are exempt from the job limits (activeJobCountsLocked
	// skips them) and are pruned by pruneProcesses like any finished job.
	//
	// launched reports that the runtime may already have started the
	// supervisor, so its process group has to be signalled before the record
	// is finalized: a launch whose reply was lost to cancellation is a running
	// job, not a failed one.
	abort := func(cause error, launched bool) (*internal.ProcessInfo, error) {
		terminal := terminalStatusForCause(cause)

		proc.mu.Lock()
		if isTerminalProcessStatus(proc.status) {
			// A concurrent cancel got here first and owns the kill, the
			// persisted record and the network reference.
			proc.mu.Unlock()
			return nil, cause
		}
		proc.status = terminal
		proc.exitCode = exitCodeForTerminal(terminal)
		proc.endedAt = time.Now()
		needDetach := proc.markFinalizedLocked()
		proc.mu.Unlock()

		// Cleanup runs on a context detached from the caller's: the record has
		// to be written even though the request that started the job has gone
		// away, which is exactly the case this path exists for.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
		defer cancelCleanup()
		if launched {
			b.killJobProcessGroupAfterLaunch(cleanupCtx, wsState, jobDir, pid)
		}
		b.finalizeJobRecord(cleanupCtx, wsState, proc)
		if needDetach {
			detachProcessNetwork(cleanupCtx, wsState, proc)
		}
		return nil, cause
	}

	// Create the job directory and write the supervisor script into it. Both
	// paths are private to this job, so no other workspace (and no concurrent
	// exec in this one) can observe a half-written script: nothing is shared,
	// and nothing is renamed over a file another account owns.
	if _, err := transport.Exec(ctx, []string{"sh", "-c", "mkdir -p " + shellQuote(jobDir)}, wsState.handle.WorkDir, nil); err != nil {
		return abort(fmt.Errorf("failed to create job directory: %w", err), false)
	}
	if err := transport.WriteFile(ctx, supervisorPath(jobDir), []byte(jobSupervisorScript), 0755); err != nil {
		return abort(fmt.Errorf("failed to install job supervisor: %w", err), false)
	}

	// A network-enabled job needs the workspace attached for its whole
	// lifetime, not just for the launch call; it is detached when the job
	// reaches a terminal state. The reference is held until then so a
	// concurrent Exec can't detach it early.
	if req.AllowNetwork {
		if err := wsState.acquireNetwork(ctx, transport, ws.ID); err != nil {
			return abort(fmt.Errorf("failed to attach network for job: %w", err), false)
		}
		// Record the reference under proc.mu and re-check the flags: a cancel
		// may have finalized the job while the attach was in flight, in which
		// case the reference just taken belongs to nobody and must be dropped
		// here rather than leaked.
		proc.mu.Lock()
		raced := proc.finalized || isTerminalProcessStatus(proc.status)
		if !raced {
			proc.netAcquired = true
		}
		proc.mu.Unlock()
		if raced {
			releaseCtx, cancelRelease := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
			wsState.releaseNetwork(releaseCtx, transport, ws.ID)
			cancelRelease()
			return nil, fmt.Errorf("job %s was cancelled while its network was being attached", pid)
		}
	}

	logger.Info("process_start", "workspace_id", ws.ID, "process_id", pid,
		"allow_network", req.AllowNetwork, "timeout_seconds", proc.timeoutSeconds,
		"foreground", foreground, "command", fmt.Sprintf("%q", req.Command))

	launch := buildJobLaunchCommand(jobDir, req.Command, b.jobLimits.MaxLogBytes)
	// If the caller's context was already done before the launch was issued,
	// the runtime never started the supervisor, so there is nothing to signal
	// and no reason to wait for it to identify itself. This keeps a cancel that
	// lands during the earlier setup steps from paying the identity wait.
	ctxDoneBeforeLaunch := ctx.Err() != nil
	if _, err := transport.Exec(ctx, []string{"sh", "-c", launch}, wsState.handle.WorkDir, nil); err != nil {
		logger.Warn("process_start_failed", "workspace_id", ws.ID, "process_id", pid, "error", err)
		// abort releases the network reference it took above, exactly once.
		return abort(fmt.Errorf("failed to launch job: %w", err), !ctxDoneBeforeLaunch)
	}

	logger.Info("process_started", "workspace_id", ws.ID, "process_id", pid)

	// Persist the job so it can be reconciled after a daemon restart.
	b.saveJob(proc)

	// Install the timeout under proc.mu and re-check the flags: the process is
	// already reachable from b.processes, so a concurrent status poll may have
	// finalized it (stopping a nil timer and setting finalized) while the
	// launch round-trips above were in flight. Assigning the timer outside the
	// lock would race that read and could leave a timer armed for a job that
	// already ended.
	if proc.timeoutSeconds > 0 {
		d := time.Duration(proc.timeoutSeconds) * time.Second
		proc.mu.Lock()
		if !proc.finalized && !isTerminalProcessStatus(proc.status) && proc.timer == nil {
			proc.timer = time.AfterFunc(d, func() {
				b.cancelProcess(wsState, proc, internal.ProcessTimedOut)
			})
		}
		proc.mu.Unlock()
	}

	// Watch network-enabled jobs so the workspace's network is detached as
	// soon as the job finishes, without waiting for a status poll.
	if req.AllowNetwork {
		go b.watchProcess(wsState, key, proc)
	}

	return &internal.ProcessInfo{
		ID:      pid,
		Command: req.Command,
		Status:  internal.ProcessQueued,
	}, nil
}

// checkJobLimitsLocked refuses a new job when the daemon or the workspace is
// at its configured concurrency limit. Only active (queued or running) jobs
// count. Caller must hold procMu so the check and the caller's insertion are
// atomic.
func (b *Backend) checkJobLimitsLocked(workspaceID string) error {
	if b.jobLimits.MaxPerWorkspace <= 0 && b.jobLimits.MaxTotal <= 0 {
		return nil
	}
	total, perWorkspace := b.activeJobCountsLocked()
	if b.jobLimits.MaxPerWorkspace > 0 && perWorkspace[workspaceID] >= b.jobLimits.MaxPerWorkspace {
		return fmt.Errorf("workspace %s already has %d active job(s); limit is %d",
			workspaceID, perWorkspace[workspaceID], b.jobLimits.MaxPerWorkspace)
	}
	if b.jobLimits.MaxTotal > 0 && total >= b.jobLimits.MaxTotal {
		return fmt.Errorf("daemon already has %d active job(s); limit is %d", total, b.jobLimits.MaxTotal)
	}
	return nil
}

// activeJobCountsLocked returns the number of active jobs daemon-wide and per
// workspace. Caller must hold procMu.
func (b *Backend) activeJobCountsLocked() (total int, perWorkspace map[string]int) {
	perWorkspace = map[string]int{}
	for _, proc := range b.processes {
		proc.mu.Lock()
		wsID, status, foreground := proc.workspaceID, proc.status, proc.foreground
		proc.mu.Unlock()
		if isTerminalProcessStatus(status) || foreground {
			continue
		}
		total++
		perWorkspace[wsID]++
	}
	return total, perWorkspace
}

// activeJobCounts returns the number of active jobs daemon-wide and per
// workspace.
func (b *Backend) activeJobCounts() (total int, perWorkspace map[string]int) {
	b.procMu.Lock()
	defer b.procMu.Unlock()
	return b.activeJobCountsLocked()
}

// effectiveTimeoutSeconds combines a per-request timeout with the daemon's
// MaxRuntime cap, returning the smaller of the two (0 means no timeout).
func (b *Backend) effectiveTimeoutSeconds(requested int) int {
	if b.jobLimits.MaxRuntime <= 0 {
		return requested
	}
	maxSeconds := int(b.jobLimits.MaxRuntime / time.Second)
	if maxSeconds <= 0 {
		return requested
	}
	if requested <= 0 || maxSeconds < requested {
		return maxSeconds
	}
	return requested
}

// execPromotePollInterval is how often a wait-then-promote Exec checks whether
// its command has finished before the wait elapses.
const execPromotePollInterval = 250 * time.Millisecond

// execAsJob runs a synchronous Exec request through the background-job
// machinery. With req.Async it returns a job_id at once (enforcing the
// background limits). Otherwise it waits up to waitSeconds: if the job
// finishes, it returns the inline output; if not, it returns the job_id so the
// caller can poll. Promoted foreground jobs are exempt from the limits.
func (b *Backend) execAsJob(ctx context.Context, wsState *workspaceState, ws *internal.Workspace, req internal.ExecRequest, waitSeconds int) (*internal.ExecResult, error) {
	info, err := b.startJob(ctx, ws, internal.StartProcessRequest{
		Command:        req.Command,
		AllowNetwork:   req.AllowNetwork,
		TimeoutSeconds: req.TimeoutSeconds,
	}, !req.Async)
	if err != nil {
		return nil, err
	}

	if req.Async {
		logger.Info("exec_async", "workspace_id", ws.ID, "job_id", info.ID)
		return &internal.ExecResult{JobID: info.ID, Status: string(info.Status)}, nil
	}

	key := processKey(ws.ID, info.ID)
	b.procMu.Lock()
	proc := b.processes[key]
	b.procMu.Unlock()
	if proc == nil {
		return nil, fmt.Errorf("job %s vanished after launch", info.ID)
	}

	// Foreground jobs are exempt from the job limits (and may have no
	// timeout), so an orphan here runs forever. Kill it on any exit path
	// where the caller's context has gone away — not just the select below —
	// because a cancelled ctx also makes the probe inside reconcileProcess
	// fail, which otherwise returned without killing anything.
	//
	// The recorded status comes from the cause, so a caller whose deadline
	// expired is recorded timed_out rather than cancelled: the two are
	// different outcomes and the caller is told which one it got.
	defer func() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			b.cancelProcess(wsState, proc, terminalStatusForCause(ctxErr))
		}
	}()

	start := time.Now()
	deadline := start.Add(time.Duration(waitSeconds) * time.Second)
	for {
		terminal, err := b.reconcileProcess(ctx, wsState, proc)
		if err != nil {
			// A probe failure is not the caller leaving: the job is still
			// running and nothing else is scheduled to stop it (foreground
			// jobs are exempt from the job limits and may have no timeout),
			// so returning here would orphan it. Kill it before returning.
			// The deferred kill above already covers caller cancellation,
			// which is why this is skipped when ctx is done.
			if ctx.Err() == nil {
				b.cancelProcess(wsState, proc, internal.ProcessFailed)
			}
			return nil, err
		}

		if terminal {
			proc.mu.Lock()
			exitCode := proc.exitCode
			jobDir := proc.jobDir
			proc.mu.Unlock()

			result := &internal.ExecResult{
				Stdout:     string(b.readProcessStream(ctx, wsState, jobDir, "stdout", 0)),
				Stderr:     string(b.readProcessStream(ctx, wsState, jobDir, "stderr", 0)),
				ExitCode:   exitCode,
				DurationMs: time.Since(start).Milliseconds(),
			}
			result.Stdout = b.scrubSecrets(ws.ID, result.Stdout, req.Secrets)
			result.Stderr = b.scrubSecrets(ws.ID, result.Stderr, req.Secrets)
			logger.Info("exec_complete", "workspace_id", ws.ID, "job_id", info.ID,
				"exit_code", exitCode, "promoted", false, "duration_ms", result.DurationMs)
			return result, nil
		}

		if !time.Now().Before(deadline) {
			proc.mu.Lock()
			status := proc.status
			proc.mu.Unlock()
			logger.Info("exec_promoted", "workspace_id", ws.ID, "job_id", info.ID,
				"status", string(status), "wait_seconds", waitSeconds)
			return &internal.ExecResult{JobID: info.ID, Status: string(status)}, nil
		}

		select {
		case <-ctx.Done():
			// The caller went away before the foreground job finished. The
			// deferred kill above tears it down; foreground jobs are exempt
			// from the job limits and may run forever if left alone.
			return nil, ctx.Err()
		case <-time.After(execPromotePollInterval):
		}
	}
}

// watchProcess polls a network-enabled job until it reaches a terminal state
// or its record is removed (e.g. the workspace was destroyed).
func (b *Backend) watchProcess(wsState *workspaceState, key string, proc *managedProcess) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		b.procMu.Lock()
		_, exists := b.processes[key]
		b.procMu.Unlock()
		if !exists {
			return
		}
		done, err := b.reconcileProcess(context.Background(), wsState, proc)
		if err != nil {
			logger.Warn("process_watch_failed", "process_id", proc.id, "error", err)
			continue
		}
		if done {
			return
		}
	}
}

// ListProcesses returns all tracked background processes for a workspace,
// refreshing each from the runtime first so the reported status is current.
func (b *Backend) ListProcesses(ctx context.Context, ws *internal.Workspace) ([]internal.ProcessInfo, error) {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	prefix := ws.ID + "/"
	b.procMu.Lock()
	procs := make([]*managedProcess, 0, len(b.processes))
	for key, proc := range b.processes {
		if strings.HasPrefix(key, prefix) {
			procs = append(procs, proc)
		}
	}
	b.procMu.Unlock()

	infos := make([]internal.ProcessInfo, 0, len(procs))
	for _, proc := range procs {
		if _, err := b.reconcileProcess(ctx, wsState, proc); err != nil {
			logger.Warn("process_reconcile_failed", "workspace_id", ws.ID, "process_id", proc.id, "error", err)
		}
		proc.mu.Lock()
		infos = append(infos, internal.ProcessInfo{
			ID:       proc.id,
			Command:  proc.command,
			Status:   proc.status,
			ExitCode: proc.exitCode,
		})
		proc.mu.Unlock()
	}

	// Provision jobs for this workspace share the job API even though they
	// are daemon-side orchestration rather than in-runtime processes.
	b.provMu.Lock()
	provJobs := make([]*provisionJob, 0)
	for _, job := range b.provisionJobs {
		if job.workspaceID == ws.ID {
			provJobs = append(provJobs, job)
		}
	}
	b.provMu.Unlock()
	for _, job := range provJobs {
		job.mu.Lock()
		infos = append(infos, internal.ProcessInfo{
			ID:       job.id,
			Command:  job.command(),
			Status:   job.status,
			ExitCode: job.exitCodeLocked(),
		})
		job.mu.Unlock()
	}
	return infos, nil
}

// GetProcessStatus returns the job's status and the output produced since
// cursor. Reading is derived entirely from the runtime's state files, so no
// output is buffered in the daemon.
func (b *Backend) GetProcessStatus(ctx context.Context, ws *internal.Workspace, processID, cursor string) (*internal.ProcessStatusResult, error) {
	// Provision jobs are daemon-side orchestration, not in-runtime shell
	// jobs, and they exist before their workspace is registered. Serve them
	// first so a not-yet-provisioned workspace can still be polled.
	if job, ok := b.lookupProvisionJob(processID); ok && job.workspaceID == ws.ID {
		return b.provisionJobStatus(job, cursor), nil
	}

	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		// The workspace may have been destroyed while a retained job record
		// still exists; fall back to the host-side store.
		return b.storedJobStatus(ws.ID, processID, cursor)
	}

	b.touch(ws.ID)

	key := processKey(ws.ID, processID)
	b.procMu.Lock()
	proc, exists := b.processes[key]
	b.procMu.Unlock()
	if !exists {
		return b.storedJobStatus(ws.ID, processID, cursor)
	}

	if _, err := b.reconcileProcess(ctx, wsState, proc); err != nil {
		logger.Warn("process_reconcile_failed", "workspace_id", ws.ID, "process_id", processID, "error", err)
	}

	cur := parseProcessCursor(cursor)

	var stdout, stderr, output string
	readAny := false
	if !cur.done {
		stdoutData := b.readProcessStream(ctx, wsState, proc.jobDir, "stdout", cur.outOffset)
		stderrData := b.readProcessStream(ctx, wsState, proc.jobDir, "stderr", cur.errOffset)
		stdout = string(stdoutData)
		stderr = string(stderrData)
		readAny = len(stdoutData) > 0 || len(stderrData) > 0

		if len(stdoutData) > 0 {
			records, consumed := streamToLog("stdout", stdoutData)
			// A chunk with no newline yields nothing to emit, and leaving it
			// unconsumed would re-read the same bytes forever (the read is
			// bounded, so the cursor would never advance past a long line).
			// Consume it as one record instead — the read cap, not the chunk
			// length, is what bounds progress.
			if consumed == 0 && len(stdoutData) > 0 {
				records, consumed = streamToLogForced("stdout", stdoutData)
			}
			output += records
			cur.outOffset += consumed
		}
		if len(stderrData) > 0 {
			records, consumed := streamToLog("stderr", stderrData)
			if consumed == 0 && len(stderrData) > 0 {
				records, consumed = streamToLogForced("stderr", stderrData)
			}
			output += records
			cur.errOffset += consumed
		}
	}

	proc.mu.Lock()
	status := proc.status
	exitCode := proc.exitCode
	proc.mu.Unlock()

	// The terminal record ends the stream, so only emit it once the reader has
	// caught up. A finished job can still have output left to read — one poll
	// returns at most maxProcessReadBytes — and marking the cursor done on a
	// poll that returned data would drop the rest of the job's output.
	if !cur.done && !readAny && isTerminalProcessStatus(status) {
		output += exitLogRecord(exitCode)
		cur = processCursor{done: true}
	}

	return &internal.ProcessStatusResult{
		ProcessInfo: internal.ProcessInfo{
			ID:       proc.id,
			Command:  proc.command,
			Status:   status,
			ExitCode: exitCode,
		},
		Stdout: stdout,
		Stderr: stderr,
		Output: output,
		Cursor: cur.String(),
	}, nil
}

// readProcessStream reads up to maxProcessReadBytes of a job's raw stdout or
// stderr starting at the given byte offset. A missing file or read failure
// yields no data; the job is still probed separately for status.
func (b *Backend) readProcessStream(ctx context.Context, wsState *workspaceState, jobDir, name string, offset int64) []byte {
	if offset < 0 {
		offset = 0
	}
	path := jobDir + "/" + name
	// tail -c +N is 1-based, so +1 starts at the beginning. The read cap comes
	// from internal.CapReadCommand, which is the single definition of "read at
	// most N bytes, portably" for the whole daemon — the transport's whole-file
	// read uses the same helper.
	//
	// The cap is applied on a pipe, so dd can return a short block (the pipe
	// buffer, typically 64 KiB, not maxProcessReadBytes). That is fine: the
	// caller consumes whatever arrives and polls again from the returned
	// cursor, so a short read costs an extra poll, not a stalled stream.
	script := fmt.Sprintf("tail -c +%d %s 2>/dev/null | %s",
		offset+1, shellQuote(path), internal.CapReadCommand(maxProcessReadBytes))
	res, err := wsState.handle.Transport.Exec(ctx, []string{"sh", "-c", script}, wsState.handle.WorkDir, nil)
	if err != nil || res == nil {
		return nil
	}
	return []byte(res.Stdout)
}

// KillProcess terminates a job's process group and marks it cancelled. The
// record and its output stay queryable. It is idempotent.
func (b *Backend) KillProcess(ctx context.Context, ws *internal.Workspace, processID string) error {
	b.mu.RLock()
	wsState, ok := b.workspaces[ws.ID]
	b.mu.RUnlock()
	if !ok {
		return fmt.Errorf("workspace %s not found", ws.ID)
	}

	b.touch(ws.ID)

	key := processKey(ws.ID, processID)
	b.procMu.Lock()
	proc, exists := b.processes[key]
	b.procMu.Unlock()
	if !exists {
		return fmt.Errorf("process %s not found in workspace %s", processID, ws.ID)
	}

	b.cancelProcess(wsState, proc, internal.ProcessCancelled)
	return nil
}

// cancelProcess signals a job's process group and marks it with the given
// terminal status. It is safe to call more than once; the first caller wins.
//
// The requested status is recorded only when the job's prior state is known. If
// the runtime cannot be probed, the job is signalled first and re-probed, so the
// record is still written from observation; only if it stays unreadable is the
// outcome recorded as failed rather than guessed.
func (b *Backend) cancelProcess(wsState *workspaceState, proc *managedProcess, terminal internal.ProcessStatus) {
	proc.mu.Lock()
	jobDir := proc.jobDir
	proc.mu.Unlock()

	// Probe before overriding: a job may have already finished (successfully)
	// between the last status poll and this cancel/timeout. Recording it as
	// cancelled or timed out would destroy a real result.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
	done, probeErr := b.reconcileProcess(probeCtx, wsState, proc)
	probeCancel()
	if done {
		return
	}
	if probeErr != nil {
		// The probe could not say whether the job had already finished, and a
		// failed probe is not evidence that it is still running. Committing the
		// requested status now would be permanent — a terminal record is never
		// re-probed (reconcileProcess returns immediately for one) — so a job
		// that had in fact already exited 0 would stay recorded as killed and
		// its result would be lost, which is exactly what this probe exists to
		// prevent.
		//
		// Signal the job first: that is the action the caller asked for and it
		// needs no knowledge of the job's prior state. It also settles the
		// question, because a job that had already finished keeps the exit code
		// it wrote, so a second probe can read the result the first one missed.
		logger.Warn("process_cancel_probe_failed", "process_id", proc.id, "error", probeErr,
			"requested", string(terminal))
		killCtx, killCancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
		if _, err := wsState.handle.Transport.Exec(killCtx, []string{"sh", "-c", buildKillCommand(jobDir)}, wsState.handle.WorkDir, nil); err != nil {
			logger.Warn("process_cancel_kill_failed", "process_id", proc.id, "error", err)
		}
		killCancel()

		retryCtx, retryCancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
		state, _, retryErr := b.probeProcess(retryCtx, wsState, jobDir)
		retryCancel()
		switch {
		case retryErr != nil:
			// Still unreadable. Record the outcome we cannot support as a
			// verified kill: failed says "it did not succeed", which is all we
			// know. The kill above has already been attempted, so the job is
			// not left orphaned either way.
			logger.Warn("process_cancel_unverified", "process_id", proc.id,
				"requested", string(terminal), "recorded", string(internal.ProcessFailed))
			terminal = internal.ProcessFailed
		case state == processStateDone:
			// The job wrote an exit code of its own, so it ended without
			// needing our signal: fold in what it actually did and leave the
			// requested kill status unrecorded. A job our signal did end
			// reports the signal-derived code and is therefore recorded failed
			// rather than cancelled — an imprecise label, but preferring the
			// observed outcome is what stops a genuine success being
			// overwritten, and that matters more than the label.
			settleCtx, settleCancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
			settled, err := b.reconcileProcess(settleCtx, wsState, proc)
			settleCancel()
			if err == nil && settled {
				return
			}
			terminal = internal.ProcessFailed
		default:
			// gone, running or starting: we signalled it and it left no exit
			// code of its own, so the requested status is the accurate one.
			// Fall through to record it and to retry the kill if it survived.
		}
	}

	proc.mu.Lock()
	// A probe or another canceller may have won the race while we probed.
	if isTerminalProcessStatus(proc.status) {
		proc.mu.Unlock()
		return
	}
	proc.status = terminal
	proc.exitCode = exitCodeForTerminal(terminal)
	proc.endedAt = time.Now()
	needDetach := proc.markFinalizedLocked()
	proc.mu.Unlock()

	// Signal the group using a context detached from the caller's so
	// cancellation still completes if the triggering request goes away.
	killCtx, cancel := context.WithTimeout(context.Background(), jobKillGrace+30*time.Second)
	defer cancel()
	if _, err := wsState.handle.Transport.Exec(killCtx, []string{"sh", "-c", buildKillCommand(jobDir)}, wsState.handle.WorkDir, nil); err != nil {
		logger.Warn("process_kill_failed", "process_id", proc.id, "error", err)
	}

	// On the no-setsid path the kill above does not reach the supervisor (see
	// waitForJobSupervisorExit), so it may still be draining readers and
	// writing exit_code/status into the job directory. Returning now would
	// leave that directory being written to after the cancel has been
	// reported, which races a workspace teardown's rm -rf and a test's
	// TempDir cleanup, and can capture an incomplete output tail below.
	if !b.waitForJobSupervisorExit(killCtx, wsState, jobDir, jobSupervisorExitWait) {
		logger.Warn("process_cancel_supervisor_survived", "process_id", proc.id)
	}

	// Capture whatever output the job produced and persist the terminal state
	// before (optionally) returning the workspace to network-off.
	b.finalizeJobRecord(killCtx, wsState, proc)
	if needDetach {
		detachProcessNetwork(killCtx, wsState, proc)
	}
}

// storedJobStatus serves a job from the host-side store. It is the fallback
// used when the workspace (or its in-memory process) is gone but the job
// record is still retained. The capped log tail is delivered once, then the
// cursor reports "done".
func (b *Backend) storedJobStatus(workspaceID, processID, cursor string) (*internal.ProcessStatusResult, error) {
	if b.jobStore == nil {
		return nil, fmt.Errorf("workspace %s not found", workspaceID)
	}
	e, ok := b.jobStore.Get(processID)
	if !ok || e.WorkspaceID != workspaceID {
		return nil, fmt.Errorf("process %s not found in workspace %s", processID, workspaceID)
	}

	cur := parseProcessCursor(cursor)
	output := ""
	if !cur.done {
		output = e.LogTail
		if output != "" && !strings.HasSuffix(output, "\n") {
			output += "\n"
		}
		if isTerminalProcessStatus(e.Status) {
			output += exitLogRecord(e.ExitCode)
		}
		cur = processCursor{done: true}
	}

	return &internal.ProcessStatusResult{
		ProcessInfo: internal.ProcessInfo{
			ID:       e.ID,
			Command:  e.Command,
			Status:   e.Status,
			ExitCode: e.ExitCode,
		},
		Output: output,
		Cursor: cur.String(),
	}, nil
}

// RecoverJobs reconciles persisted jobs after a daemon restart. Jobs whose
// workspace was recovered are adopted into memory and probed against the
// runtime's state files (the source of truth); jobs whose workspace is gone
// are marked interrupted. It never trusts the persisted status alone.
func (b *Backend) RecoverJobs(ctx context.Context) {
	if b.jobStore == nil {
		return
	}
	recovered := 0
	for _, e := range b.jobStore.All() {
		// A provision job is daemon-side orchestration and cannot survive a
		// restart (its goroutine is gone), so any non-terminal one is
		// interrupted rather than probed or adopted.
		if e.Kind == jobs.KindProvision {
			if !isTerminalProcessStatus(e.Status) {
				e.Status = internal.ProcessFailed
				if e.EndedAt.IsZero() {
					e.EndedAt = time.Now()
				}
				if err := b.jobStore.Put(e); err != nil {
					logger.Warn("recover_job_failed", "job_id", e.ID, "error", err)
				}
			}
			continue
		}

		key := processKey(e.WorkspaceID, e.ID)
		b.procMu.Lock()
		_, inMem := b.processes[key]
		b.procMu.Unlock()
		if inMem {
			continue
		}

		b.mu.RLock()
		wsState, ok := b.workspaces[e.WorkspaceID]
		b.mu.RUnlock()

		if !ok {
			// The workspace could not be recovered, so its job cannot be
			// running on this daemon. Mark it interrupted.
			if !isTerminalProcessStatus(e.Status) {
				e.Status = internal.ProcessFailed
				if e.EndedAt.IsZero() {
					e.EndedAt = time.Now()
				}
				if err := b.jobStore.Put(e); err != nil {
					logger.Warn("recover_job_failed", "job_id", e.ID, "error", err)
				}
			}
			continue
		}

		proc := &managedProcess{
			id:          e.ID,
			workspaceID: e.WorkspaceID,
			jobDir:      workspaceJobDir(e.WorkspaceID) + "/" + e.ID,
			command:     e.Command,
			status:      e.Status,
			exitCode:    e.ExitCode,
			startedAt:   e.StartedAt,
			allowNet:    e.AllowNetwork,
			// A recovered network-enabled job that was still running kept the
			// workspace attached across the restart (see adoptNetworkReference
			// below), so it does hold a reference.
			netAcquired:    e.AllowNetwork && !isTerminalProcessStatus(e.Status),
			timeoutSeconds: e.TimeoutSeconds,
			foreground:     e.Foreground,
			logTail:        e.LogTail,
		}

		// A persisted network-enabled job that was still non-terminal kept the
		// workspace's network attached across the restart. Account for that
		// reference before probing: if the probe finds the job already
		// finished, finalization must be able to detach the network.
		if e.AllowNetwork && !isTerminalProcessStatus(e.Status) {
			wsState.adoptNetworkReference()
		}

		b.procMu.Lock()
		b.processes[key] = proc
		b.procMu.Unlock()

		if _, err := b.reconcileProcess(ctx, wsState, proc); err != nil {
			logger.Warn("recover_job_reconcile_failed", "job_id", e.ID, "error", err)
			continue
		}

		// Re-arm the timeout for a job that is genuinely still running, using
		// the time remaining from its original start rather than a fresh full
		// timeout. A job already past its deadline is timed out immediately.
		proc.mu.Lock()
		timeoutSeconds := proc.timeoutSeconds
		startedAt := proc.startedAt
		rearm := timeoutSeconds > 0 && !isTerminalProcessStatus(proc.status) && proc.timer == nil
		proc.mu.Unlock()
		if rearm {
			remaining := time.Until(startedAt.Add(time.Duration(timeoutSeconds) * time.Second))
			if remaining <= 0 {
				b.cancelProcess(wsState, proc, internal.ProcessTimedOut)
			} else {
				proc.mu.Lock()
				proc.timer = time.AfterFunc(remaining, func() {
					b.cancelProcess(wsState, proc, internal.ProcessTimedOut)
				})
				proc.mu.Unlock()
			}
		}

		// Keep watching a recovered network-enabled job so its network is
		// detached promptly when it finishes, even if nobody polls it.
		proc.mu.Lock()
		watchNet := proc.allowNet && !isTerminalProcessStatus(proc.status)
		proc.mu.Unlock()
		if watchNet {
			go b.watchProcess(wsState, key, proc)
		}
		recovered++
	}
	if recovered > 0 {
		logger.Info("jobs_recovered", "count", recovered)
	}
}

// PruneJobs removes persisted job records (and their retained log tails) older
// than the configured retention, and drops the matching terminal in-memory
// process records so b.processes tracks live work rather than history. It
// returns the number of persisted records removed.
func (b *Backend) PruneJobs(now time.Time) int {
	b.pruneProvisionJobs(now)
	if b.jobLimits.Retention > 0 {
		b.pruneProcesses(now.Add(-b.jobLimits.Retention))
	}
	if b.jobStore == nil || b.jobLimits.Retention <= 0 {
		return 0
	}
	cutoff := now.Add(-b.jobLimits.Retention)
	removed := 0
	for _, e := range b.jobStore.FinishedBefore(cutoff) {
		if err := b.jobStore.Remove(e.ID); err != nil {
			logger.Warn("prune_job_failed", "job_id", e.ID, "error", err)
			continue
		}
		removed++
	}
	return removed
}

// pruneProcesses forgets terminal process records that ended before cutoff.
// Only records whose result has already been captured and persisted are
// dropped: GetProcessStatus then falls back to the host-side job store, so the
// job's status and retained tail stay queryable while the daemon stops holding
// one managedProcess per job a workspace ever ran.
func (b *Backend) pruneProcesses(cutoff time.Time) {
	b.procMu.Lock()
	defer b.procMu.Unlock()
	for key, proc := range b.processes {
		proc.mu.Lock()
		drop := isTerminalProcessStatus(proc.status) &&
			proc.finalized &&
			proc.tailCaptured &&
			!proc.endedAt.IsZero() &&
			proc.endedAt.Before(cutoff)
		proc.mu.Unlock()
		if drop {
			delete(b.processes, key)
		}
	}
}

// forgetProvisionJobsForWorkspace drops in-memory provision job records for a
// workspace that has just been destroyed, so they do not accumulate forever
// when retention is disabled. The persisted jobs-store record remains (and the
// status API falls back to it) unless retention is also disabled, in which
// case its "keep until workspace cleanup" lifetime ends here.
func (b *Backend) forgetProvisionJobsForWorkspace(workspaceID string) {
	b.provMu.Lock()
	for id, job := range b.provisionJobs {
		job.mu.Lock()
		match := job.workspaceID == workspaceID
		job.mu.Unlock()
		if match {
			delete(b.provisionJobs, id)
		}
	}
	b.provMu.Unlock()

	if b.jobStore != nil && b.jobLimits.Retention <= 0 {
		for _, e := range b.jobStore.ListForWorkspace(workspaceID) {
			if err := b.jobStore.Remove(e.ID); err != nil {
				logger.Warn("remove_job_record_failed", "job_id", e.ID, "error", err)
			}
		}
	}
}

// pruneProvisionJobs drops finished in-memory provision jobs older than the
// retention window, so a long-running daemon does not accumulate them forever.
func (b *Backend) pruneProvisionJobs(now time.Time) {
	if b.jobLimits.Retention <= 0 {
		return
	}
	cutoff := now.Add(-b.jobLimits.Retention)
	b.provMu.Lock()
	defer b.provMu.Unlock()
	for id, job := range b.provisionJobs {
		job.mu.Lock()
		terminal := isTerminalProcessStatus(job.status)
		end := job.endedAt
		job.mu.Unlock()
		if terminal && !end.IsZero() && end.Before(cutoff) {
			delete(b.provisionJobs, id)
		}
	}
}

// interruptJobsForWorkspace marks every non-terminal persisted job for a
// workspace as failed, for the case where the workspace's runtime is already
// gone (a leftover destroyed by ID, with no in-memory process to probe).
func (b *Backend) interruptJobsForWorkspace(workspaceID string, now time.Time) {
	if b.jobStore == nil {
		return
	}
	for _, e := range b.jobStore.ListForWorkspace(workspaceID) {
		if isTerminalProcessStatus(e.Status) {
			continue
		}
		e.Status = internal.ProcessFailed
		if e.EndedAt.IsZero() {
			e.EndedAt = now
		}
		if err := b.jobStore.Put(e); err != nil {
			logger.Warn("interrupt_job_failed", "job_id", e.ID, "error", err)
		}
	}
}

// removeWorkspaceJobDir deletes a workspace's background-job directory from
// inside the runtime. Callers run it while the runtime is still alive, before
// the teardown that makes exec impossible.
//
// It matters most where the workspace's /tmp is the host's: a process runtime
// whose workspaces are Unix accounts (netbsd-account) leaves /tmp/.wsd-jobs-<id>
// behind after the account is deleted, owned by a uid that no longer exists.
// The next workspace is unaffected (its directory is its own), so this is
// housekeeping rather than correctness — which is why a failure is logged and
// ignored instead of failing the destroy.
func (b *Backend) removeWorkspaceJobDir(ctx context.Context, handle *runtime.RuntimeHandle, workspaceID string) {
	if handle == nil || handle.Transport == nil {
		return
	}
	dir := workspaceJobDir(workspaceID)
	rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	res, err := handle.Transport.Exec(rmCtx, []string{"sh", "-c", "rm -rf " + shellQuote(dir)}, "", nil)
	if err != nil {
		logger.Warn("job_dir_remove_failed", "workspace_id", workspaceID, "dir", dir, "error", err)
		return
	}
	if res.ExitCode != 0 {
		logger.Warn("job_dir_remove_failed", "workspace_id", workspaceID, "dir", dir,
			"exit_code", res.ExitCode, "stderr", strings.TrimSpace(res.Stderr))
	}
}

// finalizeJobsForWorkspace marks any still-active jobs for a workspace as
// interrupted and captures their output tails before the workspace's runtime
// is torn down. Persisted records are retained for the retention window.
func (b *Backend) finalizeJobsForWorkspace(ctx context.Context, wsState *workspaceState) {
	prefix := wsState.workspace.ID + "/"
	b.procMu.Lock()
	var procs []*managedProcess
	for key, proc := range b.processes {
		if strings.HasPrefix(key, prefix) {
			procs = append(procs, proc)
		}
	}
	b.procMu.Unlock()

	// Probe before finalizing: a job that succeeded but was never polled must
	// be recorded as succeeded, not interrupted. The runtime is still up at
	// this point (callers finalize before tearing it down); use a context not
	// tied to the caller so a cancelled request still gets the real result.
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, proc := range procs {
		if done, err := b.reconcileProcess(probeCtx, wsState, proc); err != nil {
			logger.Warn("process_finalize_probe_failed", "process_id", proc.id, "error", err)
		} else if done {
			// reconcileProcess already captured and persisted the real result.
			continue
		}
		proc.mu.Lock()
		if !isTerminalProcessStatus(proc.status) {
			proc.status = internal.ProcessFailed
			proc.exitCode = exitCodeForTerminal(internal.ProcessFailed)
			proc.endedAt = time.Now()
			if proc.timer != nil {
				proc.timer.Stop()
			}
			proc.finalized = true
		}
		proc.mu.Unlock()
		b.finalizeJobRecord(probeCtx, wsState, proc)
	}
}
