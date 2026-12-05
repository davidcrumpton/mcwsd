/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * illumos / OpenIndiana zones runtime plugin: provisions each workspace as a
 * zone driven entirely through zonecfg(8), zoneadm(8), zlogin(1), and
 * dladm(8). This is the port of the former native zones.ZonesProvisioner and
 * zones.ZonesExecTransport.
 *
 * A workspace gets its own zone named wsd-<workspace-id>, either installed from
 * the ipkg brand or cloned from a golden zone, then booted and reached through
 * zlogin. Shared-IP zones share the global zone's stack; exclusive-IP zones get
 * a dedicated VNIC and run DHCP or static addressing inside the zone.
 *
 * Options (the former --zones-* flags):
 *   --zones-zonepath / --zones-brand / --zones-base-zone
 *   --zones-network-mode / --zones-interface / --zones-ip-address / --zones-defrouter
 *   --ip-base-network / --ip-pool-size   reserved: shared IP pool (core-owned)
 *   --zones-dns-servers
 *   --zones-escalation                  host escalator (pfexec/sudo/doas, "" = direct)
 *   --zones-boot-timeout / --zones-poll-interval  readiness bounds
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

// num accepts a number or a numeric string, and falls back to `def` only when
// the value is neither. Durations arrive as float64 seconds from the option
// binder; reading only `typeof v === "number"` would make a string-typed
// default silently collapse to the built-in default (a boot timeout of 0, for
// instance, which would make readiness polling give up immediately).
function num(v: unknown, def: number): number {
  if (typeof v === "number") {
    return isFinite(v) ? v : def;
  }
  if (typeof v === "string") {
    const s = v.trim();
    if (s !== "") {
      const n = Number(s);
      if (isFinite(n)) {
        return n;
      }
    }
  }
  return def;
}

// --- constants (mirroring the native provisioner/transport) ---

const zonesPath = "/usr/sbin:/usr/bin:/sbin:/bin:/usr/local/sbin:/usr/local/bin";
// pkg(1) exits 4 ("no changes were made - nothing to do") when the packages are
// already present, which is the normal case on a golden zone. Left unhandled it
// short-circuited the && chain, so the safe.directory configuration never ran
// and every provision logged "bootstrap failed (exit 4)". The --add is guarded
// so repeated provisions do not pile up duplicate entries.
const bootstrapScript =
  "(pkg install git system/ca-certificates || [ $? -eq 4 ]) && " +
  "{ git config --system --get-all safe.directory 2>/dev/null | grep -qxF '*' || " +
  "git config --system --add safe.directory '*'; }";
const zoneNamePrefix = "wsd-";
const defaultBrand = "ipkg";
const defaultBrandDir = "/usr/lib/brand";

const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;
const ipv4RE = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;

// --- options ---

function zonepath(): string {
  return str(host.options["zones-zonepath"]);
}
function brand(): string {
  // brand reaches zonecfg as a bare token (`set brand=<value>`) and a
  // filesystem path (the pkgcreatezone installer), so it is validated here
  // rather than trusted from the option.
  return validateZonecfgName("zones brand", str(host.options["zones-brand"]) || defaultBrand);
}
function baseZone(): string {
  // Likewise for the golden zone name, which becomes `create -t <value>`,
  // `zoneadm clone <value>` and a ZFS dataset path.
  const value = str(host.options["zones-base-zone"]);
  return value === "" ? "" : validateZonecfgName("zones base zone", value);
}
function networkMode(): string {
  return str(host.options["zones-network-mode"]) || "shared";
}
function iface(): string {
  return str(host.options["zones-interface"]);
}
function ipAddress(): string {
  return str(host.options["zones-ip-address"]);
}
function defRouter(): string {
  return str(host.options["zones-defrouter"]);
}
function ipBaseNetwork(): string {
  return str(host.options["ip-base-network"]);
}
function ipPoolSize(): number {
  return num(host.options["ip-pool-size"], 0);
}
function hasIPPool(): boolean {
  return ipBaseNetwork() !== "" && ipPoolSize() > 0;
}
function dnsServers(): string[] {
  return str(host.options["zones-dns-servers"])
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}
function escalationCommand(): string {
  return str(host.options["zones-escalation"]);
}
// Durations arrive as seconds (float64) from the option binder.
function bootTimeoutMs(): number {
  return num(host.options["zones-boot-timeout"], 300) * 1000;
}
function pollIntervalMs(): number {
  return num(host.options["zones-poll-interval"], 2) * 1000;
}

// escalatorArgv splits --zones-escalation into argv. "pfexec -a" is a command
// plus a flag, not a single binary whose name contains a space: prepending it
// whole produced an argv[0] that cannot exist, and the failure surfaced as
// "the privilege escalator is unavailable" rather than as the config mistake it
// is. The value is operator-supplied, so splitting on whitespace is enough;
// there is no quoting syntax to honour.
function escalatorArgv(): string[] {
  const esc = escalationCommand();
  if (esc === "") {
    return [];
  }
  return esc.split(/\s+/).filter((part) => part !== "");
}

// escalate prepends the host escalator (pfexec/sudo/doas) to a host argv.
function escalate(argv: string[]): string[] {
  return escalatorArgv().concat(argv);
}

function zonePathFor(zoneName: string): string {
  return zonepath() + "/" + zoneName;
}

// --- IP / address validation (goja has no net.ParseIP) ---

function isIPv4(addr: string): boolean {
  const m = ipv4RE.exec(addr);
  if (!m) return false;
  for (let i = 1; i <= 4; i++) {
    const n = parseInt(m[i], 10);
    if (n < 0 || n > 255) return false;
  }
  return true;
}

function isCIDRIPv4(addr: string): boolean {
  const slash = addr.indexOf("/");
  if (slash < 0) return false;
  const ip = addr.slice(0, slash);
  const prefix = addr.slice(slash + 1);
  if (!/^\d{1,2}$/.test(prefix)) return false;
  const p = parseInt(prefix, 10);
  if (p < 0 || p > 32) return false;
  return isIPv4(ip);
}

