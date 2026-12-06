# Go Code Review Findings

> **Review status (annotated 2026-12-06).** All six findings were re-checked
> against the source and confirmed. Each has been fixed, with a regression test
> that fails without the fix. The finding text is unchanged; only its line
> anchors were refreshed to point at the current code.
>
> Verified after the fixes: `go build ./...`, `go vet ./...`, `gofmt -l` clean,
> `go test ./...` and `go test -race ./...` pass, and all 275 plugin tests pass.

1. **[P1] DELETE errors are reported as success.** [`Destroy`](./pkg/wsdclient/client.go#L264) and [`CancelJob`](./pkg/wsdclient/client.go#L387) close the response and return `nil` without checking its status. A 401, 404, or 500 therefore looks like a successful destroy or cancellation to client callers.

   **Status: FIXED.** Added [`checkStatus`](./pkg/wsdclient/client.go#L461), which turns any non-2xx response into an error carrying the daemon's message (the error body read is bounded to 4 KB). `Destroy` and `CancelJob` now `defer resp.Body.Close()` and return `checkStatus(...)`. Test: [`pkg/wsdclient/status_check_test.go`](./pkg/wsdclient/status_check_test.go) covers 401/404/500 and 2xx.

2. **[P2] IPv6 bind addresses are formatted incorrectly.** [`runDaemon`](./cmd/mcwsd/main.go#L491) builds the listener address as `host:port`; an IPv6 literal such as `::1` needs brackets (or `net.JoinHostPort`). The daemon accepts IPv6 as a bind address but then fails to listen.

   **Status: FIXED.** Extracted [`listenAddress`](./cmd/mcwsd/main.go#L1275), which uses `net.JoinHostPort` so `::1` becomes `[::1]:8080`. `http.Server.Addr` now uses it. Test: [`cmd/mcwsd/listen_address_test.go`](./cmd/mcwsd/listen_address_test.go) covers IPv4, hostnames, and IPv6 literals.

3. **[P2] Shutdown signals cannot cancel startup work.** [`signal.Notify`](./cmd/mcwsd/main.go#L531) queues signals, but startup calls such as [`Validate` and `Init`](./cmd/mcwsd/main.go#L741) and [`RecoverWorkspaces`](./cmd/mcwsd/main.go#L784) use `context.Background()`. If one blocks, the signal is consumed but shutdown waits for that call to return; a second signal may also be dropped because the channel is buffered only once.

   **Status: FIXED.** Startup now runs on a cancellable `startupCtx`, passed to `Validate`, `Init`, `RecoverWorkspaces`, `RecoverJobs`, and the startup `Prune`. A single goroutine, [`watchShutdown`](./cmd/mcwsd/main.go#L1253), owns the signal channel: the first signal cancels `startupCtx` and closes a `shutdownSeen` channel that the non-blocking `receivedShutdown` checks observe; a second signal force-exits (`os.Exit(1)`) so a hung shutdown cannot trap the operator. The channel is buffered twice so the second signal is not dropped. Test: [`cmd/mcwsd/shutdown_watch_test.go`](./cmd/mcwsd/shutdown_watch_test.go).

4. **[P2] `NaN` silently disables capacity limits.** [`ParseFilesystemRules`](./internal/capacity/capacity.go#L305) accepts `NaN`, and the range checks in [`Validate`](./internal/capacity/capacity.go#L73) do not reject it because comparisons with `NaN` are false. The later threshold comparison is also always false, so a configured check never blocks provisioning.

   **Status: FIXED.** Added [`validPercent`](./internal/capacity/capacity.go#L67), which rejects `NaN`, `±Inf`, and out-of-range values, and used it in both `Config.Validate` and `ParseFilesystemRules` in place of the `pct < 0 || pct > 100` comparisons. Test: [`internal/capacity/nan_test.go`](./internal/capacity/nan_test.go).

5. **[P2] A JSON `null` store can panic on the next write.** [`state.NewStore`](./internal/state/state.go#L90) and [`jobs.NewStore`](./internal/jobs/jobs.go#L111) accept valid JSON `null` and assign a nil map. The next [`Add`](./internal/state/state.go#L135) or [`Put`](./internal/jobs/jobs.go#L178) writes to that map and panics.

   **Status: FIXED.** Both constructors keep the empty map they installed when the unmarshal yields a nil map, so a `null` file behaves like an empty store instead of panicking. Tests: [`internal/state/null_store_test.go`](./internal/state/null_store_test.go) and [`internal/jobs/null_store_test.go`](./internal/jobs/null_store_test.go); both were confirmed to panic without the guard.

6. **[P2] Workspace status can report a dead runtime as “alive.”** [`WorkspaceExists`](./internal/backend/backend.go#L549) checks only the in-memory map or state file, and [`handleStatus`](./internal/api/handlers.go#L756) returns `"alive"` based on that result. If a runtime stops outside the daemon, the liveness endpoint still reports it alive.

   **Status: FIXED.** This one needed a real runtime probe:
   - new optional interface [`runtime.LivenessChecker`](./internal/runtime/runtime.go#L220), implemented by the script provisioner, backed by a new optional plugin hook `isRunning(handle)`;
   - `isRunning` added to the docker and podman plugins (TypeScript source and rebuilt JS), treating only "no such container" as definitively stopped and throwing (unknown) otherwise;
   - [`Backend.WorkspaceStatus`](./internal/backend/backend.go#L519) returns `internal.WorkspaceStatus` with `Known`/`Live`/`Running` (tri-state; `Running == nil` means unknown);
   - [`handleStatus`](./internal/api/handlers.go#L756) reports `alive` only for a live workspace not confirmed stopped, `stopped` when the runtime stopped or only a state-file record remains, and `404` when the workspace is unknown.

   Liveness is deliberately *unknown* rather than *dead* on probe failure or for plugins without the hook, so a transient docker-daemon error or an unimplemented runtime cannot cause a healthy workspace to be declared destroyed. Runtimes without a probe (jail, vmd, zones, …) keep their previous behaviour; the change is opt-in and strictly safer. Tests: [`internal/api/status_handler_test.go`](./internal/api/status_handler_test.go), [`internal/backend/workspace_status_test.go`](./internal/backend/workspace_status_test.go), [`internal/script/isrunning_test.go`](./internal/script/isrunning_test.go), and vitest cases in [`plugin-devel/plugins/docker/plugin.test.ts`](./plugin-devel/plugins/docker/plugin.test.ts).

   Also documented: the new `stopped` status value in [`examples/docs/api.md`](./examples/docs/api.md) and the `Status` client doc comment.
