# Backlog

The active task list for mcwsd: **open work only**. Durable behavioural issues
and how they were fixed live in [ISSUES.md](ISSUES.md); the 2026-12-06 code
review is [FINDINGS.md](FINDINGS.md), and all six of its findings are closed.

Status: `[ ]` open · `[~]` in progress.

## Tests that time themselves

Closed by measurement rather than by a code change, recorded because the
diagnosis cost more than the fix.

`TestLongLineWithoutNewlineDoesNotStallCursor` failed on the OpenBSD runner at
88540 of 120000 bytes, having hit its 30s deadline. The cursor was fine. The
test built its input with a 12000-iteration shell loop, which takes **33.9s**
on that 2-CPU box (measured) and **0.10s** on a Mac — so the test was measuring
shell throughput and calling the result a cursor bug, and it could only ever
fail on hardware nobody develops on. `awk` emits byte-identical output at C
speed; the test now runs in 2.2s against the same 30s deadline, a 13x margin.

The other three tests that generate input with a shell loop are
[`process_test.go:800`](internal/backend/process_test.go#L800) (500
iterations) and `:2187` / `:2349` (200 each). Scaling the measured rate, the
largest of them costs about 1.4s on the same runner — an order of magnitude
inside its deadline. Nothing to change; the cliff is at four digits, and no
test is near it.

## Flaky `internal/backend` tests on the OpenBSD runner

Surfaced on 2026-12-06 by retrying `bsd-test` for an unrelated MR, so the
sample is small and the evidence below is what was actually observed.

Both teardown failures are now closed, and both were the same mistake in
different places: something was still writing into the test's temp directory
when the test returned.

- `TestDestroyReportsConflictWhenProvisionWillNotStop`
  ([ISSUES.md](ISSUES.md#testdestroyreportsconflictwhenprovisionwillnotstop-was-flaky-on-openbsd))
  — the provision job's goroutine published its terminal status before
  persisting the record, so a poll returned while the store write (which
  recreates `job-logs/`) was still ahead of it. The status is now persisted
  first. That also fixed a real defect: a restart inside that window recovered
  a cancelled provision as failed.
- `TestJobPerWorkspaceLimit` ([`process_test.go:760`](internal/backend/process_test.go#L760))
  failed identically: `TempDir RemoveAll cleanup: unlinkat .../proc-<id>:
  directory not empty`. It starts `sleep 30` jobs, so a process is still
  alive inside the temp dir at cleanup. **Closed:** the process was the job's
  supervisor, which on the no-setsid path is not in the group the kill signals
  and outlived it to write `exit_code`/`status` into the job directory.
  `KillProcess` now waits for it to exit before returning, so a cancel means
  the directory is quiescent. Recorded in
  [ISSUES.md](ISSUES.md#a-cancel-returned-while-the-jobs-supervisor-was-still-writing).

The remaining item is a different failure and the only one left open:

- [ ] **`TestBackgroundJobLifecycle`** ([`process_test.go:215`](internal/backend/process_test.go#L215))
  is an *assertion*, not teardown: `final status = "failed", want succeeded`,
  for a command that ends in `printf 'bye\n'` and exits 0.

  Still open, but no longer blind. The test's deadline was `15s` against a
  `15s` `jobStartTimeout`, and `startedAt` is stamped before the deadline is
  computed, so the daemon's verdict always won and the test could never print
  its own "job did not finish". It now waits `2 * jobStartTimeout` and, on
  failure, reports the elapsed time, the recorded exit code and the job's raw
  state files (`launched`, `shim`, `pid`, `pgid`, `exit_code`, `status`).

  That is what settles the open question, and the next OpenBSD failure answers
  it without further guessing: `exit_code` present with a non-zero value means
  the shell itself exited non-zero (141 for SIGPIPE, say), while `exit_code`
  absent alongside a recorded exit code of `1` means the daemon forced the
  failure — `gone`, or still `starting` past `jobStartTimeout`. Nothing has
  been changed to fix it yet, deliberately: the mechanism is not known, and a
  change that made either path less likely would only hide it.

Three runs produced three different failing tests (run 1: the documented one
plus `TestJobPerWorkspaceLimit`; the retry: `TestBackgroundJobLifecycle`), and
all three passed 3x locally on darwin at the time. `TestJobPerWorkspaceLimit`
has since been made to fail 3 runs in 3 on darwin by giving its job a
SIGTERM-ignoring descendant (see above), so the teardown class is no longer
darwin-invisible; the remaining one is still load/timing on a 2-CPU shell
executor and reproduces nowhere else yet.

It matters more now than it did: `bsd-test` has no `allow_failure`, and
`only_allow_merge_if_pipeline_succeeds` is now `true` on the project, so a
failing test blocks roughly that share of merge requests. Fixing the tests is
the honest fix and is what was done for the two above; `allow_failure: true`
would switch off OpenBSD coverage entirely, which is a target platform, so it
is not a substitute.
