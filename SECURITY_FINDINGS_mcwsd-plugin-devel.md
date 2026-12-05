# Adversarial security review — `plugin-devel` (mcwsd runtime plugins)

Date: 2026-12-05
Scope: `plugin-devel/` only (the Go tree was reviewed separately). Read: the published
contract `plugin-devel/types/mcwsd-runtime.d.ts` (168 lines), the nine implementations
`plugin-devel/plugins/*/plugin.ts` (~3.9k lines), `plugins/mock-host.ts`, the nine
`plugin.test.ts`, `scripts/build.js`, `package.json`, `tsconfig.json`, `vitest.config.ts`,
and `dist/*.js` (verified byte-identical to the deployed `plugins/*.js` for all nine — no
stale-artifact finding).

Because every finding here is a disagreement between the published contract and behaviour,
the implementation of record `internal/script/{host,script,transport,provisioner,run,fetch,
template,options}.go` and the call sites in `internal/backend` + `internal/api` were read as
ground truth. Nothing was built or run.

Trust model applied (per the brief): the agent is the attacker; it is root *inside* its own
runtime and that is the product. What matters is what crosses outward — host argv, host
paths, the daemon's credentials, and the forge/API. `workspace_id`, `image`,
`interface`, `ip4_address`, `env_overrides`, `repo_url`, `ref` and the `{id}` path segment
are all LLM-produced and therefore untrusted. `wsID` itself is core-generated
(`generateWorkspaceID`), so paths built from it are safe; `spec.instance_id` is core-generated
and opaque.

---

## Fix status (updated 2026-12-05)

The three High findings, all five Mediums and all five Lows are fixed and shipped in
`plugin-devel/dist/*.js` and the deployed `plugins/*.js` (rebuilt with `npm run deploy`).
`tsc --noEmit` is clean and the suite is 150/150 (was 113 before any fix). Each new test was
run against the pre-fix sources first and failed with the expected message before the fix went
in.

| # | Status | Change |
|---|---|---|
| H1 | Fixed | proxmox: the auth header moved out of `curl` argv into a `curl -K -` config on stdin; the `host.onFail` DELETE (the undo-log leak) replaced with an inline rollback; the pool allocation moved inside the rollback region so a failed *create* also returns the IP |
| H2 | Fixed | zones: `host.ipam.release` on destroy and on failed provision; `host.ipam.reserve` on recover (address read from `zonecfg info net`, or the zone's `ipadm` for exclusive-IP) |
| H3 | Fixed | freebsd-jail: shared mode accepts a CIDR `ip4.addr`; the pooled address is released on any failure after allocation |
| M1 | Fixed | `validateImage` (alphanumeric first character) in docker/podman/apple-container; `validateContainerRef`/`validatePodName`/`validateHostname` on every destroy/recover id in those four plus kubernetes and proxmox-lxc |
| M2 | **Partially fixed** | vmd: the ARP substring match replaced with an exact parenthesised-field comparison. proxmox: the guest must answer `hostname` with `wsd-<workspace-id>` before the handle is returned, so a hijacked address is caught before any secret is sent. Host-key pinning itself is *not* fixed — see below |
| M3 | Fixed | proxmox: `proxmox-insecure-tls` defaults to `false` and `insecureTLS()` tests `=== true`, so an absent option means verified TLS; a WARN is logged at startup when it is on |
| M4 | Fixed (exploit path) | proxmox: `assertContainerIdentity` compares the container's configured hostname against the expected one before every destroy/stop/recover and refuses on a mismatch, so a VMID collision or stale mapping is a clean error instead of acting on a stranger's container. The VMID is still hash-derived — see below |
| M5 | Fixed | all six contract/implementation disagreements documented in `types/mcwsd-runtime.d.ts` |
| L1 | Fixed | vmd: `cleanupOrphans` calls `validateVMName` on each `ls` field and skips what it rejects, so this path is no longer weaker than `destroy` |
| L2 | Fixed | freebsd-jail: the discarded `host.run(["mount"])` in `unmountJailRoot` deleted, and `mount` removed from `binaries` |
| L3 | Fixed | kubernetes `workspaceKey` widened 32 → 64 bits; the FNV-1a multiply in all three plugins replaced with `Math.imul` (the old `h * 0x01000193 >>> 0` was not FNV-1a at all) and avalanched with `fmix32` before truncation |
| L4 | Fixed | netbsd-account: `remapPath` cleans `.`/`..` lexically and leaves an escaping remainder untranslated instead of splicing it onto the home directory |
| L5 | Fixed | `mock-host` now enforces `binaries`, allocates a distinct address per workspace id, returns a real path from `fetch`, and reads `env` from a map; 17 new tests close the named gaps |

Three items are deliberately left undone, each because the fix belongs in core, not a plugin:

1. **`internal/script.redactCommand` still only shell-quotes.** The plugin-side change removes
   the proxmox leak, but any *future* plugin that puts a credential in argv would leak it
   through the undo/error paths.
2. **M2 host-key pinning.** A per-workspace `known_hosts` needs somewhere to persist across
   calls, and `host.fs` is scoped to a single call's scratch root, so a plugin cannot do it.
   The compensating control shipped here is guest *identity* (hostname), which catches
   address substitution but not an on-path attacker who can both spoof the address and answer
   `hostname` correctly. `openbsd-vmd` guests do not set a hostname, so there only the exact
   ARP comparison applies.
3. **M4 VMID derivation.** Deriving the VMID from `spec.instance_id` (as the contract wants
   for host-visible identifiers) would change the VMID of every already-provisioned container
   and make them unreachable to destroy/recover. That needs a state migration, so this round
   closes the harm (acting on the wrong container) and leaves the naming convention alone.

### One-time identifier change (read before deploying L3)

Fixing the FNV-1a multiply changes the value of every digest derived from it, and those digests
are host-visible names. After this upgrade:

- **kubernetes** — a pod created before the upgrade carries the old 8-hex
  `wsd.io/workspace-key` label, so the deny-all `NetworkPolicy` applied after the upgrade
  selects on the new 16-hex key and will not match it. A workspace that spans the upgrade
  keeps its old network access until it is recreated. Workspaces created after the upgrade are
  unaffected.
- **zones** — `dladm delete-vnic` is computed from the new digest, so a zone created before the
  upgrade leaves its VNIC behind. `deleteVNIC` tolerates the resulting "not found" error, so
  destroy still succeeds; the stale link needs a one-off `dladm delete-vnic` (or `dladm
  show-vnic` to list them).
- **freebsd-jail** — *not* affected: the jib interface name is recorded in the jail's
  `exec.poststop` hook at provision time, so the recorded name is the one used to tear the
  interface down.

There is no way to widen or correct these digests without changing their output, so the choice
is between a one-time cleanup and leaving the defect in place. Both are documented here rather
than silently absorbed.

## Summary

| # | Severity | Where | One line |
|---|---|---|---|
| H1 | High | `proxmox-lxc/plugin.ts:apiArgs` | Proxmox API token placed in `curl` **argv** → visible in the process table and written to the daemon log by the undo path |
| H2 | High | `zones/plugin.ts:destroyZone` / `:recover` | Pooled IP is never released on destroy and never reserved on recover → pool exhaustion and two live zones on one address |
| H3 | High | `freebsd-jail/plugin.ts:provision` | Default (shared) network mode + IP pool always throws after consuming an address → guaranteed provision failure + permanent pool leak |
| M1 | Medium | `docker`,`podman`,`apple-container`,`kubernetes`,`proxmox-lxc` | Agent-influenced values reach privileged CLI argv with no leading-`-`/`--` hardening; the *destroy* paths do not validate ids (4 of 9 plugins do) |
| M2 | Medium | `openbsd-vmd`,`proxmox-lxc` (`sshArgv`) | Guest host-key verification disabled, plus a substring ARP match → commands and one-shot secrets can be delivered to the wrong VM/container |
| M3 | Medium | `proxmox-lxc/plugin.ts:insecureTLS` | TLS verification off **by default** while sending a node-admin API token |
| M4 | Medium | `proxmox-lxc/plugin.ts:workspaceVMID` | VMID for destructive ops is a 32-bit hash of the *public* workspace id; collision ⇒ destroy/exec the wrong container; the justification comment's reasoning is wrong |
| M5 | Medium | `types/mcwsd-runtime.d.ts` | Six contract/implementation disagreements (throw behaviour, `keep` semantics, the two destroy ids, log levels, `env` scope) |
| L1–L5 | Low | see below | unvalidated `ls` output in vmd orphan cleanup; stray `mount` per destroy; non-crypto identifiers (and a multiply that was not FNV-1a); `remapPath` doesn't normalise `..`; the test double hid every defect above |

Definitely wrong: **H1, H2, H3, M1, M3, M4, M5, L1, L2, L4, L5** — and **M2** for the ARP
substring match, plus **L3**, where the FNV multiply turned out not to be FNV-1a at all.
Still wrong by design after this round: **M2**'s missing host-key verification (needs core
support) and **M4**'s hash-derived VMID (needs a state migration); both are now backstopped
by an explicit identity check. Nothing in this report is left open.

