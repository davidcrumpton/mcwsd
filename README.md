# Mr. Crumpton's Workspace Daemon (mcwsd)

![Logo](./images/mcwsd-256x189.png)

`mcwsd` is a Go-based daemon designed to manage ephemeral development environments for coding agents. It abstracts the complexity of environment provisioning, dependency installation, and container lifecycle management behind a simple HTTP API. Best practice is to build out a host dedicated to the Workspace Daemon.

See the [OpenWebUI Examples](./examples/OpenWebUI.md) directory for usage instructions or the [MCP Examples](./examples/MCP.md) directory for MCP-specific usage, or [combined tool usage](./examples/MCWSD-AND-FORGE-TOOL.md) for a combined tool usage.  You must create your own code for a [headless client](./examples/HEADLESS.md) which can run without AI, just program logic.

## Requirements

- Go 1.25 or later
- Docker, Podman, Kubernetes, or Apple Container (for container support)
- FreeBSD or OpenBSD (for jail/VMD support)
- OpenIndiana/illumos (for zones support)

## Features

- **Automated Environment Detection**: Automatically detects project types including Go, Rust, Python (via `pyproject.toml` or `requirements.txt`), and Node.js (via `package.json`). Supports `.devcontainer` configurations.
- **Sandboxed Execution**: Utilizes OCI containers (docker, podman, Apple Container, kubernetes), FreeBSD jails, OpenBSD VMD, and OpenIndiana/illumos zones for sandboxed execution.
- **Smart Caching**: Implements a high-performance caching mechanism based on dependency manifests (e.g., `go.sum`, `package-lock.json`) to skip redundant dependency installations.
- **Secure Secret Injection**: Provides short-lived, single-use environment variable injection for sensitive credentials during command execution.
- **Artifact Retrieval**: Easily retrieve changes from workspaces via unified `git diff` patches and untracked file lists.
- **API-First Design**: A lightweight RESTful API designed specifically for consumption by LLM agents and automation tools.
- **MCP Server**: A JavaScript Plugin (mcwsd.js) exists for the [MCP Host Engine](https://github.com/davidcrumpton/mcp-host-engine).  See the instructions for setup.
- **Runtime plugins**: The runtime layer (podman, docker, and the rest) is moving to single-purpose TypeScript plugins loaded by the daemon (`--plugin`). See [PLUGINS.md](PLUGINS.md).
- **Changeable Runtimes**: Runtimes can be switched.  You can run `mcwsd daemon --plugin kubernetes.js` to use Kubernetes as the runtime then terminate and run `mcwsd daemon --plugin podman.js` to switch to Podman.  Previously, the daemon would mix the state from one runtime with the state from another.  This version requires a clean runtime environment -- no workspaces should exist when upgrading to this new release.

## Release notes 0.4.502

- **Provisioning Hints**: Environment hints are read from a text file (`provisioning_hints.txt`) and passed to the agent for each workspace.  As of 0.4.502, this is a **breaking** change from the previous JSON format.  You can keep JSON format but must specify the full filename if you used the old default.

## Quick Starts

Substitute podman for docker below if you use docker.  This will create the files and directories needed for the daemon to run in the user's home directory.
You must note the generated token and have your API client configured to use it or use the export command `export MCWSD_TOKEN="wsd-<token>"` to set it before you run the daemon:

```bash
mcwsd daemon --plugin plugins/podman.js --port 9080 --bind-address=0.0.0.0 --workspace-auth-mode=scoped --debug
# We set the token in the environment variable to avoid having to pass it to the daemon, this is useful if you are running the bind address in case your agent is in docker and can't reach mcwsd via localhost.

# Running the daemon locally allows you to enter the container and see what the AI is doing.  Nothing prohibits you from execing docker exec -it <container-id> to see what is happening inside the container.  The same is true for all other runtimes.
```

## Installation

### Install from a package

Prebuilt packages are published on the [releases page](https://github.com/davidcrumpton/mcwsd/releases); every artifact is checksummed, signed with cosign and carries a build provenance attestation. See [PACKAGING.md](PACKAGING.md) for the full channel list and verification steps.

```bash
# macOS / Linuxbrew (Homebrew 7 asks you to trust third-party taps first)
brew trust davidcrumpton/tap
brew install davidcrumpton/tap/mcwsd

# Debian / Ubuntu
sudo apt install ./mcwsd_<version>_linux_amd64.deb

# Fedora / RHEL / openSUSE
sudo dnf install ./mcwsd-<version>-1.x86_64.rpm

# Alpine
sudo apk add --allow-untrusted ./mcwsd_<version>_linux_amd64.apk

# Arch (AUR)
yay -S mcwsd

# Windows
scoop install mcwsd
```

Packages install the binary to `/usr/bin/mcwsd`, the runtime plugins to `/usr/share/mcwsd/plugins/`, a systemd unit (OpenRC on Alpine) and `/etc/mcwsd/mcwsd.env`. The service is not started automatically: it needs a client token first.

```bash
mcwsd token                       # generate one
sudo -e /etc/mcwsd/mcwsd.env      # set MCWSD_TOKEN=...
sudo systemctl enable --now mcwsd
```

With Homebrew the plugins land in `$(brew --prefix)/opt/mcwsd/share/mcwsd/plugins` (stable across upgrades) and there is no unit file:

```bash
mcwsd daemon --plugin "$(brew --prefix)/opt/mcwsd/share/mcwsd/plugins/docker.js" \
  --workspace-auth-mode=scoped --port 9080
```

### Prerequisites

Before running the daemon, ensure you have:

- [Go](https://go.dev/) (1.21+)
- [Docker](https://www.docker.com/), Podman (3.4+), or Apple Container (macOS)
- [Kubernetes](https://kubernetes.io/) (optional, need kubeconfig and kubectl for Kubernetes support)

> **Note:** For alternative runtimes:
> - FreeBSD jails: see [`FREEBSD-SETUP.md`](FREEBSD-SETUP.md)
> - OpenBSD vmd VMs: see [`OPENBSD-VMD-SETUP.md`](OPENBSD-VMD-SETUP.md)
> - OpenIndiana/illumos zones: see [`ZONES.md`](ZONES.md)
> - NetBSD accounts: see [`NETBSD-SETUP.md`](NETBSD-SETUP.md)
> - Proxmox VE LXC containers: see [`PROXMOX-SETUP.md`](PROXMOX-SETUP.md)

### Running the Daemon

```bash
go run cmd/mcwsd/main.go daemon --plugin plugins/podman.js --workspace-auth-mode=scoped --port 9080 --bind-address=0.0.0.0
```

### Compiling the Daemon

```bash
go build -o mcwsd cmd/mcwsd/main.go
```

Or, with the release tooling (stamps the version from the git tag):

```bash
make build        # ./mcwsd, version from git describe
make check        # vet + gofmt + tests, what CI runs
make snapshot     # cross-build matrix into dist/ via goreleaser
```

`make install PREFIX=/usr/local` installs the binary and the plugins.

**Configuration flags** (defaults shown; `--workspace-auth-mode` is required):

| Flag | Default | Description |
| ------ | --------- | ------------- |
| `--port` | `8080` | HTTP port to listen on |
| `--workspace-auth-mode` | none (required) | `scoped` or `strict`; controls per-workspace token enforcement |
| `--cache-dir` | `~/wsd/cache` | Reserved — dependency caching is not implemented; accepted and unused |
| `--max-cache-gb` | `20` | Reserved — dependency caching is not implemented; accepted and unused |
| `--trusted-proxy` | none | Peer address or CIDR whose `X-Forwarded-User`/`X-Remote-User`/`X-Authenticated-User` headers are believed for the audit trail (repeatable). Default: trust nobody, so the headers are ignored |
| `--state-file` | `<plugin>.state.json` under the wsd dir | Workspace tracking file path |
| `--workspace-ttl` | `24h` | Workspace TTL before auto-destruction |
| `--prune-interval` | `1h` | How often to prune stale workspaces while running |
| `--prune-on-startup` | `true` | Prune on startup before serving requests |
| `--prune` | `false` | Prune now, then exit (for cron use) |
| `--cleanup-orphans` | `false` | Force-remove leftover containers from unclean shutdowns |
| `--capacity-memory-percent` | `0` | Memory threshold (%) - disable with `0` |
| `--capacity-swap-percent` | `0` | Swap threshold (%) - disable with `0` |
| `--capacity-cpu-percent` | `0` | CPU threshold (%) - disable with `0` |
| `--capacity-filesystems` | `-` | Comma-separated path=percent rules (e.g., `"/=90,/var=85"`) |
| `--capacity-max-workspaces` | `0` | Max live workspaces - disable with `0` |

#### Capacity Gating

For supported platforms, configure resource limits to prevent the daemon from provisioning workspaces when host resources are constrained:

```bash
mcwsd daemon \\
  --workspace-auth-mode=scoped \\
  --capacity-memory-percent 90 \\
  --capacity-swap-percent 50 \\
  --capacity-cpu-percent 95 \\
  --capacity-filesystems "/=90,/var=85,/usr/local/jails=95" \\
  --capacity-max-workspaces 20
```

Each filesystem rule applies to the filesystem containing the specified path, allowing independent gating for root, jail pools, and workspace directories. Memory, swap, and CPU checks work on Linux and FreeBSD; on other platforms, setting these values at startup results in an error rather than silently ignored settings.

#### Workspace Cleanup

The daemon automatically maintains clean workspaces:

- **Auto-deletion**: Workspaces unused for longer than `--workspace-ttl` are destroyed
- **Startup pruning**: Stale workspaces cleaned on launch (`--prune-on-startup`)
- **Periodic pruning**: Background cleanup during operation (`--prune-interval`)
- **On-demand pruning**: Manual cleanup with `--prune`

Default retention is deliberately aggressive (24h). Extend it for longer-lived environments, or set to `0` to prune immediately:

```bash
mcwsd cleanup --workspace-ttl 0s --prune
```

#### Authentication

The daemon uses Bearer token authentication with two credential classes:

- **Admin token** (`MCWSD_TOKEN`): the control-plane credential. It can provision workspaces, enumerate leftovers, and mint workspace tokens. Do not give it to an agent or place it inside a workspace.
- **Workspace token**: a per-workspace capability returned as `workspace_token` by `POST /workspaces`. It authorizes only that workspace's routes, so an agent holding workspace A's token cannot exec in or destroy workspace B even if it learns B's ID.

`--workspace-auth-mode` is **required** (or set `MCWSD_WORKSPACE_AUTH_MODE`). It has two values:

- `scoped`: workspace tokens are required for workspace routes, and the admin token is also accepted as a control-plane break-glass credential. Use this when migrating existing clients.
- `strict`: workspace routes accept only the matching workspace token. The admin token is limited to provisioning, `/admin/*`, and `POST /workspaces/{id}/token`. Use this for cross-workspace isolation.

1. **Generate and set the admin token via environment variable**:

```bash
  export MCWSD_TOKEN="$(mcwsd token)"
  mcwsd daemon --workspace-auth-mode=strict
```

   `mcwsd token` mints a cryptographically random `wsd-...` token from mcwsd's own generator; no external tooling is required.

2. **Daemon generates a random admin token** (if `MCWSD_TOKEN` not set and the listener is loopback):

```text
   2026/07/04 15:54:28 WARN MCWSD_TOKEN not set, generating random token
   2026/07/04 15:54:28 INFO generated_token token=wsd-<long-random-number>
```

   *Note: The token is logged once at startup. Keep this value or export it with `export MCWSD_TOKEN="<token>"` before running the daemon.*

The value of `MCWSD_TOKEN` is also the key used to derive workspace tokens. Keep it stable across restarts if clients should retain their workspace tokens; rotating it invalidates all existing workspace tokens (clients can re-fetch them with the admin-only `POST /workspaces/{id}/token` endpoint).

#### Audit Logging

Enable a separate structured audit trail with:

```bash
mcwsd daemon --workspace-auth-mode=strict --audit
```

By default, this writes JSONL records to `~/audit.jsonl` in the daemon user's home directory. Override the destination with `--audit-file`:

```bash
mcwsd daemon --workspace-auth-mode=strict --audit --audit-file /var/lib/wsd/audit.jsonl
```

The audit log rotates by size so an unattended daemon cannot fill the disk. When the next record would push the active file past `--audit-max-bytes` (default 10 MiB), the daemon renames it to `<audit-file>.1`, shifts the older files down, and deletes anything beyond `--audit-keep` rotated files (default 7):

```bash
mcwsd daemon --workspace-auth-mode=strict --audit \
  --audit-file /var/lib/wsd/audit.jsonl \
  --audit-max-bytes 10485760 --audit-keep 7
```

Rotation is evaluated per record, so a record is never split across two files, and the size of an existing log is re-read at startup, so restarts keep enforcing the limit. At the defaults the trail is bounded at about 80 MiB (`audit.jsonl` plus `audit.jsonl.1` … `audit.jsonl.7`); `--audit-keep 1` keeps the tightest history (active file plus one rotated file) and the daemon refuses `--audit-keep 0` rather than run without rotation.

The audit facility writes one JSON object per line containing the request lifecycle, outcome, workspace identifier, authenticated caller, and correlation ID. Secret-bearing keys such as `Authorization`, `token`, `password`, and `api_key` are redacted before writing. Audit logs are intended for daemon-level operator evidence and are not a guarantee of complete in-sandbox visibility.

The daemon still cannot prove exactly what every command inside a workspace did. A workspace token identifies the workspace it is authorized for, not a specific user or AI client inside it. For that reason, audit records should be treated as durable operational evidence for API requests only, not as a definitive record of everything executed by code running in the sandbox.

#### Running in Docker Container

**Note:** The daemon can run in a container when it drives a runtime that lives
outside that container. The Kubernetes plugin is a `kubectl` client, so it works
this way: build the included `Dockerfile` and see
[OCI-CONTAINER-SETUP.md](OCI-CONTAINER-SETUP.md#running-the-daemon-in-a-container-kubernetes-plugin).
Docker-in-Docker for the docker/podman plugins is still not supported.

To run a local workspace and inspect it:

```bash
# Run the daemon locally first (allows entry into workspaces)
mcwsd daemon --workspace-auth-mode=strict --debug

# Enter any active workspace to see what's happening
docker exec -it <container-id> bash
```

#### Next Steps

- Explore the [API Reference](./docs/api.md) for endpoint documentation
- Review [Configuration Guide](./docs/config.md) for advanced settings
- Check [Troubleshooting](./docs/troubleshooting.md) for common issues

## Timeouts

A single `exec_command` is bounded by several independent timeouts that live in
three different places. They are **not** coordinated by the daemon, so they must
be aligned by the operator or the shortest one wins in surprising ways:

| Timeout | Configured in | Notes |
| --------- | --------------- | ------- |
| Agent tool-call timeout | The LLM host (e.g. LM Studio) | Cancels the MCP call when it fires. |
| MCP Host Engine HTTP timeout | `plugins.mcwsd.http_timeout_seconds` (`config.yaml`) | Also the HTTP client timeout in `host/httpclient`. |
| mcwsd exec timeout | `plugins.mcwsd.options.timeout_seconds`, or `timeout_seconds` on the request | Sent to the daemon and enforced as the command deadline. |

Rules of thumb:

- Keep the **exec timeout** (`options.timeout_seconds`, default `180`) *lower*
  than the **MCPHE HTTP timeout** (`http_timeout_seconds`, e.g. `300`) so the
  daemon returns a real "deadline exceeded" error instead of the HTTP client
  dropping the connection. A dropped connection cancels the daemon's request
  context, which is harder to clean up and produces a bare `context canceled`.
- Keep the **agent tool-call timeout** at or above the MCPHE HTTP timeout, or
  the agent gives up while the daemon is still working.
- Commands that genuinely need to outlive all of these (large package installs,
  long test suites) should run as a **background job** instead of a synchronous
  `exec_command` (see below).

The daemon makes a best effort to detach a workspace's network even when the
request is cancelled, and its network attach/detach is idempotent, so a timed-out
command no longer wedges a workspace with `endpoint ... already exists in network`.

## Background Jobs

Long-running commands can be launched as background jobs that run detached from
the request, survive the client disconnecting, and survive a daemon restart. The
AI-facing surface uses `job_id`; the original `process` routes remain as aliases.

```bash
# Start a job; returns immediately with job_id
curl -X POST .../workspaces/$WS/jobs \
  -d '{"command":"go build ./...","allow_network":true,"timeout_seconds":600}'

# Poll only NEW output using the cursor from the previous response
curl ".../workspaces/$WS/jobs/$JOB?cursor=123:0"

# List / cancel
curl .../workspaces/$WS/jobs
curl -X DELETE .../workspaces/$WS/jobs/$JOB
```

`GET /workspaces/{id}/jobs/{job_id}` returns the status
(`queued`, `running`, `succeeded`, `failed`, `cancelled`, `timed_out`), the exit
code, an `output` field of combined, timestamped JSON-lines records
(`{"ts","stream","line"}`), and a `cursor` to pass back for incremental polling.
A finished job's record and a capped tail of its output are retained so the
result can still be read after the workspace is destroyed.

Each record's `ts` is when the daemon read the line, not when the job wrote it:
the raw stream carries no timing information. While polling this is close to the
write time, but records read back from a retained tail are all stamped when the
tail was captured. Use `started_at`/`ended_at` for job timing, not `ts`.

`exec` can also promote a slow command automatically: send `wait_seconds` (how
long to block before promoting) or `async: true` (promote at once). A command
that finishes within the wait returns output inline; otherwise the response
carries a `job_id` and empty output, and the caller polls `get_job`. Foreground
execs that are promoted never count against the background limits, so a full
background queue cannot strand a running command; an explicit `async` start is
rejected before launch when the queue is full. Secrets are synchronous-only, so
a secret-bearing exec always blocks.

Provisioning uses the same machinery. `POST /workspaces` accepts `wait_seconds`,
`async`, and `timeout_seconds`; with `async: true` it returns
`workspace_id`/`job_id`/`status` immediately and the whole pipeline (host clone,
runtime boot, repo copy, install) runs as a background provision job. Poll
`GET /workspaces/{workspace_id}/jobs/{job_id}` exactly like any other job; when
its status reaches `succeeded`, the response carries a `workspace` object with
the same `os`/`work_dir`/`profile`/`cache_hit` fields as an inline provision.
This keeps a slow VM boot or a large clone from tripping the HTTP timeout.

Job behavior is bounded by daemon flags:

| Flag | Default | Description |
| ------ | --------- | ------------- |
| `--jobs-file` | `<plugin>.jobs.json` under the wsd dir | Job tracking file (empty disables persistence) |
| `--max-jobs-per-workspace` | `1` | Concurrent background jobs per workspace (0 = unlimited) |
| `--max-jobs-total` | `0` | Concurrent background jobs daemon-wide (0 = unlimited) |
| `--job-max-runtime` | `0` | Daemon-wide cap on job duration (0 = disabled) |
| `--job-log-max-bytes` | `10 MiB` | Per-stream output cap (0 = unlimited) |
| `--job-retention` | `24h` | How long finished job records/logs are retained |
| `--secret-env-prefix` | `MCWSD_SECRET_` | Environment prefix an exec `secrets` reference is resolved under |
| `--exec-wait-seconds` | `0` | Default exec wait before promoting to a job (0 = never; requests can override) |
| `--provision-wait-seconds` | `0` | Default provision wait before promoting the whole pipeline (0 = never; requests can override) |
| `--provision-timeout` | `0` | Daemon-wide cap on a provisioning pipeline (0 = disabled; requests can override) |

The MCP/OpenWebUI tool exposes the same operations as `start_job`, `list_jobs`,
`get_job`, and `cancel_job`, and `exec_command` accepts `wait_seconds` /
`run_async`. Interactive stdin is not supported.

## Contributing

We welcome contributions! Please review our [contributing guidelines](./CONTRIBUTING.md) before submitting pull requests.

## License

This project is licensed under the MIT License - see [LICENSE](./LICENSE) for details.
