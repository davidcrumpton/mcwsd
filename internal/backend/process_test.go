package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/jobs"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/secrets"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// localTransport is a runtime.ExecTransport that runs commands with the host
// shell, rooted at a temp directory. It lets the background-job machinery be
// exercised end to end (supervisor shim, detached launch, probes, stream
// reads and cancellation) without a container runtime. Absolute job-runtime
// paths are rewritten under root so tests never touch the host's /tmp.
type localTransport struct {
	root string

	mu         sync.Mutex
	netEnabled []bool
}

func (t *localTransport) rewrite(s string) string {
	return strings.ReplaceAll(s, jobRuntimeDir, t.root)
}

func (t *localTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	argv := make([]string, len(cmd))
	copy(argv, cmd)
	// cmd is expected to be ["sh","-c",script]; rewrite any job paths.
	for i, a := range argv {
		argv[i] = t.rewrite(a)
	}
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if workDir != "" {
		c.Dir = workDir
	}
	// The backend passes granted secrets as extra environment entries; honour
	// them so the secret path is exercised end to end.
	if len(env) > 0 {
		c.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	// Mirror the real transport contract (internal/script.runHostCommand):
	// when the caller's context ended, report ctx.Err() itself rather than the
	// signal-derived exit error the killed command happens to produce. The
	// backend classifies a failed start from this error, so a test transport
	// that reported something else would be testing a contract that does not
	// exist in production.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			return nil, err
		}
		code = exitErr.ExitCode()
	}
	return &internal.ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code}, nil
}

func (t *localTransport) SetNetwork(_ context.Context, enabled bool) error {
	t.mu.Lock()
	t.netEnabled = append(t.netEnabled, enabled)
	t.mu.Unlock()
	return nil
}

func (t *localTransport) networkCalls() []bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]bool(nil), t.netEnabled...)
}

func (t *localTransport) CopyDirIn(context.Context, string, string) error { return nil }

func (t *localTransport) ReadFile(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(t.rewrite(path))
}

func (t *localTransport) WriteFile(_ context.Context, path string, content []byte, mode int64) error {
	path = t.rewrite(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return err
	}
	// The real ExecTransport carries an existing file's bits across its
	// temp-file rename, so mode 0 means "preserve"; anything else is applied
	// explicitly. Modelling that here is what lets a test catch a caller that
	// asks for 0644 and silently strips a script's exec bit.
	if mode != 0 {
		return os.Chmod(path, os.FileMode(mode))
	}
	return nil
}

// newJobTestBackend builds a Backend with one workspace backed by a
// localTransport rooted at a temp directory.
func newJobTestBackend(t *testing.T) (*Backend, *internal.Workspace) {
	t.Helper()
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	store, err := state.NewStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("state store: %v", err)
	}
	ws := &internal.Workspace{ID: "ws-test", WorkDir: repoDir}
	handle := &runtime.RuntimeHandle{
		OS:        runtime.OSLinux,
		Isolation: runtime.IsolationContainer,
		WorkDir:   repoDir,
		Transport: &localTransport{root: root},
	}
	b := &Backend{
		workspaces: map[string]*workspaceState{
			"ws-test": {workspace: ws, handle: handle, secrets: map[string]int{}},
		},
		processes:    make(map[string]*managedProcess),
		secretBroker: secrets.NewBroker(""),
		stateStore:   store,
	}
	return b, ws
}

// newJobTestBackendWithStore is newJobTestBackend plus a host-side jobs store
// rooted in the same temp directory, and the given limits.
func newJobTestBackendWithStore(t *testing.T, limits jobs.Limits) (*Backend, *internal.Workspace) {
	t.Helper()
	b, ws := newJobTestBackend(t)
	root := b.workspaces["ws-test"].handle.Transport.(*localTransport).root
	store, err := jobs.NewStore(filepath.Join(root, "jobs.json"))
	if err != nil {
		t.Fatalf("jobs store: %v", err)
	}
	b.jobStore = store
	b.jobLimits = limits
	return b, ws
}

