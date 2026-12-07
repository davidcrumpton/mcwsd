# Backlog

The active task list for mcwsd: **open work only**. Durable behavioural issues
and how they were fixed live in [ISSUES.md](ISSUES.md); the 2026-12-06 code
review is [FINDINGS.md](FINDINGS.md), and all six of its findings are closed.

Status: `[ ]` open · `[~]` in progress.

## Dependencies

- [ ] **Bump `golang.org/x/text` to v0.39.0 (GO-2026-5970).** The advisory is
  an infinite loop on invalid input. It is reachable in our binary, not merely
  present: `govulncheck` traces it to
  [`internal/script/provisioner.go:202`](internal/script/provisioner.go#L202),
  where `CleanupOrphans` exports a value the plugin returned —
  `val.Export()` — and goja normalises the string through `norm.Form.Append`.
  A plugin that hands back a string this bug cannot parse spins that goroutine
  forever; the call has no timeout of its own, so the orphan sweep never
  returns.

  The fix is one indirect dependency: `go get golang.org/x/text@v0.39.0`
  ([go.mod:20](go.mod#L20)), the first release that carries the fix. Newer
  versions exist (v0.44.0 is current) but the smallest bump that clears the
  advisory is the smallest change to have to reason about; taking the newest
  is a separate decision and belongs in its own commit if it is wanted at all.

  Acceptance is the scanner's own output, not a local build: `govulncheck
  ./...` must exit 0. It exits 3 today with the trace above.

  Follow-up, same commit: [`.gitlab-ci.yml:124`](.gitlab-ci.yml#L124) is
  `allow_failure: true` so a fresh CVE cannot block an unrelated fix, with the
  comment saying to tighten it "once the x/text bump below lands". There is
  nothing below — the bump is this entry. Make the job blocking and correct
  that comment in the same change that bumps the module, so the pipeline starts
  enforcing what it currently only advises.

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

One is already recorded: `TestDestroyReportsConflictWhenProvisionWillNotStop`
at [ISSUES.md:177](ISSUES.md#L177) — a `t.TempDir()` cleanup race where a
background goroutine is still writing job logs when the test returns,
"fails about 2 runs in 3 on OpenBSD", and "also fails on unmodified `HEAD`".

Two more are **not** documented anywhere, and are the same class or worse:

- [ ] **`TestJobPerWorkspaceLimit`** ([`process_test.go:760`](internal/backend/process_test.go#L760))
  fails identically: `TempDir RemoveAll cleanup: unlinkat .../proc-<id>:
  directory not empty`. It starts `sleep 30` jobs, so a process is still
  alive inside the temp dir at cleanup.
- [ ] **`TestBackgroundJobLifecycle`** ([`process_test.go:215`](internal/backend/process_test.go#L215))
  is a *different* failure and the one to look at first, because it is an
  assertion, not teardown: `process_test.go:254: final status = "failed", want
  succeeded`, for a command that ends in `printf 'bye\n'` and exits 0. Either
  the daemon recorded a non-zero exit for a job that succeeded, or the job hit
  an internal timeout under load. That distinction is not yet known.

Three runs produced three different failing tests (run 1: the documented one
plus `TestJobPerWorkspaceLimit`; the retry: `TestBackgroundJobLifecycle`), and
all three pass 3x locally on darwin. So this is load/timing on a 2-CPU shell
executor, not a logic bug that reproduces anywhere else.

It matters more now than it did: `bsd-test` has no `allow_failure`, and
`only_allow_merge_if_pipeline_succeeds` is now `true` on the project. A job
that fails two runs in three therefore blocks roughly that share of merge
requests. Fixing the tests (make each wait for its goroutines before
returning) is the honest fix; `allow_failure: true` would switch off OpenBSD
coverage entirely, which is a target platform, so it is not a substitute.
