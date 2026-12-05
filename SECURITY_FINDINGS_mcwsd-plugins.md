# SECURITY_FINDINGS — mcwsd runtime plugins (`plugin-devel/plugins/`)

Review method: `CODE_SECURITY_PROMPT_MCWSD_PLUGINS.md`. Nine plugins reviewed
independently, then as a set. Sources read in full; the host contract
(`types/mcwsd-runtime.d.ts`) and the Go bindings (`internal/script/host.go`,
`host_http.go`, `host_net.go`, `provisioner.go`, `transport.go`, `script.go`,
`options.go`, `internal/ipam/ipam.go`) were read to confirm rather than assume
host behaviour. Findings below are verified against the quoted source unless
marked otherwise.

## 0. Trust boundary — one correction that removes a class of false findings

`spec.workspace_id` is **not** agent-controlled. `internal/backend/provision.go:225`
sets it from `generateWorkspaceID()` → `generateID("ws")` →
`"ws-" + hex(crypto/rand, 6 bytes)` (`internal/backend/backend.go:1189,1181-1187`).
So every "workspace_id unvalidated → path traversal / option injection" reading
is wrong: the value is always `ws-` + 12 lowercase hex. I am not reporting that
class. What *is* agent-controlled, confirmed at the API layer:

| Input | Verified source | Validated upstream? |
|---|---|---|
| `spec.image` | `.devcontainer/devcontainer.json` in the workspace repo (`internal/detect/detector.go:117`) or a per-request env override | no |
| `spec.ip4_address` | JSON request body → `handlers.go:402` → `provision.go:674` | **no** — passed through verbatim |
| `spec.interface` | same | no |
| `destroyWorkspaceByID(id)` | `DELETE /workspaces/{id}` path segment (`backend.go:1039`) | no; contract requires the plugin to validate |
| `handle.*` | daemon state file, round-tripped | n/a — trust what you wrote |
| `cmd[]`, `env[]`, `workDir` in `execArgs` | agent's tool call | no |

`spec.work_dir` is the fixed `/workspace/repo` (`provision.go:665`),
`spec.cache_mount_path` is `""` (`provision.go:642`, `cacheHit` is hardcoded
false), and `spec.workspace_base_path` is daemon config. Those three are
**operator**-fed, so where they are interpolated into a root-parsed config file I
rate that Medium (defence in depth, large blast radius), not High.

All four plugins that implement `destroyWorkspaceByID` — `freebsd-jail:904`,
`openbsd-vmd:563`, `proxmox-lxc:1063`, `zones:962` — call `validateWorkspaceID`
first, which rejects `..`, `/`, `\` and a leading `-`. Correct.

> **Update (M12 fix):** all four have since dropped `destroyWorkspaceByID`, because
> the resource name is now derived from `instance_id` and can no longer be
> recomputed from a workspace id. See "Remediation — Medium findings".

---

# High

## H1. `proxmox-lxc` — agent-chosen address becomes the daemon's privileged SSH destination

**Where:** `provision` (`plugin.ts:941-943, 972-980, 1028-1034`), `handleFor`
(`:605-621`), `execArgs` (`:1114-1118`), `sshArgv` (`:573-590`), `waitForSSH`
(`:682-695`), manifest (`:735-750`).

**What is wrong.** `spec.ip4_address` is agent-controlled and is validated only
for CIDR *shape*:

```ts
941:    let ip4 = str(spec.ip4_address) !== "" ? str(spec.ip4_address) : ipAddress();
944:    if (ip4 !== "" && !isCIDR(ip4)) { throw ... }
```

It then becomes the container's PVE network config, the address the daemon
probes, and the address the daemon SSHes to:

```ts
 974:      let net0 = "name=eth0,bridge=" + bridge();
 976:        net0 += ",ip=" + ip4;
1028:      const ip = getContainerIP(vmid, ip4 === "" ? "" : stripCIDR(ip4));
1031:      waitForSSH(ip, hostname);
 613:    ip: ip,                              // → handle.ip
1117:    return sshArgv(str(handle.ip), ..., payload, 55);
```

SSH runs with host-key verification disabled:

```ts
 575:    "-o", "StrictHostKeyChecking=no",
 576:    "-o", "UserKnownHostsFile=/dev/null",
```

The author's compensating control is `verifyGuestIdentity`, whose own comment
says it runs "before any secret is delivered to it". But the value it compares
against is the container hostname, `"wsd-" + workspace_id` — public, derivable
from the workspace id the agent already holds, and trivially echoed by any sshd:

```ts
 687:    const actual = str(res.stdout).trim().split("\n")[0].trim();
 688:    if (actual !== expected) { throw ... }