---

# HIGH

## H1 — `proxmox-lxc/plugin.ts:apiArgs` — the Proxmox API token is passed in `curl` argv

**Definitely wrong.**

```ts
args.push("-H", "Authorization: PVEAPIToken=" + apiToken());   // apiArgs, line 273
```

`host.run` → `runHostCommand` → `exec.CommandContext(ctx, argv[0], argv[1:]...)`
(`internal/script/run.go:31`). The header therefore lives in the child's `cmdline`, which on
Linux is world-readable in `/proc/<pid>/cmdline` and by `ps -ww` for any local user on the
daemon host, for the whole duration of every API call. The plugin's own comment claims the
opposite posture ("it is never embedded in the plugin source"), and the contract states the
general rule for credentials: *"Credentials are referenced by environment-variable name,
never embedded"* (`mcwsd-runtime.d.ts:60-61`).

Second, more durable exposure: `provision` registers the token-bearing argv as an undo step —

```ts
host.onFail(apiArgs("DELETE", "/nodes/" + nodeName() + "/lxc/" + vmid, [...]));  // line 920
```

and on a failed provision `callState.unwind` logs every undo step with `redactCommand(argv)`
(`internal/script/provisioner.go:270`). `redactCommand` is only a shell-quoter
(`host.go:227-233`); it performs no redaction. So:

**Trigger** — provision a workspace on the proxmox backend where anything after the create
task fails (bad `ostype`, storage full, SSH never comes up, request cancelled). The unwind
replays `curl … -H 'Authorization: PVEAPIToken=…' …`; if that replay also fails, the daemon
logs at WARN:

```
undo_step_failed  argv="curl -sS -k --connect-timeout 10 --max-time 30 -X DELETE -H 'Authorization: PVEAPIToken=PVEAPIToken=root@pam!wsd=3f2c…' https://pve:8006/api2/json/nodes/…"
```

The token is a *node administrator* credential: `root@pam`-scoped PVEAPIToken can create,
destroy and `pct exec` any container on the node.

A narrower third vector: `runHostCommand`'s non-`ExitError` failure path returns
`fmt.Errorf("run %s: %w", redactCommand(argv), err)` (`run.go:49`). If `curl` exists but
cannot be executed (or `host.run` rejects it), that error propagates through `provision` and
out of `handlePrepare` as `http.Error(w, err.Error(), 500)` — the token lands in the HTTP
response body.

**Minimal fix** — keep the header off argv. Write a curl config file into the per-call
scratch root via `host.fs` (0600) and invoke `curl --config <path>`; or pass the token on
stdin with `curl --header @-` is not supported, so `--config` is the practical answer. In
core, make `redactCommand` actually redact (`Authorization:`, `PVEAPIToken=`, `Bearer `) so
the undo log and the error paths stop being a leak channel for *any* plugin. Add a test that
`unwind` on a proxmox failure logs no token.

---

## H2 — `zones/plugin.ts:destroyZone` and `:recover` — the pooled IP is never released or re-reserved

**Definitely wrong.**

`provision` takes an address from the shared pool:

```ts
if (address === "" && hasIPPool()) {
  address = host.ipam.allocate(str(spec.workspace_id));   // line 751
```

but `destroyZone` (lines 611-642) halts, unmounts, uninstalls, deletes the config, destroys
the datasets and deletes the VNIC — and never calls `host.ipam.release`. Compare the two
plugins that get this right: `freebsd-jail`'s `destroyJail` ends with
`host.ipam.release(jailName.replace(/^wsd-/, ""))` (line 658) and `proxmox-lxc`'s `destroyVM`
with `host.ipam.release(workspaceID)` (line 655).

