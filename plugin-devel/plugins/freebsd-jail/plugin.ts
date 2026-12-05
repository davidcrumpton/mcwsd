/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * FreeBSD jail runtime plugin: provisions each workspace as a jail driven
 * entirely through the jail(8)/jexec(8) command-line tools. This is the port
 * of the former native freebsd.FreeBSDJailProvisioner and
 * freebsd.FreeBSDJailExecTransport.
 *
 * The jail's filesystem is populated from the configured FreeBSD release's
 * base.txz (or an administrator-built template archive), then the jail is
 * started and reached over jexec(8). The lifecycle maps onto jail(8), tar(1),
 * and the constrained `host.run` API; the transport maps onto jexec(8).
 *
 * Options (the former --freebsd-* and --base-template-* flags):
 *   --freebsd-release / --freebsd-arch             base.txz selection + download URL
 *   --freebsd-interface / --freebsd-ip4-address     shared-stack networking
 *   --freebsd-network-mode / --freebsd-vnet-gateway VNET networking
 *   --ip-base-network / --ip-pool-size             reserved: shared IP pool (core-owned)
 *   --freebsd-dns-servers                          resolver configuration
 *   --escalation-command                           host escalator (mdo/sudo/doas, "" = direct)
 *   --base-template-url / --base-template-user / --base-template-password-env
 *   --base-template-header / --base-template-header-env
 *   --verify-signature / --template-public-key     OpenPGP signature verification
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

// num accepts a number or a numeric string, and falls back to `def` only when
// the value is neither. The option binder delivers int64/float64, so a string
// never appears today; reading only `typeof v === "number"` would turn a
// string-typed default into the built-in default instead, which is a silent
// behaviour change in a security-relevant option (see boolVal).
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

// boolVal reads a boolean option. Accepting the string spellings matters
// because this gates verifySignature(): a default delivered as the string
// "true" must not read as false and skip template signature verification.
function boolVal(v: unknown): boolean {
  if (v === true) {
    return true;
  }
  if (typeof v === "string") {
    const s = v.trim().toLowerCase();
    return s === "true" || s === "1" || s === "yes" || s === "on";
  }
  if (typeof v === "number") {
    return v !== 0;
  }
  return false;
}

// --- constants (mirroring the native provisioner) ---

const jailConfPath = "/etc/jail.conf.d";
const baseJailPath = "/usr/local/jails";
const containersDirName = "containers";
const defaultRelease = "15.1-RELEASE";
const defaultBaseURL = "https://download.freebsd.org/releases";
const jailPath = "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin";

// bootstrapScript prepares a freshly populated jail to install software:
// certctl rehash builds the OpenSSL trust store before pkg(8) bootstraps over
// HTTPS, pkg bootstrap installs the real pkg(8), and pkg install -y installs
// git plus the CA bundle. The git safe.directory entry lets git (running as
// root inside the jail) touch the nullfs-mounted, non-root-owned repo.
//
// sh/certctl/env/pkg/git below run *inside* the jail, so none of them belongs in
// `binaries`: that list gates argv[0] of a host command, and the host command
// here is jexec (or the escalator). bootstrapCmd returns the in-jail argv, which
// core hands to execArgs, which is what turns it into a host argv.
//
// The safe.directory entry is a belt for a repo whose files are owned by
// someone else inside the jail (a nullfs-mounted workspace base path), so it
// must not be skippable: as the tail of an && chain it never ran whenever an
// earlier step failed, and the workspace then reported success with a git that
// refused every command. The --add is guarded so repeated provisions do not pile
// up duplicate entries.
const bootstrapScript =
  "certctl rehash && env ASSUME_ALWAYS_YES=yes pkg bootstrap -y && pkg install -y git ca_root_nss; " +
  "rc=$?; " +
  "{ git config --system --get-all safe.directory 2>/dev/null | grep -qxF '*' || " +
  "git config --system --add safe.directory '*'; }; " +
  "exit $rc";

const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;
const ipv4RE = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;
const jailIP4AddrRE = /ip4\.addr \+= "([^"]+)"/;
const jailIfconfigIPRE = /\/sbin\/ifconfig \S+ (\S+) up/;

// --- options ---

function release(): string {
  return str(host.options["freebsd-release"]) || defaultRelease;
}
function arch(): string {
  return str(host.options["freebsd-arch"]) || "amd64";
}
function networkInterface(): string {
  return str(host.options["freebsd-interface"]);
}
function ip4Address(): string {
  return str(host.options["freebsd-ip4-address"]);
}
function networkMode(): string {
  return str(host.options["freebsd-network-mode"]) || "shared";
}
function vnetGateway(): string {
  return str(host.options["freebsd-vnet-gateway"]);
}

// requireNoJailIPv4 checks that `jail -m ip4=disable` really took the jail's
// IPv4 address away. A shared-IP jail shares the host's stack, so that policy
// change is the whole of the teardown: if the kernel left an address behind,
// the finished workspace is still reachable and the caller must be told rather
// than reading a clean log line. A `jls` that cannot report (non-zero exit, or
// output with no address in it) is not treated as a failure — the change has
// already been made, and the check must not invent a teardown error out of a
// reporting quirk.
function requireNoJailIPv4(jailName: string): void {
  const res = host.run(escalate(["jls", "-j", jailName, "-n", "ip4.addr"]));
  if (res.exit_code !== 0) {
    return;
  }
  const m = /[0-9]{1,3}(\.[0-9]{1,3}){3}/.exec(str(res.stdout));
  if (m !== null) {
    throw new Error(
      "jail " + jailName + " still has IPv4 address " + m[0] + " after ip4=disable; its network is still reachable",
    );
  }
}
function ipPoolSize(): number {
  return num(host.options["ip-pool-size"], 0);
}
function hasIPPool(): boolean {
  return str(host.options["ip-base-network"]) !== "" && ipPoolSize() > 0;
}
function dnsServers(): string[] {
  return str(host.options["freebsd-dns-servers"])
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}
function escalator(): string {
  return str(host.options["escalation-command"]);
}
function templateBaseURL(): string {
  return str(host.options["base-template-url"]);
}
function templateUser(): string {
  return str(host.options["base-template-user"]);
}
function templatePasswordEnv(): string {
  return str(host.options["base-template-password-env"]);
}
function templateHeader(): string {
  return str(host.options["base-template-header"]);
}
function templateHeaderEnv(): string {
  return str(host.options["base-template-header-env"]);
}
function verifySignature(): boolean {
  return boolVal(host.options["verify-signature"]);
}
// sharedRawSockets reports whether shared-IP jails also get allow.raw_sockets.
// VNET jails always do (their stack is their own, and dhclient(8)/ifconfig(8)
// inside the jail need it); in shared mode a raw socket reaches the host's L2
// segment and IP stack, so it is opt-in.
function sharedRawSockets(): boolean {
  return boolVal(host.options["freebsd-shared-raw-sockets"]);
}
function templatePublicKey(): string {
  return str(host.options["template-public-key"]);
}
// templateSHA256 is the pinned digest for the base archive, whichever path
// downloads it. Empty means the archive is trusted on first use, which is the
// documented default; setting it turns that into a verified download.
function templateSHA256(): string {
  return str(host.options["base-template-sha256"]).trim().toLowerCase();
}
// jailStopTimeoutMs bounds how long destroy waits for jls(8) to stop listing a
// jail it has just stopped, before refusing to delete the jail root.
function jailStopTimeoutMs(): number {
  return num(host.options["jail-stop-timeout"], 30) * 1000;
}

