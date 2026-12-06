# Validating `proxmox-lxc` — three levels, and the live run

The `proxmox-lxc` plugin is **not** unvalidatable, and it is **not** manual-only.
It has three checks, and all three are run by a command — nothing is verified by
clicking in the Proxmox UI or by eye. What is not automatic is *where the daemon
runs*: it needs the Proxmox API token and the SSH key that reaches the
containers, so it is started by hand on one host and then driven by a script.

This guide is the procedure for all three, the record of what the live run
proves that the offline tests cannot, and the list of what none of them covers.

| level | command | needs | proves |
|-------|---------|-------|--------|
| **1. offline unit tests** | `cd plugin-devel && npx vitest run plugins/proxmox-lxc` | node + `npm ci` | the plugin's own logic: argv construction, API calls, IPAM, destroy/recover, contract. 41 tests, ~0.3 s, **no Proxmox host** |
| **2. deployed artifact** | `cd plugin-devel && node scripts/build.js --check` | same | `plugins/proxmox-lxc.js` — the file the daemon actually loads — is the current build of `plugin-devel/plugins/proxmox-lxc/plugin.ts` |
| **3. live contract test** | `tests/run_live_full_test.py --instance wsd.wsd` | a running daemon + its admin token | the whole HTTP contract, end to end, through a real LXC container on a real Proxmox host |

Levels 1 and 2 need no infrastructure at all and can run on any CI runner.
Level 2 catches the failure that looks like a plugin bug but is not: a daemon
running a stale `plugins/*.js`.

The live test is **plugin-agnostic** — it speaks only the daemon's HTTP contract
(`internal/api/handlers.go`), so it validates whichever plugin the daemon
loaded. Nothing about it is proxmox-specific; that is why it is the right tool
here rather than a second harness.

## 1. The live run, step by step

Level 3 is three commands: load the secrets, start the daemon, run the test. Run
them in this order, from a shell on the host that can reach both the Proxmox API
and the container IPs:

```sh
load_project
mcwsd daemon --plugin plugins/proxmox-lxc.js \
  --proxmox-api-url https://pve02.crumpton.org:8006 \
  --proxmox-node pve02 \
  --proxmox-storage local-lvm \
  --proxmox-ostemplate local:vztmpl/debian-12-standard_12.12-1_amd64.tar.zst \
  --proxmox-bridge vmbr0 \
  --proxmox-ssh-key /Users/bear/.ssh/opnsense_ed25519 \
  --debug --workspace-auth-mode strict --port 8060
tests/run_live_full_test.py --instance wsd.wsd
```

### Step 1 — `load_project`

Not a repo command: `load_project` is the operator's `gkm` helper
(`. "$GKM_HOME/env"`, defined in `/usr/local/etc/shell_profile_snippet.sh`) that
sources this project's secrets into the current shell. For `mcwsd` it exports
two variables, and **both are load-bearing**:

| variable | read by | if it is missing |
|----------|---------|------------------|
| `PVE_API_TOKEN` | the plugin, via the env var named by `--proxmox-token-env` | the daemon starts, then the first provision fails with `proxmox API token not found in environment variable PVE_API_TOKEN` |
| `MCWSD_TOKEN` | the daemon, as its **admin** token | see below — the test gets a 401 from a perfectly healthy daemon |

The `MCWSD_TOKEN` half is the subtle one, and it is the reason these steps are
listed together rather than as three unrelated commands:

- workspace tokens are HMACs **keyed by the admin token**
  (`internal/api/auth.go`, `tokenAuthority`);
- a daemon started with `MCWSD_TOKEN` unset generates a random admin token *for
  that run only* and prints it to the banner (`cmd/mcwsd/main.go`);
- `wsd_token` in `~/.config/llmcf/plugins.json` **is** that admin token.

So a daemon started in a shell where step 1 was skipped cannot be probed by step
3, and the failure looks like a token bug rather than a missing export. Step 1
is what keeps steps 2 and 3 agreeing about a secret.

The portable equivalent, for a host without `gkm`:

```sh
cd ~/Workspace/mcwsd
export PVE_API_TOKEN="PVEAPIToken=root@pam!mcwsd=…"
export MCWSD_TOKEN="…"   # the same value as wsd_token in ~/.config/llmcf/plugins.json
```

