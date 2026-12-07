# Known Issues

This document tracks known bugs and behavioral issues in the project. Each entry describes the affected component, the nature of the problem, and any relevant context for future resolution.

---

### Multi-Backend Routing

Now that the Workspace Daemon supports multiple forges and backends, the `mcwsd.py` OpenWebUI tool should route requests to the correct backend based on the repository URL, rather than being locked to one workspace daemon which supports one forge and one container type.  For my use case, I don't need multi backend support but the **mcwsd.py** could be modified to support this without changing the core functionality of the daemon.

**Impact:** Low — This is more of a feature request but the ability to use an AI tool when your multi-platform code breaks on one of the platforms is essential for productive AI coding

**Proposed fix:** Wait to hear from user feedback on how to best implement this.

---

## Workspace Daemon

### `--cleanup-orphans` Flag May Require Full Configuration Options

Running `mcwsd --cleanup-orphans` in isolation fails because the daemon requires all forge-related options to be set before it will start. As a result, users must provide a complete configuration just to perform a clean-up, which is unintuitive.

**Impact:** Medium — the flag is difficult to use in practice and provides a poor operator experience.

**Proposed fix:** Allow `--cleanup-orphans` to run with a minimal config by deriving default workspace and forge paths from the daemon's configured home directory and by validating the orphan scan targets before startup so cleanup can work without a full end-user configuration.
---

### Blank Repository Causes Crash

When the Workspace Daemon attempts to process a repository with no commits or files, it crashes and surfaces an error to the AI.

**Impact:** Medium — the daemon should handle empty repositories gracefully rather than failing.

**Proposed fix:** Clone the empty repository to `/workspace/repo` as normal, and return a JSON response indicating that no files are present such as `blank_repo:1` in the JSON response.  Do not attempt to automatically populate the repository (e.g., by adding a `README.md`).

**Chosen fix (implemented):** The clone is still performed, so `/workspace/repo` is a real clone with `origin` configured and the first commit can be pushed.  Three things were wrong and are now fixed:

1. `cloneRepo` ran `git clone --depth 1 --branch <ref>`, and `mcwsd.py` defaults `ref` to `main`.  An empty remote has no branch at all, so git failed with `fatal: Remote branch main not found in upstream origin` — indistinguishable from a wrong ref on a populated repository.  `cloneInto` now retries without `--branch` on that specific failure; if the retry yields an empty tree the remote is empty (provisioned, `blank_repo`), and if it yields files the ref really is missing, so the original ref-naming error is still returned.
2. Detection treated a directory containing only `.git` as "unknown", telling the agent to go find a build system in a repository with no files.  `detect.HasRepoFiles` now treats a `.git`-only tree as blank, with notes that say the workspace is already a clone (as opposed to a workspace provisioned without a repository, which keeps the old notes).
3. The prepare response carries `"blank_repo": true` (also on `internal.Workspace`), and the provision job logs a `blank_repo` stage.  Nothing is auto-populated: no `README.md`, no initial commit.

---

### Cancel During Job Launch Made the Job ID Unqueryable

`startJob` registered the job in the process registry *before* creating its job directory and installing the supervisor. A cancel — a client `Exec` whose context is cancelled, or a `KillProcess` — landing in that window made the directory step fail, and the start-failure path (`abort`) responded by **deleting the registry entry**. Nothing had been written to the host-side job store yet, so the id answered `process ... not found in workspace ...`: it was visible to `ListProcesses` and to a concurrent poll, then vanished. This surfaced as a flaky `TestExecCancelKillsForegroundJob` (5 failures in 40 runs under CPU load, green when idle) rather than as a reported bug.

**Impact:** Medium — a job that disappears is indistinguishable from a bug to a client that has already seen its id, and a launch whose reply was lost to cancellation was abandoned while the runtime may already have started the supervisor, leaving an untracked running process.

**Chosen fix (implemented):** `abort` finalizes the record instead of deleting it: it marks the job terminal, signals the process group when the launch had already been issued, and persists the record through `finalizeJobRecord` on a context detached from the caller's cancellation. The record stays queryable in memory and falls back to the job store once pruned, exactly like any other finished job — terminal records are exempt from the job limits, so a rejected start still holds no slot.

**Why finalize rather than reorder registration after the directory step:** creating the job directory before registering the job does not remove the need for this path, it only moves the window. A cancel can still land between registration and the launch call, and a launch can still fail on its own (permission, full disk, a broken runtime), so an abort path has to exist either way. Registering *first* is the ordering that makes a cancel reliable: a job that is registered is always reachable by `KillProcess`, so a cancel either finds the record and takes it terminal, or finds nothing because the job genuinely does not exist yet. Registering last would let a cancel land on an unregistered job, return "not found", and then have the start proceed — a job that runs with nobody able to cancel it. Given that ordering, deleting the record on failure is the part that was wrong, because the id is visible from the moment it is registered.

**Classification:** the terminal state comes from the error that caused the abort, not from `ctx.Err() != nil`. The transport returns `ctx.Err()` unwrapped when it gives up because the caller's context ended (`runHostCommand`), so the cause distinguishes `context.Canceled` (`cancelled`) from `context.DeadlineExceeded` (`timed_out`), and a genuine runtime failure is recorded `failed` even if a cancellation happened to be in flight at the same time. Checking `ctx.Err()` alone mislabeled a caller deadline as a cancellation and a real disk or permission failure as one too.

The same `ctx.Err() != nil` test appeared in `execAsJob`'s deferred teardown of a foreground job, and it is the same defect: a caller whose deadline expired had its job recorded `cancelled`. Both sites now go through one `terminalStatusForCause` helper. The two are genuinely different outcomes — a caller deadline is not a request to cancel — and the record is what a later poll reports, so collapsing them hides why the job died. The other `ctx.Err()` checks in the daemon are not classifications and are correct as they stand: `prune`'s shutdown guard, `execAsJob`'s "was the probe failure caused by the caller leaving" guard, and the three transport sites that propagate `ctx.Err()` as the cause in the first place. `provision` already made this distinction.

**Network reference:** the abort path releases the workspace network reference exactly once, and only if this job actually took one. `allowNet` records what the request asked for, which is not the same thing: a start that fails before the attach step holds no reference, and releasing one anyway decrements a reference belonging to another caller — detaching the network from under a running job. A new `netAcquired` flag records the reference when it is taken (re-checking for a concurrent finalize, which otherwise leaks the reference the attach just took).

**Lost launch reply:** when the launch reply is lost, the runtime may already have started the supervisor. Killing immediately does not work — `buildKillCommand` signals whatever pid/pgid the job directory records, and the launcher backgrounds the supervisor and exits at once, so at that moment those files usually do not exist yet: the kill reads an empty directory and succeeds at nothing. The daemon now waits for the supervisor to identify itself (bounded by `jobIdentityWait`) before signalling it, using a `launched` marker written by the launch command to tell "not started yet" from "never ran" — the two need opposite responses, and without the marker every cancelled start would stall for the full identity wait.

**Noise trade-off:** a start that fails now leaves a terminal record whose id the caller never received, visible in `ListProcesses` until pruning. That is the cost of making the cancel race correct, and it is bounded by the existing prune/retention policy. A retry loop against a broken runtime will accumulate such records until pruning; the alternative was a job id that disappears.

Regression tests: `TestExecCancelDuringLaunchIsReportedAsCancelled` pins the window deterministically (a gate on the job-directory step) instead of relying on load; `TestStartProcessLaunchFailureIsRecordedAsFailed` covers the non-cancellation branch; `TestStartProcessDeadlineIsRecordedAsTimedOut`, `TestStartProcessRealFailureIsNotRelabeledAsCancelled` and `TestExecCallerDeadlineKillsForegroundJobAsTimedOut` cover the classification on both paths; `TestLostLaunchReplyKillsTheSupervisor` proves the process is actually dead rather than merely marked cancelled; `TestFailedLaunchReleasesNetworkExactlyOnce` asserts the reference count drops once and the network is never detached from another holder. Each fails against the previous logic.

---

### A Cancel That Could Not Probe the Runtime Recorded a Kill Over a Real Result

`cancelProcess` probes the job before overriding its status, precisely so a job that finished successfully between the last poll and the cancel is not relabelled as killed. When the probe returned an *error* it logged a warning and then recorded the requested `cancelled`/`timed_out` anyway — reading "the probe failed" as "the job is still running", which it is not evidence for.

**Impact:** Medium, and permanent. A terminal record is never re-probed — `reconcileProcess` returns immediately for one — so nothing could correct it. A job that had in fact exited 0 stayed recorded `timed_out`/124 (or `cancelled`/137) for the rest of its retention, even after the runtime became reachable again, and its output was never captured. It needs only one transient probe failure at the moment a timeout fires or a `KillProcess` arrives; a job with a timeout that nothing polls reaches that window on its own.

**Chosen fix (implemented):** in the probe-failure branch, signal the job first and then re-probe. The kill is the action the caller asked for and needs no knowledge of the job's prior state, and it also settles the question: a job that had already finished keeps the exit code it wrote, so the second probe reads the result the first one missed and `reconcileProcess` folds it in. The record is then written from observation rather than from the request. Only if the runtime stays unreadable is the outcome recorded `failed` — which claims nothing that cannot be supported — and even then the kill has already been attempted, so the job is not orphaned. A job the probe observes as gone or still running after the kill records the requested status, which is accurate there.

**Trade-off:** a job our own signal ends writes the signal-derived exit code, so in the probe-failure path it is recorded `failed`/137 rather than `cancelled`/137 — the two are indistinguishable from an OOM kill. The label is less precise, but preferring the observed outcome is what stops a genuine success being overwritten, and the client still sees a non-zero exit and its output. The normal path (probe succeeds) is unchanged and still records `cancelled`/`timed_out`.

**Not the fix:** recording `failed` on the probe failure alone. It looks right — `failed` is what this daemon records when an outcome is unknown — but it does not help, because the early return on a terminal status means a `failed` record is never re-probed either. The truth has to be established *before* the record is committed, not after.

Regression tests: `TestCancelWithFailedProbeDoesNotDestroyCompletedResult` fails one probe, then asserts a job that had exited 0 is still `succeeded`/0 and its output still readable; `TestCancelWithUnreadableRuntimeStillKillsAndRecordsFailed` keeps the runtime unreadable throughout, then asserts the record says `failed` and the job is genuinely dead rather than merely marked cancelled. Both fail against the previous logic (`timed_out`/124 and `cancelled` respectively).