`recover` (lines 897-920) likewise never calls `host.ipam.reserve`, unlike `freebsd-jail`
(line 852) and `proxmox-lxc` (line 975).

**Trigger (exhaustion)** — `--ip-base-network 192.168.1.200/24 --ip-pool-size 4`; provision
and destroy four workspaces. `IPAM.Allocate` keeps scanning for the lowest free offset, but
nothing was ever freed, so the fifth provision fails with `IP pool exhausted: 4/4 addresses
allocated` (`internal/ipam/ipam.go:Allocate`). The daemon must be restarted to recover the
pool. Repeatable by an agent that can create and delete workspaces.

**Trigger (address collision)** — with the same pool, provision two workspaces, restart the
daemon, let both be recovered (no `reserve`), then provision a third. `Allocate` hands out
`base+0` again because the in-memory map is empty, so two live zones end up with the same
`ip4.addr` — traffic for one workspace's repo/forge credentials reaches the other's zone.

**Minimal fix** — mirror the other two plugins: `host.ipam.release(idFromZoneName(zoneName))`
at the end of `destroyZone`, and `host.ipam.reserve(idFromZoneName(nativeID), extractZoneIP(...))`
in `recover` (the zone's address is already in the zonecfg output, as `freebsd-jail` reads it).
Release on the failed-provision path too — see H3's fix note.

---

## H3 — `freebsd-jail/plugin.ts:provision` — shared mode (the default) plus an IP pool always fails, and leaks the address

**Definitely wrong.**

`IPAM.Allocate` returns a **CIDR** string — `render` is `fmt.Sprintf("%s/%d", ip, prefixLen)`
(`internal/ipam/ipam.go:131`). `freebsd-jail` accepts it into `ip4` and then, for the default
`shared` mode, validates it with the plain-IPv4 regex:

```ts
if (ip4 === "" && hasIPPool()) { ip4 = host.ipam.allocate(workspaceID); ... }   // 758-760
...
} else {                                   // mode !== vnet, ip4 !== ""
  validateInterfaceName(iface);
  validateIP4Address(ip4);                 // 790 — ipv4RE has no "/prefix"
}
```

`validateIP4Address` → `isIPv4` → `ipv4RE = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/`
→ `"192.168.1.200/24"` does not match → `throw new Error("invalid freebsd jail IPv4 address …")`.

**Trigger** — `--ip-base-network 192.168.1.200/24 --ip-pool-size 50` with the default
`--freebsd-network-mode shared` and no `freebsd-ip4-address` / per-request `ip4_address`.
*Every* provision throws, and because `provision` throws after `host.ipam.allocate` and
before any `host.onFail` that could free it, each attempt burns one address permanently
(`unwind` only replays argv; IPAM is not on the undo stack). Fifty attempts exhaust the pool
and the failure message changes to `IP pool exhausted`.

The emission side is fine — `buildJailConfig` writes `ip4.addr += "192.168.1.200/24"`, which
is valid FreeBSD syntax — so the validator, not the config, is wrong. The VNET path is
correct (`validateVNETIP4Address` requires the `/prefix`), which is why the test suite misses
this: the only pool test is `"auto-assigns an IP from the pool for VNET"`
(`freebsd-jail/plugin.test.ts:174`).

**Minimal fix** — for shared mode validate `stripCIDR(ip4)` (or accept CIDR in
`validateIP4Address`); and release the allocation on every failure path after `allocate`
(wrap the remainder of `provision` in try/catch with `host.ipam.release(workspaceID)` in the
catch, or register the release as an undo step — note `host.onFail` cannot express it, so a
`try/catch` is needed). Add a shared-mode pool test.

---

# MEDIUM

## M1 — agent-influenced values in privileged CLI argv; no leading-`-` rejection, no `--`

**Fixed.** `validateImage` in `docker`, `podman` and `apple-container` requires an
alphanumeric first character (`^[A-Za-z0-9][A-Za-z0-9._\/:@+-]*$`, 512-char cap) and runs
before the first `host.run`, so `--volume=/:/host` never reaches argv. Destroy/recover ids are
now validated in all five plugins that take them: `validateContainerRef` (docker, podman,
apple-container), `validatePodName` (kubernetes), `validateHostname` (proxmox-lxc, which
previously validated only on `destroyWorkspaceByID`). Each validator rejects a leading `-`,
so the option-injection class is closed rather than merely unreachable. Kubernetes' `spec.image`
is untouched: it travels inside the manifest on stdin, not in argv.

Original finding follows.

**Likely wrong if X.** Today the positional order happens to save you; the pattern does not.

Enumerating every host `exec.Command` reachable from a plugin, and the attacker-influenced
argument in each:

| Plugin | argv builder | agent-influenced element | what stops it being an option |
|---|---|---|---|
| docker | `provision`: `docker create --name … --workdir … <image> sleep infinity` | `spec.image` | **nothing** |
| podman | same shape | `spec.image` | **nothing** |
| apple-container | `container create … <image> sleep infinity` | `spec.image` | **nothing** |
| kubernetes | `apply -f -` (manifest on stdin) | `spec.image` inside JSON | n/a — safe |
| kubernetes | `delete pod <native_id> --grace-period=5` | `id` (state-fed) | **nothing** |
| docker/podman/apple | `rm -f <native_id>` / `delete --force <id>` | `id` (state-fed) | **nothing** |
| proxmox-lxc | `DELETE /lxc/<vmid>` | `vmid` (derived) | 32-bit hash |
| freebsd-jail | `jexec -d <workDir> <jail> env …` | `workDir` (core-fixed `/workspace/repo`) | value position |
| zones | `zlogin <zone> …`, `zonecfg -z <zone> …` | `zone` | `validateZoneName` ✔ |
| netbsd-account | `sudo -u <acct> sh -c <payload>` | `acct` | `validateAccountName` ✔ |
| openbsd-vmd | `vmctl stop -f <name>`, `ssh … <payload>` | `name` | `validateVMName` ✔ |

**Trigger A (image).** `spec.Image` is fully agent-controlled through two routes, both of
which bypass any admin intent:
- `POST /workspaces {"env_overrides": {"base_image": "--volume=/:/host"}}` →
  `detect.ApplyOverrides` sets `profile.BaseImage` verbatim
  (`internal/detect/detector.go:393-394`, no validation), and
- a `.devcontainer/devcontainer.json` committed in the workspace repo with
  `"image": "--volume=/:/host"` → `detectDevcontainer` sets `BaseImage: config.Image`
  (`detector.go:101`). The repo is agent-controlled.

Result: `docker pull --volume=/:/host` → the value is parsed as an option, so the pull fails
with a confusing error; `docker create --name … --workdir … --volume=/:/host sleep infinity`
→ the option is consumed and the positional shift makes docker try to create from image
`sleep`. **This is not a host escape today** — `docker create` needs one token to be both an
option and a valid image reference, which it cannot be, and the plugin always appends its own
`<image> sleep infinity` positionals. It is a DoS on the caller's own provision plus a
misleading error. It becomes an escape the moment a second agent-controlled field is appended
after the image, or the image is used without a following positional.

**Trigger B (destroy id).** `DELETE /workspaces/{id}` on a workspace that is neither in
memory nor in the state file calls `DestroyWorkspaceByID(ctx, ws.ID)` with the raw path
segment (`internal/backend/backend.go:971`), and `DestroyLeftover` calls
`DestroyByID(ctx, entry.ContainerID)`. The four plugins that implement
`destroyWorkspaceByID` validate the id first (`freebsd-jail`, `zones`, `openbsd-vmd`,
`proxmox-lxc`, plus `netbsd-account`'s `destroyByID`); the four that do not —
`docker`, `podman`, `apple-container`, `kubernetes` — pass it straight through. `podman rm -f
-a` deletes **every** container on the host; `kubectl delete pod --all` deletes **every** pod
in the namespace. That is currently unreachable only because those plugins do not implement
`destroyWorkspaceByID` and `destroyByID` is state-fed. The asymmetry is the defect.

**Minimal fix** — (1) reject `image` at the point of use in `docker`/`podman`/`apple-container`
(`if (image.startsWith("-")) throw`), or have core validate it once in `runProvision` before
`Provision`; (2) use `--` where the CLI supports it (`kubectl delete pod -- <id>`,
`podman rm -f -- <id>`) and add a `validateNativeID` (the `safeNameRE` the other plugins
already use) to `docker`/`podman`/`apple-container`/`kubernetes`/`proxmox-lxc` destroy and
recover paths.

## M2 — `openbsd-vmd` / `proxmox-lxc` `sshArgv` — the guest is never authenticated, and the address can be wrong

**Partially fixed.** Two of the three defects are closed:

- The ARP stage in `openbsd-vmd` now compares the parenthesised address field exactly
  (`arpHasAddress`) instead of doing `stdout.indexOf(ip)`, so `100.64.1.30` no longer satisfies
  a wait for `100.64.1.3`. Covered by a test that fails on the old substring test.
- `proxmox-lxc` now asks the guest for its hostname after the readiness probe succeeds and
  compares it to `wsd-<workspace-id>` (`verifyGuestIdentity`), refusing to return the handle on
  a mismatch. Since the handle is what core uses to deliver secret environment variables, a
  hijacked address is rejected *before* any secret crosses. A test drives the wrong-IP case.

Not fixed: `StrictHostKeyChecking=no` / `UserKnownHostsFile=/dev/null` are still in both
`sshArgv` builders. Pinning a host key needs a per-workspace store that survives across calls,
and `host.fs` is scoped to one call's scratch root, so no plugin can build one. An on-path
attacker who can spoof the address *and* answer `hostname` correctly still gets the command —
which is why this is a Medium and not a High, and why the real fix is core-side.
`openbsd-vmd` guests do not set a hostname, so the identity check has nothing to compare there;
only the exact ARP match applies.

Original finding follows.

```ts
const args = ["ssh",
  "-o", "StrictHostKeyChecking=no",
  "-o", "UserKnownHostsFile=/dev/null",     // sshArgv, both plugins
  ...
```

Every exec into a workspace is an `ssh` to an address with host-key verification disabled and
`known_hosts` thrown away, so the transport cannot distinguish the intended guest from
anything else that answers at that address. Two things make the address itself untrustworthy:

- `openbsd-vmd` `waitForSSH` stage 1 matches the ARP table by **substring**:
  `str(res.stdout).indexOf(ip) !== -1` (line 304). For `ip = "100.64.1.3"` this also matches
  the entry for `100.64.1.30`. The guest address is `100.64.<vmID>.3`, and `vmID` is a small
  integer, so `.3` and `.30` coexisting is routine.
- `proxmox-lxc` `getContainerIP` takes the first non-loopback IPv4 from the container's
  `/interfaces` response, or a DHCP address discovered by polling — neither is bound to the
  container identity at connection time.

**Trigger.** An agent is root inside its own VM/container (that is the product). It adds the
victim's address to its interface (`ifconfig vio0 alias 100.64.3.3/32` inside a vmd guest;
`ip addr add` inside an LXC) and runs an sshd that accepts the daemon's key. The next exec for
the victim workspace is delivered to the attacker's VM, including any **secret environment
variables** the broker injected for that one synchronous call — which is precisely the
crossing the trust model says must not happen. The daemon also never notices, because it
never checks who it is talking to.

**Minimal fix** — write a per-workspace `known_hosts` (from the guest's host key, captured at
provision into the scratch root/state) and drop both `-o` flags; at minimum replace the ARP
substring match with an exact field comparison and verify the guest's hostname
(`ssh … 'hostname'` compared to `wsd-<wsid>`) before running anything, and refuse to send
secrets until it matches.

## M3 — `proxmox-lxc/plugin.ts:insecureTLS` — TLS verification defaults to *off*

**Fixed (fail-closed default).**

```ts
function insecureTLS(): boolean {
  return host.options["proxmox-insecure-tls"] === true;   // was !== false
}
```

The declared default is now `"false"`, and the `=== true` test means an *absent* option also
means verified TLS — a value the loader did not populate can no longer silently disable
certificate validation. `init()` logs a WARN naming the URL when the flag is on. The test
asserts the declared default, that unset and `false` both leave `-k` off argv, and that only an
explicit `true` adds it.

Original finding follows.

**Definitely wrong (fail-open default).**

```ts
function insecureTLS(): boolean {
  return host.options["proxmox-insecure-tls"] !== false;   // line 74-76
}
```

The declared default is `"true"` (option table, line 688), so unless the operator passes
`--proxmox-insecure-tls=false`, every API call is `curl -k` — certificate validation off —
while carrying the node-administrator `PVEAPIToken` (H1). An on-path attacker between the
daemon and Proxmox (same bridge, same VLAN, a compromised switch) gets a token that can create
containers and `pct exec` on the node.

**Minimal fix** — default `false`; require `--proxmox-insecure-tls` to be passed explicitly,
and log a WARN at startup when it is on (the way the Go side treats a non-loopback bind).

## M4 — `proxmox-lxc/plugin.ts:workspaceVMID` — a 32-bit hash of the public id keys destructive operations

**Fixed (the harm, not the naming).** The reasoning was wrong and is corrected in the comment,
which now states the real collision bound (≈ N²/2³³; ~1.2% at 10,000 workspaces) and says the
hash is a *hint*, not proof of identity.

The harm — a collision making destroy/stop/recover address another workspace's container — is
closed by `assertContainerIdentity(vmid, "wsd-<workspace-id>")`: it reads the container's
configured hostname from `GET /nodes/{node}/lxc/{vmid}/config` and throws on a mismatch before
any destructive call. It is called at the top of `destroyVM` and in `recover`. A container that
is already gone yields an empty hostname and is treated as a no-op, so destroy stays
idempotent. A test makes the API report a foreign hostname and asserts that neither the stop
nor the DELETE is issued.

Still not done: deriving the VMID from `spec.instance_id`, as the contract wants for
host-visible identifiers. That changes the VMID of every container already provisioned by this
plugin, which would make them unreachable to `destroy`/`recover`; it needs a state migration.
With identity verified on every destructive path, the collision now degrades to a clean error
instead of the wrong container being touched.

Original finding follows.

**Definitely wrong (reasoning); exploitability is birthday-bound.**

```ts
// "Collisions are astronomically unlikely over the ~10^9-ID range"
function workspaceVMID(workspaceID: string): number {
  let h = 0x811c9dc5; ... h = (h * 0x01000193) >>> 0;
  return 100 + (h % 999999900);            // line 340-347
}
```

The `% 999999900` does not add entropy: `h` is a 32-bit FNV-1a value, so there are only 2^32
distinct inputs to the modulus and the collision probability for N workspaces is ≈ N²/2^33,
not "astronomically unlikely". At 1,000 workspaces that is ~1.2×10⁻⁴; at 10,000 it is ~1.2%.
The comment's justification is therefore wrong even though the numbers are small.

The VMID is the key for `DELETE /nodes/{node}/lxc/{vmid}?force=1&purge=1` (`destroyVM`),
`POST …/status/stop`, and `containerStatus` — so a collision means destroying, stopping or
exec-ing into another workspace's container. Because the VMID is derived from
`workspace_id`, this also violates the documented invariant that host-visible identifiers
come from `instance_id` (`mcwsd-runtime.d.ts:92-96`) — the same defect class as
`wsd-<workspace_id>` container/jail/zone/hostname naming in `docker`, `podman`,
`apple-container`, `freebsd-jail`, `zones`, `openbsd-vmd` and `proxmox-lxc`.

**Minimal fix** — allocate the VMID from a persisted counter (or derive it from
`spec.instance_id`, which is already opaque and random) instead of hashing the public id, and
verify `entry.name === hostname` from the `GET /nodes/{node}/lxc` listing before any
destructive call.

## M5 — `types/mcwsd-runtime.d.ts` — six places where the published contract and `internal/script` disagree

**Fixed (documentation).** All six are now stated in `types/mcwsd-runtime.d.ts`: `allocate` and
`reserve` are documented as throwing (pool exhaustion is an exception, not `""`); `fs.write` /
`fs.read` as throwing and as always scratch-root-relative with a leading `/` stripped, which is
containment rather than an error; `cleanupOrphans`'s `keep` as holding **native** ids;
`destroyByID` as taking a native id while `destroyWorkspaceByID` takes an **agent-supplied**
workspace id and must validate it (the M1 distinction, now on the contract instead of only in
this report); `host.log`'s actual mapping (`<=1` Warn, `2` Info, `>=3` Error, no debug — 4 logs
at Error) replacing the misleading "4=debug" comment; and `host.env` as reading the daemon's
environment with no per-plugin allow-list, including through `fetch`'s `password_env` /
`header_env`.