### Step 2 — the daemon

Two things about this command are easy to get wrong:

- **`--plugin plugins/proxmox-lxc.js` is a relative path.** It resolves against
  the working directory, so run it from the repo root — which is what step 1's
  shell already is. A daemon started from elsewhere fails to load the plugin.
- **`--port 8060` must match `wsd_base_url`.** The LLMCF `wsd` instance points
  at `http://localhost:8060`; a daemon on any other port is invisible to step 3.

`--workspace-auth-mode strict` is the mode the contract tests pin: on
`/workspaces/{id}/...` only the matching workspace token is accepted, and the
admin token is limited to provisioning, `/admin/*`, and token minting. That is
deliberate — it is what makes a leak of the admin token to a workspace harmless
— and it is why the probe in step 3 asks an admin route, not a workspace route.

`--debug` is not required, but the `[DEBUG]` lines are the only view into the
create task and the SSH wait when something hangs.

### Step 3 — the live test

```sh
tests/run_live_full_test.py --instance wsd.wsd
```

`--instance` is required as soon as more than one plugin instance carries
`wsd_*` options **and they disagree** about the daemon. LLMCF's consolidation
migration copied the old *global* `plugin_options` map into every instance,
which leaves `wsd_token` sitting in `weather`, `git` and `web` as well; rather
than guess which daemon you meant, the script lists the candidates and refuses.
Naming the instance also documents which daemon a run was against, which is
worth the four characters even when it is not needed.

What it does, in order:

1. resolves `wsd_base_url` / `wsd_token` / timeouts from
   `~/.config/llmcf/plugins.json` (and prints the provenance of each value);
2. probes `GET /admin/leftovers` — admin-auth, read-only, and answerable in both
   auth modes, so it distinguishes "wrong token" from "fine";
3. runs the CLI full-test (`tools/openwebui/mcwsd/test_mcwsd_cli.py full-test`):
   prepare → status → exec → file round-trip → list-files → background process
   (start / status / list / kill) → artifacts → destroy.

The workspace is destroyed on the way out **even when a step fails**, so a
broken run does not leak a container.

Useful modifiers:

| flag | effect |
|------|--------|
| `--check` | probe the daemon only; changes nothing |
| `--print` | show the resolved values and exit (`eval "$(... --print)"` to export them) |
| `--all` | offline suite + full-test + `tests.test_live` |
| `--keep` | leave the workspace running |
| `--repo URL REF` | provision from a specific repo instead of the configured one |

Exit codes: `0` passed, `1` a stage failed, `2` the config could not be resolved,
`3` the daemon is unreachable or rejected the token. `--print` prints the admin
token **in full** — it is for `eval`, not for pasting into a ticket.

## 2. What a healthy run looks like

Captured on 2026-12-05 against `pve02` with the plugin at `c505436`:

```
$ tests/run_live_full_test.py --check
  instance:  wsd.wsd
  base_url:  http://localhost:8060
  token:     wsd-fbfb…40fa (68 chars)
--- daemon probe ---
ok   reachable, admin token accepted (200 from http://localhost:8060/admin/leftovers)
  PASS  daemon probe
PASSED: 1 stage(s)
```

and the full run (`tests/run_live_full_test.py --instance wsd.wsd`):

```
[Step 1/8] Preparing workspace...
✓ Workspace created: ws-fcf838667d9c
  Work dir: /workspace/repo
[Step 3/8] Executing a command...
  Duration: 263ms
[Step 7/8] Fetching artifacts...
✓ artifacts retrieved (13 entries)
[Step 8/8] Destroying workspace...
✓ workspace destroyed
✓ FULL TEST PASSED — 11/11 steps passed

  PASS  daemon probe
  PASS  cli full-test
PASSED: 2 stage(s)
```

11 checks from 8 steps, because step 6 contributes four (start, status, list,
kill). Two lines in that output are not failures:

- `stderr: X11 forwarding request failed on channel 0` on every `exec` — the
  operator's `~/.ssh/config` has `ForwardX11 yes`; exit code is still `0`.
- `._prime_finder` entries in the artifact list — AppleDouble files from a macOS
  checkout of the test repo, surfaced because `artifacts` is a diff.

## 3. What the live run proves that level 1 cannot