---

### Every Retained Job Log Lost Its First Line

`tailToLog` encoded a job's retained log tail by finding the **first** newline in the byte tail and dropping everything up to it, on the reasoning that a `tail -c N` read can begin part-way through a line and the leading fragment is not a real record. But it applied that unconditionally, so it discarded a whole line on every capture, not just the fragment of a truncated one:

- `"a\nb\n"` → only `b`
- `"the real answer\n"` → nothing at all

**Impact:** Medium. `captureJobTail` is what persists output for a finished job, so this was the log a client reads back after the workspace is gone — the only copy. Every job silently lost its first line, and a job that printed a single line lost its entire output. Nothing failed and nothing was logged, so it looked like the job had produced no output.

**Why the leading fragment is not a real case here:** the supervisor's `cap` function writes whole lines (`printf '%s\n' "$line"`), so a stream file never begins mid-line. A read can only start mid-line when it is truncated at the head, which is exactly the case where dropping the fragment is right.

**Chosen fix (implemented):** `readStreamTail` now reads the file size with `wc -c` in the same round trip and returns whether the read was cut off at the start (`size > limit`). `tailToLog` takes that flag and drops the leading fragment only when it is true. Two further losses were fixed alongside it, since both were in the same function and neither is correct for a terminal job: a stream that ended without a trailing newline now keeps its last line instead of dropping it, and a truncated read that contains no newline at all now emits its fragment rather than returning nothing.

`truncateLogTail`, which does the same job for provision logs the daemon accumulates itself, was already correct — it finds the newline *after* the cut point and starts there, and returns early when no truncation is needed. It is the contrast that shows what `tailToLog` got wrong.

Regression tests: `TestTailToLogKeepsFirstLineOfWholeFile` and `TestTailToLogDropsOnlyLeadingFragment` table-test both halves of the decision (including blank first line, CRLF, no trailing newline, and a cut exactly on a line boundary); `TestRetainedTailKeepsWholeOutput` runs a real three-line job and asserts the persisted tail contains all three; `TestRetainedTailTruncationDropsOnlyTheFragment` forces a cut mid-line with a limit that is not a multiple of the line length and asserts the first retained line is whole and the last is the job's real last line; `TestReadStreamTailBoundaryIsNotTruncated` pins the boundary — a file of exactly the limit must not be treated as truncated. All fail against the previous logic.

---

### `MaxLogBytes` Did Not Bound a Stream That Wrote Long Lines

The supervisor's `cap` loop decided per *line*: while the running total was under `limit`, it wrote the line **whole**, whatever its length, and only stopped at the next line that started past the limit. So the cap was really "stop at the first line boundary after the limit", and the file could exceed `MaxLogBytes` by the length of the longest single line — which is unbounded, not the small overshoot the shape of the code suggests.

Measured with `MaxLogBytes: 1024`:

| job output | stdout file | over cap |
|---|---|---|
| 200 short lines | 1034 bytes | 10 |
| one 100 KB line | 100001 bytes | **98×** |
| one 100 KB line, no newline | 100001 bytes | **98×** |

**Impact:** Medium. `MaxLogBytes` is documented as the bound that stops "a runaway job filling the filesystem". A job that emits one very long line — `jq -c` on a large document, `base64 -w0`, `cat` of a minified bundle — defeats it entirely, and a runaway job needs only one huge line to write gigabytes under a 1 KB cap.

There was a second, less obvious casualty. Because the supervisor kept the **first** `limit` bytes and `captureJobTail` then reads the **last** `min(limit, 32 KiB)` bytes of that file, a single long line could fill the whole retained window: the retained tail of a capped job came back **empty**, losing even the ordinary lines that preceded the long one. `TestRetainedTailOfCappedStreamKeepsPrefix` fails on the old code with "capped stream produced no retained lines".

**Chosen fix (implemented):** treat the limit as a byte budget for the stream rather than a line count. Whole lines are written while they fit; the line that would cross the limit is truncated to the room left, and recording stops. Truncating rather than dropping that line is deliberate: a job whose only output is one long line keeps a readable prefix instead of an empty file. The file still always begins at a line boundary, so a later tail read never starts mid-line — the property `tailToLog` depends on — and may now end mid-line, which its final-fragment path already handles. Every record is read even after the cap, so a runaway job never blocks on a full pipe.

### The cap runs in awk, because a shell cannot truncate a long line

The first version of this fix truncated with the shell's `printf '%.*s'`, whose precision POSIX defines as the maximum number of *bytes* written for `%s`. That is correct on Linux and macOS and was wrong on OpenBSD. Running the suite on the real hosts (`tests/run_all.py`) showed:

```
$ ./backend.test -test.run TestLogCapStillDrainsAfterLimit   # OpenBSD 7.9
    process_test.go:2197: stdout is empty
$ sh capfn.sh                                                # 2 MB single line, 1 KB cap
    printf: Argument list too long
    wrote 0 bytes
```

**The threshold is about 1 MB and the failure is total.** OpenBSD's shell `printf` fails with `E2BIG` when the string it must format reaches roughly a megabyte, because the line is passed as an argv entry. So a job whose single line was ≥1 MB wrote **nothing at all** — not a truncated prefix, the entire stream, silently.

**This is pre-existing, not introduced by the byte-budget change.** The original supervisor formatted every fitting line with `printf '%s\n' "$line"`, which has the same argv limit. Verified on OpenBSD 7.9 against unmodified `HEAD`: with `limit=0` and a 2 MB line, `wrote 0 bytes`. So a job producing one long line on OpenBSD has always lost its output, and the `MaxLogBytes` bug above only made that path more reachable. Any fix that keeps the line in a shell variable cannot truncate it, so the cap now runs in `awk`, which holds the line in its own buffer where no argv limit applies:

```sh
LC_ALL=C awk -v lim="$limit" '
{
    if (n >= lim) next
    need = lim - n
    if (length($0) + 1 <= need) { print; n += length($0) + 1 }
    else { printf "%s", substr($0, 1, need); n = lim }
}' > "$dest"
```

`LC_ALL=C` is required, not cosmetic: in a UTF-8 locale `length()` and `substr()` count characters, so the cap would be a character budget and the file could exceed `MaxLogBytes` for multibyte output. Verified byte-exact on OpenBSD, FreeBSD, `sh`, `bash` and `dash`: a 3-byte cap on `héllo` (2-byte `é`) yields exactly 3 bytes, and a 2-byte cap cuts mid-character rather than rounding up to a character boundary.

`awk` is a new external dependency for the supervisor, alongside the `mkfifo` and `cat` it already uses. It is POSIX-mandated and present on every target (busybox included), and it replaces a `printf` per line with one process per stream.

**Also fixed: `cat` for the unlimited path.** `limit=0` now uses `cat > "$dest"` instead of the per-line `printf`, which had the same `E2BIG` failure. `TestLogCapUnlimitedKeepsAVeryLongLine` pins it.

**Verified shells:** OpenBSD 7.9 (`/bin/sh`, a ksh derivative), FreeBSD 15.1 (`/bin/sh`), plus `sh`, `bash` and `dash` on Linux/macOS. The Go test binary is cross-compiled (`GOOS=openbsd|freebsd go test -c`) and run on the VMs, so the real `sh` and the real code are exercised, not a copied snippet. Not covered: NetBSD, illumos and busybox, none of which were reachable for this run.

Regression tests: `TestLogCapHoldsForOneVeryLongLine` asserts the file is within the cap, non-empty, *and* all of it is the expected byte (a size-only check passed on OpenBSD while the job had produced nothing but an error message — see the next entry); `TestLogCapStillDrainsAfterLimit` pushes 2 MB through a 1 KB cap and fails if the job blocks or loses the stream; `TestLogCapUnlimitedKeepsAVeryLongLine` covers the unlimited path's `E2BIG`; `TestLogCapZeroWritesEverything` pins that 0 still means unlimited; `TestRetainedTailOfCappedStreamKeepsPrefix` asserts a capped stream's retained tail keeps the ordinary line before the long one and ends in the expected fragment. All fail against the previous cap; the unlimited one fails only on OpenBSD, where it is a genuine regression test.

---

### The New Cap Tests Used `head -c`, Which OpenBSD Does Not Have

Worth recording because it is how the `E2BIG` bug hid for a run. The first version of the cap tests generated long lines with `head -c 100000 /dev/zero | tr '\0' 'x'`. `head -c` is a GNU and FreeBSD extension; OpenBSD's `head` has no `-c` and prints its usage text instead. So on OpenBSD the job produced 46 bytes of `usage: head [-count | -n count] [file ...]`, and `TestLogCapHoldsForOneVeryLongLine` **passed** — 46 bytes is under the 1024-byte cap and non-empty, which was all it asserted.

That is the general lesson: a test that only bounds a value cannot tell "the feature worked" from "the generator failed quietly". Both cap tests now assert the *content* (every byte is the expected character), and long lines are generated with `awk` (`awk 'BEGIN{for(i=0;i<n;i++) printf "%c", 120}'`), which is POSIX and gives an exact byte count with no trailing newline. `TestLogCapStillDrainsAfterLimit` failed loudly on OpenBSD rather than passing vacuously, which is what exposed the whole problem.

---

### OpenBSD's Shell Writes "Terminated " to a Killed Job's stderr

Pre-existing, found while running the full backend suite on OpenBSD, and unrelated to the cap: `TestBackgroundJobCancelKeepsRecord` failed 10/10 on unmodified `HEAD`, always with `cursor after terminal = "0:12", want done`. The 12 bytes are `"Terminated \n"`, which OpenBSD's `sh` writes to the job's stderr when its child is killed.

The daemon is behaving as designed. `GetProcessStatus` deliberately does not emit the exit record, or set the cursor to `done`, on a poll that also returned output — one poll returns at most `maxProcessReadBytes`, and marking the stream finished there would drop the rest of a finished job's output. The next poll returns the exit record and `done`. On OpenBSD the kill message makes data and terminal status land on the same poll, which is the normal case there, so the test's assumption held only on platforms whose shell is silent on kill.

**Fix:** the test now polls until the cursor is `done` (new `pollUntilDone` helper) instead of asserting `done` immediately after a terminal status, and reads the exit code from that final poll. This is a test fix, not a behaviour change.