Original finding follows.

The brief makes a d.ts/implementation disagreement a finding in its own right. All six are
definitely wrong as *documentation*; none is independently exploitable.

1. **`HostIPAM.allocate` / `reserve` throw.** Declared `allocate(workspaceID: string): string`
   and `reserve(...): void`; implemented `func(string) (string, error)` and
   `func(string, string) error` (`host.go:48-50`). goja surfaces a non-nil trailing `error`
   as a thrown JS exception, so pool exhaustion is a *throw*, not a return. No plugin wraps
   either call. Fix: document the throw (or return `""` and have plugins check).
2. **`HostFS.write` / `read` throw.** Declared `void` / `string`; implemented with errors
   (`host.go:148-177`). Same class. Also undocumented: an absolute path is silently
   reinterpreted as scratch-root-relative (`strings.TrimLeft(rel, "/")`), which is the safe
   direction but surprises a reader who expects `host.fs.read("/etc/passwd")` to be refused
   loudly rather than to read `<scratch>/etc/passwd`.
3. **`cleanupOrphans?(keep: string[]): number` — `keep` is undocumented.** The Go interface
   says it holds *native IDs* (`internal/runtime/runtime.go:176-179`); the d.ts says nothing.
   All five plugins that implement it compare `keep` against native ids. A plugin author who
   assumes workspace ids will delete every live resource. Fix: say "native IDs of live
   workspaces; anything else you own is an orphan".