The unit tests stub `host.http` and a mock host that enforces the plugin's
declared `http_domains`. That is the right shape for logic, and it proves
nothing about the world. The live run is what exercises:

- API authentication against a real `pve02` with a real `PVEAPIToken`;
- `--proxmox-ostemplate` actually present on `local-lvm`;
- VMID allocation and the create task reaching `stopped`;
- a DHCP lease and the address read back from `interfaces`;
- `sshd` up and reachable on port 22 from the daemon host;
- the SSH transport (the REST API has no "run a command" endpoint);
- `destroy` actually deleting the container and releasing its address.

## 4. What no level covers

Read this before treating a green run as "the plugin is fine". None of the
following is exercised by any of the three levels:

- **concurrent provisioning** — two workspaces at once, where VMID allocation
  and IPAM can race;
- **TTL prune and the startup prune** (`cleanupOrphans` is unit-tested against a
  mock, never against a host with real leftovers);
- **failure injection** — an API 500 mid-create, a create task that fails, an
  `sshd` that never comes up. Each has a code path with its own message; none is
  reached live;
- **`recover`** — reattaching to a container created by a *previous* daemon run;
- **static and pooled addressing** — the documented run uses DHCP;
- **a non-root login user** and `--proxmox-guest-escalation-command`;
- **OCI-image templates** (the lifecycle works; the SSH transport needs an
  image with an init and `sshd`).

If you change any of those, the manual run is necessary but not sufficient — say
in the PR what you did instead.

## 5. Why it is not a `run_all.py` tier

Every tier in `run_all.py` reaches its daemons through an `ssh -L` tunnel
forwarded by `bbgamer`. The proxmox daemon is different: it runs on the
operator's workstation, because that is where the `PVE_API_TOKEN` and the SSH
key the plugin injects into containers live.

Promoting it to a tier therefore means putting a Proxmox API token on whatever
host runs the tier, and giving that host the ability to create and delete
containers on `pve02`. That is a decision about blast radius, not a technical
impossibility. Until it is made, this guide is the procedure, and step 3 is a
single command that can be pasted into any runner that already has the token.

## 6. Cleaning up after a failed run

A run that dies before `destroy` leaves the container behind as `wsd-<id>`. Sweep
it:

```sh
mcwsd cleanup --plugin plugins/proxmox-lxc.js \
  --proxmox-api-url https://pve02.crumpton.org:8006 \
  --proxmox-node pve02 --orphans
```

This deletes only containers whose hostname starts with `wsd-`; unrelated
containers are never touched.

## 7. Troubleshooting

| symptom | cause |
|---------|-------|
| `proxmox API token not found in environment variable PVE_API_TOKEN` | step 1 skipped, or `--proxmox-token-env` names a different variable |
| `reachable, but the admin token was rejected (401 …)` | the daemon was started without `MCWSD_TOKEN`, so it minted its own for that run; restart it with the value in `plugins.json` |
| `not reachable at http://localhost:8060` | no daemon, or one on a different `--port` than `wsd_base_url` |
| `--instance 'wsd.wsd' matched nothing` | the instance is named differently in `plugins.json`; `--list` shows what is there |
| `timed out waiting for container <vmid> to obtain an IPv4 address` | the bridge has no DHCP server for that subnet |
| `timed out waiting for SSH on <ip>` | template lacks `sshd`, the public key was not injected, or the address is not routable from the daemon host |
| `SSH to <ip> is reachable but the guest login/escalation is misconfigured` | a non-root login user without `sudo`/`doas` for the wrapped command |
| exit `2` | the config could not be resolved (missing file, bad value, ambiguity) |
| exit `3` | the daemon is unreachable or rejected the token |

Two more that are not errors in the plugin:

- **stale build** — if `plugins/proxmox-lxc.js` predates your change, level 3
  tests the old code. `node scripts/build.js --check` (level 2) says so; the same
  trap applies to the daemon binary itself (`mcwsd version` vs `HEAD`).
- **`plugins/proxmox-lxc.js` loads, then every API call fails with a TLS error**
  — `--proxmox-insecure-tls` is `true` by default for the self-signed PVE cert;
  setting it to `false` against a self-signed host produces exactly this.

Host-side setup (token privileges, template download, key generation, network
model) is [`PROXMOX-SETUP.md`](../PROXMOX-SETUP.md); this guide assumes it is
done.
