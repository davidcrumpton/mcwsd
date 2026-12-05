/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * OpenBSD vmd(8) runtime plugin: provisions each workspace as a full virtual
 * machine cloned from an administrator-built golden image and reached over
 * SSH. This is the port of the former native openbsd.VMDProvisioner.
 *
 * A VM's filesystem is locked inside a disk image, so the daemon never writes
 * into it directly; the guest is a black box exposing only SSH. The lifecycle
 * maps onto vmctl(8) (clone/start/stop/status), and the transport maps onto
 * ssh(1) — both through the constrained `host.run` API.
 *
 * Options (the former --openbsd-* flags):
 *   --openbsd-vm-root                     base dir for per-workspace disk dirs
 *   --openbsd-master-image                golden qcow2 (default <vm-root>/disk-master.qcow2)
 *   --openbsd-memory / --openbsd-processors  vmctl -m / -p values
 *   --openbsd-login-user / --openbsd-ssh-key / --openbsd-ssh-port  guest SSH
 *   --openbsd-guest-os                    os reported on the handle (openbsd|freebsd|linux)
 *   --openbsd-escalation-command          host escalator for vmctl/rm (doas|sudo, "" = direct)
 *   --openbsd-guest-escalation-command    escalator wrapped around commands run inside the guest
 *   --openbsd-boot-timeout / --openbsd-ssh-probe-timeout  SSH readiness bounds
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

function num(v: unknown, def: number): number {
  return typeof v === "number" ? v : def;
}

// guestPath is exported for every command run in the guest. sshd starts a
// non-login shell, which on OpenBSD does not necessarily include the package
// prefix, so tools installed with pkg_add(1) would not be found.
const guestPath = "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin";

const vmNamePrefix = "wsd-";
const masterDiskName = "disk-master.qcow2";
const diskFileName = "disk.qcow2";

// vmd(8) local-interface address formula: the guest's first local interface
// gets 100.64.<id>.3 (see vmctl(8) "LOCAL INTERFACES"). Only the guest side is
// reachable as the VM; .2 is the OpenBSD host's own end of the tap.
const localNetworkPrefix = "100.64";
const localGuestLast = "3";

const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

// --- options ---

function vmRoot(): string {
  return str(host.options["openbsd-vm-root"]) || "/var/wsd/vms/openbsd";
}
function masterImage(): string {
  return str(host.options["openbsd-master-image"]) || vmRoot() + "/" + masterDiskName;
}
function memory(): string {
  return str(host.options["openbsd-memory"]) || "1G";
}
function processors(): number {
  return num(host.options["openbsd-processors"], 1);
}
// vmStopTimeoutMs bounds how long destroy waits for vmctl(8) to stop listing a
// VM it has just stopped, before refusing to delete the VM's disk.
function vmStopTimeoutMs(): number {
  return num(host.options["openbsd-vm-stop-timeout"], 30) * 1000;
}
function loginUser(): string {
  return str(host.options["openbsd-login-user"]) || "root";
}
function sshKey(): string {
  return str(host.options["openbsd-ssh-key"]);
}
function sshPort(): number {
  return num(host.options["openbsd-ssh-port"], 22);
}
function guestOS(): string {
  return str(host.options["openbsd-guest-os"]) || "openbsd";
}
function hostEscalation(): string {
  return str(host.options["openbsd-escalation-command"]);
}
function guestEscalation(): string {
  return str(host.options["openbsd-guest-escalation-command"]);
}
// Durations arrive as seconds (float64) from the option binder.
function bootTimeoutMs(): number {
  return num(host.options["openbsd-boot-timeout"], 300) * 1000;
}
function probeTimeoutSec(): number {
  return num(host.options["openbsd-ssh-probe-timeout"], 20);
}

function vmDiskDir(vmName: string): string {
  return vmRoot() + "/" + vmName;
}

function diskPath(vmName: string): string {
  return vmDiskDir(vmName) + "/" + diskFileName;
}

// nearestExistingAncestor walks up from an absolute path until it finds a
// directory that exists, without creating anything. It returns "" when no
// ancestor exists (a relative path, or a path above a missing root).
function nearestExistingAncestor(p: string): string {
  if (p.indexOf("/") !== 0) {
    return "";
  }
  let dir = p;
  for (;;) {
    const slash = dir.lastIndexOf("/");
    if (slash < 0) {
      return "";
    }
    dir = slash === 0 ? "/" : dir.slice(0, slash);
    if (host.run(["test", "-d", dir]).exit_code === 0) {
      return dir;
    }
    if (dir === "/") {
      return "";
    }
  }
}