---

### `TestDestroyReportsConflictWhenProvisionWillNotStop` Was Flaky on OpenBSD

It failed about 2 runs in 3 on OpenBSD with `TempDir RemoveAll cleanup: unlinkat .../job-logs: directory not empty`, and failed on unmodified `HEAD` too.

The writer was the provision job's own goroutine. `startProvisionJob` finished a pipeline by recording the terminal status and *then* persisting the record:

```go
job.finish(...)            // terminal status now visible to a poll
b.saveProvisionEntry(job)  // writes job-logs/<id>.tail
```

A poll that sees a terminal status returns immediately — that is the job API's contract, and `waitForJob` relies on it — so the test returned while the goroutine still had the store write ahead of it. `jobs.Store.writeTailLocked` does `MkdirAll(job-logs)`, writes `<id>.tail.tmp` and renames it, so it can recreate the directory `t.TempDir()`'s `RemoveAll` had just emptied. `unlinkat` on a directory that has become non-empty again is the error that was observed.

The disk record lagged in production too, and that half matters more than the flake: a daemon restart inside the window recovers a **cancelled** provision as **failed**, because `RecoverJobs` marks any non-terminal provision job failed rather than probing it. The job API said cancelled; `jobs.json` still said running; the restart believed the file.

**Fix:** the terminal status is now persisted before it is published. `finish` decides the state into a new `terminal` field without touching `status`, `saveProvisionEntry` writes that state through `effectiveStatusLocked`, and `publishTerminalStatus` flips `status` afterwards. All four terminal call sites and the panic handler go through the new `finishProvisionJob`, which performs exactly those three steps in that order. A poll can therefore no longer observe a finished job whose record is not yet written, and nothing touches the store after the status is published.

Regression tests: `TestProvisionJobTerminalStatusIsPersistedBeforePublished` pins the ordering in three steps (it fails if `finish` publishes directly, which is what the old code did) and asserts that `finishProvisionJob` is those three steps. `TestDestroyReportsConflictWhenProvisionWillNotStop` now also asserts, at the point the poll reports the job finished, that the persisted record already carries that status — the exact moment the OpenBSD failure happened.


---

### A Cancel Returned While the Job's Supervisor Was Still Writing

`TestJobPerWorkspaceLimit` failed on the OpenBSD runner with `TempDir RemoveAll cleanup: unlinkat .../proc-<id>: directory not empty`. The job it starts is `sleep 30`, killed by the test's deferred `KillProcess`, so the process still writing was not the job — it was the job's supervisor.

The supervisor does not always die with the job it supervises. The launcher uses `setsid(1)` where it exists, which makes the supervisor its own session leader and therefore the leader of the group the kill signals. OpenBSD and macOS have only the `setsid(2)` syscall and no `setsid(1)` binary, so the launcher falls back to `nohup` and the supervisor enables job control instead, recording the *child's* process group in `pgid`. Signalling that group therefore leaves the supervisor alive in its own group, where it goes on to drain the stream readers, remove the fifos and write `exit_code`/`status` into the job directory. `KillProcess` returned as soon as its pid-wait loop broke, so those writes could land after the caller had already begun cleaning up: `t.TempDir()`'s `RemoveAll` in the test, `removeWorkspaceJobDir`'s `rm -rf` on a workspace destroy in production. Confirmed by hand on the no-setsid path — `shim=19693`, `pid=19703`, `pgid=19703` — the supervisor is not in the group that was killed.

**Fix:** `cancelProcess` now waits, bounded by `jobSupervisorExitWait`, for the supervisor's recorded pid to disappear before it finalizes the record. A cancel that returns now means the job is stopped *and* its directory is quiescent, and the output tail captured immediately afterwards is the complete one rather than whatever had been flushed. The wait costs one extra probe in the common case, because the supervisor is usually already gone.

**Reproduced on darwin.** It needs a job with a descendant that ignores SIGTERM and holds the job's output fds, plus a job whose process group was not recorded — `pgid=<absent>` is common enough in the test backend to have been observed in a plain run. Only the child pid is signalled then, so the descendant keeps the supervisor's stream readers from seeing EOF and the supervisor outlives the kill by its two-second watchdog. `TestKillProcessWaitsForSupervisorExit` uses exactly that command and fails 3 runs in 3 without the wait and passes 3 in 3 with it. `TestWaitForJobSupervisorExit` pins the wait's semantics directly against a stand-in process, so it fails if the wait ever reports a running supervisor as gone.

---

### A Retained Tail's `ts` Is the Capture Instant, Not the Write Time

Each log record's `ts` is set by `time.Now()` when the daemon *encodes* the line, and the raw stream files carry no timing information at all. While polling that is close to the write time, but `captureJobTail` reads the whole retained tail at one moment, so every record is stamped as it is encoded — microseconds apart, however far apart the lines were really written. A job that printed `early`, slept a second, then printed `late` produces two retained records about **18 µs** apart. The sub-millisecond precision is fabricated: it reads as a write time and is not one.

**Impact:** Low but misleading, and left in place deliberately. Nothing in the daemon consumes `ts` — it is client-facing only — and the stored job record already carries real `StartedAt`/`EndedAt`, which is the correct source for job timing. A consumer that computes durations from a retained tail's `ts` gets 0 and should be using `started_at`/`ended_at` instead.

**Not fixed, and why:** the only way to get true per-line write times is for the supervisor to record them, and the script is deliberately POSIX across busybox, FreeBSD and OpenBSD, none of which give a portable sub-second clock (`date +%N` is a GNU extension). Per-line `date` calls would also fork once per line. The alternatives were all worse than the honest documentation: a parallel timestamped stream is a new on-disk format plus more supervisor complexity for a field no consumer reads, and synthesizing any value would be inventing precision rather than removing it. So the semantics are now documented at each definition (`processLogRecord.TS`, `ProcessStatusResult.Output`, README) and pinned by a test, rather than silently wrong.

Regression test: `TestRetainedTailTimestampsAreCaptureInstantNotWriteTime` runs the `early`/`sleep 1`/`late` job and asserts the two records are less than 100 ms apart, with a message telling whoever adds real timestamps to update the test and the documented limitation. It does not fail against the previous code — the behaviour is unchanged; it exists so the limitation is a recorded decision rather than an accident, and so a future fix cannot pass without confronting it.

---

### Empty `ref` Silently Clones the Remote's Default Branch

A `prepare` request that named a repository but no ref was passed to `git clone --depth 1 -- <url> <dir>` with no `--branch`, so git checked out the remote's **default branch, whatever it is called** — `main`, `master`, `trunk`, anything.  The request never named that branch, the response never said which one it got, and the agent then committed and pushed from a base branch it had not chosen.  It also made the two "empty ref" meanings collide: "the caller did not care" and "the caller assumed `main`" looked identical to the daemon.

**Impact:** Medium — a workspace can be provisioned from an unexpected base branch with nothing in the response to reveal it, which is worse than a failed request because the mistake only surfaces later, in a commit or a merge request against the wrong base.

**Proposed fix:** Stop treating an empty ref as an instruction to clone the default branch.  Require the caller to name what to check out, and tell it the remote's default branch so it can retry explicitly.

**Chosen fix (implemented):** `gitpush.ValidateRef` rejects an empty (or whitespace-only) ref with `ErrRefRequired`, and `cloneRepo` now calls it before any clone — nothing is written to the workspace directory.  Because a caller that sent no ref most likely wanted the default branch, `cloneRepo` enriches the error with `git ls-remote --symref <url> HEAD` when that lookup succeeds (best-effort, on the error path only):

```text
ref is required when a repository is requested: pass the branch, tag, or commit to check out
(an empty ref is not treated as the remote's default branch); https://forge.example/o/r.git
has default branch "trunk"
```

`POST /workspaces` maps `ErrRefRequired` to **400 Bad Request** rather than 500, since the request is wrong and not the daemon.  `ValidateRef` also refuses a ref that begins with `-`, carries control characters, or has surrounding whitespace — it reaches argv as the value of `--branch`.  The internal retry in `cloneInto` still clones without `--branch`, but only as a probe whose result is discarded when the remote turns out to have content, so the default branch is never used silently.

Note: `mcwsd.py` still defaults `ref` to `main`, so on a repository whose default branch is `master` the daemon now fails with git's own `Remote branch main not found in upstream origin` (and the retry proves the repository is not empty) instead of quietly checking out `master`.  Making the tool resolve the forge's `default_branch` would remove that last round trip.

### Every Workspace Shared One Background-Job Directory

Background-job state lived in a single `/tmp/.wsd-jobs` shared by every workspace in a runtime, with the supervisor script at the fixed path `/tmp/.wsd-jobs/supervisor.sh` inside it.  Where a runtime's workspaces are separate Unix accounts sharing one `/tmp` (`netbsd-account`), the first workspace to run a job created that directory owned 0755 by its own account, and every later workspace failed its first `start_process` with `permission denied` while installing the supervisor — reported by the fixed tier as `7/8 steps passed` at `start-process`, on a daemon that had been working a minute earlier in a different workspace.

**Impact:** High — the second and every later workspace on such a runtime could not run background jobs at all, and the failure looked like a permission problem in the workspace rather than shared daemon state.  It was invisible on container and VM runtimes, where each workspace gets its own `/tmp`, and invisible on the first workspace everywhere, so a single-workspace smoke test always passed.

**Chosen fix (implemented):** job state is now per workspace, `/tmp/.wsd-jobs-<workspace-id>`, and the supervisor script lives in the job's own directory (`<jobdir>/supervisor.sh`).  Each path is created by the account that uses it, and nothing is written into a directory another account owns.  The temp-file-then-rename that installed the shared script is gone with the shared script: it existed only so a concurrent reader would never see a half-written file, and a per-job copy has no other reader.  The workspace id is in the path rather than relying on a shared sticky directory, because a world-writable `/tmp/.wsd-jobs` would still fail: `mv -f` over a file owned by another uid is refused even with the sticky bit, which is exactly the error that was reported.

`Destroy` now removes the workspace's job directory while the runtime can still run commands.  Where `/tmp` is the host's — the same runtimes this bug came from — that directory would otherwise outlive the account that owned it.  A failure there is logged and ignored: it is housekeeping, not a reason to keep a workspace alive.

**Not fixed by this:** job directories of workspaces that were never destroyed (a daemon that died, a leftover) still sit in `/tmp` until the host cleans it.  They no longer affect any other workspace.