// pollUntilDone polls until the daemon reports the stream finished (cursor
// "done") and returns the final status, exit code and collected output.
//
// A terminal status alone is not the end of the stream: the poll that observes
// it can also carry output the daemon had not read back yet, and then the exit
// record and the "done" cursor arrive on the next poll. On OpenBSD this is the
// normal case for a cancelled job, because its shell writes "Terminated " to
// the job's stderr at the moment of the kill, so the data and the terminal
// status land on the same poll. Asserting "done" straight after a terminal
// status therefore passed on Linux/macOS/FreeBSD and failed on OpenBSD.
func pollUntilDone(t *testing.T, b *Backend, ws *internal.Workspace, id, cursor string) (internal.ProcessStatus, int, string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var out strings.Builder
	for {
		res, err := b.GetProcessStatus(context.Background(), ws, id, cursor)
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		out.WriteString(res.Output)
		cursor = res.Cursor
		if cursor == "done" {
			return res.Status, res.ExitCode, out.String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish; status=%s cursor=%s", res.Status, res.Cursor)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pollProcess polls until the job is terminal or the deadline passes.
func pollProcess(t *testing.T, b *Backend, ws *internal.Workspace, id, cursor string) (internal.ProcessStatus, string, string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := b.GetProcessStatus(context.Background(), ws, id, cursor)
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		cursor = res.Cursor
		if isTerminalProcessStatus(res.Status) {
			return res.Status, cursor, res.Output
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish; status=%s output=%q", res.Status, res.Output)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// jobDirState renders a job's raw state files for a failure message.
//
// Which of them exist, and what they say, is what separates the two ways a job
// can end up reported as failed: the supervisor writing a non-zero exit_code of
// its own (the shell it ran really did exit non-zero, e.g. 141 for SIGPIPE), or
// the daemon concluding the supervisor died without recording one -- "gone", or
// "starting" past jobStartTimeout -- which records exit code 1 with no
// exit_code file at all. Without this, a failure says only "failed".
func jobDirState(b *Backend, ws *internal.Workspace, id string) string {
	jobDir := workspaceJobDir(ws.ID) + "/" + id
	tr := b.workspaces[ws.ID].handle.Transport
	parts := make([]string, 0, 6)
	for _, name := range []string{"launched", "shim", "pid", "pgid", "exit_code", "status"} {
		data, err := tr.ReadFile(context.Background(), jobDir+"/"+name)
		if err != nil {
			parts = append(parts, name+"=<absent>")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%q", name, strings.TrimSpace(string(data))))
	}
	return "job state: " + strings.Join(parts, " ")
}

func TestBackgroundJobLifecycle(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: `printf 'hello\n'; printf 'oops\n' 1>&2; sleep 0.3; printf 'bye\n'`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	if info.Status != internal.ProcessQueued {
		t.Fatalf("new job status = %q, want queued", info.Status)
	}

	// Collect output incrementally using the returned cursor; polling twice
	// must not replay the same bytes. The stream is finished when the cursor
	// says "done": a terminal status can still be followed by output the
	// daemon had not read back yet.
	var collected strings.Builder
	cursor := ""
	var lastStatus internal.ProcessStatus
	var exitCode int
	started := time.Now()
	// Deliberately well past jobStartTimeout. The daemon fails a job that has
	// not started after that long, and startedAt is stamped before this
	// deadline is computed, so a deadline of the same order (it was 15s
	// against a 15s jobStartTimeout) lets the daemon's verdict always win and
	// hides which of the two the test observed.
	deadline := started.Add(2 * jobStartTimeout)
	for {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		collected.WriteString(res.Output)
		cursor = res.Cursor
		lastStatus = res.Status
		exitCode = res.ExitCode
		if cursor == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish after %s; status=%s exit=%d; %s",
				time.Since(started).Round(time.Millisecond), res.Status, res.ExitCode,
				jobDirState(b, ws, info.ID))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastStatus != internal.ProcessSucceeded {
		t.Fatalf("final status = %q, want succeeded (after %s, exit %d); %s\ncollected output:\n%s",
			lastStatus, time.Since(started).Round(time.Millisecond), exitCode,
			jobDirState(b, ws, info.ID), collected.String())
	}

	got := collected.String()
	for _, want := range []string{
		`"stream":"stdout"`, `"line":"hello"`,
		`"stream":"stderr"`, `"line":"oops"`,
		`"line":"bye"`, `"event":"exit"`, `"exit_code":0`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("combined log missing %q:\n%s", want, got)
		}
	}

	// Reading again after completion with the terminal cursor is a no-op,
	// and the record is still queryable.
	final, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
	if err != nil {
		t.Fatalf("GetProcessStatus after completion: %v", err)
	}
	if final.Output != "" {
		t.Errorf("expected no new output after terminal cursor, got %q", final.Output)
	}
	if !isTerminalProcessStatus(final.Status) {
		t.Errorf("record no longer queryable: status=%q", final.Status)
	}
}

func TestBackgroundJobCancelKeepsRecord(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	// Wait until it is actually running.
	running := false
	for i := 0; i < 100; i++ {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if res.Status == internal.ProcessRunning {
			running = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !running {
		t.Fatalf("job never reached running state")
	}

	if err := b.KillProcess(ctx, ws, info.ID); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}

	status, code, _ := pollUntilDone(t, b, ws, info.ID, "")
	if status != internal.ProcessCancelled {
		t.Fatalf("status after kill = %q, want cancelled", status)
	}
	if code != exitCodeCancelled {
		t.Fatalf("cancelled exit code = %d, want %d", code, exitCodeCancelled)
	}
	cursor := "done"

	// The record must remain queryable after cancellation.
	res, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
	if err != nil {
		t.Fatalf("GetProcessStatus after kill: %v", err)
	}
	if res.Status != internal.ProcessCancelled {
		t.Fatalf("record lost after kill: status=%q", res.Status)
	}
}

// waitForJobSupervisorExit is what makes the guarantee above hold, so pin its
// semantics directly rather than relying on winning the race end to end: it must
// not report the supervisor gone while the process is still running, and must
// notice as soon as it has exited.
//
// The "shim" file is written here by hand with the pid of a process this test
// owns, which is the same thing the supervisor does with its own pid.
func TestWaitForJobSupervisorExit(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()
	wsState := b.workspaces["ws-test"]

	// A stand-in supervisor: alive until this test kills it.
	helper := exec.Command("sleep", "30")
	if err := helper.Start(); err != nil {
		t.Fatalf("start stand-in supervisor: %v", err)
	}
	defer func() {
		helper.Process.Kill()
		helper.Wait()
	}()

	jobDir := workspaceJobDir(ws.ID) + "/proc-standin"
	realDir := wsState.handle.Transport.(*localTransport).rewrite(jobDir)
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("mkdir job dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "shim"), []byte(fmt.Sprintf("%d\n", helper.Process.Pid)), 0o644); err != nil {
		t.Fatalf("write shim: %v", err)
	}

	state, err := b.jobSupervisorState(ctx, wsState, jobDir)
	if err != nil {
		t.Fatalf("jobSupervisorState: %v", err)
	}
	if state != "alive" {
		t.Fatalf("state = %q, want alive", state)
	}

	if b.waitForJobSupervisorExit(ctx, wsState, jobDir, 200*time.Millisecond) {
		t.Fatal("reported the supervisor gone while it was still running")
	}

	// Reap it before checking: a zombie still answers kill -0, so waiting is
	// what distinguishes "exited" from "still running".
	helper.Process.Kill()
	helper.Wait()

	if !b.waitForJobSupervisorExit(ctx, wsState, jobDir, 5*time.Second) {
		t.Fatal("did not notice the supervisor had exited")
	}

	// A job whose supervisor never identified itself has nothing to wait for.
	if err := os.Remove(filepath.Join(realDir, "shim")); err != nil {
		t.Fatalf("remove shim: %v", err)
	}
	if !b.waitForJobSupervisorExit(ctx, wsState, jobDir, 200*time.Millisecond) {
		t.Fatal("reported a supervisor still running when none had recorded itself")
	}
}

// A cancel must not return while the job's supervisor is still writing into the
// job directory.
//
// On the no-setsid path (OpenBSD and macOS have only the setsid(2) syscall, no
// setsid(1) binary) the supervisor enables job control and records the *child's*
// group in "pgid", so it is not in the group the kill signals. It lives on to
// drain the stream readers, remove the fifos and write exit_code/status. A
// KillProcess that returned first left those writes to race the caller's
// cleanup -- t.TempDir's RemoveAll in a test, a workspace teardown's rm -rf in
// production -- which is what made TestJobPerWorkspaceLimit fail on OpenBSD
// with "unlinkat .../proc-<id>: directory not empty".
//
// The job below is built to make the supervisor really outlive the kill rather
// than to win a narrow race: a descendant that ignores SIGTERM holds the job's
// output fds, and when the job's process group was not recorded (pgid=<absent>,
// which this backend produces often enough to have been seen in a plain run)
// only the child pid is signalled. The descendant then keeps the supervisor's
// stream readers from seeing EOF, so the supervisor lives until its two-second
// watchdog. Without the wait this fails 3 runs in 3; with it, it passes 3 in 3.
func TestKillProcessWaitsForSupervisorExit(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	// A descendant that ignores SIGTERM and holds the job's output fds. When
	// the job's process group is not recorded (see the pgid note above) only
	// the child pid is signalled, so this descendant survives and keeps the
	// supervisor's stream readers from seeing EOF -- which is exactly what
	// keeps the supervisor alive after the kill. It exits on its own after
	// five seconds, so a run that does not wait cannot leak it.
	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: `sh -c 'trap "" TERM; sleep 5' & sleep 30`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	wsState := b.workspaces["ws-test"]
	jobDir := workspaceJobDir(ws.ID) + "/" + info.ID

	// Wait for the supervisor to identify itself, so what follows is a
	// statement about a real process rather than a missing state file.
	deadline := time.Now().Add(10 * time.Second)
	for {
		state, err := b.jobSupervisorState(ctx, wsState, jobDir)
		if err == nil && state == "alive" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervisor never started: state=%q err=%v", state, err)
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := b.KillProcess(ctx, ws, info.ID); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}

	// Checked immediately, with no polling: KillProcess is the thing under
	// test, and giving the supervisor more time here would hide exactly the
	// window this is about.
	state, err := b.jobSupervisorState(ctx, wsState, jobDir)
	if err != nil {
		t.Fatalf("jobSupervisorState after kill: %v", err)
	}
	if state == "alive" {
		t.Fatal("supervisor still running after KillProcess returned; it is still writing into the job directory")
	}
}

func TestBackgroundJobCompletesDespiteOrphanedOutputHolder(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	// The direct command exits but leaves a descendant that inherited
	// stdout/stderr and briefly outlives it. Recording the terminal state must
	// not depend on every descendant closing its fds, or the job would hang in
	// "running" forever (the OpenBSD no-setsid case). The supervisor bounds
	// the wait for its stream readers, so this job must still finish.
	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: "sleep 4 & echo done",
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	status, _, _ := pollProcess(t, b, ws, info.ID, "")
	if status != internal.ProcessSucceeded {
		t.Fatalf("status = %q, want succeeded", status)
	}

	// Re-read the whole log from the start: pollProcess only returns the final
	// poll's delta, and "done" may have been consumed by an earlier poll.
	final, err := b.GetProcessStatus(ctx, ws, info.ID, "")
	if err != nil {
		t.Fatalf("GetProcessStatus: %v", err)
	}
	if !strings.Contains(final.Output, `"line":"done"`) {
		t.Fatalf("output missing done: %q", final.Output)
	}
}

func TestBackgroundJobKillReapsForkedDescendants(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	// The command forks a descendant that outlives the wrapper shell and would
	// write a marker after a short delay. Cancelling must signal the whole
	// process group, not just the wrapper, or the descendant survives and the
	// marker appears. On OpenBSD, "sh -c CMD" forks a wrapper and there is no
	// setsid(1), so this is the case the supervisor's job-control fallback
	// exists to handle.
	marker := filepath.Join(ws.WorkDir, "survived")
	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: fmt.Sprintf("( sleep 3; : > %s ) & sleep 30", shellQuote(marker)),
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	// Wait until it is actually running before cancelling.
	for i := 0; i < 100; i++ {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if res.Status == internal.ProcessRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := b.KillProcess(ctx, ws, info.ID); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	// Give the forked descendant enough time to have written the marker if it
	// had survived the cancel.
	time.Sleep(4 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("forked descendant survived cancellation and wrote its marker")
	}
}

func TestBackgroundJobCursorIsIncremental(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: "printf 'alpha\\n'; sleep 0.6; printf 'beta\\n'",
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	var all strings.Builder
	cursor := ""
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		// Each poll must return only new records, never repeat earlier ones.
		if strings.Count(res.Output, `"line":"alpha"`) > 1 {
			t.Fatalf("alpha was replayed within a single poll: %q", res.Output)
		}
		all.WriteString(res.Output)
		cursor = res.Cursor
		if isTerminalProcessStatus(res.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish; status=%s", res.Status)
		}
		time.Sleep(100 * time.Millisecond)
	}

	got := all.String()
	if n := strings.Count(got, `"line":"alpha"`); n != 1 {
		t.Errorf("alpha appeared %d times across polls, want exactly 1:\n%s", n, got)
	}
	if n := strings.Count(got, `"line":"beta"`); n != 1 {
		t.Errorf("beta appeared %d times across polls, want exactly 1:\n%s", n, got)
	}
}

func TestBackgroundJobAllowNetwork(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command:      "printf 'x\\n'",
		AllowNetwork: true,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	calls := ft.networkCalls()
	// Network must have been attached for the job and detached when it
	// finished.
	if len(calls) == 0 || calls[0] != true {
		t.Fatalf("expected network attach first, got %v", calls)
	}
	last := calls[len(calls)-1]
	if last != false {
		t.Fatalf("expected network detached after job, got %v", calls)
	}
}

func TestBackgroundJobTimeout(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command:        "sleep 30",
		TimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	status, cursor, _ := pollProcess(t, b, ws, info.ID, "")
	if status != internal.ProcessTimedOut {
		t.Fatalf("status after timeout = %q, want timed_out", status)
	}
	res, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
	if err != nil {
		t.Fatalf("GetProcessStatus after timeout: %v", err)
	}
	if res.ExitCode != exitCodeTimedOut {
		t.Fatalf("timed-out exit code = %d, want %d", res.ExitCode, exitCodeTimedOut)
	}
}

func TestParseProcessCursor(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want processCursor
	}{
		{name: "empty means beginning", in: "", want: processCursor{}},
		{name: "whitespace", in: "   ", want: processCursor{}},
		{name: "done", in: "done", want: processCursor{done: true}},
		{name: "offsets", in: "12:34", want: processCursor{outOffset: 12, errOffset: 34}},
		{name: "zero offsets", in: "0:0", want: processCursor{}},
		{name: "malformed", in: "nope", want: processCursor{}},
		{name: "one field", in: "12", want: processCursor{}},
		{name: "negative", in: "-1:5", want: processCursor{}},
		{name: "non-numeric", in: "a:b", want: processCursor{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseProcessCursor(tt.in); got != tt.want {
				t.Fatalf("parseProcessCursor(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

func TestProcessCursorRoundTrip(t *testing.T) {
	for _, c := range []processCursor{
		{},
		{outOffset: 5, errOffset: 7},
		{done: true},
	} {
		if got := parseProcessCursor(c.String()); got != c {
			t.Fatalf("round trip of %+v through %q gave %+v", c, c.String(), got)
		}
	}
}

func TestStreamToLogCompleteLines(t *testing.T) {
	out, consumed := streamToLog("stdout", []byte("hello\nworld\n"))
	if consumed != int64(len("hello\nworld\n")) {
		t.Fatalf("consumed = %d, want %d", consumed, len("hello\nworld\n"))
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d records, want 2: %q", len(lines), out)
	}
	for i, want := range []string{"hello", "world"} {
		var rec processLogRecord
		if err := json.Unmarshal([]byte(lines[i]), &rec); err != nil {
			t.Fatalf("record %d not valid JSON: %v", i, err)
		}
		if rec.Stream != "stdout" || rec.Line != want {
			t.Fatalf("record %d = %+v, want stream=stdout line=%q", i, rec, want)
		}
		if rec.TS == "" {
			t.Fatalf("record %d has empty ts", i)
		}
	}
}

func TestStreamToLogPartialLineIsNotConsumed(t *testing.T) {
	// A trailing partial line must be left for the next poll so it is never
	// split across records.
	out, consumed := streamToLog("stderr", []byte("done\npartial"))
	if consumed != int64(len("done\n")) {
		t.Fatalf("consumed = %d, want %d", consumed, len("done\n"))
	}
	if !strings.Contains(out, `"line":"done"`) {
		t.Fatalf("missing complete line record: %q", out)
	}
	if strings.Contains(out, "partial") {
		t.Fatalf("partial line should not be emitted yet: %q", out)
	}
}

func TestStreamToLogNoNewline(t *testing.T) {
	out, consumed := streamToLog("stdout", []byte("no newline yet"))
	if out != "" || consumed != 0 {
		t.Fatalf("streamToLog without newline = (%q, %d), want empty and 0", out, consumed)
	}
}

func TestStreamToLogStripsCarriageReturn(t *testing.T) {
	out, _ := streamToLog("stdout", []byte("hi\r\n"))
	if strings.Contains(out, `\r`) {
		t.Fatalf("carriage return not stripped: %q", out)
	}
}

func TestExitLogRecord(t *testing.T) {
	var rec processLogRecord
	if err := json.Unmarshal([]byte(exitLogRecord(3)), &rec); err != nil {
		t.Fatalf("exit record not valid JSON: %v", err)
	}
	if rec.Event != "exit" || rec.ExitCode == nil || *rec.ExitCode != 3 {
		t.Fatalf("exit record = %+v, want event=exit exit_code=3", rec)
	}
}

func TestBuildJobLaunchCommand(t *testing.T) {
	jobDir := "/tmp/.wsd-jobs-ws-abc/proc-abc"
	cmd := buildJobLaunchCommand(jobDir, `echo "hello; rm -rf /"`, 4096)

	// Must detach (setsid preferred, nohup fallback) and return immediately.
	for _, want := range []string{"setsid", "nohup", "exit 0", "</dev/null", ">/dev/null", " 2>&1 &"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("launch command missing %q:\n%s", want, cmd)
		}
	}
	// The job directory and supervisor path must be referenced.
	if !strings.Contains(cmd, jobDir) {
		t.Errorf("launch command missing job dir:\n%s", cmd)
	}
	if !strings.Contains(cmd, supervisorPath(jobDir)) {
		t.Errorf("launch command missing supervisor path:\n%s", cmd)
	}
	// The user command and the detached flag must be passed through as
	// separate, safely quoted arguments.
	if !strings.Contains(cmd, `'echo "hello; rm -rf /"'`) {
		t.Errorf("user command not single-quoted:\n%s", cmd)
	}
	// Detached flag and per-stream log limit are passed as separate args.
	if !strings.Contains(cmd, " 1 4096 </dev/null") {
		t.Errorf("setsid branch should pass detached flag 1 and limit 4096:\n%s", cmd)
	}
	if !strings.Contains(cmd, " 0 4096 </dev/null") {
		t.Errorf("nohup branch should pass detached flag 0 and limit 4096:\n%s", cmd)
	}
}

func TestBuildKillCommand(t *testing.T) {
	cmd := buildKillCommand("/tmp/.wsd-jobs/proc-abc")
	for _, want := range []string{"kill -TERM", "kill -KILL", "$d/pid", "$d/pgid", "exit 0"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("kill command missing %q:\n%s", want, cmd)
		}
	}
	// Group cancellation is attempted before the plain pid kill.
	if strings.Index(cmd, `kill -TERM -"$pgid"`) > strings.Index(cmd, `kill -TERM "$pid"`) {
		t.Errorf("expected group TERM before pid TERM:\n%s", cmd)
	}
}

func TestSupervisorScriptIsPosixAndRecordsState(t *testing.T) {
	for _, want := range []string{
		"#!/bin/sh",
		`"$jobdir/stdout"`,
		`"$jobdir/stderr"`,
		// State files are written through put(), which renames a temp file
		// into place so a concurrent probe never sees a half-written file.
		`"$jobdir/.$1.tmp"`,
		`"$jobdir/$1"`,
		`put shim "$$"`,
		`put pid "$child"`,
		`put pgid`,
		`put exit_code "$rc"`,
		`put status succeeded`,
		`put status failed`,
		"mkfifo",
		"out.fifo",
		"err.fifo",
		"wait",
	} {
		if !strings.Contains(jobSupervisorScript, want) {
			t.Errorf("supervisor script missing %q", want)
		}
	}
	// No bash-only constructs.
	for _, bad := range []string{"[[", "function ", "arr=("} {
		if strings.Contains(jobSupervisorScript, bad) {
			t.Errorf("supervisor script uses non-POSIX construct %q", bad)
		}
	}
}

// A probe that lands while the supervisor is creating its pid file must not
// conclude the job died. Reading an empty pid made `kill -0 ""` fail, which
// reported "gone" and marked a healthy job failed — the flake that failed
// TestBackgroundJobLifecycle on CI.
func TestProbeTreatsUnreadableShimPidAsRunning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "empty", content: ""},
		{name: "partial", content: "\n"},
		{name: "garbage", content: "not-a-pid\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newJobTestBackend(t)
			ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
			jobDir := filepath.Join(ft.root, "proc-shim-"+tc.name)
			if err := os.MkdirAll(jobDir, 0o755); err != nil {
				t.Fatalf("mkdir job dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(jobDir, "shim"), []byte(tc.content), 0o644); err != nil {
				t.Fatalf("write shim: %v", err)
			}

			state, _, err := b.probeProcess(context.Background(), b.workspaces["ws-test"], jobDir)
			if err != nil {
				t.Fatalf("probeProcess: %v", err)
			}
			if state == processStateGone {
				t.Fatal("probe reported gone for an unreadable pid; a healthy job would be marked failed")
			}
			if state != processStateRunning {
				t.Fatalf("state = %v, want running", state)
			}
		})
	}
}

// A pid file naming a process that no longer exists must still be reported as
// gone, so a supervisor killed from outside is not waited on forever.
func TestProbeReportsGoneForDeadPid(t *testing.T) {
	b, _ := newJobTestBackend(t)
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	jobDir := filepath.Join(ft.root, "proc-dead-pid")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatalf("mkdir job dir: %v", err)
	}
	// Spawn and reap a process so its pid is definitely not in use.
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn helper: %v", err)
	}
	deadPid := cmd.Process.Pid
	if err := os.WriteFile(filepath.Join(jobDir, "shim"), []byte(fmt.Sprintf("%d\n", deadPid)), 0o644); err != nil {
		t.Fatalf("write shim: %v", err)
	}

	state, _, err := b.probeProcess(context.Background(), b.workspaces["ws-test"], jobDir)
	if err != nil {
		t.Fatalf("probeProcess: %v", err)
	}
	if state != processStateGone {
		t.Fatalf("state = %v, want gone", state)
	}
}

func TestIsTerminalProcessStatus(t *testing.T) {
	terminal := []internal.ProcessStatus{
		internal.ProcessSucceeded, internal.ProcessFailed,
		internal.ProcessCancelled, internal.ProcessTimedOut,
	}
	for _, s := range terminal {
		if !isTerminalProcessStatus(s) {
			t.Errorf("isTerminalProcessStatus(%q) = false, want true", s)
		}
	}
	for _, s := range []internal.ProcessStatus{internal.ProcessQueued, internal.ProcessRunning} {
		if isTerminalProcessStatus(s) {
			t.Errorf("isTerminalProcessStatus(%q) = true, want false", s)
		}
	}
}

// --- Phase 2: durability, recovery and limits ---

func TestJobPerWorkspaceLimit(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxPerWorkspace: 1})
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("first StartProcess: %v", err)
	}
	defer b.KillProcess(ctx, ws, info.ID)

	_, err = b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "echo second"})
	if err == nil {
		t.Fatal("second job should have been rejected by the per-workspace limit")
	}
	if !strings.Contains(err.Error(), "limit") {
		t.Fatalf("rejection error should mention the limit, got: %v", err)
	}
}