// escalatorArgv splits --openbsd-escalation-command into argv. "doas -n" is a
// command plus a flag, not a single binary whose name contains a space:
// prepending it whole produced an argv[0] that cannot exist, and the failure
// surfaced as "the privilege escalator is unavailable" rather than as the config
// mistake it is. The value is operator-supplied, so splitting on whitespace is
// enough; there is no quoting syntax to honour.
function escalatorArgv(): string[] {
  const esc = hostEscalation();
  if (esc === "") {
    return [];
  }
  return esc.split(/\s+/).filter((part) => part !== "");
}

// escalate prepends the host escalator (doas/sudo) to a host argv. vmctl(8)
// create/start/stop need root, and the disk directory removal is escalated for
// the same reason the native provisioner escalated removeJailRoot: the disk
// file was written by root (via the escalated vmctl create).
function escalate(argv: string[]): string[] {
  return escalatorArgv().concat(argv);
}

// --- validation helpers (ported from the native provisioner) ---

function validateWorkspaceID(id: string): void {
  if (str(id).trim() === "") {
    throw new Error("workspace id is required");
  }
  if (id.indexOf("..") !== -1 || id.indexOf("/") !== -1 || id.indexOf("\\") !== -1 || !safeNameRE.test(id)) {
    throw new Error("invalid workspace id " + JSON.stringify(id));
  }
}

// requireInstanceID returns the per-instance identity core assigns, validated
// to the same safe-name rules as a workspace id. Every host-visible name this
// plugin creates (VM name, disk directory) is derived from it rather than from
// the workspace id, which is public and enumerable via `vmctl status`.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("openbsd-vmd requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (value.indexOf("..") !== -1 || value.indexOf("/") !== -1 || value.indexOf("\\") !== -1 || !safeNameRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

function validateVMName(vmName: string): void {
  if (str(vmName).trim() === "") {
    throw new Error("openbsd VM name is required");
  }
  if (vmName.indexOf(vmNamePrefix) !== 0) {
    throw new Error("openbsd VM name " + JSON.stringify(vmName) + " must start with " + JSON.stringify(vmNamePrefix));
  }
  if (vmName.indexOf("..") !== -1 || vmName.indexOf("/") !== -1 || vmName.indexOf("\\") !== -1 || !safeNameRE.test(vmName)) {
    throw new Error("invalid openbsd VM name " + JSON.stringify(vmName));
  }
}

// parseVMID extracts the numeric VM ID from vmctl start's output; the ID keys
// the local-interface address formula.
function parseVMID(output: string): number {
  const m = /started vm ([0-9]+) successfully/.exec(output);
  if (!m) {
    throw new Error("no 'started vm N successfully' line in output: " + str(output).trim());
  }
  return parseInt(m[1], 10);
}

// parseVMIDByName extracts the numeric VM ID for vmName from `vmctl status`
// output. Each VM is one row with the name in the final column.
function parseVMIDByName(output: string, vmName: string): number {
  const lines = output.split("\n");
  for (const line of lines) {
    const fields = line.trim().split(/\s+/);
    if (fields.length < 2) {
      continue;
    }
    if (fields[fields.length - 1] !== vmName) {
      continue;
    }
    const id = parseInt(fields[0], 10);
    if (!isNaN(id)) {
      return id;
    }
  }
  throw new Error("VM " + vmName + " is not running (no row in vmctl status)");
}

function localGuestIP(vmID: number): string {
  return localNetworkPrefix + "." + vmID + "." + localGuestLast;
}

// vmIDFor returns the running VM's numeric id: from the handle when it carries
// one (both provision and recover record it), otherwise from `vmctl status`.
// The id is what labels the VM's host-side tap(4) interfaces.
function vmIDFor(handle: Handle): number {
  const recorded = handle.vm_id;
  if (typeof recorded === "number" && isFinite(recorded) && recorded > 0) {
    return recorded;
  }
  const vmName = str(handle.native_id);
  const status = host.run(escalate(["vmctl", "status"]));
  if (!vmctlStatusOk(status)) {
    throw new Error("failed to query vmctl status for VM " + vmName + ": " + status.stderr);
  }
  return parseVMIDByName(str(status.stdout), vmName);
}