4. **`destroyByID` vs `destroyWorkspaceByID` — the ids are different trust classes and the
   d.ts does not say so.** `destroyByID(id)` receives a *native id* (from the state file);
   `destroyWorkspaceByID?(id)` receives an **agent-supplied workspace id taken from the
   `DELETE /workspaces/{id}` path segment**. That distinction is exactly why four plugins
   validate and three do not (M1). Fix: document both, and state that
   `destroyWorkspaceByID` must validate its argument.
5. **`Host.log(level, msg)` — no level semantics.** `host.go:99-107` maps `level <= 1` to
   Warn, `level >= 3` to Error, everything else to Info, while its own comment says
   "1=warn, 2=info, 3=error, 4=debug". A plugin author following that comment and calling
   `host.log(4, …)` gets **Error**-level output. Fix: document the mapping, and either drop
   "debug" from the comment or fix the switch.
6. **`Host.env(name)` — not documented as the daemon's environment.** It is `os.Getenv` with
   no per-plugin allow-list (`host.go:72`), so `host.env("MCWSD_TOKEN")` reads the control-plane
   token, and `host.fetch`'s `password_env`/`header_env` will happily send *any* daemon
   environment variable to the configured URL (`template.go:61-64`). No shipped plugin does
   this (all `*_env` names are operator flags), but the contract should say "the daemon's
   environment; there is no allow-list" so a plugin author does not assume plugin scope.