Regression test: `TestJobStateIsPerWorkspace` runs a job in one workspace, makes that workspace's job directory read-only — what another account's directory looks like — and starts a job in a second workspace in the same runtime.  Against the shared path it fails with the reported error, `failed to install job supervisor: ... permission denied`; it also asserts the supervisor lives inside the job directory.

Verified on the host that reported it: `tests/run_all.py --tiers all` against `v0.5.6-45-g495e809` on all six hosts, 21/21 stages passed with no workaround applied.

### Virtual Machine Provisioning

We should add support for provisioning virtual machines for the purpose of agentic work.  The OpenBSD VMD provisioner already does this so we have an idea of how to do it on OpenBSD.  Perhaps support for any cross platform FOSS hypervisor is a good idea, e.g. QEMU/KVM.  This would allow us to have a BYO provisioner where you make a VM that does what you want.  Virtual machines bring more complexity:  FreeBSD machine with Jails in it??  That is possible but complex to do hence the reason for FreeBSD support for jails.

**Impact:** Medium — this improves flexibility for BYO environments but adds provisioning, networking, and lifecycle complexity for operators.

**Proposed fix:** Add a generic VM provisioning backend with support for QEMU/KVM or an existing host hypervisor and define a clear BYO VM contract, including networking and bootstrap expectations.

### Capacity Failure

The capacityCPUPercent flag should probably be off since any server doing something can peg the CPU to 100% which isn't a problem on a busy server.  I may disable this but I'll play with it in the lab first.

**Impact:** Medium — overly aggressive capacity checks can cause unnecessary throttling or false failures on normal workloads.

**Proposed fix:** Default `capacityCPUPercent` to a conservative or disabled setting and document the lab-tested override path for operators who need to tune it.

### Timeout

The timeout value should be configurable on a per-workspace or per-forge basis.  Right now it's hardcoded in mcwsd.py.  This hasn't been a problem after 30 days of use.

**Impact:** Low — this issue is mostly operational and affects long-running or unusually large workspaces rather than normal use.

**Proposed fix:** Add a per-workspace and per-forge timeout override in configuration, with a default that preserves current behavior while allowing explicit tuning.

### Multiple workspaces

The Workspace Daemon supports multiple forges and backends, the `mcwsd.py` OpenWebUI tool should route requests to the correct backend but the forumala for this depends on the user.  We should just provide some examples to modify mcwsd.py to help the user.  One user doesn't use forge, one user uses two forges, another uses forge and containerization, and still another uses forge, multiple containers, and multiple backends.  These combinations are not mutually exclusive and can be combined in any way the user sees fit.

**Impact:** Medium — multi-backend routing is difficult to debug and can lead to workloads being sent to the wrong backend or forge.

**Proposed fix:** Publish concrete example configurations and route-selection templates for common combinations and add validation warnings when a request is ambiguous.

### Forge in forgeless mode

AI always thinks we can forge later, even when no forge is configured. This can lead to confusion and errors when the system attempts to clone a repository that doesn't exist or cannot be accessed.  It would be true if the daemon were in forge mode and I asked for a blank workspace.  Pulling a forge is tied to creating a workspace so right now we can't forge in forgeless mode.  AI is free to run `git clone <repository_url>` inside the workspace, but the daemon won't be able to commit and PR since that requires account credentials.

```text
Your workspace has been provisioned successfully!

**Workspace Details:**
- **Workspace ID:** `ws-401b3e162`
- **Working Directory:** `/workspace/repo`
- **Operating System:** OpenBSD
- **Status:** Blank workspace (no repository files)

You can now start creating project files, or if you have a specific repository URL you'd like to clone, let me know!
```

If we aren't configured for forging, we should fail a forge request in forgeless mode.  Otherwise, we should be able to proceed.  However, what if the user did work in the repo space?  Git pull would barf due to conflicts with the existing local changes.  Perhaps we shouldn't allow this.   Not sure!  Problem for admin at this release.  A solution would be to forge in /workspace/repo/clone-here instead of using the whole repository but we'll keep it simple for now.

**Impact:** Medium — unsupported forge operations can cause confusing AI behavior and noisy failure paths when no forge is configured.

**Proposed fix:** No good proposals so far.  We want to allow the user to use the workspace as  a forge for reading and learning, etc.  But, we can't commit and PR without a forge configured.  In this mode, the user can make some great changes and have no way to save them.  This would burden the admin to login and get the files should an organization not allow access to the workspace.  Sub directories wont help the core problem: user uses the tool and does great work that can't be saved.

### Daemon values hardcoded at startup

Perhaps the mcwsd.py script should send the configuration values as command-line arguments or environment variables instead of hardcoding them to startup CLI values.  This would let the daemon be more flexible and easier to configure in different environments.

**Impact:** Low to Medium — hardcoded startup values reduce portability and make environment-specific deployments harder to manage.

**Proposed fix:** Pass configuration through CLI arguments or environment variables at startup and validate the effective configuration before daemon startup.

### AUDIT LOGGING FILE PATH

The audit logging path file doesn't rotate and it should. The audit log file should also rotate based on size or time, and old logs should be archived or deleted to prevent disk space issues.

**Impact:** Medium — unmanaged audit logs can consume disk space and make forensic review harder over time.

**Proposed fix:** Add size- and time-based log rotation, with retention or archival rules and startup validation for the configured audit log path.

**Status:** Size-based rotation with bounded retention is implemented: the daemon rotates the audit log at `--audit-max-bytes` (default 10 MiB) and keeps at most `--audit-keep` rotated files (default 7), deleting the oldest first. Time-based rotation and external archival are still open.

### FreeBSD Network Safety

The daemon disconnects networks when a task is done so a process can't communicate with the outside world after completion.  This doesn't work on OpenBSD with vmd(8) and FreeBSD uses ifconfig which the daemon cannot control.  Alternate methods for network management need to be explored such as pfctl, ipfw, or ifconfig down on the host TAP side of the interface (OpenBSD) or FreeBSD host epair interface side.

**Impact:** High — network isolation can fail on some platforms, leaving workspaces or containers unexpectedly exposed after a task completes.

**Proposed fix:** Review and implement platform-specific network teardown using firewall or host-side interface controls, then validate with a per-platform test matrix.

**Chosen fix (implemented, partly verified):** teardown is now driven from the host side on both BSD runtimes, and what cannot be enforced is declared instead of assumed.

- **OpenBSD vmd(8)** — `plugins/openbsd-vmd.js` had no `setNetwork` at all, so every teardown failed with "not a function" and the VM stayed online. It now takes the VM's **host-side `tap(4)` interface down**: vmd(8) labels each tap it allocates `description: vm<id>-if<index>-<name>` (vmctl(8), LOCAL INTERFACES), and vmctl(8) explicitly allows host-side interface configuration on it. The guest's own interface cannot be used — re-enabling it would have to travel over the network that was just cut. The whole label is matched, so `vm1` cannot take `vm10`'s link down, and every NIC the VM has is toggled. A link that is down drops established connections, not just new ones.
- **The SSH problem that blocked it** — this runtime's transport *is* the network: `ReadFile`/`WriteFile`/`Exec` all go over ssh(1) to `100.64.<id>.3`, so a workspace left detached could not be read, written or executed in. Plugins now declare `transport_needs_network`, and core wraps such a transport so every operation attaches the network, runs, and detaches again (sharing the existing reference count with `allow_network` execs and background jobs, so an operation can never cut a connection another caller is holding). The workspace is unreachable between calls, which is the state that matters, and the daemon keeps its access.
- **FreeBSD jails, VNET mode** — unchanged and correct: `jexec <jail> ifconfig <vif> down` is inside the jail's own stack, so it is reversible from the host and drops live connections.
- **FreeBSD jails, shared mode (the default)** — `jail -m ip4=disable` removes the jail's IPv4 address, which stops new IPv4 sockets, but a shared-IP jail shares the host's stack: **a connection that is already established keeps working**. No jail parameter can drop it, and the only real fix is a host firewall rule (`ipfw`/`pf`) keyed on the jail's address, which needs operator-provisioned anchors the daemon must not edit itself. So the daemon now (a) verifies the address is really gone after `ip4=disable` and reports a teardown failure if it is not, and (b) warns once at startup that shared mode cannot drop established connections and that `--freebsd-network-mode=vnet` gives a link that can be taken down.

**Still open:** the `ipfw`/`pf` path for shared-mode jails. Use VNET mode where the isolation guarantee matters.

**Verified on hardware (2026-12-05, `tests/run_all.py --tiers all`):** the OpenBSD side now works end to end on openwsd (OpenBSD 7.9, vmd 7.9): the daemon takes `tap<n>` down and back up as `_wsd` (`ifconfig tap0 down; ifconfig tap0 up` via `doas`), the workspace's ssh transport survives because every operation re-attaches the network for its own duration, and `openwsd` runs the full test 11/11. Two host requirements were missing and are now documented in `OPENBSD-VMD-SETUP.md`: the `ifconfig` rule in `/etc/doas.conf` (see the entry above) and nothing else. The FreeBSD side is exercised in VNET mode on both `freebsd` and `vnetbsd`, where `jexec <jail> ifconfig <vif> down` is unchanged and the full test passes on both. The shared-mode warning path is still only covered by unit tests.

### Root Check

The root check comes too early.  I should be able to know the version and perhaps we should only enfore root on `daemon`, `status`, and `cleanup` modes where you should be the run as user for proper access.

```text
OpenWSD# mcwsd version
2026-10-11T12:42:17-06:00 [ERROR] ERROR: This program is not designed to run as root.
```

Setting an non-root user for version is NO FUN!  On the other hand, it reinforces the user's mental model to not run it as root.

```sh
OpenWSD# su -m _wsd -c "mcwsd version"
mcwsd 0.3.400
```

**Impact:** Medium — a premature root check blocks harmless operations such as version inspection and increases setup friction for non-root operators.

**Proposed fix:** Allow read-only/version checks to run without root while retaining root enforcement for privileged daemon, status, and cleanup operations.

### Capacity checks on unsupported platforms

The daemon starts up and fails the AI call if the platform isn't supported. Would be better to fail to start so the admin can fix the configuration before the AI calls it.  The daemon should start up and log a warning that the platform isn't supported and that capacity checks are disabled.