// hostTapsFor returns the host-side tap(4) interfaces that vmd(8) created for a
// VM's network interfaces, read out of `ifconfig -a`.
//
// vmd(8) labels every tap it allocates with
// "description: vm<id>-if<index>-<name>" (vmctl(8), LOCAL INTERFACES), so the
// label — not interface order — is what identifies the interface belonging to
// this VM. The whole label is matched: an id or a name on its own would let
// "vm1" match "vm10"'s interface and cut the wrong guest's network.
function hostTapsFor(vmID: number, vmName: string): string[] {
  const res = host.run(["ifconfig", "-a"]);
  if (res.exit_code !== 0) {
    throw new Error("failed to list host interfaces: " + res.stderr);
  }
  const prefix = "vm" + vmID + "-if";
  const suffix = "-" + vmName;
  const taps: string[] = [];
  let current = "";
  for (const line of str(res.stdout).split("\n")) {
    const head = /^([A-Za-z0-9._-]+):\s/.exec(line);
    if (head !== null) {
      current = head[1];
      continue;
    }
    const desc = /^\s+description:\s*(.*)$/.exec(line);
    if (desc === null || current === "") {
      continue;
    }
    const label = desc[1].trim();
    if (label.indexOf(prefix) !== 0) {
      continue;
    }
    // "vm1-if0-wsd-abc" -> rest "0-wsd-abc": a numeric index, then "-<name>".
    const rest = label.slice(prefix.length);
    const dash = rest.indexOf("-");
    if (dash <= 0 || !/^[0-9]+$/.test(rest.slice(0, dash)) || rest.slice(dash) !== suffix) {
      continue;
    }
    if (taps.indexOf(current) === -1) {
      taps.push(current);
    }
  }
  return taps;
}

// vmctlStatusReachable reports whether `vmctl status` actually reached vmd(8).
// vmctl(8) exits non-zero when there are no VMs to list, which is the normal
// startup state, so the exit code alone cannot distinguish "empty" from
// "vmd is down". The table header is what proves the control connection worked
// — but only on the *first* line of output: an error message that happens to
// quote the VM name and its state (or any diagnostics that mention "STATE" and
// "NAME") must not be mistaken for a table.
function vmctlStatusReachable(res: { stdout: string; stderr: string; exit_code: number }): boolean {
  const out = str(res.stdout);
  if (out.trim() === "") {
    return false;
  }
  const header = out.split("\n")[0];
  return /\bID\b/.test(header) && /\bPID\b/.test(header) && /\bSTATE\b/.test(header) && /\bNAME\b/.test(header);
}

// vmctlStatusOk reports whether a `vmctl status` result can be trusted as a
// listing: either it exited 0, or it exited non-zero with a genuine table
// (the empty case). A truncated table is never trustworthy: the row for the VM
// being looked for may be the one that was cut, which would read as "gone".
function vmctlStatusOk(res: { stdout: string; stderr: string; exit_code: number; truncated?: boolean }): boolean {
  if (res.truncated === true) {
    return false;
  }
  return res.exit_code === 0 || vmctlStatusReachable(res);
}

// isBenignVMError reports whether a vmctl stop error means the VM was already
// stopped or gone, neither of which should block cleanup.
function isBenignVMError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  return (
    s.indexOf("not found") !== -1 ||
    s.indexOf("no such") !== -1 ||
    s.indexOf("not running") !== -1 ||
    s.indexOf("does not exist") !== -1 ||
    s.indexOf("not a running") !== -1
  );
}

// --- SSH transport helpers (ported from SSHExecTransport) ---