---

# LOW

## L1 — `openbsd-vmd/plugin.ts:cleanupOrphans` — `ls` output used unvalidated as an `rm -rf` path and a `vmctl` argument

`destroyVM` calls `validateVMName`; `cleanupOrphans` re-implements the stop/remove inline and
does not:

```ts
host.run(escalate(["vmctl", "stop", "-f", name]));                     // line 577
if (host.run(escalate(["rm", "-rf", root + "/" + name])).exit_code === 0) {
```

`name` comes from `ls -1 <vmRoot>` and is only checked for the `wsd-` prefix. A directory
whose name begins with `-` cannot occur here (the prefix check), and `..` cannot appear in a
single `ls` field, so this is not currently exploitable — but it is the one place in the nine
plugins where command output is used as a privileged path without the validation its sibling
path applies. Fix: call `validateVMName(name)` and skip on failure.

**Fixed.** `cleanupOrphans` now wraps each `ls` field in the same `validateVMName` that
`destroy` uses and skips what it rejects, logging at verbosity 1. The prefix check stays as a
cheap first filter. Test: `openbsd-vmd plugin > refuses to rm -rf an ls field that is not a
valid VM name (L1)` feeds `wsd-..`, `wsd-a b`, `wsd-x;rm` and `wsd-$HOME` through the listing
with the double answering "yes, it has a disk" to everything, so only the name validation can
stop the removal; it asserts no `rm -rf` and no `vmctl stop` is emitted. Fails against the
pre-fix source.

## L2 — `freebsd-jail/plugin.ts:unmountJailRoot` — a stray `mount` per destroy, result discarded

```ts
host.run(["mount"]);                       // line 415 — output never read
```

`mount` is in the plugin's `binaries` allow-list solely for this. It is a no-op cost on every
destroy and an unexplained privileged call. Fix: delete the line (and `mount` from `binaries`
unless something else needs it).

**Fixed.** The line is gone and `mount` is out of `binaries`; nothing else referenced it (the
nullfs entries in `jail.conf` are config text, not `mount` invocations — `jail(8)` applies
them). `umount` is still listed and still called. Test: `freebsd-jail plugin > never runs bare
'mount' during destroy (L2)` asserts no `mount` argv during `destroyByID`, that `mount` is
absent from `binaries`, and that `umount` is still both declared and invoked.

## L3 — non-cryptographic identifiers where a collision changes isolation

- `kubernetes/plugin.ts:workspaceKey` — FNV-1a 32-bit is the value of the
  `wsd.io/workspace-key` label that the per-workspace `NetworkPolicy` selects on. A collision
  means one workspace's ingress/egress policy applies to another's pod (either granting
  network the agent should not have, or cutting it off). The comment concedes the substitution
  from the native backend's SHA-256.
- `freebsd-jail/plugin.ts:stableDigest40` — 64 bits of FNV used for the `jib`/VNET interface
  suffix; a collision makes `jib addm`/`jib destroy` operate on another jail's interface.
- `zones/plugin.ts:stableDigest16` — same for VNIC names.

Low because every input is a core-generated random id, so an agent cannot *choose* a
collision; it can only wait for one. Fix (cheap): widen to a 128-bit FNV/xxhash-style
construction over two seeds, or use `spec.instance_id` directly where the name allows.

**Fixed, and the finding understated the defect.** The multiply in all three plugins was
`h = (h * 0x01000193) >>> 0`, which is not FNV-1a: the product of a 32-bit `h` and the 24-bit
prime reaches 2^56, past float64's 53-bit mantissa, so the low bits were rounded away. For
`h = 0xffffffff` the exact product ends in `...677` and the float64 version in `...680`; over
200,000 sampled inputs **every** value differed from correct FNV-1a. So the nominal widths
below were not being delivered. The multiply is now `Math.imul` (verified to exist and be
correct under the vendored goja: it returns the signed int32, `>>> 0` normalises) and the state
is passed through the murmur3 `fmix32` finaliser before truncation, so a hex prefix is a fair
sample rather than a biased one.

Widths, measured rather than assumed (`N` = workspaces, theory `N²/2^(b+1)`):

| Identifier | Before | After | Why |
|---|---|---|---|
| kubernetes `workspaceKey` | 32 bits — **~1% collision at N=10,000** (measured 0.9–1.2% over random ids) | 64 bits — ~3e-12 | This was the one genuinely too small: the consequence is one workspace's NetworkPolicy applied to another's pod. 64 bits is below the 48-bit entropy of the workspace id it is derived from, so the id is now the floor and further widening buys nothing. Label values allow 63 chars, so 16 hex fits. |
| zones `stableDigest16` | 64 bits | 64 bits, correctly mixed | Already above the input entropy, so the width was never the binding constraint; only the multiply was wrong. |
| freebsd-jail `stableDigest40` | 40 bits | 40 bits, correctly mixed | **The width cannot be widened.** `jib(8)` prefixes `e0b_` and `IFNAMSIZ-1` caps a FreeBSD interface name at 15 characters, so the suffix gets at most 11 — one letter plus 10 hex. ~4.6e-5 at N=10,000. What the fix buys is that those 40 bits are now actually 40 bits. |

Tests: `kubernetes plugin > gives two workspaces distinct workspace-key labels (L3)` (distinct
for adjacent ids, stable for a repeat id, 16 hex) and the widened assertion in the existing
manifest test. Both fail against the pre-fix source.

Changing a digest changes the host-visible name, so see **One-time identifier change** above
before deploying.