**Impact:** Medium — unsupported platforms can fail late and create a poor operator experience when the real issue is configuration or platform mismatch.

**Proposed fix:** Make the daemon start with a warning and disable capacity checks when the platform is unsupported, while clearly reporting the unsupported state in logs.

**Chosen fix (implemented):** Support is declared per check group rather than per platform, because a platform can support some checks and not others — macOS reads filesystem usage but cannot report memory/swap/CPU.  `capacity.Capability` (`CapabilityStats`, `CapabilityFilesystem`) plus an optional `Probe.Unsupported()` method lets each probe declare what it cannot enforce without doing any I/O; `Config.DisableUnsupported` then zeroes exactly those thresholds at startup and the daemon logs a `capacity_checks_disabled` warning naming them.  As a backstop, `Checker.Check` now skips a check whose probe returns `ErrUnsupported` instead of failing the provision, so no code path can turn "this host cannot report its own memory" into a failed workspace request.  A genuine probe error (permission denied, unreadable file) is still propagated.

### Short Repo Path instead of URL

The model assumed the short path could be used since it already used the forgeo MCP tool to interact with the code.  The `mcwsd` replied with a blank repo detected.  Need to either make it pull based on knowing it is connected in Forge mode or error out.  The model figured it out anyway with a second provisioning call anyway.

```text
The user wants to create a workspace for the prime-finder-lite repository so they can test out the code. I need to use the mcwsd function to prepare a workspace. Looking at the parameters, I need:

CommandEvent: "prepare_workspace" (to create a workspace)
project_path or repo_url: Since this is a Forgejo/GiteA repo, I should use the project_path in owner/repo format: "bear/prime-finder-lite"
The repo_url can be left empty as it will clone from the forge URL
Let me prepare the workspace with appropriate settings.
```

**Impact:** Medium — ambiguous repository input can produce blank or incorrect workspace creation and force an unnecessary second provisioning attempt.

**Proposed fix:** Resolve short forge paths automatically when a forge is configured, or return a clear validation error if the path is ambiguous or incomplete.  Should this be in daemon or mcwsd.py?  I think it should be in the daemon since it is the one that knows about the forge configuration.

### OpenPGP Module Lacke Internal Logger

Doesn't use internal logging escpeciallu DEBUG for events. 

***Impact:** Medium — lack of internal logging makes debugging and auditing OpenPGP signing operations difficult.

**Proposed fix:** Add internal logging for OpenPGP signing operations, including DEBUG level events