// quoteArg shell-quotes an argument when it contains characters that would
// otherwise be interpreted by a shell.
function quoteArg(arg: string): string {
  if (arg === "") {
    return "''";
  }
  if (!/[\s"'\\$&|;<>()*?[\]{}!#~`]/.test(arg)) {
    return arg;
  }
  return "'" + arg.replace(/'/g, "'\\''") + "'";
}

// buildRemoteCommand renders env assignments, then cd, then the command, all
// interpreted by the guest's shell rather than the local one. Env assignments
// are placed after the cd so they apply to the command, not to cd itself.
function buildRemoteCommand(cmd: string[], workDir: string, env: string[]): string {
  let cmdStr = cmd.map((arg) => quoteArg(arg)).join(" ");
  if (env.length > 0) {
    cmdStr = env.map((assignment) => quoteArg(assignment)).join(" ") + " " + cmdStr;
  }
  if (workDir !== "") {
    cmdStr = "cd " + quoteArg(workDir) + " && " + cmdStr;
  }
  return cmdStr;
}

// remotePayload wraps the inner payload in the guest escalation command
// (`doas sh -c '<inner>'`) when one is configured. The wrap is `doas sh -c`
// (not `doas <inner>`) so a compound inner command (cd/&&) is still
// interpreted by a shell, and env assignments apply inside the escalated shell.
function remotePayload(escalation: string, cmd: string[], workDir: string, env: string[]): string {
  const inner = buildRemoteCommand(cmd, workDir, env);
  if (escalation !== "") {
    return escalation + " sh -c " + quoteArg(inner);
  }
  return inner;
}

// sshArgv assembles the ssh(1) argument vector. The remote payload is a single
// argument; ssh concatenates its arguments and hands the result to the remote
// user's login shell, so a payload containing && or ; is still interpreted
// remotely (as intended) but never by the local shell.
function sshArgv(
  ip: string,
  port: number,
  user: string,
  keyPath: string,
  payload: string,
  connectTimeout: number,
): string[] {
  const args = [
    "ssh",
    "-o", "StrictHostKeyChecking=no",
    "-o", "UserKnownHostsFile=/dev/null",
    "-o", "BatchMode=yes",
    "-o", "ConnectTimeout=" + connectTimeout,
    "-o", "LogLevel=ERROR",
  ];
  if (keyPath !== "") {
    args.push("-i", keyPath);
  }
  args.push("-p", String(port), user + "@" + ip, payload);
  return args;
}

// isFatalSSHProbeError reports whether a failed readiness probe failed for a
// reason retrying cannot fix: SSH rejected the key, or the guest escalation
// command (doas/sudo) refused. Transient conditions ("connection refused") keep
// being retried.
function isFatalSSHProbeError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  return (
    s.indexOf("permission denied (publickey") !== -1 ||
    s.indexOf("permission denied (keyboard-interactive") !== -1 ||
    s.indexOf("doas:") !== -1 ||
    s.indexOf("sudo:") !== -1 ||
    s.indexOf("operation not permitted") !== -1
  );
}

// handleFor builds the per-workspace handle. Beyond the four fixed fields it
// carries the SSH connection details (ip/port/key/escalation) that execArgs
// needs, the guest os so the handle reports the right package-manager OS, and
// the VM id, which is what identifies the VM's host-side tap(4) interface when
// the network is toggled (see setNetwork).
function handleFor(vmName: string, vmID: number, ip: string, workDir: string): Handle {
  const user = loginUser();
  const privilege: "root" | "user" = user === "root" ? "root" : "user";
  const escalation = user === "root" ? "" : guestEscalation();
  return {
    native_id: vmName,
    work_dir: workDir,
    username: user,
    privilege: privilege,
    os: guestOS(),
    vm_id: vmID,
    ip: ip,
    port: sshPort(),
    key_path: sshKey(),
    escalation: escalation,
  };
}

// arpHasAddress reports whether the host's ARP table contains an entry for
// exactly ip. `arp -an` prints one of two shapes depending on the OpenBSD
// version, and both must be understood or the readiness wait silently never
// succeeds and every provision dies on the boot timeout:
//
//	OpenBSD <= 7.5   ? (100.64.1.3) at 00:11:22:33:44:55 on vio0 expires in 1155 seconds
//	OpenBSD >= 7.6   100.64.1.3       00:11:22:33:44:55  tap0  17m0s
//
// (the newer form is a table under a "Host  Ethernet Address  Netif  Expire
// Flags" header, with no parentheses anywhere). A substring test would also
// match the entry for 100.64.1.30, and the guest address is 100.64.<vmID>.3, so
// .3 and .30 coexisting is routine — that would let a wait succeed against the
// wrong guest. Compare the address field exactly in either shape.
function arpHasAddress(stdout: string, ip: string): boolean {
  const lines = stdout.split("\n");
  for (const line of lines) {
    if (line.trim() === "") {
      continue;
    }
    // Table shape: the address is the first column. The header row's first
    // column is "Host", which is never an address we ask for.
    const fields = line.trim().split(/\s+/);
    if (fields[0] === ip) {
      return true;
    }
    // Classic shape: the address is the only parenthesised field.
    const re = /\(([^)]+)\)/g;
    let m: RegExpExecArray | null;
    while ((m = re.exec(line)) !== null) {
      if (m[1] === ip) {
        return true;
      }
    }
  }
  return false;
}