func TestJobTotalLimit(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxTotal: 1})
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("first StartProcess: %v", err)
	}
	defer b.KillProcess(ctx, ws, info.ID)

	if _, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "echo second"}); err == nil {
		t.Fatal("second job should have been rejected by the total limit")
	}
}

func TestJobLogCap(t *testing.T) {
	const limit = 64
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxLogBytes: limit})
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: "i=0; while [ $i -lt 500 ]; do printf 'line-%03d-abcdefghij\\n' $i; i=$((i+1)); done",
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	// Inspect the on-disk raw stream: it must be capped (allowing for one
	// line of overshoot, since the reader stops after the line that crosses
	// the limit).
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	raw := filepath.Join(ft.rewrite(workspaceJobDir(ws.ID)), info.ID, "stdout")
	st, err := os.Stat(raw)
	if err != nil {
		t.Fatalf("stat capped stdout: %v", err)
	}
	if st.Size() > limit+64 {
		t.Fatalf("capped stdout is %d bytes, want <= %d", st.Size(), limit+64)
	}
}

// One workspace's job state must not be reachable from another workspace's
// writes. On netbsd-account each workspace is a separate Unix account sharing
// one /tmp, so a directory created by workspace A is writable by A only: a
// single shared job directory made every later workspace's first background job
// fail with "permission denied" while it installed the supervisor script.
//
// The test models that by making workspace A's job directory read-only, which
// is what another account's directory looks like, and then starting a job in
// workspace B. It passes only while the two workspaces have separate paths.
func TestJobStateIsPerWorkspace(t *testing.T) {
	b, wsA := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()
	ft := b.workspaces[wsA.ID].handle.Transport.(*localTransport)

	// A second workspace in the same runtime: same transport, same /tmp.
	wsB := &internal.Workspace{ID: "ws-other", WorkDir: wsA.WorkDir}
	b.mu.Lock()
	b.workspaces[wsB.ID] = &workspaceState{
		workspace: wsB,
		handle: &runtime.RuntimeHandle{
			OS:        runtime.OSLinux,
			Isolation: runtime.IsolationContainer,
			WorkDir:   wsA.WorkDir,
			Transport: ft,
		},
		secrets: map[string]int{},
	}
	b.mu.Unlock()

	// Workspace A runs a job, leaving its directory behind owned by A.
	infoA, err := b.StartProcess(ctx, wsA, internal.StartProcessRequest{Command: "printf 'a\\n'"})
	if err != nil {
		t.Fatalf("workspace A StartProcess: %v", err)
	}
	if status, _, out := pollUntilDone(t, b, wsA, infoA.ID, ""); status != internal.ProcessSucceeded {
		t.Fatalf("workspace A job status = %q, want succeeded (output %q)", status, out)
	}

	// The supervisor must live in the job's own directory, not in a path the
	// two workspaces would both rewrite.
	dirA := ft.rewrite(workspaceJobDir(wsA.ID))
	if _, err := os.Stat(filepath.Join(dirA, infoA.ID, "supervisor.sh")); err != nil {
		t.Fatalf("supervisor not inside the job directory: %v", err)
	}

	// Make A's directory unwritable, as it is to a different uid, then run a
	// job in B: it must not need to write anything inside A's tree.
	if err := os.Chmod(dirA, 0o555); err != nil {
		t.Fatalf("chmod %s: %v", dirA, err)
	}
	defer os.Chmod(dirA, 0o755)

	infoB, err := b.StartProcess(ctx, wsB, internal.StartProcessRequest{Command: "printf 'b\\n'"})
	if err != nil {
		t.Fatalf("workspace B StartProcess: %v", err)
	}
	status, code, out := pollUntilDone(t, b, wsB, infoB.ID, "")
	if status != internal.ProcessSucceeded || code != 0 || !strings.Contains(out, "b") {
		t.Fatalf("workspace B job = %q exit %d output %q, want succeeded with %q",
			status, code, out, "b")
	}

	// Stated directly as well, so a change that collapses the paths again
	// fails on the invariant instead of on a confusing job error.
	if workspaceJobDir(wsA.ID) == workspaceJobDir(wsB.ID) {
		t.Fatalf("both workspaces share job dir %q", workspaceJobDir(wsA.ID))
	}
}