// escalatorArgv splits --escalation-command into argv. "doas -n" is a command
// plus a flag, not a single binary whose name contains a space: prepending it
// whole produced an argv[0] that cannot exist, and the failure surfaced as
// "the privilege escalator is unavailable" rather than as the config mistake it
// is. The value is operator-supplied, so splitting on whitespace is enough;
// there is no quoting syntax to honour.
function escalatorArgv(): string[] {
  const esc = escalator();
  if (esc === "") {
    return [];
  }
  return esc.split(/\s+/).filter((part) => part !== "");
}

// escalate prepends the host escalator (mdo/sudo/doas) to a host argv. jail(8)
// lifecycle, archive extraction, and in-jail-root privileged file operations
// need root; the disk removal is escalated for the same reason the native
// provisioner escalated removeJailRoot (extracted contents are root-owned).
function escalate(argv: string[]): string[] {
  return escalatorArgv().concat(argv);
}

// --- path helpers ---

function jailRootPath(jailName: string): string {
  return baseJailPath + "/" + containersDirName + "/" + jailName;
}
function jailConfigPath(jailName: string): string {
  return jailConfPath + "/" + jailName + ".conf";
}
function baseArchivePath(releaseName: string): string {
  return baseJailPath + "/media/" + releaseName + "/base.txz";
}
function freebsdMachine(a: string): string {
  return a === "arm64" ? "aarch64" : a;
}
function baseArchiveURL(releaseName: string): string {
  return defaultBaseURL + "/" + arch() + "/" + freebsdMachine(arch()) + "/" + releaseName + "/base.txz";
}