// waitForSSH polls until the guest at ip answers on SSH, or bootTimeout
// elapses. It proceeds in three stages so a failure is reported precisely: the
// address appearing in the ARP table, the TCP port opening, then a real SSH
// command succeeding (which also proves the key, login user, and guest
// escalation all work).
function waitForSSH(ip: string): void {
  const deadline = Date.now() + bootTimeoutMs();
  const port = sshPort();
  const user = loginUser();
  const key = sshKey();
  const escalation = user === "root" ? "" : guestEscalation();

  // Stage 1: the address must appear on the host's ARP table.
  for (;;) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for " + ip + " to appear in the ARP table");
    }
    const res = host.run(["arp", "-an"]);
    if (res.exit_code === 0 && arpHasAddress(str(res.stdout), ip)) {
      break;
    }
    host.sleep(2000);
  }

  // Stage 2: the SSH port must accept a TCP connection. host.net.tcpProbe
  // replaces nc(1) here: it needs no binary on the host, its timeout is a
  // number of milliseconds rather than an implementation-specific -w, and it
  // distinguishes "refused" from "unreachable" instead of collapsing both into
  // a non-zero exit code.
  for (;;) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for TCP " + ip + ":" + port + " to open");
    }
    if (host.net.tcpProbe(ip, port, { timeoutMs: 3000 }).open) {
      break;
    }
    host.sleep(2000);
  }

  // Stage 3: a real SSH command must succeed.
  const probePayload = remotePayload(escalation, ["true"], "", ["PATH=" + guestPath]);
  for (;;) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for SSH on " + ip + " to accept commands");
    }
    const res = host.run(sshArgv(ip, port, user, key, probePayload, probeTimeoutSec()));
    if (res.exit_code === 0) {
      return;
    }
    if (isFatalSSHProbeError(res.stderr)) {
      throw new Error("SSH to " + ip + " is reachable but the guest login/escalation is misconfigured: " + str(res.stderr).trim());
    }
    host.sleep(2000);
  }
}

// vmIsRunning asks `vmctl status` whether the named VM still exists. The exit
// status is not enough on its own (vmctl(8) exits non-zero for an empty table),
// so the table is parsed and the VM name is matched as a whole column.
function vmIsRunning(vmName: string): { known: boolean; running: boolean } {
  const res = host.run(escalate(["vmctl", "status"]));
  if (!vmctlStatusOk(res)) {
    return { known: false, running: false };
  }
  const out = str(res.stdout);
  const lines = out.split("\n");
  for (let i = 0; i < lines.length; i++) {
    const fields = lines[i].trim().split(/\s+/);
    if (fields.length >= 2 && fields[fields.length - 1] === vmName) {
      return { known: true, running: true };
    }
  }
  return { known: true, running: false };
}

// waitForVMGone polls vmctl(8) until the VM is absent. Stopping is
// asynchronous, so one immediate check is a race.
function waitForVMGone(vmName: string): { known: boolean; running: boolean } {
  const deadline = Date.now() + vmStopTimeoutMs();
  let last = { known: false, running: false };
  for (;;) {
    last = vmIsRunning(vmName);
    if (last.known && !last.running) {
      return last;
    }
    if (Date.now() > deadline) {
      return last;
    }
    host.sleep(500);
  }
}

// destroyVM force-stops a VM by name and removes its disk directory. It is
// idempotent: a VM that is already stopped or gone is not an error.
//
// The disk removal is gated on a verified stop. `vmctl stop` reporting a
// "not found"/"not running" stderr is not proof the VM is down — a wrapper or a
// disk-path problem produces the same words — and deleting the disk of a live VM
// destroys a running tenant.
function destroyVM(vmName: string): void {
  validateVMName(vmName);
  const stop = host.run(escalate(["vmctl", "stop", "-f", vmName]));
  if (stop.exit_code !== 0 && !isBenignVMError(stop.stderr)) {
    throw new Error("failed to stop VM " + vmName + ": " + stop.stderr);
  }
  const gone = waitForVMGone(vmName);
  if (!gone.known) {
    throw new Error("refusing to remove " + vmDiskDir(vmName) + ": could not confirm VM " + vmName + " stopped (vmctl status unavailable)");
  }
  if (gone.running) {
    throw new Error("refusing to remove " + vmDiskDir(vmName) + ": VM " + vmName + " is still running");
  }
  const rm = host.run(escalate(["rm", "-rf", vmDiskDir(vmName)]));
  if (rm.exit_code !== 0) {
    throw new Error("failed to remove VM disk directory " + vmDiskDir(vmName) + ": " + rm.stderr);
  }
}