func TestRecoverJobsMarksOrphanInterrupted(t *testing.T) {
	b, _ := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	// A running job whose workspace was never recovered (not in memory).
	if err := b.jobStore.Put(jobs.Entry{
		ID: "proc-orphan", WorkspaceID: "ws-gone",
		Status: internal.ProcessRunning, StartedAt: time.Now(), SessionID: "old",
	}); err != nil {
		t.Fatal(err)
	}

	b.RecoverJobs(ctx)

	e, ok := b.jobStore.Get("proc-orphan")
	if !ok {
		t.Fatal("orphan entry vanished")
	}
	if e.Status != internal.ProcessFailed {
		t.Fatalf("orphan status = %q, want failed (interrupted)", e.Status)
	}
	if e.EndedAt.IsZero() {
		t.Fatal("interrupted job should have an end time")
	}
}

func TestRecoverJobsAdoptsRunningJob(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxPerWorkspace: 1})
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	defer b.KillProcess(ctx, ws, info.ID)

	// Wait until it is actually running.
	for i := 0; i < 100; i++ {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if res.Status == internal.ProcessRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Simulate a daemon restart: forget all in-memory processes but keep the
	// persisted record and the still-running runtime.
	b.procMu.Lock()
	b.processes = make(map[string]*managedProcess)
	b.procMu.Unlock()

	b.RecoverJobs(ctx)

	key := processKey(ws.ID, info.ID)
	b.procMu.Lock()
	_, adopted := b.processes[key]
	b.procMu.Unlock()
	if !adopted {
		t.Fatal("running job was not adopted on recovery")
	}
	res, err := b.GetProcessStatus(ctx, ws, info.ID, "")
	if err != nil {
		t.Fatalf("GetProcessStatus after recovery: %v", err)
	}
	if res.Status != internal.ProcessRunning {
		t.Fatalf("recovered job status = %q, want running", res.Status)
	}
}

func TestPruneJobsRetention(t *testing.T) {
	b, _ := newJobTestBackendWithStore(t, jobs.Limits{Retention: time.Hour})

	old := time.Now().Add(-2 * time.Hour)
	_ = b.jobStore.Put(jobs.Entry{ID: "proc-old", WorkspaceID: "ws", Status: internal.ProcessSucceeded, StartedAt: old, EndedAt: old})
	_ = b.jobStore.Put(jobs.Entry{ID: "proc-new", WorkspaceID: "ws", Status: internal.ProcessSucceeded, StartedAt: time.Now(), EndedAt: time.Now()})

	if n := b.PruneJobs(time.Now()); n != 1 {
		t.Fatalf("PruneJobs removed %d, want 1", n)
	}
	if _, ok := b.jobStore.Get("proc-old"); ok {
		t.Error("old job should have been pruned")
	}
	if _, ok := b.jobStore.Get("proc-new"); !ok {
		t.Error("recent job should have been kept")
	}
}

func TestStoredJobStatusAfterWorkspaceGone(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	logTail := `{"ts":"t","stream":"stdout","line":"hi"}` + "\n"
	if err := b.jobStore.Put(jobs.Entry{
		ID: "proc-r", WorkspaceID: ws.ID, Command: "echo hi",
		Status: internal.ProcessSucceeded, ExitCode: 0, LogTail: logTail,
	}); err != nil {
		t.Fatal(err)
	}

	// Workspace is gone from memory (e.g. destroyed), but the record remains.
	b.mu.Lock()
	delete(b.workspaces, ws.ID)
	b.mu.Unlock()

	res, err := b.GetProcessStatus(ctx, ws, "proc-r", "")
	if err != nil {
		t.Fatalf("GetProcessStatus from store: %v", err)
	}
	if !strings.Contains(res.Output, `"line":"hi"`) || !strings.Contains(res.Output, `"event":"exit"`) {
		t.Fatalf("retained output missing content: %q", res.Output)
	}
	if res.Cursor != "done" {
		t.Fatalf("cursor = %q, want done", res.Cursor)
	}
	if res.Status != internal.ProcessSucceeded {
		t.Fatalf("status = %q, want succeeded", res.Status)
	}
}

// --- Phase 4: Exec wait-then-promote ---

func TestExecReturnsInlineForFastCommand(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	res, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "echo hello", WaitSeconds: 5})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.JobID != "" {
		t.Fatalf("fast command should not promote, got job %s", res.JobID)
	}
	if !strings.Contains(res.Stdout, "hello") {
		t.Fatalf("stdout = %q, want it to contain hello", res.Stdout)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0", res.ExitCode)
	}
}

func TestExecPromotesSlowCommand(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	res, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "sleep 30", WaitSeconds: 1})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.JobID == "" {
		t.Fatalf("slow command should promote to a job, got %+v", res)
	}
	defer b.KillProcess(ctx, ws, res.JobID)

	// The promoted job must be pollable through the normal job API.
	st, err := b.GetProcessStatus(ctx, ws, res.JobID, "")
	if err != nil {
		t.Fatalf("GetProcessStatus(promoted): %v", err)
	}
	if isTerminalProcessStatus(st.Status) {
		t.Fatalf("promoted job unexpectedly terminal: %s", st.Status)
	}
}

func TestExecAsyncReturnsJobImmediately(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	res, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "sleep 30", Async: true})
	if err != nil {
		t.Fatalf("Exec(async): %v", err)
	}
	if res.JobID == "" {
		t.Fatalf("async exec should return a job id, got %+v", res)
	}
	defer b.KillProcess(ctx, ws, res.JobID)
}

func TestExecAsyncRejectedAtCap(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxPerWorkspace: 1})
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	defer b.KillProcess(ctx, ws, info.ID)

	if _, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "echo hi", Async: true}); err == nil {
		t.Fatal("async exec should be rejected when the background cap is full")
	}
}

func TestExecAutoPromoteExemptFromCap(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxPerWorkspace: 1})
	ctx := context.Background()

	// Fill the background cap with an explicit job.
	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	defer b.KillProcess(ctx, ws, info.ID)

	// A foreground exec must still be admitted and promoted despite the cap.
	res, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "sleep 30", WaitSeconds: 1})
	if err != nil {
		t.Fatalf("foreground exec should be exempt from the cap: %v", err)
	}
	if res.JobID == "" {
		t.Fatalf("expected promotion, got %+v", res)
	}
	defer b.KillProcess(ctx, ws, res.JobID)
}

func TestExecAsyncWithSecretsRejected(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	_, err := b.Exec(ctx, ws, internal.ExecRequest{
		Command: "echo hi", Async: true, Secrets: []string{"TOKEN"},
	})
	if err == nil {
		t.Fatal("async exec with secrets should be rejected")
	}
}