// stripLeading removes leading slashes so a jail-relative path can be joined
// onto the jail root (the native code used filepath.Clean("/"+workDir)).
function stripLeading(p: string): string {
  let out = p;
  while (out.indexOf("/") === 0) out = out.slice(1);
  return out;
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

function validateReleaseName(name: string): void {
  if (name === "") {
    throw new Error("freebsd release is required");
  }
  if (name.indexOf("..") !== -1 || /[\/\\]/.test(name) || !safeNameRE.test(name)) {
    throw new Error("invalid freebsd release " + JSON.stringify(name));
  }
}

// requireInstanceID returns the per-instance identity core assigns, validated
// to the same safe-name rules as a workspace id. Every host-visible name this
// plugin creates (jail, jail root, jail.conf filename, hostname, VNET
// interface) is derived from it rather than from the workspace id, which is
// public and enumerable via `jls` and the filesystem.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("freebsd-jail requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (value.indexOf("..") !== -1 || value.indexOf("/") !== -1 || value.indexOf("\\") !== -1 || !safeNameRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

// validateArch restricts --freebsd-arch to the architectures FreeBSD publishes// base.txz for. The value is concatenated straight into the download URL, so an
// unvalidated one could reach a different path or a different host.
function validateArch(): void {
  const a = arch();
  if (a !== "amd64" && a !== "arm64" && a !== "i386") {
    throw new Error("invalid freebsd arch " + JSON.stringify(a) + " (want amd64, arm64, or i386)");
  }
}

// validateJailConfPath checks a value that is interpolated into a quoted
// jail.conf directive. jail.conf is parsed by `jail -c -f` as root, so a quote
// or newline closes the directive and the remainder is parsed as fresh
// directives — including exec.prestart, which runs as root on the host. A ".."
// segment is rejected too: the mount target is built by joining the jail root
// with a caller-supplied path, and ".." would escape it.
function validateJailConfPath(kind: string, value: string): void {
  if (value === "") {
    return;
  }
  if (value.indexOf('"') !== -1 || /[\u0000-\u001f\u007f]/.test(value)) {
    throw new Error("refusing a " + kind + " containing a quote or control character: " + JSON.stringify(value));
  }
  if (value.split("/").indexOf("..") !== -1) {
    throw new Error("refusing a " + kind + " containing a '..' segment: " + JSON.stringify(value));
  }
}

function validateInterfaceName(name: string): void {
  if (name === "") {
    throw new Error("freebsd jail interface is required (set interface in the prepare request or -freebsd-interface)");
  }
  if (name.indexOf("..") !== -1 || /[\/\\ ]/.test(name) || !safeNameRE.test(name)) {
    throw new Error("invalid freebsd jail interface " + JSON.stringify(name));
  }
}

function isIPv4(addr: string): boolean {
  const m = ipv4RE.exec(addr);
  if (!m) return false;
  for (let i = 1; i <= 4; i++) {
    const n = parseInt(m[i], 10);
    if (n < 0 || n > 255) return false;
  }
  return true;
}

// isCIDRIPv4 matches "address/prefix" with a valid prefix length. Core's IPAM
// hands pooled addresses out in this form (addr/prefix), and FreeBSD's
// ip4.addr accepts it, so the shared-mode validator must accept it too.
function isCIDRIPv4(addr: string): boolean {
  const slash = addr.indexOf("/");
  if (slash < 0) return false;
  const prefix = addr.slice(slash + 1);
  if (!/^\d{1,2}$/.test(prefix)) return false;
  const p = parseInt(prefix, 10);
  if (p < 0 || p > 32) return false;
  return isIPv4(addr.slice(0, slash));
}

function validateIP4Address(addr: string): void {
  if (addr === "") {
    throw new Error("freebsd jail ip4 address is required (set ip4_address in the prepare request or -freebsd-ip4-address)");
  }
  if (!isIPv4(addr)) {
    throw new Error("invalid freebsd jail IPv4 address " + JSON.stringify(addr));
  }
}

function validateVNETIP4Address(addr: string): void {
  const slash = addr.indexOf("/");
  const ipPart = slash >= 0 ? addr.slice(0, slash) : addr;
  const prefix = slash >= 0 ? addr.slice(slash + 1) : "";
  if (slash < 0 || !isIPv4(ipPart) || !/^\d{1,2}$/.test(prefix)) {
    throw new Error("invalid freebsd VNET IPv4 address " + JSON.stringify(addr) + " (want address/prefix)");
  }
}

function validateJailRoot(path: string): void {
  if (str(path).trim() === "") {
    throw new Error("freebsd jail root path is empty");
  }
  if (path.indexOf("/") !== 0) {
    throw new Error("freebsd jail root path " + JSON.stringify(path) + " must be absolute");
  }
  if (path === "/") {
    throw new Error("refusing to use / as a freebsd jail root");
  }
  if (path === baseJailPath) {
    throw new Error("refusing to use base jail path " + JSON.stringify(path) + " as a jail root");
  }
}

function validateDNS(): void {
  for (const server of dnsServers()) {
    if (!isIPv4(server)) {
      throw new Error("invalid freebsd DNS server IP " + JSON.stringify(server));
    }
  }
  const mode = networkMode();
  if (mode === "vnet" && (ip4Address() !== "" || vnetGateway() !== "" || ipPoolSize() > 0) && dnsServers().length === 0) {
    throw new Error("static freebsd VNET requires explicit DNS servers");
  }
}

function isValidHeaderName(h: string): boolean {
  return /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/.test(h);
}

function validateTemplate(): void {
  const baseURL = templateBaseURL();
  const username = templateUser();
  const passwordEnv = templatePasswordEnv();
  const header = templateHeader();
  const headerEnv = templateHeaderEnv();
  const verify = verifySignature();
  const publicKey = templatePublicKey();

  if (baseURL === "") {
    // Signature verification and a pinned digest apply to the default base.txz
    // download too, so they do not require a template directory. Authentication
    // does: there is nowhere to send it.
    if (username !== "" || passwordEnv !== "" || header !== "" || headerEnv !== "") {
      throw new Error("template authentication options require base-template-url");
    }
    if (verify && publicKey === "") {
      throw new Error("verify-signature requires template-public-key");
    }
    return;
  }

  const schemeEnd = baseURL.indexOf("://");
  if ((baseURL.indexOf("http://") !== 0 && baseURL.indexOf("https://") !== 0) || schemeEnd < 0) {
    throw new Error("base-template-url must be an HTTP(S) directory URL without credentials, query, or fragment");
  }
  const rest = baseURL.slice(schemeEnd + 3);
  const slash = rest.indexOf("/");
  const authority = slash >= 0 ? rest.slice(0, slash) : rest;
  if (authority === "" || authority.indexOf("@") !== -1 || baseURL.indexOf("?") !== -1 || baseURL.indexOf("#") !== -1) {
    throw new Error("base-template-url must be an HTTP(S) directory URL without credentials, query, or fragment");
  }

  validateReleaseName(release());
  if (release() === "." || release() === "..") {
    throw new Error("template release must be a filename");
  }
  if ((username === "") !== (passwordEnv === "")) {
    throw new Error("template Basic authentication requires both user and password-env");
  }
  if ((header === "") !== (headerEnv === "")) {
    throw new Error("template header authentication requires both header and header-env");
  }
  if (username !== "" && header !== "") {
    throw new Error("choose template Basic authentication or header authentication, not both");
  }
  if (header !== "") {
    if (!isValidHeaderName(header)) {
      throw new Error("invalid template HTTP header name");
    }
    switch (header.toLowerCase()) {
      case "host":
      case "content-length":
      case "transfer-encoding":
      case "connection":
        throw new Error("template authentication header cannot control HTTP routing or framing");
    }
  }
  for (const name of [passwordEnv, headerEnv]) {
    if (name === "") continue;
    const value = host.env(name);
    if (value === "" || value.indexOf("\r") !== -1 || value.indexOf("\n") !== -1) {
      throw new Error("template credential environment variable " + name + " is missing, empty, or contains a newline");
    }
  }
  if (verify) {
    if (publicKey === "") {
      throw new Error("verify-signature requires template-public-key");
    }
    if (host.run(["test", "-r", publicKey]).exit_code !== 0) {
      throw new Error("template public key " + publicKey + " is not readable");
    }
  } else if (publicKey !== "") {
    throw new Error("template-public-key requires verify-signature");
  }
}

// --- jib / VNET helpers ---

// --- stable host-visible identifiers ---------------------------------------
//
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

// stableDigest40 returns 10 hex characters (40 bits). The width is fixed by its
// main consumer, not chosen: jib(8) prefixes "e0b_" to this suffix and
// IFNAMSIZ-1 caps a FreeBSD interface name at 15 characters, so the suffix can
// be at most 11 — one letter plus 10 hex. At 10,000 workspaces a 40-bit suffix
// collides with probability ~4.6e-5 (N^2/2^41). It cannot be widened without a
// different interface naming scheme, so the mixing is made exact and avalanched
// instead of truncating raw FNV state.
function stableDigest40(s: string): string {
  const a = fmix32(fnv1a32(s, 0x811c9dc5));
  const b = fmix32(fnv1a32(s, 0x9e3779b9) ^ a);
  // 8 hex from a plus 2 from b: 40 bits of avalanched state.
  return (hex8(a) + hex8(b)).slice(0, 10);
}

// jibNameForJail derives a stable interface suffix. jib prefixes it with
// "e0b_", and FreeBSD interface names have room for at most 11 suffix chars.
function jibNameForJail(jailName: string): string {
  let name = jailName;
  if (name.indexOf("wsd-") === 0) name = name.slice(4);
  name = name.replace(/-/g, "");
  if (name.length <= 11) return name;
  return "w" + stableDigest40(jailName);
}

// --- filesystem helpers ---

function pathExists(p: string): boolean {
  return host.run(["test", "-e", p]).exit_code === 0;
}

function makeJailDirectories(jailRoot: string, paths: string[]): void {
  if (escalator() !== "") {
    const res = host.run(escalate(["chroot", jailRoot, "/bin/mkdir", "-p", "--"].concat(paths)));
    if (res.exit_code !== 0) {
      throw new Error("failed to create jail directories: " + res.stderr);
    }
    return;
  }
  const res = host.run(["mkdir", "-p"].concat(paths.map((p) => jailRoot + "/" + p)));
  if (res.exit_code !== 0) {
    throw new Error("failed to create jail directories: " + res.stderr);
  }
}

function ensurePkgDBOwnership(jailRoot: string): void {
  const pkgdb = jailRoot + "/var/db/pkg";
  if (host.run(escalate(["mkdir", "-p", pkgdb])).exit_code !== 0) {
    host.log(1, "could not create pkg database dir " + pkgdb);
    return;
  }
  if (host.run(escalate(["chown", "0:0", pkgdb])).exit_code !== 0) {
    host.log(1, "could not chown pkg database dir " + pkgdb + " to root");
  }
}

function copyHostResolvConf(jailRoot: string): void {
  const servers = dnsServers();
  let content = "";
  if (servers.length > 0) {
    for (const server of servers) {
      content += "nameserver " + server + "\n";
    }
  } else {
    const res = host.run(["cat", "/etc/resolv.conf"]);
    if (res.exit_code !== 0) {
      throw new Error("failed to read host /etc/resolv.conf: " + res.stderr);
    }
    content = res.stdout;
  }

  if (escalator() !== "") {
    const res = host.run(
      escalate(["chroot", jailRoot, "/bin/sh", "-c", "/bin/mkdir -p /etc && umask 022 && printf '%s' \"$1\" > /etc/resolv.conf", "mcwsd-dns", content]),
    );
    if (res.exit_code !== 0) {
      throw new Error("failed to install jail DNS configuration: " + res.stderr);
    }
    return;
  }
  if (host.run(["mkdir", "-p", jailRoot + "/etc"]).exit_code !== 0) {
    throw new Error("failed to create jail /etc: ");
  }
  if (host.run(["tee", jailRoot + "/etc/resolv.conf"], { stdin: content }).exit_code !== 0) {
    throw new Error("failed to write jail resolv.conf");
  }
}

// unmountJailRoot force-unmounts the jail's nullfs mounts before the jail
// directory is removed. The list is fixed and each path is existence-checked,
// so this only ever unmounts mount points this plugin created.
//
// strict is used by destroy, where a mount point that would not unmount means
// the root is still in use and must not be deleted. The provision-time call is
// best-effort: it runs before the root is repopulated, and a leftover mount
// there is cleared by the extraction that follows.
//
// The list is a superset of what any release mounts, not a list of the mounts
// that exist right now: <root>/tmp is in it only because releases before the
// host-/tmp removal mounted it there, and <root>/workspace/repo is absent from
// a jail provisioned without a workspace mount. umount(8) answers a path that
// is not a mount point with "not a file system root directory" (or "not
// mounted", or ENOENT if a concurrent destroy already cleared it). That is the
// expected answer for a superset entry and means "nothing to unmount" — it must
// not be read as "still in use", or every destroy of a jail without a
// host-/tmp mount fails, leaving the root and its address behind.
const notMountedRE = /not a file system root directory|not a mount point|not mounted|no such file or directory|not a directory/i;

function unmountJailRoot(jailRoot: string, strict?: boolean): void {
  const mounts = [
    jailRoot + "/workspace/repo",
    jailRoot + "/cache",
    jailRoot + "/tmp",
    jailRoot + "/dev",
  ];
  const stuck: string[] = [];
  for (const mp of mounts) {
    if (!pathExists(mp)) continue;
    const res = host.run(escalate(["umount", "-f", mp]));
    if (res.exit_code === 0 || notMountedRE.test(str(res.stderr))) continue;
    // A real failure (a busy mount, say) is collected rather than thrown so the
    // remaining mounts are still cleared; the root is not removed either way.
    stuck.push("failed to unmount " + mp + ": " + str(res.stderr).trim());
  }
  if (strict && stuck.length > 0) {
    throw new Error(stuck.join("; ") + ", refusing to remove the jail root " + jailRoot);
  }
}

function removeJailRoot(jailRoot: string): void {
  let res = host.run(escalate(["rm", "-rf", jailRoot]));
  if (res.exit_code !== 0) {
    // A FreeBSD base system marks /libexec/ld-elf.so.1 (and a few neighbours)
    // schg — system-immutable — and tar -xp restores those flags into the jail
    // root. An immutable file cannot be unlinked even by root, so rm -rf stops
    // with EPERM and the root survives the destroy: the workspace's state entry
    // and its address leak with it. Clear the flags and retry once. This runs
    // only after rm has already started deleting, so it never touches a path
    // the removal was not going to reach anyway.
    host.run(escalate(["chflags", "-R", "0", jailRoot]));
    res = host.run(escalate(["rm", "-rf", jailRoot]));
  }
  if (res.exit_code !== 0) {
    throw new Error("failed to remove jail root " + jailRoot + ": " + str(res.stderr).trim());
  }
}

// jailRootMarker is written into every jail root this plugin builds. It is what
// separates "our own half-extracted root, safe to wipe and rebuild" from "an
// unrelated directory that happens to sit at the jail's path", which must never
// be deleted. The marker is a plain file at the root of the jail's own
// filesystem; nothing inside the jail reads it.
const jailRootMarker = ".wsd-jail-root";

function jailRootIsOurs(jailRoot: string): boolean {
  return host.run(["test", "-e", jailRoot + "/" + jailRootMarker]).exit_code === 0;
}

function markJailRoot(jailRoot: string): void {
  // Escalated: the root's contents are written by the escalated tar, so on a
  // host where the daemon runs non-root the directory itself may not be
  // writable by the daemon user.
  const res = host.run(escalate(["tee", jailRoot + "/" + jailRootMarker]), { stdin: "wsd jail root\n" });
  if (res.exit_code !== 0) {
    throw new Error("failed to mark jail root " + jailRoot + ": " + str(res.stderr).trim());
  }
}

// ensureSafeJailRoot throws when the jail root is non-empty but does not look
// like a FreeBSD root (no bin/sh), so a base archive is never unpacked over an
// unrelated directory.
function ensureSafeJailRoot(jailRoot: string): void {
  const ls = host.run(["ls", "-A", jailRoot]);
  if (ls.exit_code !== 0 || str(ls.stdout).trim() === "") {
    return;
  }
  if (host.run(["test", "-e", jailRoot + "/bin/sh"]).exit_code === 0) {
    return;
  }
  throw new Error("refusing to extract into non-empty directory " + jailRoot);
}

// --- archive download ---

function ensureBaseArchive(releaseName: string): string {
  if (templateBaseURL() !== "") {
    return ensureTemplateArchive(releaseName);
  }
  const dest = baseArchivePath(releaseName);
  if (host.run(["test", "-s", dest]).exit_code === 0) {
    return dest;
  }
  if (host.run(["mkdir", "-p", dest.slice(0, dest.lastIndexOf("/"))]).exit_code !== 0) {
    throw new Error("failed to create base archive cache directory");
  }
  validateArch();
  const url = baseArchiveURL(releaseName);
  // Download through host.fetch, not the fetch(1) binary. host.fetch applies
  // the manifest's http_domains allow-list (including every redirect hop), so
  // the operator's egress declaration now actually covers the root filesystem
  // this plugin boots — the fetch binary was invisible to that gate, which made
  // http_domains a false promise. host.fetch can also verify a pinned digest,
  // which fetch(1) here could not.
  const opts: Record<string, unknown> = {};
  const digest = templateSHA256();
  if (digest !== "") {
    opts.sha256 = digest;
  }
  if (verifySignature() && templatePublicKey() !== "") {
    opts.public_key = templatePublicKey();
  }
  const scratch = host.fetch(url, opts);
  if (host.run(["cp", scratch, dest]).exit_code !== 0) {
    throw new Error("failed to cache base archive for release " + releaseName);
  }
  return dest;
}

function templateCachePath(filename: string): string {
  const source = templateBaseURL() + "/" + filename;
  return baseJailPath + "/media/templates/" + stableDigest40(source) + "/" + filename;
}

function ensureTemplateArchive(filename: string): string {
  validateTemplate();
  if (filename.indexOf("..") !== -1 || /[\/\\]/.test(filename) || !safeNameRE.test(filename) || filename === "." || filename === "..") {
    throw new Error("template release must be a safe filename");
  }
  const dest = templateCachePath(filename);
  if (host.run(["test", "-s", dest]).exit_code === 0) {
    return dest;
  }
  const url = templateBaseURL() + "/" + filename;
  if (host.run(["mkdir", "-p", dest.slice(0, dest.lastIndexOf("/"))]).exit_code !== 0) {
    throw new Error("failed to create template cache directory");
  }
  const opts: Record<string, unknown> = {};
  if (templateUser() !== "") {
    opts.username = templateUser();
    opts.password_env = templatePasswordEnv();
  }
  if (templateHeader() !== "") {
    opts.header = templateHeader();
    opts.header_env = templateHeaderEnv();
  }
  if (verifySignature()) {
    opts.public_key = templatePublicKey();
  }
  const scratch = host.fetch(url, opts);
  if (host.run(["cp", scratch, dest]).exit_code !== 0) {
    throw new Error("failed to cache template archive");
  }
  return dest;
}

// --- provision ---

function populateJailRoot(jailRoot: string, baseArchive: string): void {
  if (host.run(["mkdir", "-p", jailRoot]).exit_code !== 0) {
    throw new Error("failed to create jail root " + jailRoot);
  }
  unmountJailRoot(jailRoot);

  try {
    ensureSafeJailRoot(jailRoot);
  } catch (e) {
    // A previous failed start can leave a non-empty directory that no longer
    // looks like a FreeBSD root. Rebuild over it only when the marker proves
    // this plugin created it: an unmarked directory is somebody else's data,
    // and wiping it would be an unrecorded, unrecoverable deletion.
    if (!jailRootIsOurs(jailRoot)) {
      throw new Error(
        "refusing to provision into " +
          jailRoot +
          ": it is non-empty and was not created by this plugin (no " +
          jailRootMarker +
          " marker), so it is not a jail root and will not be removed",
      );
    }
    // Recorded before the removal so a later failure in this provision replays
    // it: without the entry the wipe would be the one destructive step with no
    // undo record.
    host.onFail(escalate(["rm", "-rf", jailRoot]));
    removeJailRoot(jailRoot);
    if (host.run(["mkdir", "-p", jailRoot]).exit_code !== 0) {
      throw new Error("failed to recreate jail root " + jailRoot);
    }
  }
  markJailRoot(jailRoot);

  const extract = host.run(escalate(["tar", "-xpf", baseArchive, "-C", jailRoot]));
  if (extract.exit_code !== 0) {
    throw new Error("failed to extract base archive into " + jailRoot + ": " + extract.stderr);
  }
  if (templateBaseURL() !== "" && host.run(["test", "-e", jailRoot + "/bin/sh"]).exit_code !== 0) {
    throw new Error("template must contain a FreeBSD root with bin/sh at the archive root");
  }

  ensurePkgDBOwnership(jailRoot);

  if (host.run(["mkdir", "-p", jailRoot + "/dev"]).exit_code !== 0) {
    throw new Error("failed to create /dev in jail root");
  }

  try {
    copyHostResolvConf(jailRoot);
  } catch (e) {
    if (templateBaseURL() !== "" || dnsServers().length > 0) {
      throw e;
    }
    host.log(1, "could not install host resolv.conf in jail root " + jailRoot);
  }
}

function ensureJailMountPoints(jailRoot: string, workDir: string, cacheMountPath: string, workspaceHostDir: string): void {
  makeJailDirectories(jailRoot, ["tmp"]);
  if (escalator() !== "") {
    const chmod = host.run(escalate(["chroot", jailRoot, "/bin/chmod", "1777", "/tmp"]));
    if (chmod.exit_code !== 0) {
      throw new Error("failed to set jail /tmp permissions: " + chmod.stderr);
    }
  } else {
    if (host.run(["chmod", "1777", jailRoot + "/tmp"]).exit_code !== 0) {
      throw new Error("failed to set jail /tmp permissions");
    }
  }

  if (workspaceHostDir !== "" && workDir !== "") {
    if (host.run(["mkdir", "-p", workspaceHostDir]).exit_code !== 0) {
      throw new Error("failed to create workspace host dir " + workspaceHostDir);
    }
    makeJailDirectories(jailRoot, [stripLeading(workDir)]);
  }
  if (cacheMountPath !== "") {
    if (!pathExists(cacheMountPath)) {
      host.log(1, "WARNING: cache mount path " + cacheMountPath + " does not exist on the host; jail mount and startup will fail");
    }
    makeJailDirectories(jailRoot, ["cache"]);
  }
}

function buildJailConfig(
  jailName: string,
  jailRoot: string,
  mode: string,
  iface: string,
  ip4: string,
  gateway: string,
  workDir: string,
  cacheMountPath: string,
  workspaceHostDir: string,
): string {
  // These three reach the file as quoted mount sources/targets and are the only
  // unvalidated inputs; everything else below is checked before this runs
  // (validateInterfaceName, the IPv4 checks, validateJailName).
  validateJailConfPath("jail work_dir", workDir);
  validateJailConfPath("jail cache_mount_path", cacheMountPath);
  validateJailConfPath("jail workspace_base_path", workspaceHostDir);

  const lines: string[] = [];
  lines.push(jailName + " {");
  lines.push('  path = "' + jailRoot + '";');
  lines.push('  host.hostname = "jail-' + jailName + '.local";');
  if (mode === "vnet") {
    const jibName = jibNameForJail(jailName);
    const vnetInterface = "e0b_" + jibName;
    lines.push("  vnet;");
    lines.push('  vnet.interface = "' + vnetInterface + '";');
    lines.push("  devfs_ruleset = 11;");
    lines.push('  exec.prestart = "/usr/local/sbin/jib addm ' + jibName + ' ' + iface + '";');
    if (ip4 !== "") {
      lines.push('  exec.start = "/sbin/ifconfig ' + vnetInterface + ' ' + ip4 + ' up";');
      lines.push('  exec.start += "/sbin/route add default ' + gateway + '";');
      lines.push('  exec.start += "/bin/sh /etc/rc";');
    } else {
      lines.push('  exec.start = "/sbin/dhclient ' + vnetInterface + '";');
      lines.push('  exec.start += "/bin/sh /etc/rc";');
    }
    lines.push('  exec.poststop = "/usr/local/sbin/jib destroy ' + jibName + '";');
  } else if (ip4 !== "") {
    lines.push('  interface = "' + iface + '";');
    lines.push('  ip4.addr += "' + ip4 + '";');
  } else {
    lines.push("  ip4 = inherit;");
  }
  lines.push("  mount.devfs;");
  // No /tmp nullfs mount. The host's /tmp used to be mounted read-write into
  // every jail, which handed each workspace every other tenant's and the
  // daemon's temporary files; the jail now uses its own /tmp inside its root
  // (created and chmod 1777 by ensureJailMountPoints). unmountJailRoot still
  // unmounts <root>/tmp, because jails created by an earlier release do have
  // the host's /tmp mounted there and rm -rf'ing the root without unmounting it
  // would delete the host's /tmp contents.
  if (cacheMountPath !== "") {
    lines.push('  mount += "' + cacheMountPath + ' ' + jailRoot + '/cache nullfs rw 0 0";');
  }
  if (workspaceHostDir !== "") {
    const target = jailRoot + "/" + stripLeading(workDir);
    lines.push('  mount += "' + workspaceHostDir + ' ' + target + ' nullfs rw 0 0";');
  }
  lines.push("  exec.clean;");
  if (mode !== "vnet") {
    lines.push('  exec.start = "/bin/sh /etc/rc";');
  }
  lines.push('  exec.stop = "/bin/sh /etc/rc.shutdown";');
  // Raw sockets are granted by default only to VNET jails, whose network stack
  // is their own. A shared-IP jail sits on the host's stack with the host's
  // addresses, so a raw socket there can spoof neighbours and poison ARP for
  // hosts that never talked to a workspace at all — an escalation past the
  // isolation this runtime advertises. --freebsd-shared-raw-sockets restores
  // the old behaviour for operators who need ping(8)/traceroute(8) inside
  // shared-IP jails.
  if (mode === "vnet" || sharedRawSockets()) {
    lines.push("  allow.raw_sockets = 1;");
  }
  lines.push("  allow.sysvipc;");
  lines.push("}");
  return lines.join("\n");
}

function writeJailConfig(jailName: string, content: string): void {
  if (host.run(["tee", jailConfigPath(jailName)], { stdin: content }).exit_code !== 0) {
    throw new Error("failed to write jail config");
  }
}

function isBenignJailError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  if (s.indexOf("executable file not found") !== -1) {
    return false;
  }
  return (
    s.indexOf("not found") !== -1 ||
    s.indexOf("no such jail") !== -1 ||
    s.indexOf("not running") !== -1 ||
    s.indexOf("already stopped") !== -1
  );
}