const openbsdVMDPlugin: RuntimePlugin = {
  name: "openbsd-vmd",
  description: "OpenBSD vmd(8) virtual machines, driven through vmctl(8) and ssh(1)",
  version: "1.1.0",
  os: "openbsd",
  isolation: "vm",
  binaries: ["vmctl", "ssh", "arp", "ifconfig", "mkdir", "rm", "ls", "test", "doas", "sudo"],
  // The daemon reaches this runtime over ssh(1), so detaching the workspace
  // network also detaches the daemon's own control channel. Core therefore
  // reattaches the network around every transport operation; see
  // setNetwork below for what "attached" means on the host.
  transport_needs_network: true,
  // The only address a VM is probed at is its vmd(8) local interface,
  // 100.64.<id>.3 (see localNetworkPrefix). 100.64.0.0/10 is the whole CGNAT
  // block vmd allocates from, so this covers every VM id without naming one.
  net_allow: ["100.64.0.0/10"],
  options: [
    {
      flag: "openbsd-vm-root",
      type: "string",
      default: "/var/wsd/vms/openbsd",
      usage: "Directory under which each OpenBSD VM's disk directory is created",
    },
    {
      flag: "openbsd-master-image",
      type: "string",
      default: "",
      usage: "Path to the administrator-built golden qcow2 that workspaces are cloned from (default <vm-root>/disk-master.qcow2)",
    },
    {
      flag: "openbsd-memory",
      type: "string",
      default: "1G",
      usage: "Memory size passed to vmctl(8) -m for each VM, e.g. 1G",
    },
    {
      flag: "openbsd-processors",
      type: "int",
      default: "1",
      usage: "Number of processors passed to vmctl(8) -p for each VM (only passed when > 1)",
    },
    {
      flag: "openbsd-vm-stop-timeout",
      type: "int",
      default: "30",
      usage: "Seconds to wait for vmctl(8) to confirm a VM has stopped before refusing to delete its disk",
    },
    {
      flag: "openbsd-login-user",
      type: "string",
      default: "root",
      usage: "Guest account the daemon SSHes in as; use root or a dedicated user with doas/sudo",
    },
    {
      flag: "openbsd-ssh-key",
      type: "string",
      default: "/var/wsd/agent_ed25519",
      usage: "Host path to the SSH private key matching the public key baked into the master image",
    },
    {
      flag: "openbsd-ssh-port",
      type: "int",
      default: "22",
      usage: "Guest SSH port",
    },
    {
      flag: "openbsd-guest-os",
      type: "string",
      default: "openbsd",
      usage: "Operating system running inside the VM: openbsd, freebsd, or linux",
    },
    {
      flag: "openbsd-escalation-command",
      type: "string",
      default: "doas",
      usage: "Host privilege escalation command for vmctl(8)/rm, e.g. doas or sudo (empty runs directly)",
    },
    {
      flag: "openbsd-guest-escalation-command",
      type: "string",
      default: "doas",
      usage: "Privilege escalation command used inside the guest VM, e.g. doas or sudo (empty runs directly; ignored when the login user is root)",
    },
    {
      flag: "openbsd-boot-timeout",
      type: "duration",
      default: "5m",
      usage: "How long to wait for a freshly started VM to accept SSH",
    },
    {
      flag: "openbsd-ssh-probe-timeout",
      type: "duration",
      default: "20s",
      usage: "Bound on a single SSH readiness probe while waiting for a VM to boot",
    },
  ],

  init(): void {
    if (hostEscalation() === "") {
      return;
    }
    // One escalated call proves two things at once, so its failure is reported
    // as exactly that rather than as "the escalator is unavailable": the old
    // message sent an operator with a stopped vmd(8) hunting a doas.conf
    // problem. It is not split into two probes on purpose — the documented
    // doas.conf rule is narrow (`cmd rm`, `cmd vmctl`), so probing the escalator
    // with anything else would fail on a correctly configured host.
    const res = host.run(escalate(["vmctl", "log", "brief"]));
    if (res.exit_code !== 0) {
      throw new Error(
        "'" +
          hostEscalation() +
          " vmctl log brief' failed: " +
          str(res.stderr).trim() +
          " (either " +
          hostEscalation() +
          " is not permitted to run vmctl as root, or vmd(8) is not running; compare `doas vmctl status` as the daemon user)",
      );
    }
  },

  validate(): void {
    const key = sshKey();
    if (key === "") {
      throw new Error("openbsd VM ssh key path is required (-openbsd-ssh-key)");
    }
    if (host.run(["test", "-r", key]).exit_code !== 0) {
      throw new Error("openbsd VM ssh key " + key + " is not readable");
    }

    const master = masterImage();
    if (host.run(["test", "-f", master]).exit_code !== 0) {
      throw new Error("openbsd VM master image " + master + " is not a regular file");
    }
    if (host.run(["test", "-s", master]).exit_code !== 0) {
      throw new Error("openbsd VM master image " + master + " is empty");
    }

    const root = vmRoot();
    // validate() must not change the host, so the VM root is not created here:
    // a failed validation (a missing master image, a stopped vmd) used to leave
    // a new directory behind on every startup attempt. If the root is missing,
    // the nearest existing ancestor is checked for writability instead, which is
    // the property provisioning actually depends on.
    if (host.run(["test", "-d", root]).exit_code === 0) {
      if (host.run(["test", "-w", root]).exit_code !== 0) {
        throw new Error("openbsd VM root " + root + " is not writable");
      }
    } else {
      const parent = nearestExistingAncestor(root);
      if (parent === "") {
        throw new Error("openbsd VM root " + root + " does not exist and has no existing ancestor to create it in");
      }
      if (host.run(["test", "-w", parent]).exit_code !== 0) {
        throw new Error("openbsd VM root " + root + " does not exist and " + parent + " is not writable, so it cannot be created");
      }
    }

    // A harmless privileged query verifies both that escalation works and
    // that vmd(8) is up. vmctl(8) exits non-zero when there are no VMs to
    // list, which is the normal startup state; the table header's presence
    // proves the control connection worked.
    const status = host.run(escalate(["vmctl", "status"]));
    if (!vmctlStatusOk(status)) {
      throw new Error("vmctl status failed (is vmd(8) running, and is escalation configured?): " + status.stderr);
    }
  },

  provision(spec: ProvisionSpec): Handle {
    const workspaceID = str(spec.workspace_id);
    validateWorkspaceID(workspaceID);
    // Host-visible names come from instance_id, never from workspace_id: the VM
    // name and its disk directory are visible to every other tenant through
    // `vmctl status` and the vm root, and a workspace id is public.
    const instanceID = requireInstanceID(str(spec.instance_id));

    const vmName = vmNamePrefix + instanceID;
    const diskDir = vmDiskDir(vmName);
    const disk = diskPath(vmName);

    const mk = host.run(["mkdir", "-p", diskDir]);
    if (mk.exit_code !== 0) {
      throw new Error("failed to create VM directory " + diskDir + ": " + mk.stderr);
    }
    // Undo the disk directory if anything downstream fails.
    host.onFail(escalate(["rm", "-rf", diskDir]));

    // Copy-on-write clone of the golden image. -b (not -i) makes this
    // near-instant regardless of the master's size.
    const clone = host.run(escalate(["vmctl", "create", "-b", masterImage(), disk]));
    if (clone.exit_code !== 0) {
      throw new Error("failed to create VM disk from master " + masterImage() + ": " + clone.stderr);
    }
    // Undo the VM (if it gets started) before the disk removal above.
    host.onFail(escalate(["vmctl", "stop", "-f", vmName]));

    // Start with a local interface (-L) so vmd(8) runs DHCP and assigns a
    // predictable address derived from the VM ID. -B disk boots from the
    // cloned disk. -p is only passed when > 1 (OpenBSD 7.9 and earlier lack it).
    const startArgs = ["vmctl", "start", "-L", "-B", "disk", "-d", disk, "-m", memory()];
    if (processors() > 1) {
      startArgs.push("-p", String(processors()));
    }
    startArgs.push(vmName);
    const started = host.run(escalate(startArgs));
    if (started.exit_code !== 0) {
      throw new Error("failed to start VM " + vmName + ": " + started.stderr);
    }

    // vmctl(8) prints "started vm N successfully" on stderr, not stdout, so
    // the VM ID is parsed from the combined output (the native provisioner
    // read CombinedOutput for the same reason).
    const vmID = parseVMID(str(started.stdout) + "\n" + str(started.stderr));
    const ip = localGuestIP(vmID);

    waitForSSH(ip);

    return handleFor(vmName, vmID, ip, spec.work_dir);
  },

  destroy(handle: Handle): void {
    destroyVM(str(handle.native_id));
  },

  destroyByID(id: string): void {
    destroyVM(id);
  },

  // There is deliberately no destroyWorkspaceByID: the VM name is derived from
  // instance_id, which is random and independent of the workspace id, so it
  // cannot be recomputed from a workspace id. Core reaches the VM through the
  // state file (destroy/destroyByID) and, for a leftover with no state entry,
  // through cleanupOrphans.

  recover(nativeID: string, workDir: string): Handle {
    validateVMName(nativeID);
    if (host.run(["test", "-d", vmDiskDir(nativeID)]).exit_code !== 0) {
      throw new Error("VM " + nativeID + " not found");
    }
    // The guest address derives from the numeric vmd(8) ID, which is assigned
    // at start time and is not part of the VM name; query the running table.
    const status = host.run(escalate(["vmctl", "status"]));
    if (!vmctlStatusOk(status)) {
      throw new Error("failed to query vmctl status for VM " + nativeID + ": " + status.stderr);
    }
    const vmID = parseVMIDByName(str(status.stdout), nativeID);
    const ip = localGuestIP(vmID);
    return handleFor(nativeID, vmID, ip, workDir);
  },

  cleanupOrphans(keep: string[]): number {
    const root = vmRoot();
    const ls = host.run(["ls", "-1", root]);
    if (ls.exit_code !== 0) {
      return 0;
    }
    const keepSet: Record<string, boolean> = {};
    for (const name of keep) {
      keepSet[name] = true;
    }
    let removed = 0;
    const lines = str(ls.stdout).split("\n");
    for (const raw of lines) {
      const name = raw.trim();
      if (name.indexOf(vmNamePrefix) !== 0 || keepSet[name]) {
        continue;
      }
      // `name` is `ls` output, not a value we generated. Validate it with the
      // same rules destroy() uses before it becomes an rm -rf path and a vmctl
      // argument, so this path cannot be weaker than its sibling.
      try {
        validateVMName(name);
      } catch (e) {
        host.log(1, "openbsd-vmd: skipping unparseable directory name " + JSON.stringify(name) + " in " + root);
        continue;
      }
      // Not one of ours (no per-workspace disk); leave it alone.
      if (host.run(["test", "-f", root + "/" + name + "/" + diskFileName]).exit_code !== 0) {
        continue;
      }
      // Reuse the same verified stop-then-remove path destroy() takes, so this
      // sweep cannot be weaker than its sibling: it used to discard the stop
      // result and rm -rf regardless, and to swallow a failed removal silently.
      try {
        destroyVM(name);
        removed++;
      } catch (e) {
        host.log(1, "openbsd-vmd: cleanupOrphans failed for " + name + ": " + str(e));
      }
    }
    return removed;
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], _opts: ExecArgsOptions): string[] {
    const fullEnv = ["PATH=" + guestPath].concat(env || []);
    const payload = remotePayload(str(handle.escalation), cmd, workDir, fullEnv);
    return sshArgv(str(handle.ip), num(handle.port, sshPort()), str(handle.username), str(handle.key_path), payload, 55);
  },

  // setNetwork takes the VM's network away by taking its host-side tap(4)
  // interface down. That is the host side of the link, so it needs nothing from
  // the guest and is reversible in the other direction — bringing the guest's
  // own interface down would be a one-way trip, because re-enabling it would
  // have to travel over the network that was just cut. vmctl(8) sanctions this
  // explicitly: "Any valid host-side interface configuration may be performed
  // on these tap interfaces". A link that is down drops the connections that are
  // already open, which is what "the task is finished" has to mean.
  setNetwork(handle: Handle, enabled: boolean): void {
    const vmName = str(handle.native_id);
    validateVMName(vmName);
    const vmID = vmIDFor(handle);
    const taps = hostTapsFor(vmID, vmName);
    if (taps.length === 0) {
      throw new Error(
        "no host tap interface labelled " + JSON.stringify("vm" + vmID + "-if*-" + vmName) +
          " for VM " + vmName + ": was it started without a local interface (-L)?",
      );
    }
    const state = enabled ? "up" : "down";
    for (const tap of taps) {
      const res = host.run(escalate(["ifconfig", tap, state]));
      if (res.exit_code !== 0) {
        throw new Error("failed to set " + tap + " " + state + " for VM " + vmName + ": " + res.stderr);
      }
    }
  },
};

module.exports = openbsdVMDPlugin;