function validateAddress(addr: string, requireCIDR: boolean): void {
  if (requireCIDR) {
    if (!isCIDRIPv4(addr)) {
      throw new Error("invalid zones IPv4 address " + JSON.stringify(addr) + " (want address/prefix)");
    }
    return;
  }
  if (isCIDRIPv4(addr)) return;
  if (!isIPv4(addr)) {
    throw new Error("invalid zones IPv4 address " + JSON.stringify(addr));
  }
}

function validateRouter(router: string): void {
  if (!isIPv4(router)) {
    throw new Error("invalid zones default router " + JSON.stringify(router));
  }
}

function validateDNSServers(): void {
  for (const server of dnsServers()) {
    if (!isIPv4(server)) {
      throw new Error("invalid zones DNS server IP " + JSON.stringify(server));
    }
  }
}

// --- validation ---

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
// plugin creates (zone, ZFS dataset, VNIC, host workspace directory) is derived
// from it rather than from the workspace id, which is public and enumerable via
// `zoneadm list` and the zonepath.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("zones requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (value.indexOf("..") !== -1 || value.indexOf("/") !== -1 || value.indexOf("\\") !== -1 || !safeNameRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

function validateZoneName(name: string): void {
  if (str(name).trim() === "") {
    throw new Error("zone name is required");
  }
  if (name.indexOf(zoneNamePrefix) !== 0) {
    throw new Error("zone name " + JSON.stringify(name) + " must start with " + JSON.stringify(zoneNamePrefix));
  }
  if (name.indexOf("..") !== -1 || name.indexOf("/") !== -1 || name.indexOf("\\") !== -1 || !safeNameRE.test(name)) {
    throw new Error("invalid zone name " + JSON.stringify(name));
  }
}

function validateZonePath(path: string): void {
  if (str(path).trim() === "") {
    throw new Error("zones zonepath is required (-zones-zonepath)");
  }
  if (path.indexOf("/") !== 0) {
    throw new Error("zones zonepath " + JSON.stringify(path) + " must be absolute");
  }
  if (path === "/") {
    throw new Error("refusing to use / as the zones zonepath");
  }
}

function validateInterfaceName(ifaceName: string): void {
  if (str(ifaceName).trim() === "") {
    throw new Error("zones network interface is required (-zones-interface)");
  }
  if (ifaceName.indexOf("..") !== -1 || /[\/\\ ]/.test(ifaceName) || !safeNameRE.test(ifaceName)) {
    throw new Error("invalid zones network interface " + JSON.stringify(ifaceName));
  }
}

function validateConfig(): void {
  validateZonePath(zonepath());
  const mode = networkMode();
  if (mode !== "shared" && mode !== "exclusive") {
    throw new Error("unsupported zones network mode " + JSON.stringify(mode) + " (want shared or exclusive)");
  }
  const base = ipBaseNetwork();
  const size = ipPoolSize();
  if ((base === "") !== (size === 0)) {
    throw new Error("zones IP base network and pool size must be set together");
  }
  if (base !== "") {
    if (!isCIDRIPv4(base)) {
      throw new Error("invalid zones IP base network " + JSON.stringify(base));
    }
    if (size < 1) {
      throw new Error("zones IP pool size must be positive, got " + size);
    }
  }
  validateDNSServers();
}

// --- zonecfg helpers ---

// controlCharsRE matches C0 controls and DEL. None of the values zonecfg is fed
// can legitimately contain one, and a newline is the dangerous case: `zonecfg
// -f` is line-oriented, so an embedded newline ends the current directive and
// the next line is parsed as a fresh subcommand (`add fs` of "/", `set brand=`,
// ...). Quoting does not help — the quote is just a character inside a token
// that the parser has already split on the newline.
const controlCharsRE = /[\u0000-\u001f\u007f]/;