// jailIsRunning asks jls(8) whether the jail still exists. The exit status is
// the signal, not the wording of an error message: `jail -r` reports "not
// found" for a missing mount or a wrapper's own failure too, and reading that
// as "already stopped" is what allowed a live jail's root to be rm -rf'd.
function jailIsRunning(jailName: string): boolean {
  return host.run(escalate(["jls", "-j", jailName])).exit_code === 0;
}

// waitForJailGone polls jls(8) until the jail is absent. A stopped jail is
// removed asynchronously by the kernel, so one immediate check is a race.
function waitForJailGone(jailName: string): boolean {
  const deadline = Date.now() + jailStopTimeoutMs();
  for (;;) {
    if (!jailIsRunning(jailName)) {
      return true;
    }
    if (Date.now() > deadline) {
      return false;
    }
    host.sleep(500);
  }
}

function destroyJail(jailName: string): void {
  validateJailName(jailName);
  const jailRoot = jailRootPath(jailName);

  const stop = host.run(escalate(["jail", "-r", jailName]));
  if (stop.exit_code !== 0 && !isBenignJailError(stop.stderr)) {
    throw new Error("failed to stop jail " + jailName + ": " + stop.stderr);
  }
  // A benign-looking stderr is not proof the jail stopped. Verify it with
  // jls(8) before anything destructive: deleting the root of a running jail
  // corrupts a live tenant, and recycling its address hands it to a stranger.
  if (!waitForJailGone(jailName)) {
    throw new Error("refusing to remove " + jailRoot + ": jail " + jailName + " is still running");
  }

  const rmConfig = host.run(["rm", "-f", jailConfigPath(jailName)]);
  if (rmConfig.exit_code !== 0) {
    throw new Error("failed to remove jail config " + jailConfigPath(jailName) + ": " + str(rmConfig.stderr).trim());
  }
  unmountJailRoot(jailRoot, true);
  removeJailRoot(jailRoot);

  host.ipam.release(jailName.replace(/^wsd-/, ""));
}