```

And `net_allow` is **not declared** (grep count 0 in `plugin.ts`), so
`host.net.tcpProbe` reaches any unicast address — `host_net.go`'s default policy
is "any address not denied outright".

**Scenario.** Agent provisions with `"ip4_address": "10.20.30.40/24"` where
`10.20.30.40` is a host it controls on the container bridge (its own LXC, a
spoofed ARP claim, or a container it created earlier on this same PVE node). PVE
configures the new container for that address; the address is contested, and the
attacker's sshd answers first. The daemon connects with the agent's injected key,
the attacker's sshd returns `wsd-ws-<id>` for `hostname`, `verifyGuestIdentity`
passes, `handle.ip` is the attacker's host — and core then delivers the
workspace's secret environment variables through that transport
(`handle` → `ExecTransport` → `execArgs`).

**Evaluation site:** third party (agent-chosen host), then host (the daemon's ssh
and the secret delivery run from the daemon account).

**Fix (minimal).** Pick one, ideally two: (a) refuse a `spec.ip4_address` that is
not inside the pool CIDR or an operator-declared range — the address space is
knowable at startup, unlike a booting guest's; (b) declare
`net_allow: ["$proxmox-lxc-network"]` so `tcpProbe` cannot reach arbitrary
unicast; (c) replace the hostname echo with something the attacker cannot
predict — the injected SSH key already proves control of the guest, so require
that the *key* authenticated and stop treating a self-reported string as
identity.

**Confidence:** definitely wrong (the guard is a tautology against an
agent-chosen peer). Exploitation needs L2 adjacency to the chosen address, so
this is "certainly a defect, conditionally exploitable".

## H2. `zones` — pool address leaked on every pre-`try` failure, agent-triggerable

**Where:** `provision` — `host.ipam.allocate` at `plugin.ts:820`, `try` at
`plugin.ts:911`.

**What is wrong.** The allocation sits 91 lines before the only handler that
releases it:

```ts
 820:      address = host.ipam.allocate(str(spec.workspace_id));
 ...
 830:      validateInterfaceName(ifaceName);
 834:      validateAddress(address, false);
 836:        validateRouter(router);
 856:    validateDNSServers();
 858:    if (!isDir(zonepath())) { throw ... }
 866:        throw new Error("workspace base path " + ... + " must be absolute for zones");
 871:        throw new Error("failed to create workspace host directory ...");
 881:      ensureVNIC(ifaceName, vnic);
 886:    deleteZoneConfig(zoneName);
 892:    if (baseZone() !== "") { zoneHasResource(baseZone(), ...) }
 895:    const config = buildZoneConfig({ ... });
 911:    try {
```

Every one of `830, 834, 836, 856, 858, 866, 871, 881, 886, 892, 895` can throw,
and none of them releases the address. `cleanupFailedProvision` — which does
release (`:664`) — is only reachable from the catch at `:945`.

**Scenario.** With `--ip-base-network`/`--ip-pool-size` configured, the agent
sends `"ip4_address": "1.2.3.4.5"` (or a bad `interface`). `allocate` succeeds,
`validateAddress` throws at `:834`, the address is never returned. Repeat
`pool-size` times and the pool is permanently empty: every subsequent provision
on this daemon fails, including for other tenants, and a daemon restart does not
help (`ipam` is core state, rebuilt empty — but the *pool is now the ceiling*, so
each leaked slot is lost for the process lifetime). This is a one-parameter DoS
against the whole daemon.

**Why the tests miss it.** `plugin.test.ts:273` "returns the pooled address when
a zone provision fails" injects its failure at `zoneadm -z <name> boot`
(`:290-292`) — which is *inside* the try at `:935` — so it passes and asserts the
opposite of the property a reader would infer from the name.

**Fix.** Move `allocate` inside the `try`, or wrap `820-909` in a
`try { ... } catch (e) { if (allocated) host.ipam.release(id); throw e; }` that
mirrors `freebsd-jail:807-891` (which gets this right by allocating at `:809` and
opening the `try` at `:819` with nothing throwable in between).

**Confidence:** definitely wrong.

---

# Medium

## M1. `proxmox-lxc` — the VMID-collision guard fails open on any API error

`assertContainerIdentity` (`:363-378`) is the stated defence for the 32-bit
derived VMID ("a collision ... can no longer redirect a destructive call to a
stranger's container"). It reads through `apiCallLenient`, which returns `null`
on *every* throw (`:322-328`), and treats the resulting `""` as "not a conflict":

```ts
 369:    const actual = containerHostname(vmid);
 370:    if (actual === "") {
 371:      return;
 372:    }
```

A 401 from a rotated token, a 500, a proxy 502, or a network blip disables the
check entirely and `destroyVM` proceeds to `POST .../status/stop` and
`DELETE ...?force=1&purge=1` on a VMID it has just failed to verify. Fix:
distinguish "container absent" (404 / explicit null data) from "could not ask";
fail closed on the latter. **Definitely wrong.**

## M2. `proxmox-lxc` — a 4xx/5xx is logged, then its body is used as the payload

```ts
 297:  const status = typeof res.status === "number" ? res.status : 0;
 298:  if (status >= 400) {
 302:    logWarn("proxmox-api " + method + " " + path + " returned HTTP " + status);
 303:  }
 307:    parsed = JSON.parse(bodyText);
 316:  return parsed && parsed.data !== undefined ? parsed.data : parsed;
```

The call only fails if the body is non-JSON or carries `errors`. A 500 that
returns `{"data": ...}` — a reverse proxy's error envelope, or a partially
applied PVE response — is returned as success to `provision`, `waitForTask`
(`data.status`/`data.exitstatus`) and `cleanupOrphans` (`Array.isArray(raw)`).
Fix: treat `status >= 400` as a throw unless `apiCallLenient` was asked for.
**Definitely wrong.**

## M3. `proxmox-lxc` — destroy releases the address whether or not the delete worked

```ts
 723:    apiCallLenient("DELETE", "/nodes/" + nodeName() + "/lxc/" + vmid +
 724:      "?force=1&purge=1&destroy-unreferenced-disks=1", []);
 730:    host.ipam.release(workspaceID);
```

`apiCallLenient` swallows an auth failure or a 5xx, then the pooled address goes
back to the allocator while the container may still hold it. The next workspace
gets the same address → two containers on one IP. Fix: only release after a
verified delete (re-read `containerStatus`/`containerHostname` and require
"absent"). Same shape at `:1042-1045`, where a failed rollback is downgraded to
`logWarn`. **Definitely wrong.**

## M4. `zones` — a root-parsed config file is staged in a world-writable directory

`applyZoneConfig` (`:487-499`):

```ts
 488:  const path = "/tmp/wsd-zonecfg-" + zoneName;
 489:  const write = host.run(["tee", path], { stdin: script });   // NOT escalated
 493:  host.onFail(["rm", "-f", path]);
 494:  const res = host.run(escalate(["zonecfg", "-z", zoneName, "-f", path]));  // root
 495:  host.run(["rm", "-f", path]);
```

The file is created by the unprivileged daemon in `/tmp`, then parsed by `zonecfg`
**as root**. Any local account on the zone host — which is exactly the multi-tenant
model this runtime serves, since every other workspace is a local account — can
pre-create `/tmp/wsd-zonecfg-wsd-<id>` or win the race between `:489` and `:494`
and have root `zonecfg` parse attacker-chosen directives (`add fs` of `/`,
`set brand=`, …). The name is fully predictable because `zoneName` is
`"wsd-" + workspace_id` and workspace ids are enumerable.

**Evaluation site:** host-as-root. **Fix:** write into the call's scratch root and
hand `zonecfg` that path, or `mkdtemp` + `O_EXCL` with mode 0600 under a
daemon-owned directory; and drop the redundant `onFail` at `:493` (the file is
already removed at `:495`). **Definitely wrong** (the pattern); exploitation
needs a local unprivileged account.

## M5. `freebsd-jail` — the declared egress allow-list does not cover the download that matters

The manifest declares `http_domains: ["$base-template-url"]` (`:756`), which gates
`host.http` and `host.fetch`. But the base archive — a FreeBSD **root filesystem**
that becomes the jail root — is fetched with the `fetch` *binary*, which no gate
sees:

```ts
 498:  const res = host.run(["fetch", "-o", dest, url]);
```

`fetch` is in `binaries` (`:750`), so this is permitted. Consequences: (a) the
operator's `http_domains` gives a false impression that egress is constrained to
the template host — it is not, this path can reach any URL; (b) `arch()` is
unvalidated (`:66-67`, `:142`) and concatenated into the URL; (c) there is no
`sha256` and no `public_key`, so the root filesystem is trusted on first use even
though `host.fetch` supports both. Fix: use `host.fetch` with `sha256` (it is
already gated and already used elsewhere in this plugin at `:536`), and validate
`arch` against `amd64|arm64|i386`. **Definitely wrong** as a manifest-honesty and
integrity issue; not agent-exploitable (the URL base is a constant and `arch` is
an operator option).

## M6. `freebsd-jail` — a stderr substring decides whether to `rm -rf` a possibly-running jail

```ts
 676: function isBenignJailError(stderr: string): boolean {
 682:     s.indexOf("not found") !== -1 ||
 683:     s.indexOf("no such jail") !== -1 ||
 ...
 692:  const stop = host.run(escalate(["jail", "-r", jailName]));
 693:  if (stop.exit_code !== 0 && !isBenignJailError(stop.stderr)) { throw ... }
 696:  host.run(["rm", "-f", jailConfigPath(jailName)]);
 697:  unmountJailRoot(jailRoot);
 698:  removeJailRoot(jailRoot);
 700:  host.ipam.release(jailName.replace(/^wsd-/, ""));
```

Any `jail -r` failure whose stderr contains "not found" (a missing mount, a
`jail` wrapper that reports a path problem) is treated as a successful stop, and
the jail root is `rm -rf`'d underneath a live jail. Separately, `umount -f`
(`:462`) and `rm -rf` (`:467`) discard their exit codes, and `ipam.release`
(`:700`) runs regardless — so a root that failed to unmount is deleted anyway and
the address is recycled. Fix: gate the destructive steps on a verified stop
(`jls -j <name>` returning absent), and propagate a non-zero `rm`/`umount`.
**Definitely wrong.**

## M7. `openbsd-vmd` — same substring-then-`rm -rf` shape, and a header check that accepts failure

```ts
 168:  return out.indexOf("STATE") !== -1 && out.indexOf("NAME") !== -1;   // vmctlStatusReachable
 173: function isBenignVMError(stderr) { ... "not found" | "no such" | "not running" ... }
 367:  if (stop.exit_code !== 0 && !isBenignVMError(stop.stderr)) { throw ... }
 370:  host.run(escalate(["rm", "-rf", vmDiskDir(vmName)]));
```

`vmctlStatusReachable` accepts a *non-zero* `vmctl status` if its output happens to
contain both words (an error message quoting the VM name and state does), so
`validate()` (`:500`) and `recover()` (`:574`) both treat an unreachable vmd as
healthy. `cleanupOrphans` additionally discards the `vmctl stop` result entirely
(`:613`) and only counts a removal when `rm -rf` exits 0 (`:614`), with no log on
failure. Fix: parse `vmctl status` on exit 0 only; require a verified stop before
removing the disk. **Definitely wrong.**

## M8. `kubernetes` — "network off" is a NetworkPolicy, which may be a no-op

`setNetwork(handle, false)` (`:292-298`) applies a deny-all NetworkPolicy. The
daemon's core invariant is that network is off except during install. If the
cluster's CNI does not enforce NetworkPolicy (flannel in its default mode, many
managed offerings without a policy engine), the call succeeds, the policy object
exists, and the pod keeps full egress. Nothing in the plugin detects this. Also
`setNetwork(enabled=true)` (`:288`) merely deletes the policy, so a leftover
policy from another writer would be removed. Fix: document the CNI requirement in
the manifest `description`/option usage, and verify enforcement once at `init()`
(e.g. assert a policy-capable CNI) rather than silently trusting it.
**Likely wrong if the operator's CNI lacks policy support** — the plugin is
correct code against a possibly-absent control.

## M9. `netbsd-account` — an unvalidated handle field reaches an escalated `rm -rf`

```ts
 371:  destroy(handle: Handle): void {
 372:    destroyAccount(str(handle.native_id), str(handle.home));
 373:  }
 ...
 229: function destroyAccount(account: string, home: string): void {
 230:   validateAccountName(account);
 ...
 244:   host.run(escalate(["rm", "-rf", home]));
```

`account` is validated against `accountNameRE`; `home` is not validated at all and
is taken from the persisted handle. The plugin always writes a well-formed
`homeBase() + "/" + account`, so this is only reachable through a corrupted or
hand-edited state file — but the failure mode is `sudo rm -rf <arbitrary path>`.
Fix: derive `home` from the validated account (`homeBase() + "/" + account`)
rather than trusting the handle, exactly as `destroyByID` already does at `:376`.
**Definitely wrong** (defence in depth); exploitability depends on state-file
integrity.

## M10. `freebsd-jail` — `jail.conf` built by string concatenation with no escaping

`buildJailConfig` (`:613-668`) interpolates nine variables into a file that
`jail -c -f` parses **as root**. Three are unvalidated:

```ts
 652:  if (cacheMountPath !== "") {
 653:    lines.push('  mount += "' + cacheMountPath + ' ' + jailRoot + '/cache nullfs rw 0 0";');
 656:    const target = jailRoot + "/" + stripLeading(workDir);
 657:    lines.push('  mount += "' + workspaceHostDir + ' ' + target + ' nullfs rw 0 0";');
```

`stripLeading` (`:147-151`) removes leading `/` only; `..` survives. A `"` or
newline in any of `work_dir`, `cache_mount_path`, `workspace_base_path` closes the
quoted mount line and the remainder is parsed as fresh directives — including
`exec.prestart = "<command>"`, which runs **as root on the host** at `jail -c`
(`:881`). All three values are core/operator-fed (see §0), so this is not
agent-reachable; it is an operator footgun with root blast radius. The other six
(`jailName`, `jailRoot`, `vnetInterface`, `jibName`, `iface`, `ip4`, `gateway`)
are validated before use — `validateInterfaceName` (`:173-181`) and the IPv4
checks (`:203-220`) run at `:826-850`, ahead of the builder. Fix: reject `"`,
`\n`, and `..` in the three mount inputs (or quote-and-escape in the builder).
**Definitely wrong** as an escaping gap.

## M11. `zones` — `zonecfgValue` does not reject newlines; `brand`/`baseZone` unvalidated

```ts
 221: function zonecfgValue(value: string): string {
 225:   if (!/[\s"'\\;]/.test(value)) { return value; }
 228:   const escaped = value.replace(/\\/g, "\\\\").replace(/"/g, '\\"');
 229:   return '"' + escaped + '"';
```

The regex *detects* whitespace (including `\n`) but the escape step only handles
`\` and `"` — a newline is wrapped in quotes and left intact, so `zonecfg -f`
sees a broken token and parses the next line as a new subcommand. Reached by
`workDir`, `workspaceHostDir`, `cacheMountPath` (`:276, 278, 287`) — all
operator-fed — and by `brand()` (`:256`) and `baseZone()` (`:251, 914`), which are
never validated at all. Fix: reject control characters in `zonecfgValue` rather
than quoting them, and validate `brand`/`baseZone` against the same `safeNameRE`
used for zone names. **Definitely wrong.**

## M12. All plugins — `spec.instance_id` is ignored, so host-visible names publish the workspace id

`types/mcwsd-runtime.d.ts:274-280` requires `instance_id` for "any host-visible
resource name ... so a workspace cannot learn another workspace's public ID by
enumerating the host". Only `netbsd-account` reads it (`:333`). Every other plugin
derives the name from `workspace_id`, which is public and enumerable:

| Plugin | Host-visible name | Line |
|---|---|---|
| `freebsd-jail` | jail `wsd-<id>`, root path, `/etc/jail.conf.d/wsd-<id>.conf`, hostname `jail-wsd-<id>.local`, VNET iface | `:853, 857, 132-134, 627, 854` |
| `zones` | zone `wsd-<id>`, ZFS dataset, VNIC, `/tmp/wsd-zonecfg-wsd-<id>`, host dir | `:803, 880, 488, 868` |
| `openbsd-vmd` | vmctl VM name, disk dir, `native_id` | `:510, 274` |
| `proxmox-lxc` | container **hostname**, `native_id`, and the derived VMID | `:952, 609, 958` |
| `docker`/`podman`/`apple-container`/`kubernetes` | container/pod name `wsd-<id>` | `docker:90`, `podman:72`, `apple-container:34,102`, `kubernetes:35` |

Consequence: `/home`, `/etc/passwd`, `jls`, `zoneadm list`, `vmctl status`,
`docker ps`, `kubectl get pods` and `pct list` all disclose other tenants'
workspace ids to any workspace that can read them. `proxmox-lxc` compounds it by
hashing the workspace id into the VMID (`:345-352`), making the mapping
workspace-id → host resource a pure function. Fix: derive host-visible names from
`instance_id` in every plugin that names a resource, as `netbsd-account` does.
**Definitely wrong** (contract violation, cross-tenant information disclosure).

---

# Low

> **Update:** all fifteen are addressed — see "Remediation — Low findings" at the
> end of this document. Line numbers below refer to the pre-fix sources.

1. **`freebsd-jail:747-751` vs `:982`** — `bootstrapCmd` returns
   `["sh", "-c", bootstrapScript]` but `"sh"` is not in `binaries`. Any core path
   that runs that argv through `host.run` is refused. (`bootstrapScript` also
   needs `env`, `pkg`, `git`, `certctl`, absent from the list — harmless if they
   are only reached inside the jail, where the list does not apply.)
2. **`zones:745-748` vs `:1009`** — `cleanupOrphans` calls
   `host.run(["ls", "-1", zonepath()])` and `"ls"` is not declared, so the call
   throws and `:1010`'s `if (ls.exit_code === 0)` never runs: orphan discovery by
   zonepath is dead code, silently. No test covers `cleanupOrphans`.
3. **`kubernetes:243-251`** — `provision` never calls `validatePodName`, while
   `destroy:267`, `destroyByID:272` and `recover:277` all do. Benign today
   (`ws-<hex>` yields a valid name), but the asymmetry means an invalid name
   surfaces as an opaque `kubectl apply` error instead of a clear rejection.
4. **`num()`/`boolVal()` fail open** — `freebsd-jail:32-38` vs the string-typed
   defaults at `:765` (`ip-pool-size: "0"`) and `:773` (`verify-signature:
   "false"`). The binder delivers `int64`/`bool` (`options.go:111-119`), so this
   is currently correct, but if a default is ever delivered as a string,
   `verifySignature()` silently becomes `false` and template signature
   verification is skipped. Same shape in `proxmox-lxc:38-40` and
   `zones:29-31` for durations.
5. **`truncated` never checked before parsing stdout** — `freebsd-jail:914`
   (`recover` parses a `jail.conf` that could be truncated at 8 MiB and silently
   skips `ipam.reserve`), `:934` (`cleanupOrphans` splits `ls` output),
   `zones:1021` (`zoneadm list -pc`), `openbsd-vmd:578` (`vmctl status`).
6. **Escalation is one argv element** — `freebsd-jail:122-125`,
   `zones:94-97`, `openbsd-vmd:102-105`, `netbsd-account:79-82`:
   `return esc ? [esc].concat(argv) : argv`. `--escalation-command "doas -n"`
   becomes a single unexecutable binary and the error is reported as the
   escalator being unavailable.
7. **`proxmox-lxc:975`** — `bridge()` is unvalidated into the PVE property string;
   a value containing `,ip=`/`,gw=` rewrites the container's network config.
8. **`proxmox-lxc` URL path segments are concatenated unencoded** — `:358, 396,
   404, 438, 516, 713, 723, 1011, 1021, 1080, 1096`, e.g. `"/nodes/" + nodeName() +
   "/lxc/" + vmid`. `nodeName()` is checked only for non-emptiness (`:208`);
   `vmid` in `cleanupOrphans` comes straight from the response (`:1103`). Form
   *values* are correctly encoded via `host.url.buildQuery` (`:264`).
9. **`openbsd-vmd:464-467`** — `init()` reports any `vmctl log brief` failure as
   "privilege escalator ... is unavailable", conflating an escalator problem with
   vmd being down. `validate():489` creates the VM root as a side effect.
10. **`kubernetes:196-206`** — `waitForRunning` is a fixed 120 × 1 s (2 min) with
    no operator option, unlike every other runtime's `*-boot-timeout`. A slow
    image pull fails provisioning at exactly 2 minutes.
11. **Container trio has no `validateWorkspaceID`** — `docker`, `podman`,
    `apple-container` build `"wsd-" + spec.workspace_id` and
    `workspace_base_path + "/" + workspace_id` (`docker:90,102`, `podman:72,84`,
    `apple-container:34,123`) with no check. Safe today because ids are
    `ws-<hex>`; defence in depth only, and none of the three implements
    `destroyWorkspaceByID`, so no agent-supplied string reaches argv here.
12. **`netbsd-account:325-326`** — `accountGroup()` (an option) is interpolated
    into a `grep` pattern `"^" + grp + ":"` with no validation, unlike
    `loginClassOpt()` which is checked at `:313`.
13. **`freebsd-jail:651, 664`** — the host `/tmp` is nullfs-mounted read-write into
    every jail, and `allow.raw_sockets = 1` is set in shared mode, so a jailed
    workspace shares the host's `/tmp` and can craft raw packets on the host IP
    stack. Both are deliberate-looking; flagging because they widen the isolation
    the runtime advertises.
14. **`apple-container:136-137`** — `const id = str(created.stdout).trim() || name;`
    then `host.onFail(["container","delete","--force", id])`. The fallback `name`
    is never passed through `validateContainerRef`.
15. **`freebsd-jail:551-560`** — `ensureSafeJailRoot` throwing leads to
    `removeJailRoot(jailRoot)` on a pre-existing, non-empty root, and because
    `host.onFail(rm -rf)` is only registered when `!rootExisted` (`:869-872`), that
    removal has no undo record.

---

# Sound patterns — do not "fix" these

- **`validateImage`** (`docker:34-48`, `podman:25-39`, `apple-container:45-59`):
  alphanumeric-first-character regex + 512-byte cap. Closes the whole
  option-injection class for the image positional, and the comment explains why
  one token cannot be both a flag and a valid image reference.
- **`validateWorkspaceID`** in `freebsd-jail:155`, `zones:155`, `openbsd-vmd:109`,
  `proxmox-lxc:183`, `netbsd-account:93` — rejects `..`, `/`, `\`, leading `-`.
  Applied by all four `destroyWorkspaceByID` implementations, as the contract
  demands.
- **`netbsd-account` as the reference plugin**: `spec.instance_id` for the account
  name (`:333`), `accountNameRE` gating `cleanupOrphans` (`:52, 109-111`),
  `cleanRemaining`/`cleanRelative` lexical confinement with an explicit
  "leave an escaping path untranslated rather than clamp it" rationale
  (`:128-179`), and `validate()` refusing an empty escalator (`:301-303`).
- **Per-call token lookup** in `proxmox-lxc`: `apiToken()` → `host.env(...)` on
  every request (`:72-74, 265`), so rotation is immediate and nothing is cached.
  The token travels only as an `Authorization` header — never argv, body, log,
  handle or error. `apiCall` logs `method + path` only (`:260`).
- **No `host.onFail` in `proxmox-lxc`** (`:1036-1045`) is correct and
  well-reasoned: `onFail` carries only an argv slice, so any argv that
  authenticated would put the API token on a command line.
- **`freebsd-jail` allocate/release pairing** (`:807-891`): allocation is outside
  the `try` but nothing throwable sits between it and the `try`, and the catch
  releases only when `allocated` is set. This is the shape `zones` should copy.
- **`host.url.buildQuery`** for form values (`proxmox-lxc:264`), never
  `encodeURIComponent` (which is not equivalent to the host's Go `QueryEscape`).
- **`kubernetes`**: `--` before the command (`:304`), a 64-bit workspace key with
  the collision arithmetic in the comment (`:98-113`), and a bounded poll.
- **`openbsd-vmd`**: `net_allow: ["100.64.0.0/10"]` (`:386`) — the one plugin that
  narrows `tcpProbe`, and the guest address is derived from the vm id, so
  `spec.ip4_address` is ignored entirely. This is the pattern `proxmox-lxc`
  needs.
- **`host.fetch` with `password_env`/`header_env`** (`freebsd-jail:526-531`):
  credentials referenced by env-var name, never embedded, with a newline check on
  the value (`:308-311`).
- **The strict mock host** (`mock-host.ts`): `binaries`, `httpDomains` and
  `netAllow` gates, distinct per-workspace `ipam` addresses, and a `fetch` that
  returns a plausible path instead of `""`. Correct as written — the gap is that
  most plugin tests never pass those options.

---

# Fix order

1. **H1** (`proxmox-lxc` agent-chosen ssh destination) — credential exposure;
   constrain `spec.ip4_address` and/or declare `net_allow`, and replace the
   hostname echo as the identity proof.
2. **H2** (`zones` pool leak) — one agent parameter permanently disables the
   daemon's provisioning.
3. **M4** (`zones` root-parsed `/tmp` file) — local privilege escalation.
4. **M1, M2, M3** (`proxmox-lxc` fail-open identity, ignored status, release
   without verified delete) — wrong-resource destruction and address collisions.
5. **M6, M7** (substring-then-`rm -rf`) — data loss on a live resource.
6. **M10, M11** (config-file escaping) — operator footgun with root blast radius.
7. **M12** (`instance_id`) — cross-tenant disclosure; a rename, not a redesign.
8. **M5, M8, M9**, then the Low list.

# Regression tests that would catch the high-severity findings

- `proxmox-lxc`: `provision` with `ip4_address: "10.0.0.99/24"` where `10.0.0.99`
  is outside the declared pool/`net_allow` → expect a throw before any
  `tcpProbe`/`ssh`; assert `host.net.tcpProbe` was never called with it. Plus:
  `verifyGuestIdentity` must fail when the guest answers with the expected
  hostname but authenticated with a key the plugin did not inject.
- `zones`: with `ip-base-network`/`ip-pool-size` set, call
  `provision({ ip4_address: "1.2.3.4.5" })` → expect `ipam.release` called exactly
  once. Repeat for a bad `interface`, a non-directory `zonepath`, and a failing
  `mkdir`. The existing test at `plugin.test.ts:273` must be moved to a
  pre-`try` failure or it keeps asserting the wrong property.
- `zones`: assert the `zonecfg -f` argument is *not* under `/tmp`, or that the
  staged file is mode 0600 in a daemon-owned directory.
- `proxmox-lxc`: `destroy` where `GET .../config` returns 401 → expect a throw and
  no `DELETE`, no `ipam.release`. Currently returns success.
- `proxmox-lxc`: `POST .../status/start` returning `HTTP 500` with
  `{"data":null}` → expect a throw.
- `freebsd-jail`: `destroyJail` where `jail -r` exits non-zero with
  `"mount point not found"` → expect a throw and **no** `rm -rf` of the root.
- `freebsd-jail`: `provision` with a `work_dir` containing `"\n"` → expect a
  rejection, and assert the generated `jail.conf` has exactly one `mount +=` line
  per mount.
- `netbsd-account`: `destroy({ native_id: "ac-0123456789ab", home: "/" })` →
  expect a throw, not `sudo rm -rf /`.

# Fix status — H1 and H2 (fixed)

Both high findings are fixed in `plugin-devel/plugins/`. No manifest surface
changed: no new options, no `net_allow` declaration, so no operator action and no
Go-side change is required. `npx tsc --noEmit` is clean and the full plugin suite
passes (169 tests, 7 of them new).

## H1 — `proxmox-lxc`, agent-chosen SSH destination

Fixed in two layers, both in `plugin.ts`.

1. **`validateGuestAddress()` — remove the agent's choice of address.** A
   non-empty `spec.ip4_address` must fall inside a network the operator declared
   (`--ip-base-network` pool CIDR or `--proxmox-ip-address`). With neither
   configured there is nothing to authorise against, so the request is rejected
   and the workspace uses DHCP. The check runs before the pool is touched, so a
   rejected request never consumes a slot. This is the load-bearing half: the set
   of legitimate addresses *is* knowable at startup, so an arbitrary destination
   is now simply refused.

2. **`assertContainerAddress()` — corroborate the destination out of band.**
   Before `waitForSSH`, the address the daemon is about to authenticate to must
   match the `net0` address Proxmox reports for that VMID over the authenticated
   API. That value is not writable by the workspace, so a VMID collision or stale
   mapping now fails closed instead of pointing ssh(1) at a stranger.

**What I did *not* do, and why.** The finding recommended declaring
`net_allow` on `host.net.tcpProbe` as a second layer. I left it out:
`resolveNetAllow` fails closed on an empty option (`internal/script/host_net.go`),
so `net_allow: ["$ip-base-network"]` would refuse every probe when the operator
uses DHCP — the supported default. A declaration that breaks DHCP to harden the
static path is a net loss. Layer 1 already bounds the destination space, and the
unconditional denials in `checkDestination` still apply to every probe.

**Correction to the finding's proposed test.** "`verifyGuestIdentity` must fail
when the guest answers with the expected hostname but authenticated with a key the
plugin did not inject" is not implementable: the plugin holds the private key and
the guest holds the public one, so a rogue sshd accepts *any* key and reports
success. Key authentication cannot identify the server, and neither can the
hostname echo — the expected hostname is public. That is exactly why the real
check had to be out-of-band (`assertContainerAddress`), and why the comment on
`verifyGuestIdentity` was rewritten to stop presenting it as the compensating
control. It is retained as a cheap consistency check, not a security boundary.

**Residual, not fixed.** An attacker that answers ARP for a *legitimately
configured* pool address on the same L2 segment still wins: the daemon connects to
an address Proxmox also believes it owns. Closing that needs bridge-level port
isolation or pinned host keys per workspace, neither of which a plugin can
arrange. Documented in the `assertContainerAddress` comment so it is not mistaken
for solved.

## H2 — `zones`, pool leak on pre-`try` failure

Fixed by moving the `try` up to immediately after `host.ipam.allocate()`, so the
single existing catch (`cleanupFailedProvision`) now covers the address/interface
validation, the zonepath check, the `mkdir`, the VNIC setup and the zonecfg build
— not just the install and boot. `let vnic` was hoisted above the `try` so the
handle can still name the VNIC on success.

This also fixes a second leak in the same region: an exclusive-mode `ensureVNIC()`
that was followed by a throw left the VNIC behind, because `deleteVNIC` is only
reached from `cleanupFailedProvision`. `cleanupFailedProvision` is safe to call on
a zone that was never created — `zoneadm`/`zonecfg`/`zfs` exit codes are ignored
there, `deleteVNIC` is already wrapped in a try, and `host.ipam.release` is
idempotent (`internal/ipam/ipam.go` deletes from a map).

New tests (`plugins/zones/plugin.test.ts`): an agent-supplied bad `interface`, a
non-absolute `workspace_base_path`, and a no-allocation case proving a failure
before `allocate()` does not touch the pool. All three fail against the previous
code; the third passes on both, as it should.

## Verification

The 7 new tests were run against the pre-fix source (`git stash` of the two
plugin files, tests left in place): 5 fail there and pass with the fix. The
remaining 2 assert behaviour that was already correct (no release when nothing was
allocated; an in-pool agent-supplied address is still accepted) and pass on both.

---

# Remediation — Medium findings

All twelve Medium findings are fixed. Each fix has a regression test that fails
against the previous code. `plugin-devel/plugins/*/plugin.ts` changed; the built
artifacts in `plugins/*.js` were regenerated (`npm run deploy`), and
`internal/script/*_lifecycle_test.go` and `plugin_artifacts_test.go` were updated
to carry an `InstanceID` and to model the new `jls`/`vmctl`/`kubectl` checks.

## M1 — `proxmox-lxc`: the identity guard now fails closed

The API layer was split so the caller can tell "the API answered and the object
is not there" from "we could not ask". `apiCall`/`apiCallLenient` keep their old
shapes on top of a new `apiRequest`, which classifies every outcome into
`{ok, status, data, error, absent}` instead of throwing or returning `null`.

`assertContainerIdentity` reads the config via `apiTry`. If the read succeeds the
hostname must match. If it fails, the guard does **not** conclude "no conflict":
it asks the node which containers exist (`listContainers`, the authoritative
`GET /nodes/{node}/lxc`), and only a positive "absent" passes. An expired token, a
5xx, a proxy 502 or a network blip therefore throws instead of disabling the
guard, while destroy stays idempotent for a container that is genuinely gone.

This also handles Proxmox's actual behaviour for a missing container (a 500 with
"Configuration file does not exist", not a 404) without matching on error text:
the container list is the signal, not a substring.

## M2 — `proxmox-lxc`: a 4xx/5xx is a failure even when its body is JSON

`apiRequest` treats `status >= 400` as a failure before it looks at the body, so
a proxy error envelope or a half-applied PVE response carrying `{"data":...}` can
no longer be returned as success to `provision`, `waitForTask` or
`cleanupOrphans`. `cleanupOrphans` additionally now refuses to report "0 removed"
when the container list itself cannot be read.

## M3 — `proxmox-lxc`: the address is released only after a verified delete

`destroyVM` checks the DELETE result (404 = already gone = success), then polls
the node's container list until the VMID is absent (`waitForContainerGone`) — a
PVE delete is an asynchronous task, so one immediate check would be a race. A
failed delete, an unreadable list, or a container still listed all throw and leave
the address reserved, instead of handing it to the next workspace while this
container still holds it. The provision rollback now logs a failed cleanup at
Error level rather than as a warning.

## M4 — `zones`: the zonecfg script is staged in a private directory

`applyZoneConfig` no longer writes `/tmp/wsd-zonecfg-wsd-<id>`. It creates
`/tmp/wsd-zonecfg-<32 hex>` with `mkdir -m 700` (128 bits of randomness, no `-p`,
so an existing path — including a symlink — makes it refuse rather than adopt it),
writes the script inside, hands `zonecfg` that path, and removes the directory.
No other local account can write there, so root `zonecfg` can no longer be made to
parse attacker-chosen directives.

## M5 — `freebsd-jail`: the root filesystem download is gated and verifiable

The base archive is fetched with `host.fetch` instead of the `fetch` binary, so
the manifest's `http_domains` actually covers it; `http_domains` now declares
`download.freebsd.org` explicitly, and `fetch` is gone from `binaries`. `arch()`
is validated against `amd64|arm64|i386` at `init()` and before it is concatenated
into the URL. A new `--base-template-sha256` pins the digest for either download
path, and `verify-signature` now also applies to the default `base.txz`.

## M6 — `freebsd-jail`: a verified stop gates the `rm -rf`

`destroyJail` stops the jail, then confirms with `jls -j <name>` (exit status, not
an error substring) that it is gone, polling up to `--jail-stop-timeout` (new,
default 30s). Only then does it remove the config, unmount and delete the root.
`unmountJailRoot(root, strict)` propagates a failed `umount` on the destroy path,
`removeJailRoot` propagates a failed `rm`, and `ipam.release` runs only after all
of that succeeded.

## M7 — `openbsd-vmd`: the status check parses the table; the disk removal is gated

`vmctlStatusReachable` now requires the real header (`ID PID ... STATE NAME`) on
the first line of output, so an error message that quotes those words is no longer
mistaken for a healthy vmd. `destroyVM` stops the VM, then confirms via
`vmctl status` that the name is gone (polling up to `--openbsd-vm-stop-timeout`,
new, default 30s) before removing the disk. `cleanupOrphans` now goes through the
same `destroyVM`, so it can no longer discard the stop result and `rm -rf`
regardless, and a failed removal is logged instead of silently uncounted.

## M8 — `kubernetes`: "network off" is verified, not assumed

`init()` now checks that the cluster's CNI enforces NetworkPolicy, by reading the
`kube-system` pod names and matching known policy-capable CNIs (Calico, Cilium,
Antrea, Weave, kube-router, OVN-Kubernetes, Canal) against known-incapable ones
(flannel, AWS VPC CNI). If nothing policy-capable is found, it refuses to start
with an explanation, because a CNI that ignores NetworkPolicy leaves every
workspace with full egress while the plugin reports network as off. The CNI
requirement is documented in the manifest `description`; an operator who has
verified enforcement another way can set `--kubernetes-skip-cni-check`.

## M9 — `netbsd-account`: the home directory is derived, not trusted

`destroyAccount` ignores the caller-supplied home, recomputes
`homeBase() + "/" + account` from the validated account, and logs when the handle
disagrees. A corrupted or hand-edited state file can no longer turn the escalated
`rm -rf` into `sudo rm -rf /`.

## M10 — `freebsd-jail`: jail.conf mount inputs are validated

`buildJailConfig` rejects a quote, a control character, or a `..` segment in
`work_dir`, `cache_mount_path` and `workspace_base_path` before interpolating
them, so a value cannot close the quoted mount line and have the remainder parsed
as `exec.prestart` (which runs as root).

## M11 — `zones`: control characters are rejected, brand/base zone are validated

`zonecfgValue` throws on any C0 control character or DEL instead of quoting it —
`zonecfg -f` is line-oriented, so a newline ends the directive and the next line
is parsed as a fresh subcommand. `brand()` and `baseZone()` are validated against
the same safe-name rules as a zone name, at the point of use.

## M12 — all plugins: host-visible names derive from `instance_id`

Every plugin that names a host-visible resource now derives it from
`spec.instance_id` (validated as a safe name, required) instead of the public
`workspace_id`: the jail, zone, VM, container and pod names, their root/dataset/
disk paths, `jail.conf` filenames, host workspace directories, the proxmox guest
hostname, and the IPAM key (so `release` matches `allocate`). `proxmox-lxc` no
longer hashes the workspace id into the VMID, so workspace-id → host-resource is
no longer a pure function.

`destroyWorkspaceByID` is therefore removed from `freebsd-jail`, `zones`,
`openbsd-vmd` and `proxmox-lxc`: the name cannot be recomputed from a workspace
id. Core already treats a missing lifecycle function as a no-op
(`internal/script/provisioner.go`), reaches these resources through the state file
(`destroy`/`destroyByID`), and falls back to `cleanupOrphans` for a leftover with
no state entry — the same pattern `netbsd-account` already used.

## Verification

`npx tsc --noEmit` is clean; `npx vitest run` is 216 tests passing (was 169);
`node scripts/build.js --check` reports every deployed artifact up to date;
`go build ./...` and `go test ./...` pass.

---

# Remediation — Low findings

All fifteen Low findings are addressed. Two turned out not to be bugs as
described (L1, L11) and are closed with an invariant test rather than a code
change; the rest are code changes, each with a regression test that fails
against the previous code. The deployed artifacts in `plugins/*.js` were
regenerated.

## L1 — `freebsd-jail`: the bootstrap argv never reaches `host.run`

Not a defect. `bootstrapCmd` returns the **in-jail** argv; core hands it to
`execArgs`, so the host `argv[0]` is `jexec` (or the escalator), both declared.
The gate at `internal/script/transport.go:135` therefore never sees `sh`. The
`sh`/`env`/`pkg`/`git`/`certctl` names run inside the jail, where the list does
not apply — now stated in the source. A test runs `bootstrapCmd()` through
`execArgs` with the strict `binaries` gate and asserts the resulting `argv[0]`
is declared, so the manifest claim is checked rather than assumed.

## L2 — `zones`: `ls` is declared, so orphan discovery works

`cleanupOrphans` calls `host.run(["ls", "-1", zonepath()])` and `"ls"` was not in
`binaries`, so the call threw and the zonepath half of orphan discovery was dead
code. `"ls"` is now declared, a failed listing is logged instead of silently
ignored, and a test drives `cleanupOrphans` through the strict gate.

## L3 — `kubernetes`: `provision` runs the pod-name guard

`provision` now calls `validatePodName` like `destroy`, `destroyByID` and
`recover`. `requireInstanceID` already restricts the shape, so the guard is
unreachable today; the test asserts the invariant instead — the name `provision`
builds is one the destroy path accepts.

## L4 — `num()`/`boolVal()` read the string spellings

`num()` in `freebsd-jail`, `zones`, `proxmox-lxc` and `kubernetes`, and
`boolVal()` in `freebsd-jail`, accept a numeric/boolean string before falling
back to the built-in default. The binder delivers `int64`/`bool`/`float64`
seconds, so nothing changes today; what changes is the failure mode if a default
is ever delivered as a string — `verify-signature: "true"` now verifies
signatures instead of silently skipping them, and a string-typed poll interval is
read instead of collapsing to the default. Tests assert the parsed value through
observable behaviour (`host.sleep`, `init()` rejecting a missing public key).

## L5 — truncated output is never parsed

`host.run` truncates stdout at 8 MiB and reports it. That flag is now checked
before the output is used:

- `freebsd-jail` `recover` **throws** — a truncated `jail.conf` would drop the
  `ip4.addr` line and silently skip `ipam.reserve`, letting the next workspace
  be given this jail's address.
- `freebsd-jail` `cleanupOrphans` returns 0 without destroying anything: a
  truncated `ls` ends mid-name.
- `zones` `cleanupOrphans` skips a truncated listing and logs it, and warns when
  `zoneadm list -pc` was truncated.
- `openbsd-vmd` `vmctlStatusOk` treats a truncated table as unknown, so
  `destroyVM` refuses to remove a disk it cannot prove is not in use.

## L6 — a multi-word escalator is split into argv

`--escalation-command "doas -n"` is a command plus a flag. `freebsd-jail`,
`zones`, `openbsd-vmd` and `netbsd-account` now split the value on whitespace
(`escalatorArgv()`), including in `netbsd-account`'s `init`/`validate` probes and
`dropAs`. Previously the whole string became one `argv[0]`, and the resulting
ENOENT was reported as "the escalator is unavailable".

## L7 — `proxmox-lxc`: the bridge name is validated

`net0` is a comma-separated property string, so a bridge value containing
`,ip=`/`,gw=` appended network settings of its own. `bridge()` enforces
`^[A-Za-z0-9][A-Za-z0-9_.-]*$` at the accessor, and `validateConfig()` calls it
so a bad value fails at startup.

## L8 — `proxmox-lxc`: URL path segments are encoded and validated

Every API path is built through `apiPath()`, which percent-encodes the node name
and any segment passed through `seg()`. `nodeName()` is additionally validated as
a single path segment (and rejected in `validateConfig`). A VMID taken from a
container-list response is validated as numeric before a DELETE
(`validateVMID`), and a task UPID — whose colons are structural, so encoding it
would change the path Proxmox routes on — is validated instead
(`validateUPID`).

## L9 — `openbsd-vmd`: `init()` and `validate()` tell the truth

`init()` no longer asserts a cause it cannot know. The single escalated probe
(`vmctl log brief`) is kept, because the documented `doas.conf` rule is narrow
(`cmd rm`, `cmd vmctl`) and probing the escalator with anything else — a
`test -d /` was the obvious candidate — would fail on a correctly configured
host. The error now names **both** possible causes, quotes the escalator's own
stderr (which says which one it is: `doas: ... not permitted` or `vmctl: connect:
/var/run/vmd.sock`), and suggests the operator compare `doas vmctl status`.

`validate()` no longer creates the VM root: it checks the existing directory for
writability, or the nearest existing ancestor when the root does not exist yet.

## L10 — `kubernetes`: the Running wait is an option

`waitForRunning` used a fixed 120 x 1 s. It now honours
`--kubernetes-boot-timeout` (default `2m`) and `--kubernetes-poll-interval`
(default `1s`), and the attempt count is derived from both so the loop stays
bounded when `host.sleep` returns immediately.

## L11 — the container trio validates the workspace id

`docker`, `podman` and `apple-container` now have `validateWorkspaceID` and call
it in `provision`. None of the three derives a host-visible name from the
workspace id any more (M12 moved that to `instance_id`), so this is defence in
depth: the contract requires the check, and a future change that puts the id back
into a name or a path must not inherit nothing.

## L12 — `netbsd-account`: `--account-group` is validated

The group reached a `grep(1)` pattern (`"^<group>:"`) and `useradd -G <group>`,
where a leading `-` is an option. `accountGroup()` now validates against
`^[A-Za-z0-9_][A-Za-z0-9_.-]*$` at the accessor, so no use site can miss it.

## L13 — `freebsd-jail`: no shared host `/tmp`, no raw sockets in shared mode

The host's `/tmp` is no longer nullfs-mounted into the jail; each jail uses its
own `/tmp` inside its root. The repo and file transfers are streamed over
`jexec(8)`'s stdin, so nothing needed the host directory. `unmountJailRoot` still
unmounts `<root>/tmp`, because jails created by an earlier release do have it
mounted and `rm -rf` on the root would otherwise delete the host's `/tmp`.

`allow.raw_sockets` is now granted only to VNET jails (whose stack is their own)
and to shared-IP jails only with `--freebsd-shared-raw-sockets`, because a raw
socket on the host's stack can spoof neighbours. Both are documented in
`FREEBSD-SETUP.md`.

## L14 — `apple-container`: the created id is validated

The id `container create` prints is used as the failure-path delete target. It
now goes through `validateContainerRef`, and so does the name fallback used when
the CLI prints nothing.

## L15 — `freebsd-jail`: a jail root is wiped only if it is ours

`populateJailRoot` wiped a non-empty directory that did not look like a FreeBSD
root, with no undo record and no check that the plugin had created it. Every jail
root now carries a `.wsd-jail-root` marker; an unmarked non-empty directory is
**refused** with an explicit error, and a marked one is wiped with the removal
registered through `host.onFail` before it happens.

## Verification

`npx tsc --noEmit` is clean; `npx vitest run` is 252 tests passing (was 216);
`node scripts/build.js --check` reports every deployed artifact up to date;
`go build ./...` and `go test ./...` pass. The `freebsd-jail`, `zones` and
`openbsd-vmd` test helpers now pass `binaries: plugin.binaries` to the mock host,
so an undeclared binary is a test failure rather than a silent no-op — the gap
that hid L2.