func TestUnpolledFinishedJobFinalizedSucceeded(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "printf 'ok\\n'"})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	// Wait for the job to finish without polling it through the API, so the
	// in-memory status never leaves "queued"/"running".
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(ft.rewrite(workspaceJobDir(ws.ID)), info.ID, "exit_code")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish in time")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Destroy/prune calls finalizeJobsForWorkspace before tearing the runtime
	// down. It must probe first and preserve the real result.
	b.finalizeJobsForWorkspace(ctx, b.workspaces[ws.ID])

	e, ok := b.jobStore.Get(info.ID)
	if !ok {
		t.Fatal("job record missing after finalize")
	}
	if e.Status != internal.ProcessSucceeded {
		t.Fatalf("unpolled finished job recorded as %q, want succeeded", e.Status)
	}
	if e.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0", e.ExitCode)
	}
}

func TestExecCancelKillsForegroundJob(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, err := b.Exec(ctx, ws, internal.ExecRequest{
			Command:     "sleep 30",
			WaitSeconds: 60,
		})
		errCh <- err
	}()

	// Wait until the promoted foreground job is registered.
	var id string
	deadline := time.Now().Add(15 * time.Second)
	for {
		b.procMu.Lock()
		for key := range b.processes {
			id = strings.TrimPrefix(key, ws.ID+"/")
		}
		b.procMu.Unlock()
		if id != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job was never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Exec returned success after the context was cancelled")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Exec did not return after cancellation")
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	if status != internal.ProcessCancelled {
		t.Fatalf("status after client cancel = %q, want cancelled", status)
	}
}