## L4 — `netbsd-account/plugin.ts:remapPath` does not normalise `..`

```ts
if (p.indexOf(workspacePrefix + "/") === 0) return home + p.slice(workspacePrefix.length);
```

`/workspace/../../etc/passwd` becomes `<home>/../../etc/passwd` — i.e. `/etc/passwd` relative
to the account's home. Because the payload runs as the unprivileged workspace account, this
buys nothing beyond what the account could already reach, and core's `resolveWorkspacePath`
already rejects such a path before it reaches the transport. It is still a lexical rewrite
that leaves `..` intact; fix with a `Clean`-equivalent so the remap cannot widen a path.

**Fixed.** A `cleanRelative` helper resolves `.`/`..` lexically before the join, so
`/workspace/repo/sub/../foo.txt` → `<home>/repo/foo.txt` and `..` no longer survives into the
result. A remainder that climbs above the home directory is left **untranslated** rather than
clamped or rejected, and the reasoning is worth stating because both alternatives are worse:
clamping would silently redirect the operation to a different file inside the home, and
throwing would break the legitimate case where an agent passes such a string as an ordinary
argv element — `remapPath` is applied to every argument, not just to paths
(`netbsd-account/plugin.ts:376`). Leaving it alone is the conservative option: the remap never
produces a path wider than the one it was given, and an untranslated `/workspace/...` simply
does not exist from the account's point of view. Tests: `does not widen a path that escapes
the workspace root (L4)` and `normalises a '..' that stays inside the workspace root (L4)`.

## L5 — the test suite cannot catch any of the above

Judged as "would this catch the defect", not as evidence of correctness:

- **`plugins/mock-host.ts`** — `defaultRun` returns `{stdout:"", stderr:"", exit_code:0}` for
  **every** command, and the double **ignores the plugin's `binaries` list** entirely, so a
  test can never fail because a plugin ran a binary it did not declare. `ipam.allocate`
  returns the constant `"192.168.1.10/24"` for every workspace (so cross-workspace collision
  and the CIDR/plain mismatch of H3 are invisible), `fetch` returns `""` (an empty path a
  plugin would happily hand to `cp`), and `env` always returns `""` (so the proxmox token path
  is never exercised). This is the "a fake `host.run` that ignores the binary allow-list"
  pattern the brief names.
- **`zones/plugin.test.ts`** — `"destroys a zone: halt, uninstall, delete, and release the
  VNIC"` asserts halt/uninstall/delete/VNIC and stops there, so it *encodes* H2: the test
  passes with the IPAM release missing.
- **`docker/plugin.test.ts`** — has no `provision` test at all, so the image-injection path
  (M1) is untested; `podman` and `apple-container` likewise.
- No test anywhere for: an `image` beginning with `-`; `base_image` arriving via
  `env_overrides` or `devcontainer.json`; `destroyByID`/`destroyWorkspaceByID` with a hostile
  id; `cleanupOrphans` with a `keep` set that is empty or workspace-id-shaped; a plugin whose
  `provision` throws *after* an `ipam.allocate`; a pool that is exhausted; `recover` after a
  restart with a pool configured.

**Fixed.** `mock-host.ts` was rewritten:

- `binaries` is a new option and is **enforced** — `host.run` throws
  `mock-host: plugin ran undeclared binary "<x>"` for any `argv[0]` not in the list (including
  an empty argv), and the message names the full argv and the declared list. Enforcement is
  opt-in so the tests that are not about the allow-list keep working, but `mock-host.test.ts`
  proves the double can fail and `kubernetes plugin > declares every binary its own paths
  invoke` runs a real provision/`setNetwork`/`destroy` cycle with `binaries: plugin.binaries`.
- `ipam.allocate` hands out a **distinct** address per workspace id and the same address for a
  repeat call with the same id, so a cross-workspace collision is visible instead of masked by
  one constant; `allocate` can also be supplied per test, including one that collides
  deliberately.
- `fetch` returns a plausible host path (`/var/wsd/cache/base-template.tar.xz`) instead of `""`.
- `env` reads from a supplied map, so credential paths can actually be exercised.

New tests, by gap:

| Gap named above | Test |
|---|---|
| a plugin that runs an undeclared binary | `mock-host.test.ts` (4 cases) + `kubernetes … declares every binary its own paths invoke` |
| cross-workspace address collision | `mock-host.test.ts > allocates a distinct address per workspace id` |
| a pool that is exhausted | `zones … surfaces an exhausted pool instead of silently reusing an address` |
| a `provision` that throws after `ipam.allocate` | already covered by `zones … returns the pooled address when a zone provision fails` and `freebsd-jail … releases on failed provision` |
| `recover` with a pool configured | already covered by `zones … re-reserves the pooled address when a zone is recovered` |
| a full provision/destroy cycle `poolSize+1` times | `zones … completes a full provision/destroy cycle poolSize+1 times` — the end-to-end shape of H2 |
| `cleanupOrphans` with an empty `keep` set | `netbsd-account … with an empty keep set removes every workspace account and nothing else` (also feeds `ac-XYZ`, `ws-short` and a 13-hex `ac-` name, which must not match `accountNameRegex`) |
| an `image` beginning with `-` | covered by the M1 tests added with that fix |
| `destroyByID` with a hostile id | covered by the M1 tests added with that fix |

Suite: **150/150** (was 133 after the High/Medium round, 113 before any fix).

---

# What is sound — do not "fix" these into regressions