**Chosen fix (implemented):** `internal/script/template.go` now logs through `internal.Log`.  DEBUG: `template_keyring_load_start`, `template_keyring_loaded` (key id, fingerprint, armored/binary, entry count), `template_signature_verify_start`, `template_signature_verified` (signer id and signature issuer id).  WARN, visible without `--debug`: `template_keyring_load_failed`, `template_keyring_parse_failed`, `template_keyring_empty`, `template_keyring_is_private`, `template_signature_read_failed`, `template_archive_open_failed`, `template_signature_verify_failed` (with the library's reason: unknown issuer, bad signature, ...).  Field names deliberately avoid the word "key" (`pubring`, `signer`, `issuer`, `fingerprint`): the log sanitizer redacts any field whose name contains it, which would hide the public identifiers that make a verification failure diagnosable.  Note this covers template-archive verification only; commit signing is the separate entry below.

### OpenPGP Signing

It doesn't use the OpenPGP keyring for signing commits.  This is a problem for users who want to sign their commits with their OpenPGP keys.  The daemon should be able to use the OpenPGP keyring to sign commits when configured to do so.

**Impact:** Medium — users relying on signed commits cannot meet their policy or trust requirements when working through the daemon.

**Proposed fix:** Add explicit OpenPGP signing configuration and key selection so commit signing uses the available keyring when enabled.

### Commit and PR

This should probably run backgrounded like exec and provision so the user can continue to work while the commit and PR is being processed.  The daemon should provide feedback on the status of the commit and PR operation, including any errors encountered during the process.

**Impact:** Medium — long-running commit/PR jobs can block user workflows and leave the operator without useful progress feedback.

**Proposed fix:** Run commit and PR creation asynchronously with status updates and clear error reporting so users can continue working while the job completes.

### `commit_and_pr` commits macOS AppleDouble files (`._*`)

**Priority: Low.** Reported as Medium, downgraded on review: this is repository hygiene, not a daemon defect. A repository that carries a `.gitignore` covering macOS sidecars is unaffected, and supplying that ignore is the repo owner's job — mcwsd only clones repositories, it does not create them.

Found on 2026-12-05 by the first end-to-end `commit_and_pr` smoke test on this host (Apple container runtime, `--git-auth-mode=ssh`, Gitea). The test wrote one file, `SMOKE.md`, and the resulting PR changed three:

```text
._.git       +0/-0      (Bin 0 -> 163 bytes)
._README.md  +0/-0      (Bin 0 -> 163 bytes)
SMOKE.md     +4/-0
```

The throwaway repo had no `.gitignore`, so nothing filtered them.

**Cause, for the record.** The host-side clone is clean (**0** `._*` files) and so is the archive — `tar -cf` of that tree, exactly what `createTarArchive` runs (`internal/script/transport.go:399`), adds **0** `._` entries. What it carries is 47 pax xattr headers (`SCHILY.xattr.com.apple.provenance`), and extraction writes those back as sidecars. The commit step is a bare `git add -A` at `internal/backend/backend.go:1037`, with no filter anywhere in the tree.

**Recommended fix: `.gitignore` in the repository.** The standard macOS block:

```gitignore
# macOS
._*
.DS_Store
```

That resolves the visible symptom completely. **Verified through the daemon**, not just reasoned about: a second workspace on the same repo added `.gitignore` and `NOTES.md`, and `commit_and_pr` produced PR #2 with exactly two files — `.gitignore` and `NOTES.md` — and no `._*` anywhere in the diff.

One nuance: the sidecars are still *written* into the workspace (2 on disk in that run, `find . -name '._*'`); `.gitignore` only stops them being tracked. Harmless, since nothing else reads them.

**One caveat, noted once and not argued.** A `.gitignore` cannot reach inside `.git/`, and the workspace showed the pack index getting a sidecar too:

```text
error: index file .git/objects/pack/._pack-*.idx is too small
```

Git printed this and carried on — exit status was 0 and the commit succeeded — so the practical effect appears to be a harmless warning. Worth remembering only if a pack index ever fails to read.

**Optional, if defence in depth is ever wanted** (not planned):

- Stage with exclusions: `git add -A -- . ':(exclude,glob)**/._*' ':(exclude,glob)._*'`. Both patterns are needed; the `glob` form misses root-level files. Verified on a tree with `._rootjunk`, `sub/._nestedjunk`, `real.txt`, `sub/real2.txt`: real files staged, sidecars not.
- Drop the xattrs from the archive. `COPYFILE_DISABLE=1` is the obvious guess and is **not** sufficient — measured, it keeps all 47 keys and only strips their values. `tar --no-xattrs` gives 0, but it is a bsdtar long option that GNU tar rejects, and `transport.go:211` already notes "OpenBSD's base tar has no long options at all", so it would have to be selected per tar flavour.

**Evidence left in place:** `https://git.crumpton.org/bear/mcwsd-smoke/pulls/1` (throwaway repo, safe to delete).

### Platform Features

The daemon should probably compile in the options it needs specifically for the platform it is running on.  This would reduce the complexity of the codebase and make it easier to maintain.  For example, if the daemon is running on OpenBSD, it should only include the VMD provisioner and related features, while excluding FreeBSD-specific code.

**Impact:** Low — unnecessary platform-specific code increases maintenance complexity and risks misconfiguration across deployments.

**Proposed fix:** Split platform-specific features behind compile-time or build-time flags so each daemon build only includes the relevant backend set and related features.

### Token Used for Mismatched Forge


The server below is configured for Forgejo but it can't pull an anoymous public repo from GitHub because it adds the token.

```text
2026-10-17T00:22:13-06:00 [ERROR] provision_failed error=failed to clone repo: git -c http.extraHeader=Authorization: [redacted] clone --depth 1 --branch main https://github.com/davidcrumpton/llm-control-engine.git /tmp/wsd-repo-2418104480 failed: exit status 128: Cloning into '/tmp/wsd-repo-2418104480'...
fatal: could not read Username for 'https://github.com': terminal prompts disabled
```

```text
wsd     330   0.0 54.6 3956356 1757548  -  S    14:49       3:06.61 /usr/local/bin/mcwsd daemon --port 9080 --workspace-base-path /home/wsd --cache-dir /home/wsd/cache --runtime jail --state-file /home/wsd/state.json --provisioning-hints-file=/etc/wsd/provisioning_hints.json --max-cache-gb=20 --workspace-ttl=24h --prune-interval=1h --prune-on-startup=true --capacity-memory-percent=0 --capacity-swap-percent=0 --capacity-cpu-percent=0 --capacity-filesystems= --max-jobs-per-workspace=1 --max-jobs-total=0 --job-max-runtime=0s --job-log-max-bytes=10485760 --job-retention=24h --provision-wait-seconds=0 --provision-timeout=0s --forge-type=forgejo --git-auth-mode=token --bind-address=0.0.0.0 --jobs-file=/home/wsd/jobs.json --exec-wait-seconds=300 --forgejo-api-base=http://docker-vm.crumpton.org:3000 --forgejo-token-env-var=FORGEJO_TOKEN --git-commit-name=mcwsd-agent --git-commit-email=mcwsd-agent@localhost --freebsd-release=organization-15.1-v2.tgz --freebsd-network-mode=vnet --freebsd-ip-pool-size=0 --escalation-command=doas --base-template-url=http://localhost/freebsd --verify-signature=true --template-public-key=/usr/local/etc/wsd/organization-template.pub --freebsd-interface=em0 --audit --audit-file=/var/log/mcwsd-audit.jsonl --debug
```


**Impact:** Medium — the token is used for a mismatched forge, which can lead to authentication failures.

**Proposed fix:** Ensure that the token is only used for the correct forge by checking the forge type before adding the token to the git command.  If the URL is public and doesn't match the forge we have a token for, we should not add the token to the git command.  This may require a more sophisticated URL parsing and forge matching logic in the daemon.  This may be out of scope since the tool is meant to work with the forge it is configured for.  The user should be able to configure the daemon to use the correct forge for the repository they are trying to clone.

### SSH Auth Mode with HTTPS Repo URL Fails to Push

When the daemon runs with `--git-auth-mode=ssh` but a workspace is provisioned from an `https://` repository URL, `commit_and_pr` fails at the push step:

```text
fatal: could not read Username for 'https://github.com': terminal prompts disabled
```

In SSH mode `GitAuthArgs` returns no credentials (`internal/gitpush/push.go`) and `GitEnv` only configures `GIT_SSH_COMMAND`, which applies to `git@host:path` remotes — never to `https://` remotes.  A public repo therefore clones anonymously all the way through provisioning, and only the host-side push fails, with a misleading "could not read Username" error rather than a clear auth-mode mismatch.

This is not caused by the runtime plugin conversion; the failing path (`gitpush.PushAndOpenMR` / `backend.CommitAndPR`) is unchanged host-side code, and the in-jail `git bundle create` succeeds.

**Impact:** Medium — a daemon configured for SSH auth cannot push HTTPS-provisioned workspaces, and the failure surfaces only at the end of the commit flow.

**Proposed fix:** Either run with `--git-auth-mode=token` (a `GITHUB_TOKEN` is already available on the affected host) or provision from an SSH URL (`git@github.com:...`).  Additionally, fail fast in `Validate`/`runProvision` when an `https://` URL is supplied under `--git-auth-mode=ssh`, so the mismatch is reported at provision time instead of as an obscure push error.

**Alternate fix:** Add an option to control the decision when both HTTP and SSH options are present: `fail` (the daemon exits with an error by default), `forceToHTTP`, or `forceToSSH`.  How do we know the URL?  We could guess, but the URLs can be different for the SSH intake, unusual but possible.  At least, if we got an SSH URL and the admin wants to forceToHTTP, we can convert it to the corresponding HTTPS URL as long as the base URL is specified.  This option really requires base URLs specified so the daemon doesn't guess something wrong.

**Chosen fix (implemented):** `--git-push-url-policy=fail|convert`, default `fail`.  The policy applies only to the privileged push (`commit_and_pr`), not to provisioning: an anonymous HTTPS clone is still valid for read-only use under ssh auth mode.  `fail` reports the scheme mismatch clearly at push time; `convert` rewrites only the push target to the transport implied by `--git-auth-mode`, preserving host and path, and refuses to convert when the host does not match the configured forge host.  No separate HTTP/SSH force flags and no extra base-URL options: the existing forge API base already provides the host, and `--git-auth-mode` determines the direction.

### Host Workspace Directories Are Never Removed on Destroy

When `--workspace-base-path` is set, a runtime plugin creates a per-instance host directory `<workspace_base_path>/<instance_id>` (e.g. `/home/wsd/ac-c86a03dcb419`) and mounts it into the workspace as `work_dir`.  Nothing ever removes it.  Five runtimes create one — `docker`, `podman`, `apple-container`, `zones` and `freebsd-jail` — and not one of them removes it in `destroy`/`destroyByID`; the destroy paths only tear down the container/zone/jail (`docker rm -f`, `zoneadm uninstall`, `jail -r` + `rm -rf <jailRoot>`).  Core passes the path in at provision time only (`internal/backend/provision.go` → `ProvisionSpec.WorkspaceBasePath` → `internal/script/provisioner.go`) and never cleans it either.  The prune loop cannot help: it reaps through `DestroyLeftover`, which calls the same `provisioner.DestroyByID` that the manual path reaches.

Each leaked directory holds the workspace's git clone — the tenant's working copy, including untracked files the agent wrote.  Observed on the FreeBSD daemon (FreeBSD 15.1, `freebsd-jail` 1.0.1) after a handful of full-test runs:

```text
$ sudo ls -d /home/wsd/ac-*
/home/wsd/ac-1083912484ed  /home/wsd/ac-64a0471fc010  /home/wsd/ac-74f4f0548fc6
/home/wsd/ac-b23276ec451b  /home/wsd/ac-c15647439f69  /home/wsd/ac-c86a03dcb419
/home/wsd/ac-df69f77da6cd
$ sudo du -sh /home/wsd/ac-c86a03dcb419
214K    /home/wsd/ac-c86a03dcb419
```

Every one of those was an orphan: `state.json` held zero entries and `/admin/leftovers` was empty, so no live workspace owned any of them.  214K is just a small test repo; a real repository is orders of magnitude larger, and the leak is one directory per workspace ever created, forever.

The naming makes the debris hard to attribute after the fact: the directory is named after the random per-instance id, so once the state entry is gone there is nothing on disk tying it to a workspace id, an owner or a repo.  `cleanupOrphans` does not cover it — it scans only the jail-root directory (`<base_jail_path>/containers`), not `--workspace-base-path`.

On FreeBSD there is an ordering constraint for any fix: the host directory is the nullfs source for the jail's `work_dir` mount (`mount += "<workspaceHostDir> <jailRoot>/workspace/repo nullfs rw 0 0"`), so it must be unmounted before it can be removed — `unmountJailRoot` currently unmounts the jail-side target, not the host side.

**Impact:** Medium — unbounded host disk growth proportional to workspace count, plus retention of finished tenants' source code and untracked files well past the workspace's lifetime, which contradicts what `destroy` is documented to do.  It is silent: destroy reports success and `/admin/leftovers` shows nothing, so the only symptom is a filesystem that slowly fills.

**Proposed fix:** The directory cannot be removed by the plugin as things stand: `--workspace-base-path` is a daemon flag, and the destroy payloads never carry it — `destroy` receives `handleToJS(handle)` (native id, work dir, os, no base path) and `destroyByID` receives only the native id string.  Two workable shapes:

1. *Core owns it.*  Core chose the path, so core should clean it up.  Record the directory in the state entry at provision time, when core knows both `workspaceBasePath` and the instance id it just generated, then remove it after `provisioner.Destroy`/`DestroyByID` succeeds — before the state entry is dropped, so a crash between the two steps is recoverable.  This fixes all five runtimes at once and needs no per-plugin naming knowledge, which matters because the `wsd-<instance>` convention is plugin-private.
2. *Plugins own it.*  Add the base path to the destroy payload (or to the options the script host exposes), and have each plugin remove `<base>/<instance_id>` in the same place it already releases the IPAM lease.

Either way, guard the removal the way the jail root is guarded: derive the path only from a validated instance id, require the base path to be non-empty and absolute, refuse to act unless the resolved path is a direct child of it, and refuse a base path of `/`.  Remove only after the runtime resource is confirmed gone, so a failed destroy still leaves the working copy for debugging.  For leftovers from an earlier daemon run the state entry's `container_id` (`wsd-ac-…` → `ac-…`) is the only remaining link, so widening `cleanupOrphans` to scan `--workspace-base-path` outside the keep-set covers the case where the entry is already gone.  On FreeBSD the host side of the `work_dir` nullfs must be unmounted before the directory can be removed.

**Status:** Resolved in core (`internal/backend/hostdir.go`), which fixes all five runtimes without a plugin change — core chose the path, so core owns the removal.  The directory is computed at provision time from `--workspace-base-path` and the instance id core generated, recorded on the handle and in the state entry as `workspace_host_dir`, and removed after `provisioner.Destroy`/`DestroyByID` succeeds and before the state entry is dropped (so a crash in between is recoverable).  Every removal is gated the way the jail root is: absolute, non-empty base path, not `/`, resolved path a direct child of it, and the final path element must match the `ac-<12 hex>` instance id; the directory is `Lstat`ed first so a planted symlink is never followed.

One thing the proposal did not account for: the daemon runs unprivileged, but everything written through the host mount — core's own repo copy, which runs as root inside the runtime, and every file the agent creates — is owned by the runtime's user on the host, so a plain `os.RemoveAll` after destroy fails with `EPERM` and the directory leaks anyway.  Core therefore re-owns the tree (`chown -R` to the daemon's uid:gid, run inside the runtime while it is still alive) immediately before the destroy, and hands the original owner back if the destroy then fails, so a workspace that survives a failed destroy is left exactly as it was.  The FreeBSD nullfs ordering takes care of itself: `freebsd-jail`'s `destroyJail` unmounts the jail-side `work_dir` target before removing the jail root, so the mount is gone by the time core reaches the host directory.

`mcwsd cleanup --orphans` now also sweeps `--workspace-base-path`, which gains a flag of its own on the `cleanup` command (defaulting to the daemon's default).  It removes `ac-*` directories that no tracked entry claims, skipping symlinks and any name that is not an instance id, and refuses to sweep at all while a tracked entry has no recorded host directory — a keep-set that might be missing a live workspace's directory would delete a running tenant's working copy.

**Still open:** debris left by a daemon from *before* this fix cannot be removed by the sweep.  Those directories were never re-owned, so they still hold root-owned files and `os.RemoveAll` fails with `EPERM`; the sweep logs each one it could not remove (`workspace_host_dir_orphan_remove_failed`) rather than failing silently.  Clearing them is a one-time operator action with escalation, e.g. `doas rm -rf /home/wsd/ac-*` after checking `mcwsd status` reports no live workspaces.

---

### Git "dubious ownership" on forge-cloned workspaces

When the daemon provisions a workspace from a forge repository, the clone lands in `/workspace/repo` and the files are all present (`.git`, sources, `Makefile`), but any `git` command the agent runs inside the workspace fails:

```text
fatal: detected dubious ownership in repository at '/workspace/repo'
To add an exception for this directory, call:

	git config --global --add safe.directory /workspace/repo
```

The clone is created under one uid (the provisioning/root context) while `git` executes as a different, unprivileged workspace user, so git's `safe.directory` guard refuses to operate on it. The `full-test` git check exits 128 for this reason even though the clone itself succeeded.

**Impact:** Medium — a forge workspace looks correctly provisioned, but every git operation the agent attempts (`status`, `diff`, `commit`, `rev-parse`) fails, and the failure is easy to miss because provisioning reports success.

**Proposed fix:** Make the working copy owned by the user that will run git inside it — `chown -R <workspace-uid> /workspace/repo` after the clone (or perform the clone as that user). As a belt-and-suspenders for the single-tenant sandbox, set `safe.directory` for the work dir in the workspace image (`git config --global --add safe.directory '*'`, or scope it to `/workspace/repo`). Add a git smoke test to provisioning so an ownership mismatch fails loudly instead of silently.

**Chosen fix (implemented):** three parts, in the order they take effect.

1. **The copy no longer imports the daemon's uid.** `CopyDirIn` streams a tar archive built on the host, and the extraction preserved the archived owner — so a repo created by `_wsd` (uid 1001) landed inside a jail or VM owned by 1001, a user that does not exist there, while git ran as root. The extraction now passes `--no-same-owner` (`copyInExtractArgv`), so the files belong to the user doing the extracting, which is the ownership the runtime expects.
2. **A check that fails loudly, and repairs when it can.** After bootstrap (which is where a runtime that does not ship git installs it), provisioning runs `git -C <work_dir> rev-parse --is-inside-work-tree`. If git answers with its ownership complaint, core hands the tree to the exec user (`chown -R <handle.Username>`) and asks again; if git still refuses, provisioning fails with git's own words instead of registering a workspace whose every git command will fail. Any other failure — no git yet, not a repository — is not an ownership problem and is left alone (`repo_ownership_check_skipped`).
3. **The `safe.directory` belt is no longer skippable.** `freebsd-jail`'s bootstrap had the entry as the tail of an `&&` chain, so it never ran whenever an earlier step failed — the same bug `zones` had. It now runs unconditionally (guarded against duplicate entries) while the chain's own exit status is still what gets reported.

Verified by unit tests for the repair path (`repoowner_test.go`) and the plugin bootstrap argv; the jail-side ownership itself can only be confirmed on a real FreeBSD host, where `mcwsd full-test`'s git check (exit 128) is the signal.

**Correction (found on openwsd, OpenBSD 7.9):** part 1 as first shipped used `tar -xf - --no-same-owner`, and that is a GNU long option. OpenBSD's base tar has no long options at all — it answers `tar: unknown option -- -`, prints usage and exits 1 — so the copy failed and **a blank workspace could not be provisioned on OpenBSD at all**:

```text
error: failed to copy repo: tar extraction failed (exit 1):
tar: unknown option -- -
usage: tar {crtux}[014578beFfHhjLmNOoPpqsvwXZz] ...
```

`-o` is not a portable substitute: for OpenBSD tar it means V7 directory headers on create, for bsdtar (FreeBSD, NetBSD) it is exactly `--no-same-owner`, and illumos tar does something else again. The ownership rule is now applied by core instead of by tar: extract as root, then `chown -R <handle username>` the tree (`chownCopyIn` in `internal/script/transport.go`), which is the user that runs git in it. Container runtimes name `root`, where the extraction already produces root-owned files, so they skip it. Covered by `copyin_test.go`: the extract argv may contain no long option, the chown decision is per-handle, and the chown reaches the vm runtime through ssh as an escalated command.

---

### OpenBSD vmd: readiness never matches the ARP table OpenBSD 7.6+ prints

`waitForSSH` waits for the guest's address to appear in the host's ARP table before probing TCP and SSH, and matched it with `/\(([^)]+)\)/` — the classic shape:

```text
? (100.64.1.3) at 00:11:22:33:44:55 on vio0 expires in 1155 seconds
```

OpenBSD 7.6 and later print a table instead, with no parentheses anywhere:

```text
Host                                 Ethernet Address    Netif Expire    Flags
100.64.1.3                           00:11:22:33:44:55   tap0 17m0s
```

So the address never matched, stage 1 always ran to the boot timeout, and **every** `openbsd-vmd` provision failed with

```text
provision_failed error=plugin provision: Error: timed out waiting for 100.64.6.3
  to appear in the ARP table
```

while the guest was up, in the ARP table and answering ssh(1). The whole OpenBSD runtime was unprovisionable on 7.9.

**Impact:** High — no OpenBSD workspace could be created at all. It went unnoticed because the harness could not read openwsd's admin token (`FIXED_VMS` had an empty token command) and therefore skipped the host on every run.

**Chosen fix (implemented):** both shapes are parsed, still comparing the address field exactly, so `100.64.6.30` cannot satisfy a wait for `100.64.6.3` in either shape (`plugin.test.ts` covers the table shape and its neighbouring-address case). The harness now reads openwsd's token from the OpenBSD login class that supplies it (`/etc/login.conf.d/mcwsd`), so the host is exercised instead of skipped. With this and the `doas` rule below, `openwsd` runs the full test 11/11.

---

### OpenBSD vmd: teardown needs `ifconfig` in the daemon's `doas` rule

The network teardown takes the VM's host-side `tap(4)` down with `ifconfig tap<n> down`, escalated with the host escalation command (`--openbsd-escalation-command doas`). A `doas.conf` that grants only `rm` and `vmctl` — which is what `OPENBSD-VMD-SETUP.md` documented — rejects it with `doas: Operation not permitted`. Because the transport *is* the network on this runtime (ssh to `100.64.<id>.3`), the failure is not confined to teardown: **every** exec, file operation and background job then returns 500, while provisioning still reports success:

```text
exec_failed error=failed to create job directory: plugin setNetwork: Error:
  failed to set tap0 up for VM wsd-ac-50fb328a384f: doas: Operation not permitted
```

**Impact:** High — a workspace that provisions successfully is unusable.

**Chosen fix (implemented):** `OPENBSD-VMD-SETUP.md` now requires `permit nopass keepenv _wsd as root cmd ifconfig` and explains why. `args tap*` does not narrow it — doas(1) matches the argument list literally — so the rule is per-command. Verified on openwsd: 4/8 full-test steps before the rule, 11/11 after.

---

### Destroy during an in-flight provision leaves the VM running

`DELETE /workspaces/<id>` returns 2xx and drops the state entry while the workspace's provision job is still running, but nothing stops the runtime it started: the VM stays in `vmctl status` (and in the plugin's disk directory) until the provision job reaches its own boot timeout and fails, minutes later. `/admin/leftovers` reports nothing in the meantime, because the entry is gone.

Observed on openwsd (2026-12-05) after the harness process was killed mid-provision: `DELETE` logged `destroy workspace_id=...` and returned 204, the workspace vanished from state, and `wsd-ac-2282d4ae65df` was still listed as running 15 minutes later.

**Impact:** Medium — an abandoned workspace keeps holding a VM, its memory and its IP; the operator sees a clean destroy.

**Chosen fix (implemented): cancel and wait.** Destroy is now ordered against provisioning per workspace, and a 204 means the runtime is gone rather than that a state entry was dropped.

- Every running pipeline registers a cancellation handle by **workspace ID** (`provisionRuns` in `internal/backend/provision.go`), not by job ID: a destroy addresses a workspace, and a blocking `Provision` call has no job record at all. That registry is published under the same `provMu` critical section as the job record, so a destroy cannot land in a gap where the pipeline is running but unreachable.
- `Destroy` cancels the run and waits for the pipeline to return (`stopProvisionForDestroy`). The wait is bounded at 90s by default — `provisionRollbackBudget` (60s, the pipeline's own teardown budget) plus a margin, overridable with `--destroy-provision-grace`. The bound was first written as 30s, which is *shorter than the rollback budget it is waiting on*: it would have answered 409 during an ordinary, healthy rollback. A test now pins the invariant. The real unwind cost is host-specific and set by the plugins — openbsd-vmd polls up to 30s in destroy, proxmox bounds its stop/delete task waits by its 5-minute boot timeout — so a proxmox host needs a larger value.
- The wait is meaningful because the teardown is now unconditional: `runProvision` installs one deferred rollback the moment the runtime exists, and every non-registering return — cancellation, deadline, copy error, ownership failure, interrupted step, panic — goes through it. Three failure paths (bootstrap, install and post-create "interrupted") previously returned with the runtime still up, so a timed-out provision leaked a VM as well; that is fixed by the same guard.
- The cancelled pipeline is recorded as `cancelled` (exit 137), not `failed`, so a client can tell "the daemon stopped this on request" from "the pipeline broke". `interruptJobsForWorkspace` still marks leftovers `failed`; that path is unchanged.
- If the grace period expires, the answer is 409 with the job to poll (`internal.ProvisionStopTimeoutError` → `writeBackendError`), and the workspace is left untouched for a retry — the daemon never claims a destroy it could not verify.

Verified by `TestDestroyStopsInFlightProvision`, `TestDestroyStopsBlockingProvision` (both assert the plugin's `Destroy` was called and the state entry is gone), `TestDestroyReportsConflictWhenProvisionWillNotStop` (a plugin that ignores the interrupt yields the 409, with nothing torn down behind the caller's back) and `TestWriteBackendErrorReportsDestroyConflict`.

**Not covered:** a daemon that is killed outright still leaves a runtime behind with no process to cancel — that is the leftovers sweep's job (`/admin/leftovers`, `DestroyLeftover`), unchanged here.

---

### GitHub commit/PR daemon (freebsd) has an invalid `GITHUB_TOKEN`

The `freebsd` daemon is the only one wired to GitHub (`--forge-type=github --git-auth-mode=ssh --git-push-url-policy=convert`), so it is the host the commit+PR test (`tests/run_all.py --tiers commit`, repo `git@github.com:davidcrumpton/mcwsd-test-commit.git`) targets. Its SSH key pushes fine, but the `GITHUB_TOKEN` in `/etc/wsd/env` is rejected by the GitHub API:

```text
$ curl -sH "Authorization: token $GITHUB_TOKEN" https://api.github.com/user
{"message": "Bad credentials", ...}
$ curl -s -o /dev/null -w '%{http_code}' -H "Authorization: token $GITHUB_TOKEN" \
      https://api.github.com/repos/davidcrumpton/mcwsd-test-commit
404
```

Consequently `commit_and_pr` clones over SSH, writes and commits, pushes the branch, and then fails at PR creation with HTTP 500 (the API call behind it 401/404s). The harness reports `commit-and-pr ... 500 Server Error`.

**Impact:** Medium — the commit/push half works, but no PR can be opened on any GitHub-backed workspace until the token is valid and scoped to the repo.

**Proposed fix:** Replace `GITHUB_TOKEN` in `/etc/wsd/env` with a valid token that has **Contents: read** and **Pull requests: write** on `davidcrumpton/mcwsd-test-commit` (a fine-grained PAT), or a classic PAT with `repo` scope. Because clone and push use SSH (`id_ed25519`), the token is only needed for the PR API, so a minimal fine-grained token scoped to that one repo is enough.

**Chosen fix (implemented — daemon side; the token itself still needs replacing):** the daemon no longer waits until the end of a commit to find out its token is dead.

- `forge.Forge` gained `CheckAccess`, an identity probe of `<api-base>/user` using each provider's own scheme (`PRIVATE-TOKEN` for GitLab, `Authorization: Bearer` for GitHub, `Authorization: token` for Gitea/Forgejo), mapping HTTP 401/403 (and a missing token) onto the sentinel `forge.ErrCredentialRejected`. A 404 is reported as a wrong API base rather than a bad token, and anything else is left as a transient error.
- At startup the daemon probes it once (10s timeout, non-fatal) and logs `forge_credentials_ok`, `forge_credentials_rejected` ("commit_and_pr will refuse to push until this is fixed; workspaces are unaffected") or `forge_unreachable_at_startup`. Startup never fails on it: workspaces do not need the forge, and it may simply be unreachable at boot.
- `commit_and_pr` now checks the credential **before** it touches the remote. This matters because the failure used to be unrecoverable: the branch was pushed, the PR call failed, and the retry then refused with `branch "agent/..." already exists on remote — refusing to overwrite`. A rejected credential is now `refusing to push branch "..."` with the HTTP status and body, so nothing is left half-done; a transient failure (unreachable forge, 5xx) still only warns and pushes, as before.

**Still open:** the token in `/etc/wsd/env` on the `freebsd` daemon. Once replaced, `forge_credentials_ok` at startup is the signal that PR creation will work, and the `commit` tier should pass.

**Resolved on the host (2026-12-05):** the token in `/etc/wsd/env` is valid now. The restarted `freebsd` daemon logs `forge_credentials_ok forge_type=github`, and the harness's GitHub target reports `api 200; https read ok (public); https→ssh convert; write ok` — the repo is public (so the anonymous https clone works) and the ssh key still writes, which is exactly the "public read over https, authenticated write over ssh" arrangement the convert policy exists for. Nothing in the daemon needed changing beyond the probe already described; the entry is kept because it is the record of what the probe is for.

---

### `git.crumpton.org`: clone failure attributed to an inactive owner — retracted

**Status: closed — the diagnosis was wrong. Resolved 2026-12-05 by an authenticated read, which is the check the original analysis should have run first.** Kept as the record of a reasoning error, because the bad inference is the interesting part.

The original claim was that `bear` had never been activated, on this evidence:

```text
$ curl -s https://git.crumpton.org/api/v1/users/bear
{"login":"bear","is_admin":false,"last_login":"0001-01-01T00:00:00Z","active":false, ...}
```

**That output proves nothing.** Those fields are zero values for any caller who is neither the user nor a site admin — `services/convert/user.go`:

```go
// only site admin will get these information and possibly user himself
if authed {                      // authed = doer.ID == user.ID || doer.IsAdmin
    result.IsAdmin       = user.IsAdmin
    result.LastLogin     = user.LastLoginUnix.AsTime()
    result.IsActive      = user.IsActive
    result.ProhibitLogin = user.ProhibitLogin
}
```

The curls were unauthenticated, so `active:false` was a serialization default, not a fact about the account. The control that settles it: `dcrumpton`, the account that created the instance on 2025-02-19, returns byte-for-byte the same `active:false`, zero `last_login` and `is_admin:false` — an account that demonstrably logged in. (The email is the same tell: `2+bear@noreply.localhost` is `GetPlaceholderEmail()`.)

**The account is in fact active.** `git ls-remote git@git.crumpton.org:bear/shapes.git` succeeds, and every git-over-SSH command passes `ServCommand`'s `if !user.IsActive || user.ProhibitLogin` (→ `Your account is disabled.`) before it reaches the owner check that produces `Repository cannot be accessed, the owner is inactive.` Both checks are in the same function, so a successful clone disproves inactivity. All 12 repos under `bear` clone over SSH from this host today.

`serv.go` does contain the quoted check, at the wording given (`routers/private/serv.go:151`, and the same in `routers/web/repo/githttp.go:104`), so that part was right — but it is not the only thing that can produce a clone failure, and it is not firing now.

**The authenticated read settles it.** With a real credential (`gt auth login`, then `gt auth token`) the self record is:

```text
SELF: {"login":"bear","is_admin":false,"active":true,
       "last_login":"2026-12-06T00:46:14Z","prohibit_login":false,
       "restricted":false,"email":"bear@crumpton.org"}
```

`active: true`, `prohibit_login: false`, real email, and `last_login` set 29 seconds after the login that produced the token. The account is active and always was; nothing was ever waiting on an activation email.

The two gates are visible in a single response — reading `dcrumpton` with the same credential, where `bear` is neither self nor admin:

| field | `bear` as self | `dcrumpton` as `bear` | gate |
|---|---|---|---|
| `email` | `bear@crumpton.org` | `crumptondavid@icloud.com` (real) | `signed` |
| `active` | `true` | `false` | `authed` |
| `last_login` | `2026-12-06T00:46:14Z` | `0001-01-01` | `authed` |

One response, some fields populated and others zeroed, because they sit behind different conditions. That is precisely the trap the original analysis fell into.

**What actually produced the original message is still unknown** — no server log was ever read. Since the account was never inactive, the owner-inactivity check is not a candidate, and the remaining explanation is that the failing request resolved to a different owner than assumed (no organisations exist on the instance, so a deploy key or a since-deleted owner). If it recurs, read the Gitea server log: it names the check that fired, the resolved user and the key.

**Impact:** None. Clones work; the account is active.

**Lesson, recorded because it cost real time:** when an API field is the evidence, first establish that the caller is entitled to see it. `curl -H "Authorization: token $TOKEN" .../api/v1/user` with a valid credential is one command and returns the true `active`/`last_login`, because a user is `authed` against themselves. An unauthenticated response is not weaker evidence about a user — it is no evidence at all.

**Separate finding — `forge.env` on this host, resolved.** Originally recorded as "`MCWSD_FORGEJO_TOKEN` is rejected (401), so the daemon cannot push". That conclusion was wrong as well, and for the same root cause: **there are two forge instances, and the file paired a token with the wrong one.**

| instance | software | variable | authenticates as |
|---|---|---|---|
| `forge.crumpton.org` | Forgejo 17.0.2 | `MCWSD_FORGEJO_TOKEN` (`18ac7189…`) | `mcwsd` ✅ |
| `git.crumpton.org` | Gitea 28.2.0 | `MCWSD_GITEA_TOKEN` (`05289139…`) | `bear` ✅ |

Both tokens are valid — `GET /api/v1/user` returns 200 on their own instances, which is exactly the probe `forge.CheckAccess` makes. The 401 came from sending the **Forgejo** token to the **Gitea** host, whose token line was commented out in the copied file. Neither token was ever dead.

Four distinct faults were stacked on top of each other, and fixing any one alone would not have helped:

1. **Wrong pairing.** The active token belonged to `forge.crumpton.org`; the repos live on `git.crumpton.org`.
2. **Missing API bases.** The copied file had no `MCWSD_FORGEJO_API_BASE` / `MCWSD_GITEA_API_BASE`, so even a correct token had nowhere to be sent (`CheckAccess` builds `<apiBase>/user`).
3. **Nothing loaded the file.** `ps eww` on the running daemon showed no `MCWSD_GITEA_*` or `MCWSD_FORGEJO_*` variables at all. `forge.env` is not read by the daemon — it must be sourced by whatever starts it (`set -a; . ~/.config/mcwsd/forge.env; set +a`).
4. **The daemon was forgeless.** It ran without `--git-auth-mode`, and `main.go:600` rejects any forge option supplied without it, so the token could not have been consulted. Separately, `--forge-type` defaults to **gitlab**, which is wrong for both instances.

`forge.env` is now rewritten with both instances, their API bases, and `MCWSD_GIT_FORGE_TYPE=gitea`, and both pairings verified with the `/api/v1/user` probe. **Still required:** the daemon must be restarted with `--git-auth-mode=ssh` (SSH already authenticates as `bear`, and a PR still needs the API token) and with the file sourced. Until then the running daemon remains in forgeless mode.

**Hygiene note:** while diagnosing this, both tokens were printed in full to the session transcript (`od -c` of the file, and a masked-`awk` that only masked values over 20 chars on the second pass). If that transcript is retained or shared, rotate both tokens.


---

## Test Harness

### The harness covers podman and docker but not Proxmox

`tests/run_all.py` drives two home daemons (`HOME_DAEMONS`: podman scoped on bbgamer, docker strict on bbgamer) and the five fixed VMs. The Proxmox LXC backend is exercised by no tier.

This was an explicit requirement of the original harness brief ("ProxMox requires the ProxMox token loaded") and is the last one still unmet. It is not a small addition: `PROXMOX-SETUP.md` says the plugin needs `--proxmox-*` flags and the `pve02` host, so it cannot follow the home tier's "start a daemon on bbgamer and tunnel to it" shape — it needs its own daemon-spec entry, the token sourced the way `forge.env` is sourced for the commit tier, and a preflight check that the Proxmox API answers before the tier runs. Without that preflight, an unloaded token looks like a provisioning bug in the plugin rather than a missing credential.

**Impact:** Low for releases (the plugin has its own tests and is not the default backend), medium for confidence: the four remaining backends are covered and this one silently is not.

### Deploying a new build to the fixed hosts is still manual

Every run of `tests/run_all.py --tiers fixed` tests whatever binary each VM was last started with, and nothing compares that to `HEAD`. Keeping the six hosts current is a hand-run sequence: cross-build six binaries, `scp` them to bbgamer, `scp` them on to each VM, install with that host's escalation (`sudo`/`doas`, `/usr/local/bin` vs `/usr/pkg/bin`, `rc.d` vs `svcadm`), restart, then verify each with `mcwsd version`. It takes about ten minutes and it is easy to skip — a run reported as "20 passed" against a build six commits old is not the result anyone thinks they got.

The original brief asked for this to be automated and preferred not to hand-roll shell scripts ("Ansible is okay to use but options for delivery and automation need to be thought out"). Ansible is the obvious candidate but is heavier than the problem: six hosts, one binary each, five of them reachable only through bbgamer. A `--deploy` mode on `run_all.py` that reuses `FIXED_VMS` (which already carries each host's escalation method) would need no new dependency and would put the version check next to the run that depends on it.

**Impact:** Medium — a stale binary makes a green run meaningless in a way that is invisible from the summary line.