// launchGateTransport wraps localTransport and holds the first command that
// creates a job directory until the test releases it. That pins the window
// between a job being registered and its directory existing, so a test can
// cancel inside it deterministically instead of waiting for CPU load to widen
// the gap.
type launchGateTransport struct {
	*localTransport
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (t *launchGateTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	if len(cmd) == 3 && strings.Contains(cmd[2], "mkdir -p") {
		t.once.Do(func() {
			close(t.entered)
			<-t.release
		})
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// A cancel that lands between registering a job and creating its directory
// must still leave the job queryable as cancelled. The record is visible to
// ListProcesses and to a concurrent poll from the moment it is registered, so
// dropping it on the way out makes an id that a client can already see answer
// "not found".
func TestExecCancelDuringLaunchIsReportedAsCancelled(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	gate := &launchGateTransport{
		localTransport: b.workspaces[ws.ID].handle.Transport.(*localTransport),
		entered:        make(chan struct{}),
		release:        make(chan struct{}),
	}
	b.workspaces[ws.ID].handle.Transport = gate

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := b.Exec(ctx, ws, internal.ExecRequest{
			Command:     "sleep 30",
			WaitSeconds: 60,
		})
		errCh <- err
	}()

	select {
	case <-gate.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("job launch never reached the job-directory step")
	}

	// The job is registered before this point, so its id is already visible.
	var id string
	b.procMu.Lock()
	for key := range b.processes {
		id = strings.TrimPrefix(key, ws.ID+"/")
	}
	b.procMu.Unlock()
	if id == "" {
		t.Fatal("job was never registered")
	}

	cancel()
	close(gate.release)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Exec returned success after the context was cancelled")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Exec did not return after cancellation")
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	if status != internal.ProcessCancelled {
		t.Fatalf("status after cancel during launch = %q, want cancelled", status)
	}
}

// failLaunchTransport makes the job-directory step fail outright, without any
// cancellation involved.
type failLaunchTransport struct {
	*localTransport
}

func (t *failLaunchTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	if len(cmd) == 3 && strings.Contains(cmd[2], "mkdir -p") {
		return nil, fmt.Errorf("simulated runtime failure")
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// A start that fails for its own reasons is recorded as failed, and stays
// queryable, rather than being reported as cancelled or dropped.
func TestStartProcessLaunchFailureIsRecordedAsFailed(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ft := b.workspaces[ws.ID].handle.Transport.(*localTransport)
	b.workspaces[ws.ID].handle.Transport = &failLaunchTransport{localTransport: ft}

	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err == nil {
		t.Fatal("StartProcess should have failed")
	}
	if info != nil {
		t.Fatalf("StartProcess returned info %+v alongside an error", info)
	}

	b.procMu.Lock()
	var id string
	for key := range b.processes {
		id = strings.TrimPrefix(key, ws.ID+"/")
	}
	b.procMu.Unlock()
	if id == "" {
		t.Fatal("failed start left no record; the job is unqueryable")
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	if status != internal.ProcessFailed {
		t.Fatalf("status after launch failure = %q, want failed", status)
	}

	// A terminal record must not hold a job slot.
	b.procMu.Lock()
	total, perWorkspace := b.activeJobCountsLocked()
	b.procMu.Unlock()
	if total != 0 || perWorkspace[ws.ID] != 0 {
		t.Fatalf("failed start still counts as active: total=%d workspace=%d", total, perWorkspace[ws.ID])
	}
}

// gatedFailureTransport holds the job-directory step until the test releases
// it, then reports the error the test chose. It pins the moment a start fails,
// so the state recorded for it can be checked against a known cause.
type gatedFailureTransport struct {
	*localTransport
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
	failWith error
}

func (t *gatedFailureTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	if len(cmd) == 3 && strings.Contains(cmd[2], "mkdir -p") {
		first := false
		t.once.Do(func() {
			first = true
			close(t.entered)
			<-t.release
		})
		if first {
			return nil, t.failWith
		}
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// startWithGatedFailure runs a start whose job-directory step blocks until the
// test releases it, then fails with failWith. beforeRelease runs while the
// start is still in flight, so a test can cancel or expire the context at a
// known point.
func startWithGatedFailure(t *testing.T, failWith error, beforeRelease func(cancel context.CancelFunc)) (internal.ProcessStatus, string) {
	t.Helper()
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	gate := &gatedFailureTransport{
		localTransport: b.workspaces[ws.ID].handle.Transport.(*localTransport),
		entered:        make(chan struct{}),
		release:        make(chan struct{}),
		failWith:       failWith,
	}
	b.workspaces[ws.ID].handle.Transport = gate

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{Command: "sleep 30"})
		errCh <- err
	}()

	select {
	case <-gate.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("start never reached the job-directory step")
	}

	b.procMu.Lock()
	var id string
	for key := range b.processes {
		id = strings.TrimPrefix(key, ws.ID+"/")
	}
	b.procMu.Unlock()
	if id == "" {
		t.Fatal("job was never registered")
	}

	if beforeRelease != nil {
		beforeRelease(cancel)
	}
	close(gate.release)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("start should have failed")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("start did not return")
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	return status, id
}

// A caller's deadline is not a cancellation: it is recorded as timed_out, the
// same status the daemon uses for every other deadline.
func TestStartProcessDeadlineIsRecordedAsTimedOut(t *testing.T) {
	status, _ := startWithGatedFailure(t, context.DeadlineExceeded, nil)
	if status != internal.ProcessTimedOut {
		t.Fatalf("status after caller deadline = %q, want timed_out", status)
	}
}

// A real runtime failure that happens to coincide with the caller going away is
// still a failure. Recording it as cancelled would hide the cause the caller
// was actually told about.
func TestStartProcessRealFailureIsNotRelabeledAsCancelled(t *testing.T) {
	status, _ := startWithGatedFailure(t, fs.ErrPermission, func(cancel context.CancelFunc) {
		cancel()
		// Give the cancellation time to be observable before the failure is
		// reported, so the two genuinely coincide.
		time.Sleep(50 * time.Millisecond)
	})
	if status != internal.ProcessFailed {
		t.Fatalf("status after a permission failure during cancellation = %q, want failed", status)
	}
}

// A launch whose reply was lost may still have started the supervisor. The
// daemon must not leave it running untracked.
func TestLostLaunchReplyKillsTheSupervisor(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ft := b.workspaces[ws.ID].handle.Transport.(*localTransport)
	b.workspaces[ws.ID].handle.Transport = &lostReplyTransport{localTransport: ft}

	_, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{Command: "sleep 30"})
	if err == nil {
		t.Fatal("StartProcess should have reported the lost reply")
	}

	b.procMu.Lock()
	var id string
	for key := range b.processes {
		id = strings.TrimPrefix(key, ws.ID+"/")
	}
	b.procMu.Unlock()
	if id == "" {
		t.Fatal("lost launch left no record")
	}

	// The supervisor recorded the child's pid before it was signalled.
	pidPath := filepath.Join(ft.rewrite(workspaceJobDir(ws.ID)), id, "pid")
	var pid string
	for i := 0; i < 100; i++ {
		if data, err := os.ReadFile(pidPath); err == nil {
			pid = strings.TrimSpace(string(data))
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == "" {
		t.Fatal("supervisor never recorded a pid; nothing could have been killed")
	}

	// The job must not survive the lost reply.
	deadline := time.Now().Add(15 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("job pid %s is still running after a lost launch reply", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	if status != internal.ProcessCancelled {
		t.Fatalf("status after lost launch reply = %q, want cancelled", status)
	}
}

// The workspace network reference a start takes must be released exactly once
// when the launch fails. Releasing it twice would detach the network from under
// another job that still holds a reference.
func TestFailedLaunchReleasesNetworkExactlyOnce(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ft := b.workspaces[ws.ID].handle.Transport.(*localTransport)
	b.workspaces[ws.ID].handle.Transport = &failLaunchTransport{localTransport: ft}
	wsState := b.workspaces[ws.ID]

	// Another caller holds a reference, as a concurrent Exec would.
	if err := wsState.acquireNetwork(context.Background(), ft, ws.ID); err != nil {
		t.Fatalf("acquireNetwork: %v", err)
	}

	_, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{
		Command: "sleep 30", AllowNetwork: true,
	})
	if err == nil {
		t.Fatal("StartProcess should have failed")
	}

	wsState.netMu.Lock()
	refs := wsState.netRefs
	wsState.netMu.Unlock()
	if refs != 1 {
		t.Fatalf("network references after a failed launch = %d, want 1 (the other caller's)", refs)
	}

	// The workspace must still be attached for that other caller.
	calls := ft.networkCalls()
	if len(calls) == 0 || calls[0] != true {
		t.Fatalf("expected the network to be attached, got %v", calls)
	}
	for _, c := range calls[1:] {
		if !c {
			t.Fatalf("failed launch detached the network still held by another caller: %v", calls)
		}
	}

	// Dropping the last reference detaches it exactly once.
	wsState.releaseNetwork(context.Background(), ft, ws.ID)
	calls = ft.networkCalls()
	if calls[len(calls)-1] != false {
		t.Fatalf("expected a detach after the last release, got %v", calls)
	}
}

// lostReplyTransport runs the launch command for real — so the supervisor
// starts and records its identity — then reports the reply as lost, as a
// cancelled or broken transport would.
type lostReplyTransport struct {
	*localTransport
}

func (t *lostReplyTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	if len(cmd) == 3 && (strings.Contains(cmd[2], "setsid") || strings.Contains(cmd[2], "nohup")) {
		if _, err := t.localTransport.Exec(context.Background(), cmd, workDir, env); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// processAlive reports whether a pid still exists.
func processAlive(pid string) bool {
	if pid == "" {
		return false
	}
	return exec.Command("ps", "-p", pid).Run() == nil
}

// A foreground job killed because the caller's deadline expired is recorded
// timed_out, not cancelled. The two are different outcomes and the record is
// what a later poll reports, so collapsing them hides why the job died.
func TestExecCallerDeadlineKillsForegroundJobAsTimedOut(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	// Long enough that the job is registered and running first, short enough
	// that the test does not stall.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := b.Exec(ctx, ws, internal.ExecRequest{
			Command:     "sleep 30",
			WaitSeconds: 60,
		})
		errCh <- err
	}()

	// Wait until the promoted foreground job is registered.
	var id string
	deadline := time.Now().Add(15 * time.Second)
	for {
		b.procMu.Lock()
		for key := range b.processes {
			id = strings.TrimPrefix(key, ws.ID+"/")
		}
		b.procMu.Unlock()
		if id != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job was never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Exec error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Exec did not return after the caller deadline")
	}

	status, _, _ := pollProcess(t, b, ws, id, "")
	if status != internal.ProcessTimedOut {
		t.Fatalf("status after caller deadline = %q, want timed_out", status)
	}
}

func TestNetworkReferenceCounting(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	ctx := context.Background()

	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command:      "sleep 30",
		AllowNetwork: true,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	defer b.KillProcess(context.Background(), ws, info.ID)

	for i := 0; i < 100; i++ {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, "")
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		if res.Status == internal.ProcessRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A concurrent network-enabled exec finishing must not detach the network
	// that the background job still needs.
	if _, err := b.Exec(ctx, ws, internal.ExecRequest{Command: "printf hi", AllowNetwork: true}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	calls := ft.networkCalls()
	if len(calls) == 0 || !calls[len(calls)-1] {
		t.Fatalf("network was detached while a background job still held it: %v", calls)
	}

	// Once the job is cancelled and the last reference is released, the
	// network is detached exactly once.
	if err := b.KillProcess(ctx, ws, info.ID); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")
	calls = ft.networkCalls()
	if len(calls) == 0 || calls[len(calls)-1] {
		t.Fatalf("network not detached after the last reference was released: %v", calls)
	}
}

// countLogLineBytes decodes combined JSON log records and returns the total
// number of line bytes they carry.
func countLogLineBytes(t *testing.T, output string) int {
	t.Helper()
	total := 0
	for _, ln := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if ln == "" {
			continue
		}
		var rec processLogRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("bad log record %q: %v", ln, err)
		}
		total += len(rec.Line)
	}
	return total
}

// TestLongLineWithoutNewlineDoesNotStallCursor covers the read-cap footgun: a
// job writes a single line far longer than one read returns, then a newline.
// Each poll must consume what it read (advancing the cursor) instead of
// re-reading the same head bytes forever and losing the rest of the output.
func TestLongLineWithoutNewlineDoesNotStallCursor(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ctx := context.Background()

	// 120000 bytes with no intervening newline: well past any single read.
	//
	// awk, not a 12000-iteration shell loop. The loop this test used to run
	// takes 34 seconds on a 2-CPU OpenBSD runner and blew the deadline below,
	// so a perfectly healthy implementation failed on a machine that was
	// merely slow. The subject here is the cursor, not shell throughput; awk
	// emits the same 120001 bytes at C speed.
	info, err := b.StartProcess(ctx, ws, internal.StartProcessRequest{
		Command: `awk 'BEGIN{for(i=0;i<12000;i++)printf "0123456789"; printf "\n"}'`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}

	const wantBytes = 120000
	var cursor string
	var lineBytes int
	var status internal.ProcessStatus
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := b.GetProcessStatus(ctx, ws, info.ID, cursor)
		if err != nil {
			t.Fatalf("GetProcessStatus: %v", err)
		}
		cursor = res.Cursor
		lineBytes += countLogLineBytes(t, res.Output)
		if isTerminalProcessStatus(res.Status) && res.Cursor == "done" {
			status = res.Status
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job stalled: status=%s, %d of %d line bytes delivered, cursor=%q",
				res.Status, lineBytes, wantBytes, cursor)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if status != internal.ProcessSucceeded {
		t.Fatalf("status = %q, want succeeded", status)
	}
	if lineBytes < wantBytes {
		t.Fatalf("delivered %d line bytes, want at least %d (output was lost or re-read)", lineBytes, wantBytes)
	}
}

// TestPruneJobsDropsTerminalProcessRecords verifies finished jobs do not stay
// in the in-memory process table forever: past retention, a captured record is
// dropped and the status API falls back to the host-side store.
func TestPruneJobsDropsTerminalProcessRecords(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{Retention: time.Hour})
	old := time.Now().Add(-2 * time.Hour)

	// The pruned job's result is in the store, as it would be after
	// finalization.
	// The store record is inside the retention window (PruneJobs would remove
	// an older one); the in-memory record is what has aged out.
	if err := b.jobStore.Put(jobs.Entry{
		ID: "proc-old", WorkspaceID: ws.ID, Command: "echo old",
		Status: internal.ProcessSucceeded, StartedAt: old, EndedAt: time.Now(),
		LogTail: `{"ts":"t","stream":"stdout","line":"old output"}` + "\n",
	}); err != nil {
		t.Fatal(err)
	}

	b.procMu.Lock()
	b.processes[processKey(ws.ID, "proc-old")] = &managedProcess{
		id: "proc-old", workspaceID: ws.ID, status: internal.ProcessSucceeded,
		endedAt: old, finalized: true, tailCaptured: true,
	}
	b.processes[processKey(ws.ID, "proc-live")] = &managedProcess{
		id: "proc-live", workspaceID: ws.ID, status: internal.ProcessRunning,
	}
	b.processes[processKey(ws.ID, "proc-new")] = &managedProcess{
		id: "proc-new", workspaceID: ws.ID, status: internal.ProcessSucceeded,
		endedAt: time.Now(), finalized: true, tailCaptured: true,
	}
	// Finalized but never captured (no jobs store at the time): its only copy
	// of the result is in memory, so it must be kept.
	b.processes[processKey(ws.ID, "proc-untailed")] = &managedProcess{
		id: "proc-untailed", workspaceID: ws.ID, status: internal.ProcessSucceeded,
		endedAt: old, finalized: true,
	}
	b.procMu.Unlock()

	b.PruneJobs(time.Now())

	b.procMu.Lock()
	_, haveOld := b.processes[processKey(ws.ID, "proc-old")]
	_, haveLive := b.processes[processKey(ws.ID, "proc-live")]
	_, haveNew := b.processes[processKey(ws.ID, "proc-new")]
	_, haveUntailed := b.processes[processKey(ws.ID, "proc-untailed")]
	b.procMu.Unlock()

	if haveOld {
		t.Error("terminal record past retention should have been dropped")
	}
	if !haveLive {
		t.Error("running job must not be dropped")
	}
	if !haveNew {
		t.Error("terminal job inside the retention window must not be dropped")
	}
	if !haveUntailed {
		t.Error("record whose tail was never captured must not be dropped")
	}

	// The pruned job is still answerable from the store.
	res, err := b.GetProcessStatus(context.Background(), ws, "proc-old", "")
	if err != nil {
		t.Fatalf("GetProcessStatus after prune: %v", err)
	}
	if !strings.Contains(res.Output, "old output") {
		t.Fatalf("retained output missing after prune: %q", res.Output)
	}
}

// TestExecFailsClosedOnUnknownSecret verifies a secret reference the daemon
// cannot resolve fails the exec instead of delivering a placeholder that looks
// like a credential.
func TestExecFailsClosedOnUnknownSecret(t *testing.T) {
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	_, err := b.Exec(ctx, ws, internal.ExecRequest{
		Command: "echo hi", Secrets: []string{"NOT_SET_ANYWHERE"},
	})
	if err == nil {
		t.Fatal("exec with an unresolvable secret should fail")
	}
	if !strings.Contains(err.Error(), "NOT_SET_ANYWHERE") {
		t.Fatalf("error should name the unresolved reference, got %v", err)
	}
}

// TestExecInjectsResolvedSecret verifies a resolvable reference is delivered to
// the command (and scrubbed from the output).
func TestExecInjectsResolvedSecret(t *testing.T) {
	t.Setenv(secrets.DefaultEnvPrefix+"MY_TOKEN", "tok-123")
	b, ws := newJobTestBackend(t)
	ctx := context.Background()

	res, err := b.Exec(ctx, ws, internal.ExecRequest{
		Command: `printf '%s' "$MY_TOKEN"`, Secrets: []string{"MY_TOKEN"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !strings.Contains(res.Stdout, "[REDACTED]") {
		t.Fatalf("expected the injected value to be scrubbed from output, got %q", res.Stdout)
	}
	if strings.Contains(res.Stdout, "tok-123") {
		t.Fatalf("secret value leaked into output: %q", res.Stdout)
	}

	// The grant is revoked when the call returns.
	if _, ok := b.secretBroker.GetValue(ws.ID, "MY_TOKEN"); ok {
		t.Error("secret grant outlived the exec call")
	}
}

// failingProbeTransport is localTransport with a switch that makes the job
// state probe fail. That is what a transient transport error (a hiccuping
// docker exec/jexec/ssh, a non-zero probe exit) looks like to the backend: the
// launch succeeded, the probe afterwards did not.
type failingProbeTransport struct {
	*localTransport

	mu   sync.Mutex
	fail bool
}

func (t *failingProbeTransport) setFail(v bool) {
	t.mu.Lock()
	t.fail = v
	t.mu.Unlock()
}

func (t *failingProbeTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	// The probe script is the only command that inspects exit_code directly.
	if len(cmd) == 3 && strings.Contains(cmd[2], `-f "$d/exit_code"`) {
		t.mu.Lock()
		fail := t.fail
		t.mu.Unlock()
		if fail {
			return nil, fmt.Errorf("simulated transport failure")
		}
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// TestExecProbeErrorKillsForegroundJob is the regression test for M1: a probe
// failure must not abandon a running foreground job. Foreground jobs are exempt
// from the job limits and may have no timeout, so if this path returned without
// killing, nothing would ever stop the command.
func TestExecProbeErrorKillsForegroundJob(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	local := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	transport := &failingProbeTransport{localTransport: local}
	b.workspaces["ws-test"].handle.Transport = transport

	ctx := context.Background()
	errCh := make(chan error, 1)
	go func() {
		_, err := b.Exec(ctx, ws, internal.ExecRequest{
			Command:     "sleep 30",
			WaitSeconds: 60,
		})
		errCh <- err
	}()

	// Wait until the job is registered, then break the probe.
	var proc *managedProcess
	deadline := time.Now().Add(15 * time.Second)
	for proc == nil {
		b.procMu.Lock()
		for _, p := range b.processes {
			proc = p
		}
		b.procMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("job was never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	transport.setFail(true)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Exec returned success even though the probe failed")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Exec did not return after the probe failed")
	}

	proc.mu.Lock()
	status := proc.status
	proc.mu.Unlock()
	if !isTerminalProcessStatus(status) {
		t.Fatalf("job status = %q after a probe failure; want terminal (the job must be killed, not orphaned)", status)
	}
}

// probeFailingTransport wraps localTransport and fails the probe script only,
// leaving the kill, stream-read and launch paths working. That isolates "we
// could not learn the job's state" from "the runtime is unreachable".
type probeFailingTransport struct {
	*localTransport
	mu        sync.Mutex
	remaining int // >0: fail this many more probes; <0: fail every probe; 0: pass
}

// failProbes sets how many subsequent probes fail: a positive count models a
// transient blip, a negative one a runtime that stays unreadable.
func (t *probeFailingTransport) failProbes(n int) {
	t.mu.Lock()
	t.remaining = n
	t.mu.Unlock()
}

func (t *probeFailingTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	isProbe := len(cmd) > 2 && strings.Contains(cmd[2], `printf 'done %s\n'`)
	t.mu.Lock()
	fail := false
	if isProbe && t.remaining != 0 {
		fail = true
		if t.remaining > 0 {
			t.remaining--
		}
	}
	t.mu.Unlock()
	if fail {
		// A transport-level failure (connection reset, runtime unreachable) is
		// an error, not a non-zero exit: the two are classified differently.
		return nil, context.DeadlineExceeded
	}
	return t.localTransport.Exec(ctx, cmd, workDir, env)
}

// withProbeFailingTransport installs a probe-failing transport over the test
// backend's local one and returns it.
func withProbeFailingTransport(t *testing.T, b *Backend) *probeFailingTransport {
	t.Helper()
	base := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	ft := &probeFailingTransport{localTransport: base}
	b.workspaces["ws-test"].handle.Transport = ft
	return ft
}

// A cancel whose probe cannot reach the runtime must not record the requested
// kill status. A terminal record is never re-probed, so a job that had already
// exited successfully would stay recorded as killed forever and its result
// would be lost — exactly what the pre-cancel probe exists to prevent.
func TestCancelWithFailedProbeDoesNotDestroyCompletedResult(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ft := withProbeFailingTransport(t, b)

	// A job that succeeds with output, and that nothing polls — so the only
	// thing that will touch its record is the timeout that fires below.
	info, err := b.startJob(context.Background(), ws, internal.StartProcessRequest{
		Command: `printf 'the real answer\n'`,
	}, false)
	if err != nil {
		t.Fatalf("startJob: %v", err)
	}

	// Wait for the supervisor to record its exit code, without reconciling.
	jobDir := workspaceJobDir(ws.ID) + "/" + info.ID
	waitUntil(t, 15*time.Second, "job never finished", func() bool {
		return b.jobStateFileExists(context.Background(), b.workspaces["ws-test"], jobDir, "exit_code")
	})

	proc := b.processes[processKey(ws.ID, info.ID)]
	if proc == nil {
		t.Fatal("job vanished")
	}

	// The timeout fires at a moment when the runtime cannot be probed once.
	ft.failProbes(1)
	b.cancelProcess(b.workspaces["ws-test"], proc, internal.ProcessTimedOut)
	ft.failProbes(0)

	proc.mu.Lock()
	status, exitCode := proc.status, proc.exitCode
	proc.mu.Unlock()
	if status != internal.ProcessSucceeded || exitCode != 0 {
		t.Fatalf("status=%q exit=%d after a probe-failed cancel, want succeeded/0", status, exitCode)
	}

	// The result the caller sees must survive too, not just the status.
	res, err := b.GetProcessStatus(context.Background(), ws, info.ID, "")
	if err != nil {
		t.Fatalf("GetProcessStatus: %v", err)
	}
	if !strings.Contains(res.Output, "the real answer") {
		t.Fatalf("job output lost after a probe-failed cancel; output=%q", res.Output)
	}
}

// The other half: when the runtime stays unreadable the cancel is still carried
// out — the caller asked for it and it needs no knowledge of the job's state —
// but the record must not claim a verified cancellation. It says failed, which
// is all that is known.
func TestCancelWithUnreadableRuntimeStillKillsAndRecordsFailed(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	ft := withProbeFailingTransport(t, b)

	info, err := b.startJob(context.Background(), ws, internal.StartProcessRequest{
		Command: "sleep 30",
	}, false)
	if err != nil {
		t.Fatalf("startJob: %v", err)
	}
	jobDir := workspaceJobDir(ws.ID) + "/" + info.ID
	waitUntil(t, 15*time.Second, "job never recorded its pid", func() bool {
		return b.jobStateFileExists(context.Background(), b.workspaces["ws-test"], jobDir, "pid")
	})

	proc := b.processes[processKey(ws.ID, info.ID)]
	if proc == nil {
		t.Fatal("job vanished")
	}

	ft.failProbes(-1)
	b.cancelProcess(b.workspaces["ws-test"], proc, internal.ProcessCancelled)
	ft.failProbes(0)

	proc.mu.Lock()
	status := proc.status
	proc.mu.Unlock()
	if status != internal.ProcessFailed {
		t.Fatalf("status = %q after an unverified cancel, want failed", status)
	}

	// The cancel must actually cancel: no supervisor left running.
	waitUntil(t, 15*time.Second, "cancelled job was not actually killed", func() bool {
		state, _, perr := b.probeProcess(context.Background(), b.workspaces["ws-test"], jobDir)
		return perr == nil && state != processStateRunning
	})
}

// waitUntil polls cond until it holds, failing the test after timeout.
func waitUntil(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// linesOf extracts the "line" field of each JSON record in a captured log tail.
func linesOf(t *testing.T, log string) []string {
	t.Helper()
	var out []string
	for _, raw := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
		if raw == "" {
			continue
		}
		var rec processLogRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("bad log record %q: %v", raw, err)
		}
		if rec.Event != "" {
			continue // terminal/exit record, not output
		}
		out = append(out, rec.Line)
	}
	return out
}

// A whole-file read must keep its first line. The supervisor writes whole lines,
// so a stream file never begins mid-line and there is nothing to discard.
func TestTailToLogKeepsFirstLineOfWholeFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"single line", "the real answer\n", []string{"the real answer"}},
		{"single line no trailing newline", "the real answer", []string{"the real answer"}},
		{"two lines", "a\nb\n", []string{"a", "b"}},
		{"blank first line", "\nb\n", []string{"", "b"}},
		{"crlf", "a\r\nb\r\n", []string{"a", "b"}},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := linesOf(t, tailToLog("stdout", []byte(tc.in), false))
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

// A truncated read begins mid-line: that fragment is dropped, but every complete
// line after it is kept, including the last one when it has no newline.
func TestTailToLogDropsOnlyLeadingFragment(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"cut mid-line", "rtial\na\nb\n", []string{"a", "b"}},
		{"cut exactly at a line start", "\na\nb\n", []string{"a", "b"}},
		{"cut mid-line, no trailing newline", "rtial\na\nb", []string{"a", "b"}},
		{"cut mid-line, nothing complete", "rtial", []string{"rtial"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := linesOf(t, tailToLog("stdout", []byte(tc.in), true))
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

// End to end: a finished job's retained tail must contain all of its output.
// This is what a client reads back after the workspace is gone.
func TestRetainedTailKeepsWholeOutput(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})

	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{
		Command: `printf 'first\n'; printf 'second\n'; printf 'third'`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	proc := b.processes[processKey(ws.ID, info.ID)]
	if proc == nil {
		t.Fatal("job vanished")
	}
	proc.mu.Lock()
	tail := proc.logTail
	proc.mu.Unlock()

	got := linesOf(t, tail)
	want := []string{"first", "second", "third"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("retained tail lines = %q, want %q", got, want)
	}
}

// A tail larger than the read limit is truncated at the head, and the fragment
// left by the cut must not be emitted as a line — but nothing else may be lost.
func TestRetainedTailTruncationDropsOnlyTheFragment(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})

	// 200 lines of a known shape, then a limit that lands mid-line.
	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{
		Command: `i=0; while [ $i -lt 200 ]; do printf 'line-%03d\n' $i; i=$((i+1)); done`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	proc := b.processes[processKey(ws.ID, info.ID)]
	if proc == nil {
		t.Fatal("job vanished")
	}
	jobDir := proc.jobDir

	// A limit that is not a multiple of the line length, so the read starts
	// part-way through a line.
	const limit = 95
	data, truncated := b.readStreamTail(context.Background(), b.workspaces["ws-test"], jobDir, "stdout", limit)
	if !truncated {
		t.Fatalf("expected a truncated read at limit %d", limit)
	}
	if len(data) != limit {
		t.Fatalf("read %d bytes, want %d", len(data), limit)
	}

	got := linesOf(t, tailToLog("stdout", data, truncated))
	if len(got) == 0 {
		t.Fatal("truncated tail produced no lines")
	}
	// The first line must be a whole line, never a fragment of one.
	if !strings.HasPrefix(got[0], "line-") || len(got[0]) != len("line-000") {
		t.Fatalf("first retained line = %q, want a whole line-XXX line", got[0])
	}
	// And the final line must be the job's real last line.
	if last := got[len(got)-1]; last != "line-199" {
		t.Fatalf("last retained line = %q, want line-199", last)
	}
}

// A whole-file read must not be mistaken for a truncated one just because the
// file happens to be exactly the limit in size.
func TestReadStreamTailBoundaryIsNotTruncated(t *testing.T) {
	b, _ := newJobTestBackendWithStore(t, jobs.Limits{})
	base := b.workspaces["ws-test"].handle.Transport.(*localTransport)

	// The transport rewrites the runtime job dir under its root, so write the
	// file where the backend will look for it.
	path := jobRuntimeDir + "/boundary/stdout"
	if err := base.WriteFile(context.Background(), path, []byte("abcdefgh\n"), 0); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, truncated := b.readStreamTail(context.Background(), b.workspaces["ws-test"], jobRuntimeDir+"/boundary", "stdout", 9)
	if truncated {
		t.Fatal("a file of exactly the limit was reported truncated")
	}
	if string(data) != "abcdefgh\n" {
		t.Fatalf("data = %q, want the whole file", data)
	}
}

// longLine returns a shell command that writes n bytes of ch with no trailing
// newline, using only POSIX tools. It exists because the obvious spelling,
// `head -c N /dev/zero | tr '\\0' x`, is not portable: OpenBSD's head has no -c
// and prints its usage text instead. That mattered -- the usage text is short,
// so a size-only assertion passed on OpenBSD while the job had produced no long
// line at all. awk is in POSIX and produces the exact byte count.
func longLine(n int, ch byte) string {
	return fmt.Sprintf(`awk 'BEGIN{for(i=0;i<%d;i++) printf "%%c", %d}'`, n, ch)
}

// streamContent runs a job under the given limits and returns the raw bytes of
// its on-disk stdout file.
func streamContent(t *testing.T, limits jobs.Limits, command string) []byte {
	t.Helper()
	b, ws := newJobTestBackendWithStore(t, limits)
	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{Command: command})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")
	proc := b.processes[processKey(ws.ID, info.ID)]
	if proc == nil {
		t.Fatal("job vanished")
	}
	ft := b.workspaces["ws-test"].handle.Transport.(*localTransport)
	data, err := os.ReadFile(ft.rewrite(proc.jobDir + "/stdout"))
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	return data
}

// streamSize runs a job under the given limits and returns the on-disk size of
// its raw stdout file.
func streamSize(t *testing.T, limits jobs.Limits, command string) int64 {
	t.Helper()
	return int64(len(streamContent(t, limits, command)))
}

// MaxLogBytes is a byte budget for the stream, not a line count. A job whose
// only output is one line far larger than the cap must not be able to carry the
// file past it: the old cap wrote any line that started under the limit in full,
// so a single 100 KB line produced a 100 KB file under a 1 KB cap.
//
// This asserts the *content* as well as the size. A size-only check is satisfied
// by a short error message from the job's own generator, which is how this test
// once passed on OpenBSD while producing no long line at all.
func TestLogCapHoldsForOneVeryLongLine(t *testing.T) {
	const limit = 1024
	got := streamContent(t, jobs.Limits{MaxLogBytes: limit}, longLine(100000, 'x'))
	if len(got) > limit {
		t.Fatalf("stdout is %d bytes under a %d-byte cap", len(got), limit)
	}
	// The line is truncated, not dropped: a job whose only output is one long
	// line must still leave a readable prefix.
	if len(got) == 0 {
		t.Fatal("stdout is empty: the oversized line was dropped rather than truncated")
	}
	if strings.Trim(string(got), "x") != "" {
		t.Fatalf("stdout is not a prefix of the long line: %q", got)
	}
}

// An unlimited cap must keep a very long single line intact.
//
// This is a platform regression test: on OpenBSD 7.9 the shell cap used to lose
// the *entire* stream once one line reached about a megabyte, because printf
// with an argument that large fails with "Argument list too long" and writes
// nothing. Linux and macOS have no such argv limit, so this passes there either
// way -- it only bites when the suite runs on OpenBSD, which is why it is worth
// keeping. 2 MB is comfortably past the observed threshold.
func TestLogCapUnlimitedKeepsAVeryLongLine(t *testing.T) {
	const n = 2000000
	got := streamContent(t, jobs.Limits{}, longLine(n, 'q'))
	if len(got) != n {
		t.Fatalf("stdout is %d bytes, want %d (a long line was lost entirely)", len(got), n)
	}
	if strings.Trim(string(got), "q") != "" {
		t.Fatalf("stdout is not the long line: %q", got[:min(len(got), 80)])
	}
}

// A job that writes far more than the cap must still finish. The cap has to
// keep draining the pipe after it stops recording, or the writer blocks on a
// full fifo and the job never terminates.
func TestLogCapStillDrainsAfterLimit(t *testing.T) {
	const limit = 1024
	// ~2 MB, far beyond the cap and beyond any pipe buffer.
	got := streamContent(t, jobs.Limits{MaxLogBytes: limit}, longLine(2000000, 'z'))
	if len(got) > limit {
		t.Fatalf("stdout is %d bytes under a %d-byte cap", len(got), limit)
	}
	if len(got) == 0 {
		t.Fatal("stdout is empty")
	}
	if strings.Trim(string(got), "z") != "" {
		t.Fatalf("stdout is not a prefix of the long line: %q", got)
	}
}

// A cap of 0 means unlimited, and must keep every byte.
func TestLogCapZeroWritesEverything(t *testing.T) {
	got := streamSize(t, jobs.Limits{},
		`i=0; while [ $i -lt 200 ]; do printf 'abcdefghij\n'; i=$((i+1)); done`)
	if want := int64(200 * 11); got != want {
		t.Fatalf("stdout is %d bytes, want %d (unlimited must not truncate)", got, want)
	}
}

// A capped stream ends mid-line. Capturing its tail must still work: the
// truncated last line is delivered as a final fragment rather than dropped, and
// nothing is lost from the lines that did fit.
func TestRetainedTailOfCappedStreamKeepsPrefix(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{MaxLogBytes: 1024})
	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{
		Command: `printf 'keep-me\n'; ` + longLine(100000, 'x'),
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	proc := b.processes[processKey(ws.ID, info.ID)]
	proc.mu.Lock()
	tail := proc.logTail
	proc.mu.Unlock()

	got := linesOf(t, tail)
	if len(got) == 0 {
		t.Fatal("capped stream produced no retained lines")
	}
	if got[0] != "keep-me" {
		t.Fatalf("first retained line = %q, want keep-me", got[0])
	}
	// The long line was cut by the cap, so the final record is a fragment of
	// 'x' — present, and not a whole 100 KB line.
	last := got[len(got)-1]
	if strings.Trim(last, "x") != "" {
		t.Fatalf("final retained line = %q, want a fragment of x", last)
	}
}

// Documented limitation: a job's raw stream carries no timing information, so
// every retained-tail record is stamped with the instant the daemon captured
// it. Two lines written a second apart share one timestamp. Callers that need
// job timing must use the record's started_at/ended_at.
func TestRetainedTailTimestampsAreCaptureInstantNotWriteTime(t *testing.T) {
	b, ws := newJobTestBackendWithStore(t, jobs.Limits{})
	info, err := b.StartProcess(context.Background(), ws, internal.StartProcessRequest{
		Command: `printf 'early\n'; sleep 1; printf 'late\n'`,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	pollProcess(t, b, ws, info.ID, "")

	proc := b.processes[processKey(ws.ID, info.ID)]
	proc.mu.Lock()
	tail := proc.logTail
	proc.mu.Unlock()

	var stamps []string
	for _, raw := range strings.Split(strings.TrimSuffix(tail, "\n"), "\n") {
		if raw == "" {
			continue
		}
		var rec processLogRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("bad record %q: %v", raw, err)
		}
		if rec.Event != "" {
			continue
		}
		stamps = append(stamps, rec.TS)
	}
	if len(stamps) != 2 {
		t.Fatalf("got %d records, want 2: %q", len(stamps), stamps)
	}
	first, err := time.Parse(time.RFC3339Nano, stamps[0])
	if err != nil {
		t.Fatalf("parse %q: %v", stamps[0], err)
	}
	second, err := time.Parse(time.RFC3339Nano, stamps[1])
	if err != nil {
		t.Fatalf("parse %q: %v", stamps[1], err)
	}
	// The lines were written a second apart, but both are stamped when the
	// daemon encoded them, so they sit microseconds apart. The sub-millisecond
	// precision is fabricated: it looks like a write time and is not one.
	if gap := second.Sub(first); gap > 100*time.Millisecond {
		t.Fatalf("timestamps are %v apart; if per-line write times are now "+
			"recorded, update this test and the documented limitation", gap)
	}
}