- **Name validation before host paths.** `freebsd-jail`, `zones`, `openbsd-vmd` and
  `netbsd-account` all validate the resource name (`wsd-` prefix + `safeNameRE`, no `/`, `\`,
  `..`) *before* building a host path or an argv, and re-validate in `destroy`/`recover`. This
  is what keeps `rm -rf <jailRoot>` and `vmctl stop -f <name>` confined. Extend it, don't
  weaken it.
- **`netbsd-account`'s `accountNameRE` + `validateAccountName`** is the strongest of the nine:
  it refuses to `userdel` anything not matching `^(ac-[0-9a-f]{12}|ws-[0-9a-f]{9,12})$`, so
  `cleanupOrphans` walking `/etc/passwd` cannot touch a real account.
- **The `jail.conf` and `zonecfg` writers escape correctly.** Every value interpolated into
  the jail config (`iface`, `ip4`, `gateway`) is validated first, and every value
  interpolated into the zonecfg script goes through `zonecfgValue`, which quotes anything
  containing whitespace, `;`, `"` or `\`. These are shell/config-injection surfaces and they
  hold.
- **In-runtime shell payloads quote correctly.** `buildRemoteCommand` in `kubernetes`,
  `zones`, `netbsd-account`, `openbsd-vmd` and `proxmox-lxc` uses the same
  `quoteArg` set as Go's `host.go:quoteArg`; the payload is a single argv element, so the
  *local* shell never sees agent data, and inside the runtime it is quoted.
- **`zones` handles the `{argv, stdin}` override pitfall correctly.** It returns a `stdin`
  payload only when core is *not* streaming data (`opts.stdin === false`), and routes
  `WriteFile` through `zones … tee <path>` and `CopyDirIn` through `zones … tar -xf -` so the
  data-bearing stdin is never clobbered by the command payload. That is the right reading of
  `transport.go:50-54`.
- **`zones` uses `ipadm create-addr -T static -a <cidr>` with a validated CIDR**, and
  `configureExclusiveNetwork`'s interpolated script only ever contains validated `vnic`,
  `address` and `router` values.
- **`proxmox-lxc` bounds every API call** (`--connect-timeout 10 --max-time 30`) and uses
  `--data-urlencode` for POST bodies rather than string-concatenated form data, and it
  percent-encodes GET/DELETE parameters.
- **`freebsd-jail`'s `copyHostResolvConf` / `zones`' `writeZoneResolvConf`** pass the
  resolv.conf body as `"$1"` to a fixed `sh -c` script instead of interpolating it.
- **`dist/*.js` is byte-identical to the deployed `plugins/*.js` for all nine** (checked by
  md5), and `build.js --deploy` always rebuilds before copying, so the shipped artifacts are
  not stale.

---

# Findings that depend on code I could not read

- **`docker` / `podman` / `apple-container` CLI flag parsing.** Whether `--env <x>` and
  `--workdir <x>` consume the next token when it begins with `-` (they should: spf13/pflag
  takes the next token for a flag that requires a value), and whether `container create`
  accepts `--volume=` — which decides whether M1's image value is merely a confusing failure
  or something worse. Needs the three CLIs' flag definitions.
- **`vmd(8)` local-interface switching** (`openbsd-vmd` M2): whether guests on `-L` local
  interfaces share one L2 segment, i.e. whether an agent with root in its own VM can claim
  another VM's `100.64.<id>.3`. Needs the vmd source or its man page's "LOCAL INTERFACES"
  section beyond the formula the plugin already encodes.
- **The Proxmox VE REST API** (`proxmox-lxc`): whether `PUT`/`POST` on
  `/nodes/{node}/lxc/{vmid}/status/start` and `DELETE …/lxc/{vmid}` authorise per-VMID or
  per-node, and whether `ssh-public-keys` is only honoured for `root`. Needs the PVE API docs.
- **`goja`'s handling of `(T, error)` returns** (M5.1/M5.2): I assert it throws; that is
  goja's documented reflection behaviour, but it is not visible in this tree.
- **`jexec -d`** exists only from FreeBSD 14.3 — confirmed against `FREEBSD-SETUP.md:347`, not
  a finding, but it means the freebsd transport silently requires ≥14.3.

---

# Suggested fix order

1. **H1** — get the Proxmox token out of `curl` argv (scratch-root `--config` file) and make
   `redactCommand` actually redact. This is a live credential leak on every proxmox
   deployment.
2. **H2 / H3** — IPAM release on destroy and on every failed-provision path, reserve on
   recover, and the freebsd shared-mode CIDR bug. These are guaranteed-failure and
   address-collision bugs with a one-line fix each.
3. **M1** — reject a leading `-` in `image` at the point of use (or in `runProvision`), and
   add `validateNativeID` to the four plugins whose destroy paths trust their argument.
4. **M3 / M4** — flip `proxmox-insecure-tls` to default-off; stop deriving destructive keys
   from a 32-bit hash of the public id (use `instance_id` or a persisted counter).
5. **M2** — per-workspace `known_hosts` for the two SSH transports, and an exact ARP match.
6. **M5** — fix the six contract statements (documentation only, but it is what plugin
   authors write against).
7. **L1–L5** — validation symmetry in vmd orphan cleanup, the stray `mount`, wider
   identifiers, `remapPath` cleaning, and the test double. **Done** (see the L-section
   write-ups). The one thing to sequence around a deploy is the identifier change in L3 —
   read **One-time identifier change** first.

# Regression tests that would catch the high-severity findings

- `proxmox-lxc`: provision whose create-task wait fails → assert `unwind`'s logged argv (and
  the error returned) contains no `PVEAPIToken=` and that `curl`'s argv contains no
  `Authorization` value. Assert `apiArgs` never puts the token in the returned argv.
- `proxmox-lxc`: `insecureTLS()` is `false` when the option is omitted.
- `proxmox-lxc`: two workspace ids chosen to collide under `workspaceVMID` → destroy one and
  assert the other is untouched (or, once fixed, assert the VMIDs differ).
- `zones`: provision with `ip-base-network`/`ip-pool-size`, then `destroyByID`, then assert
  `host.ipam.release` was called with the workspace id; and `recover` → assert
  `host.ipam.reserve`. Then a full provision/destroy cycle repeated `poolSize+1` times must
  still succeed.
- `freebsd-jail`: provision with `ip-base-network`/`ip-pool-size` and the **default** shared
  mode → succeeds, emits `ip4.addr += "<addr>/<prefix>"`, and a provision that throws after
  `allocate` calls `host.ipam.release`.
- `docker` / `podman` / `apple-container`: `provision` with `spec.image = "--volume=/:/host"`
  → throws before any `docker create`; `destroyByID("-a")` → throws (podman) rather than
  emitting `podman rm -f -a`.
- `kubernetes`: `destroyByID("--all")` → throws, and the emitted argv contains `-- <id>`.
- `openbsd-vmd`: `waitForSSH` with an ARP table containing `100.64.1.30` must not accept it as
  `100.64.1.3`; and `sshArgv` must not contain `StrictHostKeyChecking=no` once fixed.
- `mock-host`: make the double enforce `binaries` and let `ipam.allocate` be supplied per
  call, so the tests above can fail for the right reason. **Done** — see L5.