function zonecfgValue(value: string): string {
  if (value === "") {
    return '""';
  }
  if (controlCharsRE.test(value)) {
    throw new Error("refusing to write a zonecfg value containing a control character: " + JSON.stringify(value));
  }
  if (!/[\s"'\\;]/.test(value)) {
    return value;
  }
  const escaped = value.replace(/\\/g, "\\\\").replace(/"/g, '\\"');
  return '"' + escaped + '"';
}

// validateZonecfgName checks a value that zonecfg receives as a bare token
// (brand, base zone). It cannot be quoted, so it is restricted to the same
// character set as a zone name.
function validateZonecfgName(kind: string, value: string): string {
  if (str(value).trim() === "") {
    throw new Error(kind + " is required");
  }
  if (value.indexOf("..") !== -1 || /[\/\\]/.test(value) || controlCharsRE.test(value) || !safeNameRE.test(value)) {
    throw new Error("invalid " + kind + " " + JSON.stringify(value));
  }
  return value;
}

interface zoneConfig {
  name: string;
  zonePath: string;
  brand: string;
  baseZone: string;
  networkMode: string;
  physical: string;
  address: string;
  defRouter: string;
  workDir: string;
  workspaceHostDir: string;
  cacheMountPath: string;
  removeNet: boolean;
  removeFS: boolean;
}

function buildZoneConfig(c: zoneConfig): string {
  const lines: string[] = [];
  if (c.baseZone !== "") {
    lines.push("create -t " + zonecfgValue(c.baseZone));
    if (c.removeNet) lines.push("remove net");
    if (c.removeFS) lines.push("remove fs");
  } else {
    lines.push("create");
    lines.push("set brand=" + zonecfgValue(c.brand));
  }
  lines.push(
    "set zonepath=" + zonecfgValue(c.zonePath),
    "set autoboot=false",
    "set ip-type=" + c.networkMode,
    "add net",
    "set physical=" + zonecfgValue(c.physical),
  );
  if (c.networkMode === "shared" && c.address !== "") {
    lines.push("set address=" + zonecfgValue(c.address));
    if (c.defRouter !== "") {
      lines.push("set defrouter=" + zonecfgValue(c.defRouter));
    }
  }
  lines.push("end");

  if (c.workspaceHostDir !== "" && c.workDir !== "") {
    lines.push(
      "add fs",
      "set dir=" + zonecfgValue(c.workDir),
      "set special=" + zonecfgValue(c.workspaceHostDir),
      "set type=lofs",
      "set options=rw",
      "end",
    );
  }
  if (c.cacheMountPath !== "") {
    lines.push(
      "add fs",
      "set dir=/cache",
      "set special=" + zonecfgValue(c.cacheMountPath),
      "set type=lofs",
      "set options=rw",
      "end",
    );
  }
  lines.push("verify", "commit");
  return lines.join("\n") + "\n";
}

// --- VNIC naming ---

// fnv1a32 is FNV-1a performed exactly. The original port wrote
// `h = (h * 0x01000193) >>> 0`, which is not FNV-1a at all: the product of a
// 32-bit h and the 24-bit prime reaches 2^56, past float64's 53-bit mantissa,
// so the low bits were rounded away (for h = 0xffffffff the exact product ends
// in ...677, the float64 version in ...680 — every input differed).
// Math.imul does the 32-bit multiply exactly.
function fnv1a32(s: string, seed: number): number {
  let h = seed >>> 0;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h >>> 0;
}

// fmix32 is the murmur3 finaliser. Raw FNV state has weak low bits, so taking a
// prefix of it keeps a biased subset; avalanching first makes every prefix
// usable, which is what lets the digest be truncated safely.
function fmix32(h: number): number {
  h = h >>> 0;
  h ^= h >>> 16;
  h = Math.imul(h, 0x85ebca6b) >>> 0;
  h ^= h >>> 13;
  h = Math.imul(h, 0xc2b2ae35) >>> 0;
  h ^= h >>> 16;
  return h >>> 0;
}

function hex8(n: number): string {
  return ("00000000" + n.toString(16)).slice(-8);
}

// stableDigest16 returns 16 hex characters (64 bits) used as the VNIC name
// suffix, where a collision would make `dladm create-vnic`/`delete-vnic`
// operate on another zone's link. 64 bits is already above the 48-bit entropy
// of the workspace id it is derived from (collisions ~2.7e-12 at 10,000
// workspaces), so the width is adequate; only the mixing needed fixing. The
// result fits dladm's 32-character link-name limit (one letter plus 16 hex).
function stableDigest16(s: string): string {
  const a = fmix32(fnv1a32(s, 0x811c9dc5));
  const b = fmix32(fnv1a32(s, 0x9e3779b9) ^ a);
  return hex8(a) + hex8(b);
}

function validDladmLinkName(name: string): boolean {
  if (name === "" || name.length >= 32) return false;
  if (name[0] >= "0" && name[0] <= "9") return false;
  const last = name[name.length - 1];
  if (last < "0" || last > "9") return false;
  let i = name.length - 1;
  while (i >= 0 && name[i] >= "0" && name[i] <= "9") i--;
  if (name.length - 1 - i > 1 && name[i + 1] === "0") return false;
  for (let j = 0; j < name.length; j++) {
    const ch = name[j];
    if ((ch >= "a" && ch <= "z") || (ch >= "A" && ch <= "Z") ||
      (ch >= "0" && ch <= "9") || ch === "_" || ch === ".") {
      continue;
    }
    return false;
  }
  return true;
}

// vnicNameForZone derives a stable, short VNIC name that always satisfies
// dladm_valid_linkname(3DADM): under 32 chars, not starting with a digit, and
// ending in a number without a leading zero.
function vnicNameForZone(zoneName: string): string {
  let base = zoneName.replace(/-/g, "");
  if (base.length > 20) {
    base = "z" + stableDigest16(zoneName);
  }
  if (!validDladmLinkName(base)) {
    base = base.replace(/[0-9]+$/, "") + "0";
  }
  return base;
}

// --- command helpers ---

function isBenignZoneError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  if (s.indexOf("executable file not found") !== -1) {
    return false;
  }
  // "must be mounted before unmount" is what zoneadm(1) says after a halt (the
  // root is already unmounted), so a plain destroy used to log a warning on
  // every workspace teardown and bury real problems in the noise.
  const markers = ["not found", "no such zone", "does not exist", "not installed", "not running", "already stopped", "already halted", "is not configured", "must be mounted before unmount", "not mounted"];
  for (const marker of markers) {
    if (s.indexOf(marker) !== -1) return true;
  }
  return false;
}

function quoteArg(arg: string): string {
  if (arg === "") {
    return "''";
  }
  if (!/[\s"'\\$&|;<>()*?[\]{}!#~`]/.test(arg)) {
    return arg;
  }
  return "'" + arg.replace(/'/g, "'\\''") + "'";
}

// stripLeading removes leading slashes so a jail/zone-relative path can be
// joined onto a root.
function stripLeading(p: string): string {
  let out = p;
  while (out.indexOf("/") === 0) out = out.slice(1);
  return out;
}

// cleanAbsPath mirrors filepath.Clean("/"+workDir): an absolute, cleaned path.
function cleanAbsPath(p: string): string {
  let out = "/" + stripLeading(p);
  out = out.replace(/\/+/g, "/");
  if (out.length > 1 && out.slice(-1) === "/") out = out.slice(0, -1);
  return out;
}

function isDir(path: string): boolean {
  return host.run(["test", "-d", path]).exit_code === 0;
}

// --- zone lifecycle primitives ---

function globalZonePrimaryIPv4(): string {
  const res = host.run(escalate(["ipadm", "show-addr", "-p", "-o", "addr"]));
  if (res.exit_code !== 0) {
    throw new Error("failed to determine the global zone IPv4 address; pass --zones-ip-address: " + res.stderr);
  }
  for (const raw of res.stdout.split("\n")) {
    const line = raw.trim();
    if (line === "" || line.indexOf("127.") === 0) continue;
    const slash = line.indexOf("/");
    const ipStr = slash >= 0 ? line.slice(0, slash) : line;
    if (!isIPv4(ipStr)) continue;
    return line;
  }
  throw new Error("could not determine the global zone IPv4 address; pass --zones-ip-address");
}

function validateInterfaceExists(ifaceName: string): void {
  const res = host.run(escalate(["dladm", "show-link", "-p", "-o", "link"]));
  if (res.exit_code !== 0) {
    throw new Error("failed to list data links: " + res.stderr);
  }
  const links: string[] = [];
  for (const line of res.stdout.split("\n")) {
    const l = line.trim();
    if (l === "") continue;
    links.push(l);
    if (l === ifaceName) return;
  }
  throw new Error("zones interface " + JSON.stringify(ifaceName) + " does not exist; available data links: " + links.join(", ") + " (find it with 'dladm show-phys')");
}

function ensureVNIC(uplink: string, vnic: string): void {
  const list = host.run(escalate(["dladm", "show-vnic", "-p", "-o", "link"]));
  if (list.exit_code === 0) {
    for (const line of list.stdout.split("\n")) {
      if (line.trim() === vnic) return;
    }
  }
  const create = host.run(escalate(["dladm", "create-vnic", "-l", uplink, vnic]));
  if (create.exit_code !== 0) {
    if (create.stderr.toLowerCase().indexOf("already exists") !== -1) return;
    throw new Error("failed to create VNIC " + vnic + " on " + uplink + ": " + create.stderr);
  }
}

function deleteVNIC(vnic: string): void {
  if (vnic === "") return;
  const res = host.run(escalate(["dladm", "delete-vnic", vnic]));
  if (res.exit_code !== 0 && !isBenignZoneError(res.stderr)) {
    throw new Error("failed to delete VNIC " + vnic + ": " + res.stderr);
  }
}

function deleteZoneConfig(zoneName: string): void {
  host.run(escalate(["zonecfg", "-z", zoneName, "delete", "-F"]));
}

function zoneHasResource(zoneName: string, resType: string): boolean {
  const res = host.run(escalate(["zonecfg", "-z", zoneName, "info", resType]));
  if (res.exit_code !== 0) {
    throw new Error("failed to inspect zone " + zoneName + " resources: " + res.stderr);
  }
  return res.stdout.trim() !== "";
}

// applyZoneConfig writes a zonecfg script and runs `zonecfg -f` on it as root.
//
// The file must not be reachable by any other local account on the zone host:
// this runtime's isolation model is one local account per workspace, so every
// other tenant is an unprivileged local user who can write to /tmp. A fixed
// name there ("/tmp/wsd-zonecfg-wsd-<id>", with an enumerable id) let such a
// user pre-create the file, or win the race between the write and the escalated
// zonecfg, and have root parse attacker-chosen directives — `add fs` of "/",
// `set brand=`, ... The write itself is unprivileged, so it cannot defend
// against a hostile directory.
//
// Instead: create a fresh directory whose name is 128 bits of randomness, mode
// 0700, owned by the daemon. `mkdir` without -p fails if the path already
// exists (including as a symlink), so losing a race means refusing, never
// reusing someone else's directory. Everything below it is then writable only
// by the daemon and root.
function applyZoneConfig(zoneName: string, script: string): void {
  const dir = "/tmp/wsd-zonecfg-" + host.crypto.randomBytes(16);
  const mk = host.run(["mkdir", "-m", "700", dir]);
  if (mk.exit_code !== 0) {
    throw new Error("failed to create a private zonecfg directory " + dir + ": " + str(mk.stderr).trim());
  }
  // Whatever happens next, the directory does not outlive this call.
  host.onFail(["rm", "-rf", dir]);

  const path = dir + "/zonecfg";
  const write = host.run(["tee", path], { stdin: script });
  if (write.exit_code !== 0) {
    host.run(["rm", "-rf", dir]);
    throw new Error("failed to write temporary zonecfg file");
  }
  const res = host.run(escalate(["zonecfg", "-z", zoneName, "-f", path]));
  host.run(["rm", "-rf", dir]);
  if (res.exit_code !== 0) {
    throw new Error("zonecfg failed for " + zoneName + ": " + res.stderr);
  }
}

function ensureZoneMountPoints(zonePath: string, workDir: string, cacheMountPath: string): void {
  const root = zonePath + "/root";
  const dirs: string[] = [];
  if (workDir !== "") dirs.push(cleanAbsPath(workDir));
  if (cacheMountPath !== "") dirs.push("/cache");
  if (dirs.length === 0) return;
  const res = host.run(escalate(["chroot", root, "/usr/bin/mkdir", "-p"].concat(dirs)));
  if (res.exit_code !== 0) {
    throw new Error("failed to create zone mount points: " + res.stderr);
  }
}

function resolvConf(): string {
  const servers = dnsServers();
  if (servers.length > 0) {
    let content = "";
    for (const server of servers) content += "nameserver " + server + "\n";
    return content;
  }
  const res = host.run(["cat", "/etc/resolv.conf"]);
  if (res.exit_code !== 0) {
    throw new Error("failed to read host resolver configuration: " + res.stderr);
  }
  return res.stdout;
}

function writeZoneResolvConf(zonePath: string): void {
  const data = resolvConf();
  const root = zonePath + "/root";
  const res = host.run(escalate(["chroot", root, "/bin/sh", "-c", "umask 022; /usr/bin/mkdir -p /etc; printf '%s' \"$1\" > /etc/resolv.conf", "mcwsd-dns", data]));
  if (res.exit_code !== 0) {
    throw new Error("failed to write zone resolver configuration: " + res.stderr);
  }
}

function configureExclusiveNetwork(zoneName: string, vnic: string, address: string, router: string): void {
  let script = "ipadm show-if " + vnic + " >/dev/null 2>&1 || ipadm create-ip " + vnic + "; ";
  if (address === "") {
    script += "ipadm show-addr " + vnic + "/v4 >/dev/null 2>&1 || ipadm create-addr -T dhcp " + vnic + "/v4";
  } else {
    script += "ipadm show-addr " + vnic + "/v4 >/dev/null 2>&1 || ipadm create-addr -T static -a " + address + " " + vnic + "/v4";
    if (router !== "") {
      script += "; route -p add default " + router + " 2>/dev/null || true";
    }
  }
  script += "; ifconfig " + vnic + " up";

  const deadline = Date.now() + bootTimeoutMs();
  let lastErr = "";
  for (;;) {
    const res = host.run(escalate(["zlogin", zoneName, "sh", "-c", quoteArg(script)]));
    if (res.exit_code === 0) return;
    lastErr = res.stderr;
    if (Date.now() > deadline) break;
    host.sleep(pollIntervalMs());
  }
  throw new Error("failed to configure exclusive networking in zone " + zoneName + ": " + lastErr);
}

function zoneState(zoneName: string): string {
  const res = host.run(escalate(["zoneadm", "list", "-pc"]));
  if (res.exit_code !== 0) {
    throw new Error(res.stderr);
  }
  for (const line of res.stdout.split("\n")) {
    const fields = line.split(":");
    if (fields.length >= 3 && fields[1] === zoneName) {
      return fields[2];
    }
  }
  throw new Error("zone " + zoneName + " not found");
}

// extractZoneIPv4 returns the address a zone is configured with, so a recovered
// zone can re-register it in the shared pool. Shared-IP zones carry the address
// in the zonecfg net resource; exclusive-IP zones configure it inside the zone,
// so ask the zone's ipadm. Returns "" when no static address is configured.
function extractZoneIPv4(zoneName: string): string {
  const cfg = host.run(escalate(["zonecfg", "-z", zoneName, "info", "net"]));
  if (cfg.exit_code === 0) {
    const m = /address:\s*([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)/.exec(str(cfg.stdout));
    if (m) {
      return m[1];
    }
  }
  if (networkMode() === "exclusive") {
    const vnic = vnicNameForZone(zoneName);
    const addr = host.run(escalate(["zlogin", zoneName, "ipadm", "show-addr", "-p", "-o", "addr", vnic + "/v4"]));
    if (addr.exit_code === 0) {
      for (const raw of str(addr.stdout).split("\n")) {
        let line = raw.trim();
        const slash = line.indexOf("/");
        if (slash >= 0) {
          line = line.slice(0, slash);
        }
        if (isIPv4(line)) {
          return line;
        }
      }
    }
  }
  return "";
}

function waitForZoneReady(zoneName: string): void {
  const deadline = Date.now() + bootTimeoutMs();
  let lastErr = "";
  for (;;) {
    try {
      const state = zoneState(zoneName);
      if (state === "running") {
        const res = host.run(escalate(["zlogin", zoneName, "true"]));
        if (res.exit_code === 0) return;
        lastErr = res.stderr;
      }
    } catch (e) {
      lastErr = str(e);
    }
    if (Date.now() > deadline) {
      if (lastErr !== "") {
        throw new Error("timed out waiting for zone " + zoneName + " to accept zlogin: " + lastErr + " (a golden zone that completed sysding is recommended)");
      }
      throw new Error("timed out waiting for zone " + zoneName + " to become ready (first boot may be waiting on sysding; use a golden zone for unattended provisioning)");
    }
    host.sleep(pollIntervalMs());
  }
}

function unmountZoneRoot(zoneName: string): void {
  const root = zonePathFor(zoneName) + "/root";
  host.run(escalate(["umount", root]));
}

function destroyCloneSnapshot(zoneName: string): void {
  const golden = zonePathFor(baseZone()).replace(/^\//, "");
  const res = host.run(escalate(["zfs", "list", "-H", "-t", "snapshot", "-o", "name", "-r", golden]));
  if (res.exit_code !== 0) return;
  const prefix = zoneName + "_snap";
  for (const line of res.stdout.split("\n")) {
    const l = line.trim();
    const at = l.lastIndexOf("@");
    if (at < 0 || !l.slice(at + 1).startsWith(prefix)) continue;
    host.run(escalate(["zfs", "destroy", l]));
  }
}

function destroyZoneDatasets(zoneName: string): void {
  const dataset = zonePathFor(zoneName).replace(/^\//, "");
  host.run(escalate(["zfs", "destroy", "-r", dataset]));
  if (baseZone() !== "") {
    destroyCloneSnapshot(zoneName);
  }
}

function cleanupFailedProvision(zoneName: string): void {
  host.run(escalate(["zoneadm", "-z", zoneName, "halt"]));
  host.run(escalate(["zoneadm", "-z", zoneName, "unmount"]));
  unmountZoneRoot(zoneName);
  host.run(escalate(["zoneadm", "-z", zoneName, "uninstall", "-F"]));
  host.run(escalate(["zonecfg", "-z", zoneName, "delete", "-F"]));
  destroyZoneDatasets(zoneName);
  // Return the pooled address even though this provision never completed;
  // otherwise every failed attempt permanently burns one pool slot.
  host.ipam.release(zoneName.replace(/^wsd-/, ""));
  if (networkMode() === "exclusive") {
    try {
      deleteVNIC(vnicNameForZone(zoneName));
    } catch (e) {
      host.log(1, "failed to delete VNIC for zone " + zoneName + ": " + str(e));
    }
  }
}

function destroyZone(zoneName: string): void {
  validateZoneName(zoneName);

  const halt = host.run(escalate(["zoneadm", "-z", zoneName, "halt"]));
  if (halt.exit_code !== 0 && !isBenignZoneError(halt.stderr)) {
    host.log(1, "halt zone " + zoneName + " reported: " + halt.stderr + " (continuing)");
  }
  const unmount = host.run(escalate(["zoneadm", "-z", zoneName, "unmount"]));
  if (unmount.exit_code !== 0 && !isBenignZoneError(unmount.stderr)) {
    host.log(1, "unmount zone " + zoneName + " reported: " + unmount.stderr + " (continuing)");
  }
  unmountZoneRoot(zoneName);

  const uninstall = host.run(escalate(["zoneadm", "-z", zoneName, "uninstall", "-F"]));
  if (uninstall.exit_code !== 0 && !isBenignZoneError(uninstall.stderr)) {
    throw new Error("failed to uninstall zone " + zoneName + ": " + uninstall.stderr);
  }
  const del = host.run(escalate(["zonecfg", "-z", zoneName, "delete", "-F"]));
  if (del.exit_code !== 0 && !isBenignZoneError(del.stderr)) {
    throw new Error("failed to delete zone configuration " + zoneName + ": " + del.stderr);
  }

  destroyZoneDatasets(zoneName);

  if (networkMode() === "exclusive") {
    try {
      deleteVNIC(vnicNameForZone(zoneName));
    } catch (e) {
      host.log(1, "failed to delete VNIC for zone " + zoneName + ": " + str(e));
    }
  }

  // Free the pooled address so a later provision can reuse it. A no-op for an
  // unpooled zone (core's Release ignores an unknown workspace id). Mirrors the
  // FreeBSD jail and Proxmox plugins; without this the pool leaks one address
  // per destroyed zone and eventually reports exhaustion.
  host.ipam.release(zoneName.replace(/^wsd-/, ""));
}

function handleFor(zoneName: string, workDir: string, vnic: string): Handle {
  return {
    native_id: zoneName,
    work_dir: workDir,
    username: "root",
    privilege: "root",
    os: "illumos",
    vnic: vnic,
  };
}

// --- transport payload ---

function buildZloginPayload(cmd: string[], workDir: string, env: string[]): string {
  const assigns: string[] = ["PATH=" + zonesPath];
  for (const e of env || []) {
    assigns.push(quoteArg(e));
  }
  const parts = cmd.map((arg) => quoteArg(arg));
  let payload = "env " + assigns.join(" ") + " " + parts.join(" ");
  if (workDir !== "") {
    payload = "cd " + quoteArg(workDir) + " && " + payload;
  }
  return payload;
}

const zonesPlugin: RuntimePlugin = {
  name: "zones",
  description: "illumos / OpenIndiana zones, driven through zonecfg(8)/zoneadm(8)/zlogin(1)",
  version: "1.0.1",
  os: "illumos",
  isolation: "zone",
  binaries: [
    "zoneadm", "zonecfg", "zlogin", "zfs", "dladm", "ipadm", "chroot", "umount",
    "mkdir", "tee", "rm", "test", "cat", "ls", "pfexec", "sudo", "doas",
  ],
  options: [
    { flag: "zones-zonepath", type: "string", default: "", usage: "Parent ZFS dataset for workspace zone roots, e.g. /rpool1/zones" },
    { flag: "zones-brand", type: "string", default: "ipkg", usage: "Zone brand used by zoneadm install" },
    { flag: "zones-base-zone", type: "string", default: "", usage: "Installed, halted golden zone cloned for each workspace; empty uses zoneadm install" },
    { flag: "zones-network-mode", type: "string", default: "shared", usage: "Zone network mode: shared or exclusive" },
    { flag: "zones-interface", type: "string", default: "", usage: "Global-zone data link for shared-IP zones, or the VNIC uplink for exclusive-IP zones" },
    { flag: "zones-ip-address", type: "string", default: "", usage: "Shared-IP address, or exclusive-IP static address/prefix; empty uses the global address (shared) or DHCP (exclusive)" },
    { flag: "zones-defrouter", type: "string", default: "", usage: "Default router for static zone addressing" },
    { flag: "ip-base-network", type: "string", default: "", usage: "Base network in CIDR notation for automatic address allocation, e.g. 192.168.1.200/24" },
    { flag: "ip-pool-size", type: "int", default: "0", usage: "Number of addresses to allocate from --ip-base-network" },
    { flag: "zones-dns-servers", type: "string", default: "", usage: "Comma-separated DNS server IPs for zones; defaults to the global zone resolver" },
    { flag: "zones-escalation", type: "string", default: "pfexec", usage: "Privilege escalation command for zonecfg/zoneadm/zlogin/dladm: pfexec, sudo, doas, or empty to run directly" },
    { flag: "zones-boot-timeout", type: "duration", default: "5m", usage: "How long to wait for a freshly booted zone to accept zlogin" },
    { flag: "zones-poll-interval", type: "duration", default: "2s", usage: "How often to probe a booting zone's readiness" },
  ],

  init(): void {
    if (escalationCommand() === "") return;
    const res = host.run(escalate(["zoneadm", "list", "-cv"]));
    if (res.exit_code !== 0) {
      throw new Error("privilege escalator " + escalationCommand() + " is unavailable: " + res.stderr);
    }
  },

  validate(): void {
    validateConfig();
    if (!isDir(zonepath())) {
      throw new Error("zones zonepath " + zonepath() + " is not a directory");
    }
    const zfs = host.run(escalate(["zfs", "list", "-H", "-o", "name", zonepath()]));
    if (zfs.exit_code !== 0) {
      throw new Error("zones zonepath " + zonepath() + " is not a ZFS dataset (create it with 'zfs create <pool>/zones'): " + zfs.stderr);
    }
    if (baseZone() === "") {
      const installer = defaultBrandDir + "/" + brand() + "/pkgcreatezone";
      if (host.run(["test", "-f", installer]).exit_code !== 0) {
        throw new Error("zone brand " + JSON.stringify(brand()) + " installer " + installer + " is missing; update the system/zones package or use a golden zone");
      }
    }
    if (escalationCommand() !== "") {
      const res = host.run(escalate(["zoneadm", "list", "-cv"]));
      if (res.exit_code !== 0) {
        throw new Error("privilege escalator " + escalationCommand() + " is unavailable: " + res.stderr);
      }
    }
    if (iface() !== "") {
      validateInterfaceExists(iface());
    }
  },

  provision(spec: ProvisionSpec): Handle {
    validateConfig();
    validateWorkspaceID(str(spec.workspace_id));

    const zoneName = zoneNamePrefix + requireInstanceID(str(spec.instance_id));
    validateZoneName(zoneName);
    const zonePath = zonePathFor(zoneName);
    validateZonePath(zonePath);

    let mode = networkMode();
    let ifaceName = iface();
    let address = ipAddress();
    let router = defRouter();
    if (str(spec.interface) !== "") {
      ifaceName = str(spec.interface);
    }
    if (str(spec.ip4_address) !== "") {
      address = str(spec.ip4_address);
    }

    if (address === "" && hasIPPool()) {
      address = host.ipam.allocate(requireInstanceID(str(spec.instance_id)));
      if (mode === "exclusive" && router === "") {
        router = host.ipam.gateway();
      }
    }

    // Declared before the try so the handle can still name the VNIC after a
    // successful provision.
    let vnic = "";
    // Everything past the allocation can fail, and a failed provision must hand
    // the pooled address back. The pool lives in core, not in this process, so a
    // leaked slot is never reclaimed: a caller that sends `pool-size` requests
    // that fail validation would exhaust the pool permanently and take
    // provisioning down for every workspace on this daemon. The catch therefore
    // starts here, not at the zonecfg step, and covers the address/interface
    // validation and VNIC setup below as well as the install and boot.
    try {
      if (mode === "shared") {
        if (ifaceName === "") {
          throw new Error("zones shared networking requires a data link (-zones-interface)");
        }
        validateInterfaceName(ifaceName);
        if (address === "") {
          address = globalZonePrimaryIPv4();
        }
        validateAddress(address, false);
        if (router !== "") {
          validateRouter(router);
        }
      } else {
        if (ifaceName === "") {
          throw new Error("zones exclusive networking requires an uplink interface (-zones-interface)");
        }
        validateInterfaceName(ifaceName);
        if (address !== "") {
          validateAddress(address, true);
          if (router === "") {
            throw new Error("static exclusive-IP requires a default router (-zones-defrouter)");
          }
          validateRouter(router);
          if (dnsServers().length === 0) {
            throw new Error("static exclusive-IP requires explicit DNS servers (-zones-dns-servers)");
          }
        } else if (router !== "") {
          throw new Error("zones default router provided without an IPv4 address; omit it for DHCP");
        }
      }
      validateDNSServers();

      if (!isDir(zonepath())) {
        throw new Error("zones zonepath " + zonepath() + " is not a directory");
      }

      let workspaceHostDir = "";
      if (str(spec.workspace_base_path) !== "") {
        const base = str(spec.workspace_base_path);
        if (base.indexOf("/") !== 0) {
          throw new Error("workspace base path " + JSON.stringify(base) + " must be absolute for zones");
        }
        workspaceHostDir = base + "/" + requireInstanceID(str(spec.instance_id));
        const mkdir = host.run(["mkdir", "-p", workspaceHostDir]);
        if (mkdir.exit_code !== 0) {
          throw new Error("failed to create workspace host directory " + workspaceHostDir + ": " + mkdir.stderr);
        }
      }
      if (str(spec.cache_mount_path) !== "" && str(spec.cache_mount_path).indexOf("/") !== 0) {
        throw new Error("cache mount path " + JSON.stringify(str(spec.cache_mount_path)) + " must be absolute for zones");
      }

      if (mode === "exclusive") {
        vnic = vnicNameForZone(zoneName);
        ensureVNIC(ifaceName, vnic);
      }
      const physical = mode === "exclusive" ? vnic : ifaceName;

      // A previous failed run may have left a partial configuration behind.
      deleteZoneConfig(zoneName);

      let removeNet = false;
      let removeFS = false;
      if (baseZone() !== "") {
        removeNet = zoneHasResource(baseZone(), "net");
        removeFS = zoneHasResource(baseZone(), "fs");
      }

      const config = buildZoneConfig({
        name: zoneName,
        zonePath: zonePath,
        brand: brand(),
        baseZone: baseZone(),
        networkMode: mode,
        physical: physical,
        address: address,
        defRouter: router,
        workDir: str(spec.work_dir),
        workspaceHostDir: workspaceHostDir,
        cacheMountPath: str(spec.cache_mount_path),
        removeNet: removeNet,
        removeFS: removeFS,
      });

      applyZoneConfig(zoneName, config);
      if (baseZone() !== "") {
        const clone = host.run(escalate(["zoneadm", "-z", zoneName, "clone", "-X", baseZone()]));
        if (clone.exit_code !== 0) {
          throw new Error("failed to clone zone " + zoneName + " from " + baseZone() + ": " + clone.stderr);
        }
      } else {
        const install = host.run(escalate(["zoneadm", "-z", zoneName, "install"]));
        if (install.exit_code !== 0) {
          throw new Error("failed to install zone " + zoneName + ": " + install.stderr);
        }
      }

      ensureZoneMountPoints(zonePath, str(spec.work_dir), str(spec.cache_mount_path));
      writeZoneResolvConf(zonePath);

      if (baseZone() !== "") {
        const unmount = host.run(escalate(["zoneadm", "-z", zoneName, "unmount"]));
        if (unmount.exit_code !== 0) {
          throw new Error("failed to unmount cloned zone " + zoneName + ": " + unmount.stderr);
        }
      }

      const boot = host.run(escalate(["zoneadm", "-z", zoneName, "boot"]));
      if (boot.exit_code !== 0) {
        throw new Error("failed to boot zone " + zoneName + ": " + boot.stderr);
      }

      waitForZoneReady(zoneName);

      if (mode === "exclusive") {
        configureExclusiveNetwork(zoneName, vnic, address, router);
      }
    } catch (e) {
      cleanupFailedProvision(zoneName);
      throw e;
    }

    return handleFor(zoneName, str(spec.work_dir), vnic);
  },

  destroy(handle: Handle): void {
    destroyZone(str(handle.native_id));
  },

  destroyByID(id: string): void {
    destroyZone(id);
  },

  // There is deliberately no destroyWorkspaceByID: the zone name is derived
  // from instance_id, which is random and independent of the workspace id, so it
  // cannot be recomputed from a workspace id. Core reaches the zone through the
  // state file (destroy/destroyByID) and, for a leftover with no state entry,
  // through cleanupOrphans.

  recover(nativeID: string, workDir: string): Handle {
    validateZoneName(nativeID);
    const state = zoneState(nativeID);
    switch (state) {
      case "running":
        break;
      case "ready":
        waitForZoneReady(nativeID);
        break;
      case "installed":
      case "down": {
        const boot = host.run(escalate(["zoneadm", "-z", nativeID, "boot"]));
        if (boot.exit_code !== 0) {
          throw new Error("failed to boot recovered zone " + nativeID + ": " + boot.stderr);
        }
        waitForZoneReady(nativeID);
        break;
      }
      default:
        throw new Error("zone " + nativeID + " is in state " + JSON.stringify(state) + " and cannot be recovered");
    }
    const vnic = networkMode() === "exclusive" ? vnicNameForZone(nativeID) : "";
    // Re-register the pooled address so a later provision cannot be handed the
    // same IP while this zone is still live. Without this, a daemon restart
    // empties the in-memory map and the next allocate() reuses a live address.
    if (hasIPPool()) {
      const ip = extractZoneIPv4(nativeID);
      if (ip !== "") {
        try {
          host.ipam.reserve(nativeID.replace(/^wsd-/, ""), ip);
        } catch (e) {
          host.log(1, "failed to reserve IP " + ip + " for recovered zone " + nativeID + ": " + str(e));
        }
      }
    }
    return handleFor(nativeID, workDir, vnic);
  },

  cleanupOrphans(keep: string[]): number {
    const keepSet: Record<string, boolean> = {};
    for (const name of keep) keepSet[name] = true;
    const names: Record<string, boolean> = {};
    if (zonepath() !== "") {
      const ls = host.run(["ls", "-1", zonepath()]);
      if (ls.exit_code === 0) {
        // "ls" has to be in `binaries` or host.run refuses it and this whole
        // discovery path is silently dead code. A truncated listing would end
        // mid-name, so it is skipped rather than parsed.
        if (ls.truncated) {
          host.log(1, "cleanupOrphans: " + zonepath() + " listing was truncated; not using it to find orphan zones");
        } else {
          for (const raw of ls.stdout.split("\n")) {
            const name = raw.trim();
            if (name !== "" && name.indexOf(zoneNamePrefix) === 0 && isDir(zonepath() + "/" + name)) {
              names[name] = true;
            }
          }
        }
      } else {
        host.log(1, "cleanupOrphans: cannot list " + zonepath() + ": " + str(ls.stderr).trim());
      }
    }
    const list = host.run(escalate(["zoneadm", "list", "-pc"]));
    if (list.exit_code === 0) {
      // A truncated "zoneadm list -pc" ends mid-row, and a partial row is not a
      // zone name; the rows it did deliver are still complete, but a name that
      // is missing entirely would be an orphan this pass never destroys. Say so
      // rather than report a complete cleanup.
      if (list.truncated) {
        host.log(1, "cleanupOrphans: 'zoneadm list -pc' output was truncated; some orphan zones may not be found");
      }
      for (const line of list.stdout.split("\n")) {
        const fields = line.split(":");
        if (fields.length >= 2 && fields[1].indexOf(zoneNamePrefix) === 0) {
          names[fields[1]] = true;
        }
      }
    }
    let removed = 0;
    for (const name in names) {
      if (keepSet[name] || name === baseZone()) continue;
      try {
        destroyZone(name);
        removed++;
      } catch (e) {
        host.log(1, "failed to remove orphan zone " + name + ": " + str(e));
      }
    }
    return removed;
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], opts: ExecArgsOptions): string[] | { argv: string[]; stdin?: string } {
    const zone = str(handle.native_id);
    if (opts.stdin) {
      // Core is streaming data: either a tar for CopyDirIn or file content for
      // WriteFile. zlogin re-parses its argv through the zone's shell, so an
      // argv element holding a script or a path with spaces/metacharacters does
      // not survive; only CopyDirIn's simple-token argv can be passed straight
      // through.
      if (str(opts.op) === "copy_in" || (cmd.length >= 2 && cmd[0] === "tar" && cmd[1] === "-xf")) {
        return escalate(["zlogin", zone].concat(cmd));
      }
      // WriteFile: tee(1) copies the content from stdin to the destination with
      // no shell in between. The destination comes from opts.path, never from
      // an argv element: core's write command is a temp-file-and-rename script
      // whose last argument is the file mode, so the old "last argv element is
      // the path" guess wrote every file to a file literally named "0" in the
      // zone's home directory and still reported success.
      const path = str(opts.path);
      if (path === "") {
        throw new Error("zones: execArgs got streamed stdin for op " + JSON.stringify(str(opts.op)) + " with no destination path");
      }
      return escalate(["zlogin", zone, "tee", path]);
    }
    // Plain command: zlogin re-parses argv through su -c and mangles shell
    // metacharacters, so stream the script to `sh -s` on stdin instead.
    return {
      argv: escalate(["zlogin", zone, "sh", "-s"]),
      stdin: buildZloginPayload(cmd, workDir, env) + "\n",
    };
  },

  setNetwork(handle: Handle, enabled: boolean): void {
    if (networkMode() !== "exclusive") {
      return;
    }
    const vnic = str(handle.vnic);
    if (vnic === "") {
      throw new Error("exclusive-IP zone " + str(handle.native_id) + " has no VNIC");
    }
    const state = enabled ? "up" : "down";
    const res = host.run(escalate(["zlogin", str(handle.native_id), "ifconfig", vnic, state]));
    if (res.exit_code !== 0) {
      throw new Error("failed to set zone network " + state + ": " + res.stderr);
    }
  },

  bootstrapCmd(): string[] | null {
    return ["sh", "-c", bootstrapScript];
  },
};

module.exports = zonesPlugin;