function validateJailName(jailName: string): void {
  if (str(jailName).trim() === "") {
    throw new Error("jail name is required");
  }
  if (jailName.indexOf("wsd-") !== 0) {
    throw new Error("jail name " + JSON.stringify(jailName) + " must start with \"wsd-\"");
  }
  if (jailName.indexOf("..") !== -1 || jailName.indexOf("/") !== -1 || jailName.indexOf("\\") !== -1 || !safeNameRE.test(jailName)) {
    throw new Error("invalid jail name " + JSON.stringify(jailName));
  }
}

function extractJailIPv4(config: string): string {
  let m = jailIP4AddrRE.exec(config);
  if (m) return stripCIDR(m[1]);
  m = jailIfconfigIPRE.exec(config);
  if (m) return stripCIDR(m[1]);
  return "";
}

function stripCIDR(addr: string): string {
  const i = addr.indexOf("/");
  return i >= 0 ? addr.slice(0, i) : addr;
}

function handleFor(jailName: string, workDir: string, vnetInterface: string): Handle {
  return {
    native_id: jailName,
    work_dir: workDir,
    username: "root",
    privilege: "root",
    os: "freebsd",
    vnet_interface: vnetInterface,
  };
}

const freebsdJailPlugin: RuntimePlugin = {
  name: "freebsd-jail",
  description: "FreeBSD jails, driven through jail(8)/jexec(8)",
  version: "1.0.1",
  os: "freebsd",
  isolation: "jail",
  binaries: [
    "jail", "jexec", "jls", "tar", "chroot", "umount", "chflags", "rm", "mkdir",
    "chmod", "chown", "cat", "test", "ls", "tee", "cp",
    "mdo", "sudo", "doas",
  ],
  // Both downloads go through host.fetch, which consults this same allow-list.
  // "$base-template-url" resolves to the operator's mirror host and port (an
  // unset option grants nothing); download.freebsd.org is the default source of
  // the base.txz root filesystem, declared so the gate is honest about what the
  // plugin actually reaches. No other host is reachable.
  http_domains: ["$base-template-url", "download.freebsd.org"],
  options: [
    { flag: "freebsd-release", type: "string", default: "15.1-RELEASE", usage: "FreeBSD release, or archive filename when base-template-url is configured" },
    { flag: "freebsd-arch", type: "string", default: "amd64", usage: "FreeBSD architecture used to construct the base.txz download URL (amd64, arm64, or i386)" },
    { flag: "freebsd-interface", type: "string", default: "", usage: "Host network interface for FreeBSD jails, e.g. vtnet0 (only needed with a fixed IP; may be supplied per workspace)" },
    { flag: "freebsd-ip4-address", type: "string", default: "", usage: "IPv4 address for FreeBSD jails: plain address in shared mode, CIDR address in VNET mode (optional, omit for DHCP)" },
    { flag: "freebsd-network-mode", type: "string", default: "shared", usage: "FreeBSD jail network mode: shared or vnet" },
    { flag: "freebsd-vnet-gateway", type: "string", default: "", usage: "IPv4 default gateway for VNET FreeBSD jails; required only with static IP in VNET mode" },
    { flag: "ip-base-network", type: "string", default: "", usage: "Base network in CIDR notation for automatic IP allocation, e.g. 192.168.1.200/24" },
    { flag: "ip-pool-size", type: "int", default: "0", usage: "Number of IP addresses to allocate from the base network; used with ip-base-network" },
    { flag: "freebsd-dns-servers", type: "string", default: "", usage: "Comma-separated DNS server IPs; overrides template/host resolv.conf; required for static VNET" },
    { flag: "escalation-command", type: "string", default: "mdo", usage: "Host privilege escalation command for jail(8)/jexec(8)/tar, e.g. mdo, sudo, or doas (empty runs directly)" },
    { flag: "jail-stop-timeout", type: "int", default: "30", usage: "Seconds to wait for jls(8) to confirm a jail has stopped before refusing to delete its root" },
    { flag: "base-template-url", type: "string", default: "", usage: "HTTP(S) directory URL containing custom jail archives; freebsd-release selects the filename" },
    { flag: "base-template-sha256", type: "string", default: "", usage: "Pinned SHA-256 of the base archive (template or default base.txz); empty trusts the download on first use" },
    { flag: "base-template-user", type: "string", default: "", usage: "HTTP Basic authentication username for jail template downloads" },
    { flag: "base-template-password-env", type: "string", default: "", usage: "Environment variable containing the template HTTP Basic authentication password" },
    { flag: "base-template-header", type: "string", default: "", usage: "Authentication header name for jail template downloads, e.g. Authorization" },
    { flag: "base-template-header-env", type: "string", default: "", usage: "Environment variable containing the complete template authentication header value" },
    { flag: "verify-signature", type: "bool", default: "false", usage: "Require a valid detached OpenPGP signature at <archive>.sig before using a jail template" },
    { flag: "template-public-key", type: "string", default: "", usage: "Local trusted OpenPGP public-key file for verify-signature (armored or binary)" },
    { flag: "freebsd-shared-raw-sockets", type: "bool", default: "false", usage: "Also grant allow.raw_sockets to shared-IP jails (VNET jails always get it). Needed for ping(8)/traceroute(8) in shared mode, but lets a workspace spoof packets on the host's L2 segment" },
  ],

  init(): void {
    validateTemplate();
    validateDNS();
    // --freebsd-arch only feeds the default base.txz URL; a template directory
    // names its own archive, so the check would be noise there.
    if (templateBaseURL() === "") {
      validateArch();
    }
    // A shared-IP jail shares the host's network stack, so "network off" can
    // only be expressed as a policy change (ip4=disable): the jail's address is
    // taken away, which stops new IPv4 sockets, but a connection that is
    // already established keeps working until it closes. Operators deserve to
    // hear that at startup rather than infer it from a workspace that is
    // supposed to be offline but still talks.
    if (networkMode() === "shared") {
      host.log(
        1,
        "freebsd-jail: network-mode=shared cannot drop established connections; " +
          "a finished workspace is cut with `jail -m ip4=disable`, which removes its IPv4 address " +
          "but leaves connections that are already open. Use --freebsd-network-mode=vnet for a link " +
          "that can be taken down.",
      );
    }
    if (escalator() !== "") {
      const res = host.run(escalate(["jls"]));
      if (res.exit_code !== 0) {
        throw new Error("privilege escalator " + escalator() + " is unavailable: " + res.stderr);
      }
    }
  },

  provision(spec: ProvisionSpec): Handle {
    const workspaceID = str(spec.workspace_id);
    validateWorkspaceID(workspaceID);
    // Host-visible names come from instance_id, never from workspace_id: the
    // jail name, its root path, its jail.conf filename, its hostname and its
    // VNET interface are all visible to every other tenant through `jls`,
    // /etc/jail.conf.d and the filesystem, and a workspace id is public.
    const instanceID = requireInstanceID(str(spec.instance_id));

    let iface = networkInterface();
    let ip4 = ip4Address();
    let mode = networkMode();
    let gateway = vnetGateway();
    const releaseName = release();

    if (str(spec.interface) !== "") {
      iface = str(spec.interface);
    }
    if (str(spec.ip4_address) !== "") {
      ip4 = str(spec.ip4_address);
    }

    // Auto-assign an IP from the shared pool when one is configured and no
    // explicit address was supplied.
    let allocated = false;
    if (ip4 === "" && hasIPPool()) {
      const assigned = host.ipam.allocate(instanceID);
      ip4 = assigned;
      allocated = true;
      if (gateway === "" && mode === "vnet") {
        gateway = host.ipam.gateway();
      }
    }

    // Everything past the allocation can fail; a failed provision must hand the
    // pooled address back, or repeated attempts exhaust the pool permanently.
    try {
      validateReleaseName(releaseName);
      if (mode === "") {
        mode = "shared";
      }
      if (mode !== "shared" && mode !== "vnet") {
        throw new Error("unsupported freebsd jail network mode " + JSON.stringify(mode) + " (want shared or vnet)");
      }
      if (mode === "vnet") {
        if (ip4 !== "") {
          validateVNETIP4Address(ip4);
          validateIP4Address(gateway);
          if (dnsServers().length === 0) {
            throw new Error("static freebsd VNET requires explicit DNS servers");
          }
        } else if (gateway !== "") {
          throw new Error("freebsd VNET gateway provided without an IPv4 address; provide a CIDR address or omit both for DHCP");
        }
      }
      if (mode === "vnet") {
        validateInterfaceName(iface);
      } else if (ip4 === "") {
        // DHCP: the jail inherits the host's addresses.
      } else {
        validateInterfaceName(iface);
        // ip4.addr accepts an optional /prefix, and core's IPAM hands pooled
        // addresses out as "addr/prefix", so shared mode must accept both
        // forms. validateIP4Address stays strict for the VNET gateway, which
        // must be a bare address.
        if (!isIPv4(ip4) && !isCIDRIPv4(ip4)) {
          throw new Error("invalid freebsd jail IPv4 address " + JSON.stringify(ip4));
        }
      }

      const jailName = "wsd-" + instanceID;
      const jibName = jibNameForJail(jailName);
      const vnetInterface = "e0b_" + jibName;

      const jailRoot = jailRootPath(jailName);
      validateJailRoot(jailRoot);

      let workspaceHostDir = "";
      if (str(spec.workspace_base_path) !== "") {
        workspaceHostDir = str(spec.workspace_base_path) + "/" + instanceID;
      }

      const rootExisted = pathExists(jailRoot);
      const baseArchive = ensureBaseArchive(releaseName);

      populateJailRoot(jailRoot, baseArchive);
      if (!rootExisted) {
        // Undo the root removal if anything downstream fails.
        host.onFail(escalate(["rm", "-rf", jailRoot]));
      }

      ensureJailMountPoints(jailRoot, str(spec.work_dir), str(spec.cache_mount_path), workspaceHostDir);

      const config = buildJailConfig(jailName, jailRoot, mode, iface, ip4, gateway, str(spec.work_dir), str(spec.cache_mount_path), workspaceHostDir);
      writeJailConfig(jailName, config);
      host.onFail(["rm", "-f", jailConfigPath(jailName)]);

      host.onFail(escalate(["jail", "-r", jailName]));
      const start = host.run(escalate(["jail", "-c", "-f", jailConfigPath(jailName)]));
      if (start.exit_code !== 0) {
        throw new Error("failed to start jail: " + start.stderr);
      }

      return handleFor(jailName, str(spec.work_dir), vnetInterface);
    } catch (e) {
      if (allocated) {
        host.ipam.release(instanceID);
      }
      throw e;
    }
  },

  destroy(handle: Handle): void {
    destroyJail(str(handle.native_id));
  },

  destroyByID(id: string): void {
    destroyJail(id);
  },

  // There is deliberately no destroyWorkspaceByID: the jail name is derived
  // from instance_id, which is random and independent of the workspace id, so
  // it cannot be recomputed from a workspace id. Core reaches the jail through
  // the state file (destroy/destroyByID) and, for a leftover with no state
  // entry, through cleanupOrphans.

  recover(nativeID: string, workDir: string): Handle {
    validateJailName(nativeID);
    const res = host.run(["cat", jailConfigPath(nativeID)]);
    if (res.exit_code !== 0) {
      throw new Error("jail " + nativeID + " not found");
    }
    // host.run truncates stdout at 8 MiB. A truncated jail.conf would still
    // parse, but a missing ip4.addr line would silently skip ipam.reserve and
    // let the next provision hand this jail's address to another workspace.
    // A jail.conf is a few hundred bytes, so truncation means something is
    // wrong and recovery must not proceed on a partial read.
    if (res.truncated) {
      throw new Error("refusing to recover jail " + nativeID + ": its config at " + jailConfigPath(nativeID) + " was truncated by host.run, so its address cannot be read");
    }
    const config = res.stdout;
    if (hasIPPool()) {
      const ip = extractJailIPv4(config);
      if (ip !== "") {
        host.ipam.reserve(nativeID.replace(/^wsd-/, ""), ip);
      }
    }
    return handleFor(nativeID, workDir, "e0b_" + jibNameForJail(nativeID));
  },

  cleanupOrphans(keep: string[]): number {
    const keepSet: Record<string, boolean> = {};
    for (const name of keep) {
      keepSet[name] = true;
    }
    let removed = 0;
    const ls = host.run(["ls", "-1", baseJailPath + "/" + containersDirName]);
    if (ls.exit_code !== 0) {
      return 0;
    }
    // A truncated listing ends mid-name, and the tail entry would then be a
    // directory that does not exist. Refuse to guess: report nothing removed
    // rather than act on a partial view of the containers directory.
    if (ls.truncated) {
      host.log(1, "cleanupOrphans: " + baseJailPath + "/" + containersDirName + " listing was truncated; skipping orphan cleanup");
      return 0;
    }
    for (const raw of str(ls.stdout).split("\n")) {
      const name = raw.trim();
      if (name.indexOf("wsd-") !== 0 || keepSet[name]) {
        continue;
      }
      try {
        destroyJail(name);
        removed++;
      } catch (e) {
        host.log(1, "cleanupOrphans failed for " + name + ": " + str(e));
      }
    }
    return removed;
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], _opts: ExecArgsOptions): string[] {
    const args = ["jexec"];
    if (workDir !== "") {
      args.push("-d", workDir);
    }
    args.push(str(handle.native_id), "env", "PATH=" + jailPath);
    for (const e of env || []) {
      args.push(e);
    }
    return escalate(args.concat(cmd));
  },

  setNetwork(handle: Handle, enabled: boolean): void {
    if (networkMode() === "vnet") {
      const vif = str(handle.vnet_interface);
      if (vif === "") {
        throw new Error("VNET jail " + str(handle.native_id) + " has no network interface");
      }
      const state = enabled ? "up" : "down";
      const res = host.run(escalate(["jexec", str(handle.native_id), "ifconfig", vif, state]));
      if (res.exit_code !== 0) {
        throw new Error("failed to set VNET jail network " + state + ": " + res.stderr);
      }
      return;
    }
    const mode = enabled ? "inherit" : "disable";
    const res = host.run(escalate(["jail", "-m", "name=" + str(handle.native_id), "ip4=" + mode]));
    if (res.exit_code !== 0) {
      throw new Error("failed to set jail network " + mode + ": " + res.stderr);
    }
    if (!enabled) {
      requireNoJailIPv4(str(handle.native_id));
    }
  },

  bootstrapCmd(): string[] | null {
    return ["sh", "-c", bootstrapScript];
  },
};

module.exports = freebsdJailPlugin;
