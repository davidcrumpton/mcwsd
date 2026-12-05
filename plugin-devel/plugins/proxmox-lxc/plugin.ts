/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * Proxmox VE LXC runtime plugin: provisions each workspace as an LXC container
 * on a Proxmox VE node, driven over the Proxmox REST API (in-process through
 * host.http with a stateless PVEAPIToken), and reached over SSH into the
 * container's IP address.
 *
 * Lifecycle maps onto the Proxmox REST API (`/nodes/{node}/lxc`, `.../status`,
 * `.../interfaces`, `.../tasks`); the transport maps onto ssh(1) — the same
 * remote model as the openbsd-vmd plugin. The Proxmox REST API has no
 * command-execution endpoint for containers, so per-command transport must be
 * SSH (or `pct exec` on the node, which this remote-oriented plugin does not
 * use).
 *
 * Networking mirrors the FreeBSD jail plugin: an explicit `proxmox-ip-address`
 * (CIDR) or an address allocated from the shared `ip-base-network`/`ip-pool-size`
 * pool yields a static `net0`; omitting both yields `net0=...,ip=dhcp`.
 *
 * A per-workspace `ip4_address` in the provision spec is honoured only when it
 * falls inside one of those operator-declared networks, because that address
 * becomes the destination of the daemon's ssh(1) call and therefore the place
 * the workspace's secrets are delivered. With neither option set there is no
 * network to authorise it against and the request is rejected; the workspace
 * uses DHCP instead.
 *
 * Options (the `--proxmox-*` flags):
 *   --proxmox-api-url / --proxmox-node / --proxmox-token-env  API endpoint + auth
 *   --proxmox-insecure-tls                                   accept the self-signed PVE cert
 *   --proxmox-storage / --proxmox-ostemplate / --proxmox-ostype / --proxmox-rootfs-size
 *   --proxmox-bridge / --proxmox-ip-address / --proxmox-gateway / --proxmox-dns-servers
 *   --ip-base-network / --ip-pool-size                        reserved: shared IP pool (core-owned)
 *   --proxmox-memory / --proxmox-swap / --proxmox-cores       container resources
 *   --proxmox-ssh-key / --proxmox-ssh-public-key / --proxmox-ssh-port / --proxmox-login-user
 *   --proxmox-guest-escalation-command                        guest escalator for a non-root login user
 *   --proxmox-boot-timeout / --proxmox-poll-interval / --proxmox-ssh-probe-timeout
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

// num accepts a number or a numeric string, and falls back to `def` only when
// the value is neither. Durations and sizes arrive as float64/int64 from the
// option binder; reading only `typeof v === "number"` would make a string-typed
// default collapse to the built-in default (a boot timeout of 0, for instance,
// which would make readiness polling give up immediately).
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

// Logging helpers. host.log levels: 1 warn, 2 info, 3 error. These make the
// lifecycle observable from the daemon log; host.run itself is silent.
function logInfo(msg: string): void {
  host.log(2, msg);
}
function logWarn(msg: string): void {
  host.log(1, msg);
}

// guestPath is exported for every command run in the guest. sshd starts a
// non-login shell, which may not include the full system path, so tools
// installed under /usr/bin or /usr/local/bin are pinned explicitly.
const guestPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";

const hostnamePrefix = "wsd-";

const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;
const ipv4RE = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;

// --- options ---

function apiURL(): string {
  return str(host.options["proxmox-api-url"]);
}
function nodeName(): string {
  return str(host.options["proxmox-node"]);
}
function tokenEnv(): string {
  return str(host.options["proxmox-token-env"]) || "PVE_API_TOKEN";
}
function apiToken(): string {
  return host.env(tokenEnv());
}
// insecureTLS reports whether certificate validation is disabled. It is opt-in:
// the default is a verified TLS connection, because every request carries a
// node-administrator API token (H1 in SECURITY_FINDINGS). A daemon that silently
// accepted any certificate would hand that token to an on-path attacker, so
// turning this on must be a deliberate operator choice and is logged at startup.
function insecureTLS(): boolean {
  return host.options["proxmox-insecure-tls"] === true;
}
function storage(): string {
  return str(host.options["proxmox-storage"]) || "local";
}
function ostemplate(): string {
  return str(host.options["proxmox-ostemplate"]);
}
function ostype(): string {
  return str(host.options["proxmox-ostype"]) || "debian";
}
// bridgeNameRE matches a Proxmox bridge or SDN VNet name. The bridge is
// interpolated into the net0 property string ("name=eth0,bridge=<value>,..."),
// which is a comma-separated list: a value containing ",ip=" or ",gw=" would
// append network settings of its own and rewrite the container's addressing, so
// the shape is enforced here rather than trusted from the option.
const bridgeNameRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

function bridge(): string {
  const value = str(host.options["proxmox-bridge"]) || "vmbr0";
  if (!bridgeNameRE.test(value)) {
    throw new Error("invalid proxmox bridge name " + JSON.stringify(value) + " (--proxmox-bridge)");
  }
  return value;
}
function ipAddress(): string {
  return str(host.options["proxmox-ip-address"]);
}
function gateway(): string {
  return str(host.options["proxmox-gateway"]);
}
function dnsServers(): string[] {
  return str(host.options["proxmox-dns-servers"])
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}
function memory(): number {
  return num(host.options["proxmox-memory"], 512);
}
function swap(): number {
  return num(host.options["proxmox-swap"], 512);
}
function cores(): number {
  return num(host.options["proxmox-cores"], 1);
}
function rootfsSize(): number {
  return num(host.options["proxmox-rootfs-size"], 8);
}
function sshKey(): string {
  return str(host.options["proxmox-ssh-key"]);
}
function sshPublicKeyPath(): string {
  const explicit = str(host.options["proxmox-ssh-public-key"]);
  return explicit !== "" ? explicit : sshKey() + ".pub";
}
function sshPort(): number {
  return num(host.options["proxmox-ssh-port"], 22);
}
function loginUser(): string {
  return str(host.options["proxmox-login-user"]) || "root";
}
function guestEscalation(): string {
  return str(host.options["proxmox-guest-escalation-command"]);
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
// Durations arrive as seconds (float64) from the option binder.
function bootTimeoutMs(): number {
  return num(host.options["proxmox-boot-timeout"], 300) * 1000;
}
function pollIntervalMs(): number {
  return num(host.options["proxmox-poll-interval"], 2) * 1000;
}
function probeTimeoutSec(): number {
  return num(host.options["proxmox-ssh-probe-timeout"], 20);
}

// --- validation helpers ---

function isIPv4(addr: string): boolean {
  const m = ipv4RE.exec(addr);
  if (!m) return false;
  for (let i = 1; i <= 4; i++) {
    const n = parseInt(m[i], 10);
    if (n < 0 || n > 255) return false;
  }
  return true;
}

function isCIDR(addr: string): boolean {
  const slash = addr.indexOf("/");
  if (slash < 0) return false;
  const ip = addr.slice(0, slash);
  const prefix = addr.slice(slash + 1);
  if (!/^\d{1,2}$/.test(prefix)) return false;
  const p = parseInt(prefix, 10);
  if (p < 0 || p > 32) return false;
  return isIPv4(ip);
}

function stripCIDR(addr: string): string {
  const i = addr.indexOf("/");
  return i >= 0 ? addr.slice(0, i) : addr;
}

// ipv4ToInt renders a dotted-quad as an unsigned 32-bit integer. Both inputs to
// ipv4InCIDR are already validated, so this does no checking of its own.
function ipv4ToInt(addr: string): number {
  const p = addr.split(".");
  return (((parseInt(p[0], 10) << 24) | (parseInt(p[1], 10) << 16) | (parseInt(p[2], 10) << 8) | parseInt(p[3], 10)) >>> 0);
}

// ipv4InCIDR reports whether addr falls inside cidr. Parenthesised because
// "a & b === c & d" would otherwise parse as "a & (b === c) & d".
function ipv4InCIDR(addr: string, cidr: string): boolean {
  const slash = cidr.indexOf("/");
  if (slash < 0) {
    return false;
  }
  const bits = parseInt(cidr.slice(slash + 1), 10);
  const mask = bits === 0 ? 0 : (0xffffffff << (32 - bits)) >>> 0;
  const net = ipv4ToInt(cidr.slice(0, slash));
  return ((ipv4ToInt(addr) & mask) >>> 0) === ((net & mask) >>> 0);
}

// declaredGuestNetworks returns the networks the operator has vouched for: the
// shared IP pool and the static --proxmox-ip-address. Both come from options,
// so neither can be chosen by a workspace.
function declaredGuestNetworks(): string[] {
  const nets: string[] = [];
  if (hasIPPool()) {
    nets.push(ipBaseNetwork());
  }
  if (ipAddress() !== "") {
    nets.push(ipAddress());
  }
  return nets;
}

// validateGuestAddress refuses an agent-supplied spec.ip4_address that does not
// fall inside a network the operator declared.
//
// The address in a provision request is caller-controlled, and it is not inert:
// it becomes the container's net0 ip, the address host.net.tcpProbe dials, and
// the address ssh(1) authenticates to with the workspace's injected key and
// host-key verification off (see assertContainerAddress for the corroborating
// check). Unconstrained, a workspace could name any host on the container
// bridge and have the daemon hand it the workspace's credentials. The set of
// legitimate addresses *is* knowable up front — it is the pool, or the static
// address — so anything outside it is a bug or an attack, and both are refused.
//
// An empty option set means the operator never declared an address space, so
// there is nothing to authorise against and the request is rejected rather than
// allowed through on trust.
function validateGuestAddress(addr: string): void {
  const ip = stripCIDR(addr);
  if (!isIPv4(ip)) {
    throw new Error("invalid container IPv4 address " + JSON.stringify(addr) + " (want address/prefix)");
  }
  const nets = declaredGuestNetworks();
  if (nets.length === 0) {
    throw new Error(
      "refusing the requested IPv4 address " +
        JSON.stringify(addr) +
        ": this plugin has no --ip-base-network or --proxmox-ip-address to authorise it against, " +
        "so a per-workspace address cannot be verified (omit ip4_address to use DHCP, " +
        "or configure the pool)",
    );
  }
  for (const net of nets) {
    if (ipv4InCIDR(ip, net)) {
      return;
    }
  }
  throw new Error(
    "refusing the requested IPv4 address " +
      JSON.stringify(addr) +
      ": it is outside every declared network (" +
      nets.join(", ") +
      "); a workspace may only name an address from the operator's pool",
  );
}

function validateWorkspaceID(id: string): void {
  if (str(id).trim() === "") {
    throw new Error("workspace id is required");
  }
  if (id.indexOf("..") !== -1 || id.indexOf("/") !== -1 || id.indexOf("\\") !== -1 || !safeNameRE.test(id)) {
    throw new Error("invalid workspace id " + JSON.stringify(id));
  }
}

// requireInstanceID returns the instance identity core assigns to a runtime
// instance, validated to the same safe-name rules as a workspace id. Every
// host-visible name this plugin creates is derived from it rather than from the
// workspace id, which is public: `pct list` and the PVE API would otherwise let
// any tenant enumerate other tenants' workspace ids.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("proxmox-lxc requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (value.indexOf("..") !== -1 || value.indexOf("/") !== -1 || value.indexOf("\\") !== -1 || !safeNameRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

// validateVMID accepts only the numeric VMID Proxmox uses (100..999999999,
// the range workspaceVMID() derives). A VMID reaches API paths and, via
// cleanupOrphans, comes straight out of a response body, so its shape is
// checked rather than assumed.
const vmidRE = /^[1-9][0-9]{2,8}$/;

function validateVMID(vmid: string): void {
  if (!vmidRE.test(vmid)) {
    throw new Error("invalid proxmox VMID " + JSON.stringify(vmid));
  }
}

// validateUPID guards a task id taken from a response body before it becomes a
// URL path segment. A UPID is "UPID:node:pid:pstart:starttime:type:id:user:",
// so its colons are structural and cannot be percent-encoded without changing
// the path Proxmox routes on; the shape is checked instead.
const upidRE = /^UPID:[A-Za-z0-9_.@!:-]+$/;

function validateUPID(upid: string): void {
  if (!upidRE.test(upid)) {
    throw new Error("invalid proxmox task id " + JSON.stringify(upid));
  }
}

function validateHostname(name: string): void {
  if (str(name).trim() === "") {
    throw new Error("proxmox container name is required");
  }
  if (name.indexOf(hostnamePrefix) !== 0) {
    throw new Error("proxmox container name " + JSON.stringify(name) + " must start with " + JSON.stringify(hostnamePrefix));
  }
  if (name.indexOf("..") !== -1 || name.indexOf("/") !== -1 || name.indexOf("\\") !== -1 || !safeNameRE.test(name)) {
    throw new Error("invalid proxmox container name " + JSON.stringify(name));
  }
}

function validateConfig(): void {
  if (apiURL() === "") {
    throw new Error("proxmox API URL is required (-proxmox-api-url)");
  }
  if (nodeName() === "") {
    throw new Error("proxmox node name is required (-proxmox-node)");
  }
  if (!nodeNameRE.test(nodeName())) {
    throw new Error("invalid proxmox node name " + JSON.stringify(nodeName()));
  }
  if (ostemplate() === "") {
    throw new Error("proxmox OS template is required (-proxmox-ostemplate)");
  }
  const base = ipBaseNetwork();
  const size = ipPoolSize();
  if ((base === "") !== (size === 0)) {
    throw new Error("ip-base-network and ip-pool-size must be set together");
  }
  if (base !== "" && !isCIDR(base)) {
    throw new Error("invalid ip-base-network " + JSON.stringify(base));
  }
  if (size < 0) {
    throw new Error("ip-pool-size must be positive, got " + size);
  }
  if (ipAddress() !== "" && !isCIDR(ipAddress())) {
    throw new Error("proxmox-ip-address must be a CIDR address (address/prefix), got " + JSON.stringify(ipAddress()));
  }
  if (gateway() !== "" && !isIPv4(gateway())) {
    throw new Error("invalid proxmox gateway " + JSON.stringify(gateway()));
  }
  // bridge() is what validates the name (it becomes part of net0's
  // comma-separated property string), so calling it here makes a bad value fail
  // at startup instead of at the first provision.
  bridge();
  for (const server of dnsServers()) {
    if (!isIPv4(server)) {
      throw new Error("invalid proxmox DNS server IP " + JSON.stringify(server));
    }
  }
}

// --- Proxmox REST API helpers (host.http + JSON.parse) ---

function apiBase(): string {
  return apiURL().replace(/\/+$/, "") + "/api2/json";
}

// nodeNameRE matches a Proxmox node name: it is an operator option that becomes
// a URL path segment, so a "/", "?" or "#" in it would silently address a
// different endpoint. The accessor is not the only defence — apiPath()
// percent-encodes every segment — but a node name that needs encoding is a
// configuration mistake worth reporting as one.
const nodeNameRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

// apiPath builds an API path from a node-relative tail, percent-encoding the
// node name and any further dynamic segments the caller passes through seg().
//
// Path segments used to be concatenated raw, which is the same class of bug as
// an unencoded query value: a "?" in a vmid taken from an API response, or a
// "#" in an operator's node name, truncates the path or injects a query, so the
// request addresses an endpoint nobody asked for. encodeURIComponent is the
// right encoder for a path segment (it is not a substitute for
// host.url.buildQuery, which stays the only encoder used for form values).
function seg(v: string): string {
  return encodeURIComponent(v);
}

function apiPath(tail: string): string {
  return "/nodes/" + seg(nodeName()) + tail;
}

// authConfig and apiArgs are gone: they built a curl invocation whose
// Authorization header travelled as a config on stdin, purely to keep the token
// out of argv (which is world-readable via /proc/<pid>/cmdline). host.http sets
// the header in-process, so there is no argv to leak into and no curl config
// syntax to quote around.
//
// APIResult is the outcome of one API request, classified rather than thrown.
//
// A nullable "data or null" return cannot express the distinction a destructive
// call depends on: "Proxmox answered and the object is not there" versus "we
// could not ask" (expired token, 5xx, proxy error, transport failure). Folding
// both into null is what let an auth failure disable the VMID-collision guard.
interface APIResult {
  /** The request completed with a 2xx and a well-formed PVE body. */
  ok: boolean;
  /** HTTP status, or 0 when the request never produced a response. */
  status: number;
  /** The parsed `data` member (or the whole body when there is no `data`). */
  data: any;
  /** Human-readable failure reason; "" when ok. */
  error: string;
  /** The API answered and said the object does not exist (404). */
  absent: boolean;
}

// apiRequest runs an API request and classifies the outcome. It never throws.
//
// Proxmox takes GET/DELETE parameters as URL query parameters and POST/PUT
// parameters as an x-www-form-urlencoded body; sending a body on DELETE is
// rejected with "Unexpected content for method 'DELETE'".
//
// One-shot calls log their method+path and any error; poll loops pass
// quiet=true to avoid a log line every poll interval.
function apiRequest(method: string, path: string, form: Array<[string, string]>, quiet?: boolean): APIResult {
  if (!quiet) {
    logInfo("proxmox-api " + method + " " + path);
  }

  const encoded = host.url.buildQuery(form);
  const headers: Record<string, string> = { Authorization: "PVEAPIToken=" + apiToken() };
  let url = apiBase() + path;
  let body = "";
  if (method === "GET" || method === "DELETE") {
    if (encoded !== "") {
      url += "?" + encoded;
    }
  } else if (encoded !== "") {
    // Only declare a form body when there is one: curl sent no Content-Type for
    // a parameterless POST (e.g. status/start), and neither do we.
    headers["Content-Type"] = "application/x-www-form-urlencoded";
    body = encoded;
  }

  let res: any;
  try {
    res = host.http.request({
      url,
      method,
      headers,
      body,
      // Bound every API call so a hung connection cannot block a provision
      // indefinitely. All API responses are small JSON returned within
      // seconds; 30s matches the curl --max-time this replaced.
      timeout_seconds: 30,
      insecure_tls: insecureTLS(),
    });
  } catch (e) {
    const msg = "proxmox API " + method + " " + path + " failed: " + str((e as Error).message);
    logWarn("proxmox-api " + method + " " + path + " failed: " + str((e as Error).message));
    return { ok: false, status: 0, data: null, error: msg, absent: false };
  }

  const status = typeof res.status === "number" ? res.status : 0;
  const bodyText = str(res.body).trim();
  let parsed: any = null;
  let parsedOK = true;
  if (bodyText !== "") {
    try {
      parsed = JSON.parse(bodyText);
    } catch (e) {
      parsedOK = false;
    }
  }

  if (status >= 400) {
    // A 4xx/5xx is a failure even when the body parses to JSON with a `data`
    // member. A reverse proxy's error envelope or a half-applied PVE response
    // would otherwise be returned as a successful result to provision,
    // waitForTask and cleanupOrphans.
    const hasErrors = parsedOK && parsed && parsed.errors !== undefined && parsed.errors !== null;
    const detail = hasErrors ? JSON.stringify(parsed.errors) : bodyText.slice(0, 200);
    const msg = "proxmox API " + method + " " + path + " returned HTTP " + status + (detail !== "" ? ": " + detail : "");
    logWarn("proxmox-api " + method + " " + path + " returned HTTP " + status + (detail !== "" ? ": " + detail : ""));
    return { ok: false, status, data: null, error: msg, absent: status === 404 };
  }

  if (!parsedOK) {
    const msg = "proxmox API " + method + " " + path + " returned non-JSON (HTTP " + status + "): " + bodyText.slice(0, 200);
    logWarn("proxmox-api " + method + " " + path + " returned non-JSON (HTTP " + status + "): " + bodyText.slice(0, 200));
    return { ok: false, status, data: null, error: msg, absent: false };
  }
  if (parsed && parsed.errors !== undefined && parsed.errors !== null) {
    const msg = "proxmox API " + method + " " + path + " error: " + JSON.stringify(parsed.errors);
    logWarn("proxmox-api " + method + " " + path + " error: " + JSON.stringify(parsed.errors));
    return { ok: false, status, data: null, error: msg, absent: false };
  }
  const data = parsed && parsed.data !== undefined ? parsed.data : parsed;
  return { ok: true, status, data, error: "", absent: false };
}

// apiCall runs an API request and throws unless it succeeded, returning the
// parsed `data` member (or the full body when there is no `data`).
function apiCall(method: string, path: string, form: Array<[string, string]>, quiet?: boolean): any {
  const res = apiRequest(method, path, form, quiet);
  if (!res.ok) {
    throw new Error(res.error);
  }
  return res.data;
}

// apiCallLenient returns null instead of throwing on an API error, for readiness
// polling where "not ready yet" is the expected end state and the caller cannot
// act on the distinction. Never use it where absence and failure must be told
// apart — use apiTry for that.
function apiCallLenient(method: string, path: string, form: Array<[string, string]>): any {
  const res = apiRequest(method, path, form, true);
  return res.ok ? res.data : null;
}

// apiTry returns the classified result for callers that must distinguish a
// missing object from an API that did not answer.
function apiTry(method: string, path: string, form: Array<[string, string]>): APIResult {
  return apiRequest(method, path, form, true);
}

// ContainerListing is the answer to "which containers exist on this node?".
// `known` is false when the API did not answer, so a caller can never mistake
// "we could not ask" for "there is nothing there".
interface ContainerListing {
  known: boolean;
  vmids: Record<string, boolean>;
  reason: string;
}

// listContainers enumerates the node's containers. It is the authoritative
// existence check: unlike a per-VMID GET it succeeds even when the container is
// missing, and a body that is not a list is reported as unknown rather than as
// an empty node.
function listContainers(): ContainerListing {
  const res = apiTry("GET", apiPath("/lxc"), []);
  if (!res.ok) {
    return { known: false, vmids: {}, reason: res.error };
  }
  if (!Array.isArray(res.data)) {
    return { known: false, vmids: {}, reason: "the container list was not an array: " + JSON.stringify(res.data).slice(0, 120) };
  }
  const vmids: Record<string, boolean> = {};
  for (let i = 0; i < res.data.length; i++) {
    const vmid = str(res.data[i] && res.data[i].vmid);
    if (vmid !== "") {
      vmids[vmid] = true;
    }
  }
  return { known: true, vmids, reason: "" };
}

// workspaceVMID derives a candidate Proxmox VMID (100..999999999) from the
// workspace ID. It replaces GET /cluster/nextid, whose returned value is not
// atomic across concurrent provisions: two simultaneous provisions read the
// same "next free" ID and collide.
//
// The modulus does NOT add entropy: h is a 32-bit FNV-1a value, so there are
// only 2^32 distinct inputs and the collision probability for N workspaces is
// about N^2/2^33 — roughly 1.2e-4 at 1,000 workspaces and 1.2% at 10,000. That
// is small but not "astronomically unlikely", and a collision would make
// destroy/stop/exec address another workspace's container. The hash is
// therefore treated as a *hint*, never as proof of identity:
// assertContainerIdentity() compares the container's configured hostname
// against the expected one before every destructive call and refuses on a
// mismatch, so a collision degrades to a clean error instead of acting on the
// wrong container.
function workspaceVMID(workspaceID: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < workspaceID.length; i++) {
    h ^= workspaceID.charCodeAt(i);
    h = (h * 0x01000193) >>> 0;
  }
  return 100 + (h % 999999900);
}

// assertContainerIdentity refuses to touch a container that is not the expected
// "wsd-<instance-id>". This is what makes the 32-bit VMID safe to derive: a
// collision, a stale VMID, or an operator renumbering can no longer redirect a
// destructive call to a stranger's container.
//
// The failure path is the whole point. Reading the config through a nullable
// helper treated *every* error — a rotated token, a 500, a proxy 502, a network
// blip — as "no hostname, therefore no conflict", which disabled the guard in
// precisely the conditions it exists for. Instead: a config read that fails is
// resolved by asking the node which containers exist, which is authoritative and
// still answers when the per-VMID endpoint does not. Only a positive "absent"
// passes; anything else throws, so destroy stays idempotent for a container that
// is genuinely gone while refusing to act on one it could not verify.
function assertContainerIdentity(vmid: string, expectedHostname: string): void {
  if (expectedHostname === "") {
    return;
  }
  const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/config"), []);
  if (res.ok) {
    const actual = res.data && res.data.hostname ? str(res.data.hostname) : "";
    if (actual === "") {
      throw new Error(
        "refusing to act on container " + vmid + ": the API returned its config without a hostname, so it cannot be matched to " + JSON.stringify(expectedHostname),
      );
    }
    if (actual !== expectedHostname) {
      throw new Error(
        "refusing to act on container " +
          vmid +
          ": it is " +
          JSON.stringify(actual) +
          ", expected " +
          JSON.stringify(expectedHostname) +
          " (VMID collision or stale mapping)",
      );
    }
    return;
  }

  const listing = listContainers();
  if (listing.known && !listing.vmids[vmid]) {
    // Confirmed absent by an independent, authoritative read: nothing to guard.
    return;
  }
  throw new Error(
    "cannot verify that container " +
      vmid +
      " is " +
      JSON.stringify(expectedHostname) +
      ": " +
      res.error +
      (listing.known
        ? " (the node's container list still contains it)"
        : " (and the container list could not be read either: " + listing.reason + ")"),
  );
}

// containerNet0IP returns the static IPv4 address configured in a container's
// net0 property string ("name=eth0,bridge=vmbr0,ip=10.0.0.5/24,gw=..."), or ""
// when net0 is DHCP/manual or cannot be read. The value comes from Proxmox over
// the authenticated API, never from the guest.
function containerNet0IP(cfg: any): string {
  if (!cfg || typeof cfg.net0 !== "string") {
    return "";
  }
  const fields = str(cfg.net0).split(",");
  for (const field of fields) {
    const eq = field.indexOf("=");
    if (eq < 0) {
      continue;
    }
    if (field.slice(0, eq).trim() !== "ip") {
      continue;
    }
    const value = field.slice(eq + 1).trim();
    if (value === "" || value === "dhcp" || value === "manual") {
      return "";
    }
    return stripCIDR(value);
  }
  return "";
}

// assertContainerAddress refuses to hand back a handle whose SSH destination is
// not the address Proxmox has configured for this VMID.
//
// verifyGuestIdentity() cannot carry this weight on its own: it asks the guest
// to report its own hostname, and the expected value is "wsd-<workspace-id>",
// which any sshd can echo — an sshd on the wrong host accepts any key, so
// authentication proves nothing about *which* host answered either. The
// authoritative statement is Proxmox's own net0 for this VMID, which the
// workspace cannot write.
//
// What this catches: a VMID collision or a stale mapping where the container at
// this VMID is not the one this provision configured, so the address the daemon
// is about to connect to belongs to a stranger. It does not catch an attacker
// that answers ARP for a legitimately-configured address on the same L2 segment;
// that needs bridge-level port isolation or pinned host keys, neither of which a
// plugin can arrange. DHCP containers report no static net0 address, so there is
// nothing to compare — their address came from Proxmox's own /interfaces reply,
// not from the caller.
function assertContainerAddress(vmid: string, ip: string): void {
  if (ip === "") {
    return;
  }
  const cfg = apiCallLenient("GET", apiPath("/lxc/" + seg(vmid) + "/config"), []);
  const declared = containerNet0IP(cfg);
  if (declared === "") {
    return;
  }
  if (declared !== ip) {
    throw new Error(
      "refusing to use container " +
        vmid +
        " at " +
        ip +
        ": Proxmox has its net0 address as " +
        JSON.stringify(declared) +
        " (VMID collision or stale mapping)",
    );
  }
}

// vmidFromHostname returns the VMID for a "wsd-<workspace-id>" hostname.
function vmidFromHostname(hostname: string): string {
  return String(workspaceVMID(hostname.replace(/^wsd-/, "")));
}

// containerStatus returns the container's status string, or "" when the API
// gives no status (absent container, or no answer). Callers that must tell the
// two apart use apiTry directly.
function containerStatus(vmid: string): string {
  const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/status/current"), []);
  return res.ok && res.data && res.data.status ? str(res.data.status) : "";
}

// taskLogTail returns the last few lines of a task's Proxmox-side log, so a
// stuck or failed task surfaces the actual worker error instead of just
// "running"/"failed".
function taskLogTail(upid: string, lines: number): string {
  validateUPID(upid);
  const data: any = apiCallLenient("GET", apiPath("/tasks/" + upid + "/log"), []);
  if (!data || !Array.isArray(data) || data.length === 0) {
    return "";
  }
  const last = data.slice(-lines);
  const texts: string[] = [];
  for (let i = 0; i < last.length; i++) {
    const t = str(last[i] && last[i].t).trim();
    if (t !== "") {
      texts.push(t);
    }
  }
  return texts.join(" | ");
}

// waitingWarn emits a periodic "still waiting" warning so a stalled provision
// is visible in the daemon log instead of hanging silently. Returns the new
// last-warn timestamp.
function waitingWarn(lastWarn: number, what: string): number {
  const now = Date.now();
  if (now - lastWarn >= 15000) {
    logWarn("proxmox: still waiting for " + what);
    return now;
  }
  return lastWarn;
}

// waitForTask polls a task UPID until it finishes, failing fast on a non-OK
// exit status. A stuck task surfaces its Proxmox-side log tail so the cause
// (template/storage/lock) is visible from the daemon.
function waitForTask(upid: string): void {
  validateUPID(upid);
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (;;) {
    const data: any = apiCall("GET", apiPath("/tasks/" + upid + "/status"), [], true);
    if (data && data.status === "stopped") {
      const exit = str(data.exitstatus);
      if (exit !== "" && exit !== "OK" && exit !== "WARNINGS") {
        const tail = taskLogTail(upid, 5);
        throw new Error("proxmox task " + upid + " failed: " + exit + (tail !== "" ? " (log: " + tail + ")" : ""));
      }
      if (exit === "WARNINGS") {
        logWarn("proxmox: task " + upid + " completed with warnings (see container task log)");
      }
      return;
    }
    if (Date.now() > deadline) {
      const tail = taskLogTail(upid, 5);
      throw new Error("timed out waiting for proxmox task " + upid + (tail !== "" ? " (last log: " + tail + ")" : ""));
    }
    const now = Date.now();
    if (now - lastWarn >= 15000) {
      const tail = taskLogTail(upid, 3);
      logWarn("proxmox: task " + upid + " still running" + (tail !== "" ? ": " + tail : ""));
      lastWarn = now;
    }
    host.sleep(pollIntervalMs());
  }
}

// waitForRunning polls status/current until the container reports "running".
// A definite API error (auth, 5xx, transport) will not clear by waiting, so it
// is reported at once instead of burning the whole boot timeout and then
// surfacing as a misleading "timed out".
function waitForRunning(vmid: string): void {
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (;;) {
    const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/status/current"), []);
    if (res.ok) {
      const status = res.data && res.data.status ? str(res.data.status) : "";
      if (status === "running") {
        return;
      }
    } else if (!res.absent) {
      throw new Error("failed to query container " + vmid + " status: " + res.error);
    }
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for container " + vmid + " to become running");
    }
    lastWarn = waitingWarn(lastWarn, "container " + vmid + " to run");
    host.sleep(pollIntervalMs());
  }
}

// firstIPv4 extracts the first non-loopback IPv4 address from the /interfaces
// response. The address may appear under `inet` (plain or CIDR) or under the
// `ip-addresses` array (as `ip-address`), depending on the Proxmox version and
// whether the interface is DHCP or static.
function firstIPv4(ifaces: any[]): string {
  for (let i = 0; i < ifaces.length; i++) {
    const iface = ifaces[i];
    if (!iface) continue;
    const inet = stripCIDR(str(iface.inet));
    if (inet !== "" && isIPv4(inet) && inet.indexOf("127.") !== 0) {
      return inet;
    }
    const addrs = iface["ip-addresses"];
    if (Array.isArray(addrs)) {
      for (let j = 0; j < addrs.length; j++) {
        const ip = stripCIDR(str(addrs[j] && addrs[j]["ip-address"]));
        if (ip !== "" && isIPv4(ip) && ip.indexOf("127.") !== 0) {
          return ip;
        }
      }
    }
  }
  return "";
}

// getContainerIP returns the container's IPv4 address. For a static address it
// is known up front and returned immediately; for DHCP it polls the
// /interfaces endpoint until an address appears.
function getContainerIP(vmid: string, fallback: string): string {
  if (fallback !== "") {
    return fallback;
  }
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (;;) {
    const raw: any = apiCallLenient("GET", apiPath("/lxc/" + seg(vmid) + "/interfaces"), []);
    const ifaces: any[] = Array.isArray(raw) ? raw : [];
    const ip = firstIPv4(ifaces);
    if (ip !== "") {
      return ip;
    }
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for container " + vmid + " to obtain an IPv4 address (interfaces: " + JSON.stringify(raw) + ")");
    }
    const now = Date.now();
    if (now - lastWarn >= 15000) {
      logWarn("proxmox: still waiting for container " + vmid + " IPv4 (interfaces: " + JSON.stringify(raw) + ")");
      lastWarn = now;
    }
    host.sleep(pollIntervalMs());
  }
}

// --- SSH transport helpers (ported from the openbsd-vmd plugin) ---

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
// interpreted by the guest's shell rather than the local one.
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
// (`sudo sh -c '<inner>'`) when one is configured and the login user is not root.
function remotePayload(escalation: string, cmd: string[], workDir: string, env: string[]): string {
  const inner = buildRemoteCommand(cmd, workDir, env);
  if (escalation !== "") {
    return escalation + " sh -c " + quoteArg(inner);
  }
  return inner;
}

// sshArgv assembles the ssh(1) argument vector.
function sshArgv(ip: string, port: number, user: string, keyPath: string, payload: string, connectTimeout: number): string[] {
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
// reason retrying cannot fix.
function isFatalSSHProbeError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  return (
    s.indexOf("permission denied (publickey") !== -1 ||
    s.indexOf("permission denied (keyboard-interactive") !== -1 ||
    s.indexOf("sudo:") !== -1 ||
    s.indexOf("doas:") !== -1 ||
    s.indexOf("operation not permitted") !== -1
  );
}

// handleFor builds the per-workspace handle. Beyond the four fixed fields it
// carries the SSH connection details (ip/port/key/escalation) that execArgs
// needs, plus the hostname and VMID for lifecycle operations.
function handleFor(vmid: string, hostname: string, ip: string, workDir: string): Handle {
  const user = loginUser();
  const privilege: "root" | "user" = user === "root" ? "root" : "user";
  const escalation = user === "root" ? "" : guestEscalation();
  return {
    native_id: hostname,
    work_dir: workDir,
    username: user,
    privilege: privilege,
    os: "linux",
    vmid: vmid,
    hostname: hostname,
    ip: ip,
    port: sshPort(),
    key_path: sshKey(),
    escalation: escalation,
  };
}

// waitForSSH polls until the container at ip accepts SSH commands. It proceeds
// in two stages: the TCP port opening, then a real SSH command succeeding
// (which also proves the injected key and login user work). The ARP stage from
// the vmd plugin is omitted because a remote daemon host is not on the same
// L2 segment as the container's bridge.
function waitForSSH(ip: string, expectedHostname: string): void {
  const deadline = Date.now() + bootTimeoutMs();
  const port = sshPort();
  const user = loginUser();
  const key = sshKey();
  const escalation = user === "root" ? "" : guestEscalation();

  // Stage 1: the SSH port must accept a TCP connection. host.net.tcpProbe
  // replaces nc(1): the container address is assigned by Proxmox or supplied
  // per workspace, so no binary and no address list is needed to check it.
  let lastWarn = Date.now();
  for (;;) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for TCP " + ip + ":" + port + " to open");
    }
    if (host.net.tcpProbe(ip, port, { timeoutMs: 3000 }).open) {
      break;
    }
    lastWarn = waitingWarn(lastWarn, "TCP " + ip + ":" + port + " to open");
    host.sleep(2000);
  }

  // Stage 2: a real SSH command must succeed, and the guest must prove it is
  // the container we asked for before any secret is delivered to it.
  const probePayload = remotePayload(escalation, ["true"], "", ["PATH=" + guestPath]);
  const idPayload = remotePayload(escalation, ["hostname"], "", ["PATH=" + guestPath]);
  lastWarn = Date.now();
  for (;;) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for SSH on " + ip + " to accept commands");
    }
    const res = host.run(sshArgv(ip, port, user, key, probePayload, probeTimeoutSec()));
    if (res.exit_code === 0) {
      verifyGuestIdentity(ip, port, user, key, idPayload, expectedHostname);
      return;
    }
    if (isFatalSSHProbeError(res.stderr)) {
      throw new Error("SSH to " + ip + " is reachable but the guest login/escalation is misconfigured: " + str(res.stderr).trim());
    }
    lastWarn = waitingWarn(lastWarn, "SSH on " + ip + " to accept commands");
    host.sleep(2000);
  }
}

// verifyGuestIdentity asks the guest for its hostname and compares it to the
// container name we created.
//
// This is a consistency check, not an authenticity proof, and it is deliberately
// not relied on as one. The expected value is "wsd-<workspace-id>", which is
// public and which any sshd can echo; and because host-key verification is off
// (no per-workspace known_hosts exists yet) a rogue sshd accepts the injected
// key regardless of whether it holds the matching private half, so a successful
// login says nothing about which host answered either. The check that actually
// binds the address to this VMID is assertContainerAddress(), which reads net0
// from Proxmox over the authenticated API — a value the workspace cannot write.
// What is left here is the cheap in-band sanity check: a container that booted
// from the wrong template, or a DHCP lease that moved, shows up as a mismatch.
function verifyGuestIdentity(ip: string, port: number, user: string, key: string, idPayload: string, expected: string): void {
  if (expected === "") {
    return;
  }
  const res = host.run(sshArgv(ip, port, user, key, idPayload, probeTimeoutSec()));
  if (res.exit_code !== 0) {
    throw new Error("could not verify the guest identity at " + ip + ": " + str(res.stderr).trim());
  }
  const actual = str(res.stdout).trim().split("\n")[0].trim();
  if (actual !== expected) {
    throw new Error(
      "guest at " +
        ip +
        " reports hostname " +
        JSON.stringify(actual) +
        ", expected " +
        JSON.stringify(expected) +
        "; refusing to use it",
    );
  }
}

// waitForContainerGone polls the node's container list until `vmid` is absent.
// Deleting a container is an asynchronous PVE task, so the row can linger after
// the DELETE returns; a fixed sleep would be a guess in both directions.
function waitForContainerGone(vmid: string): ContainerListing {
  const deadline = Date.now() + bootTimeoutMs();
  let last: ContainerListing = { known: false, vmids: {}, reason: "no attempt made" };
  for (;;) {
    last = listContainers();
    if (last.known && !last.vmids[vmid]) {
      return last;
    }
    if (Date.now() > deadline) {
      return last;
    }
    host.sleep(pollIntervalMs());
  }
}

// destroyVM stops and removes a container by VMID, releasing its pooled IP.
// It is idempotent: a container that is already stopped or gone is not an error.
//
// The address is released only after the container is verified gone. Releasing
// it earlier is the one failure this function must not have: a swallowed auth
// error or 5xx on the DELETE would hand the address back to the allocator while
// the container still held it, and the next workspace would be given the same
// IP — two containers on one address.
function destroyVM(vmid: string, instanceID: string): void {
  if (vmid === "") {
    return;
  }
  // cleanupOrphans takes the VMID straight out of an API response. apiPath()
  // percent-encodes it, but a VMID is a number in Proxmox, so anything else is
  // a malformed answer and not something to send a DELETE for.
  validateVMID(vmid);
  // Never act on a VMID that no longer names this workspace's container.
  if (instanceID !== "") {
    assertContainerIdentity(vmid, hostnamePrefix + instanceID);
  }
  // Stop first: a running container cannot be removed. Wait for the stop task
  // so the delete below does not race an in-progress stop (which leaves the
  // container locked). A container that is already stopped yields no task.
  const stop = apiCallLenient("POST", apiPath("/lxc/" + seg(vmid) + "/status/stop"), []);
  if (typeof stop === "string" && stop !== "") {
    try {
      waitForTask(stop);
    } catch (e) {
      logWarn("proxmox: stop task for " + vmid + " did not complete cleanly, deleting anyway");
    }
  }
  // Remove, purging volumes and force-destroying if still running. A 404 means
  // it was already gone, which is the idempotent case rather than a failure.
  const del = apiTry("DELETE", apiPath("/lxc/" + seg(vmid)), [
    ["force", "1"],
    ["purge", "1"],
    ["destroy-unreferenced-disks", "1"],
  ]);
  if (!del.ok && !del.absent) {
    throw new Error("failed to remove container " + vmid + ", so its address is not released: " + del.error);
  }
  const gone = waitForContainerGone(vmid);
  if (!gone.known) {
    throw new Error("container " + vmid + " may still exist: the container list could not be read after the delete (" + gone.reason + "); its address is not released");
  }
  if (gone.vmids[vmid]) {
    throw new Error("container " + vmid + " is still present after the delete; its address is not released");
  }
  // Releasing an unpooled workspace is a no-op in core, so this is safe to
  // call unconditionally (mirrors the FreeBSD jail plugin).
  if (instanceID !== "") {
    host.ipam.release(instanceID);
  }
}

const proxmoxLXCPlugin: RuntimePlugin = {
  name: "proxmox-lxc",
  description: "Proxmox VE LXC containers, driven through the REST API and ssh(1)",
  version: "1.1.0",
  os: "linux",
  isolation: "container",
  binaries: ["ssh", "cat", "test"],
  // host.http may reach exactly the endpoint the operator configured: "$flag"
  // resolves to the host and port of that option's value, so changing
  // --proxmox-api-url changes the allow-list with it. No literal hostname is
  // baked in, and nothing else is reachable.
  http_domains: ["$proxmox-api-url"],
  // The PVE node normally presents a self-signed certificate on :8006. This
  // grants the capability; the request still asks for it per call, so the
  // operator's --proxmox-insecure-tls stays authoritative.
  http_insecure_tls: true,
  options: [
    {
      flag: "proxmox-api-url",
      type: "string",
      default: "",
      usage: "Base URL of the Proxmox VE API, e.g. https://pve.example:8006",
    },
    {
      flag: "proxmox-node",
      type: "string",
      default: "",
      usage: "Proxmox VE node name that containers are created on",
    },
    {
      flag: "proxmox-token-env",
      type: "string",
      default: "PVE_API_TOKEN",
      usage: "Environment variable holding the Proxmox API token (PVEAPIToken=user@realm!id=uuid)",
    },
    {
      flag: "proxmox-insecure-tls",
      type: "bool",
      default: "false",
      usage: "Accept the Proxmox VE TLS certificate without verifying it; only for self-signed certificates you control",
    },
    {
      flag: "proxmox-storage",
      type: "string",
      default: "local",
      usage: "Storage the container rootfs volume is allocated on",
    },
    {
      flag: "proxmox-ostemplate",
      type: "string",
      default: "",
      usage: "OS template or OCI image used to create containers, e.g. local:vztmpl/debian-12-standard_12.7-1_amd64.tar.zst",
    },
    {
      flag: "proxmox-ostype",
      type: "string",
      default: "debian",
      usage: "OS type used for in-container setup: debian, ubuntu, alpine, unmanaged, ...",
    },
    {
      flag: "proxmox-rootfs-size",
      type: "int",
      default: "8",
      usage: "Container rootfs size in GiB",
    },
    {
      flag: "proxmox-bridge",
      type: "string",
      default: "vmbr0",
      usage: "Bridge the container's net0 interface is attached to",
    },
    {
      flag: "proxmox-ip-address",
      type: "string",
      default: "",
      usage: "Static container IPv4 address in CIDR form, e.g. 192.168.1.50/24; empty uses DHCP",
    },
    {
      flag: "proxmox-gateway",
      type: "string",
      default: "",
      usage: "IPv4 default gateway for a static container address; empty uses the pool gateway",
    },
    {
      flag: "proxmox-dns-servers",
      type: "string",
      default: "",
      usage: "Comma-separated DNS server IPs; defaults to the host configuration",
    },
    {
      flag: "ip-base-network",
      type: "string",
      default: "",
      usage: "Base network in CIDR notation for automatic IP allocation, e.g. 192.168.1.200/24",
    },
    {
      flag: "ip-pool-size",
      type: "int",
      default: "0",
      usage: "Number of addresses to allocate from --ip-base-network",
    },
    {
      flag: "proxmox-memory",
      type: "int",
      default: "512",
      usage: "Container RAM in MB",
    },
    {
      flag: "proxmox-swap",
      type: "int",
      default: "512",
      usage: "Container swap in MB",
    },
    {
      flag: "proxmox-cores",
      type: "int",
      default: "1",
      usage: "Number of CPU cores assigned to the container",
    },
    {
      flag: "proxmox-ssh-key",
      type: "string",
      default: "/var/wsd/agent_ed25519",
      usage: "Host path to the SSH private key used to reach containers",
    },
    {
      flag: "proxmox-ssh-public-key",
      type: "string",
      default: "",
      usage: "Host path to the SSH public key injected via ssh-public-keys; empty derives <ssh-key>.pub",
    },
    {
      flag: "proxmox-ssh-port",
      type: "int",
      default: "22",
      usage: "Container SSH port",
    },
    {
      flag: "proxmox-login-user",
      type: "string",
      default: "root",
      usage: "Account the daemon SSHes in as; ssh-public-keys injects into root only",
    },
    {
      flag: "proxmox-guest-escalation-command",
      type: "string",
      default: "sudo",
      usage: "Privilege escalation command used inside the container for a non-root login user (ignored for root)",
    },
    {
      flag: "proxmox-boot-timeout",
      type: "duration",
      default: "5m",
      usage: "How long to wait for a freshly created container to accept SSH",
    },
    {
      flag: "proxmox-poll-interval",
      type: "duration",
      default: "2s",
      usage: "How often to poll task/status/IP readiness while provisioning",
    },
    {
      flag: "proxmox-ssh-probe-timeout",
      type: "duration",
      default: "20s",
      usage: "Bound on a single SSH readiness probe while waiting for a container to boot",
    },
  ],

  init(): void {
    if (insecureTLS()) {
      logWarn("proxmox: TLS certificate verification is DISABLED (-proxmox-insecure-tls); the API token is exposed to any host that can impersonate " + apiURL());
    }
    // A harmless privileged query verifies the API endpoint, node, and token.
    apiCall("GET", apiPath("/status"), []);
  },

  validate(): void {
    validateConfig();

    if (apiToken() === "") {
      throw new Error("proxmox API token not found in environment variable " + tokenEnv() + " (set PVEAPIToken=...)");
    }

    const key = sshKey();
    if (key === "") {
      throw new Error("proxmox SSH private key path is required (-proxmox-ssh-key)");
    }
    if (host.run(["test", "-r", key]).exit_code !== 0) {
      throw new Error("proxmox SSH private key " + key + " is not readable");
    }

    const pub = sshPublicKeyPath();
    if (pub === "") {
      throw new Error("proxmox SSH public key path is required (-proxmox-ssh-public-key)");
    }
    if (host.run(["test", "-r", pub]).exit_code !== 0) {
      throw new Error("proxmox SSH public key " + pub + " is not readable");
    }
  },

  provision(spec: ProvisionSpec): Handle {
    validateConfig();
    const workspaceID = str(spec.workspace_id);
    validateWorkspaceID(workspaceID);
    // Host-visible names come from instance_id, never from workspace_id: the
    // container's hostname and VMID are visible to every other tenant through
    // `pct list` and the PVE API, and a workspace id is public and enumerable.
    const instanceID = requireInstanceID(spec.instance_id);

    // Resolve the address: per-workspace, then explicit option, then the
    // shared pool, then DHCP (mirrors the FreeBSD jail plugin precedence).
    const specIP4 = str(spec.ip4_address);
    let ip4 = specIP4 !== "" ? specIP4 : ipAddress();
    let gw = gateway();
    if (ip4 !== "" && !isCIDR(ip4)) {
      throw new Error("invalid container IPv4 address " + JSON.stringify(ip4) + " (want address/prefix)");
    }
    // A per-workspace address is caller-controlled and becomes the address the
    // daemon probes and then authenticates to, so it must be one the operator
    // declared. This runs before the pool is touched, so a rejected request
    // never consumes a slot.
    if (specIP4 !== "") {
      validateGuestAddress(specIP4);
    }
    if (gw !== "" && !isIPv4(gw)) {
      throw new Error("invalid container gateway " + JSON.stringify(gw));
    }

    const hostname = hostnamePrefix + instanceID;
    validateHostname(hostname);

    // Derive a stable VMID from the instance id (race-free, unlike
    // GET /cluster/nextid across concurrent provisions). Computed before the
    // rollback region so the catch below can always name the container. Hashing
    // the instance id rather than the workspace id also removes the pure
    // workspace-id -> VMID mapping that let an observer invert it.
    const vmid = String(workspaceVMID(instanceID));

    // Allocate only after every pure check, so a request rejected for a bad
    // address or hostname never consumes a pool slot. From here on any failure
    // must roll back, which is why the allocation sits inside the try.
    try {
      if (ip4 === "" && hasIPPool()) {
        ip4 = host.ipam.allocate(instanceID);
        if (gw === "") {
          gw = host.ipam.gateway();
        }
        if (!isCIDR(ip4)) {
          throw new Error("invalid container IPv4 address " + JSON.stringify(ip4) + " (want address/prefix)");
        }
      }

      // Build net0 (PVE property string): static ip/gw or DHCP.
      let net0 = "name=eth0,bridge=" + bridge();
      if (ip4 !== "") {
        net0 += ",ip=" + ip4;
        if (gw !== "") {
          net0 += ",gw=" + gw;
        }
      } else {
        net0 += ",ip=dhcp";
      }

      const pubkey = readPublicKey();

      logInfo("proxmox: provisioning " + hostname + " on node " + nodeName() + " (net0=" + net0 + ")");
      logInfo("proxmox: using VMID " + vmid + " for " + hostname);

      const form: Array<[string, string]> = [
        ["vmid", vmid],
        ["hostname", hostname],
        ["ostemplate", ostemplate()],
        ["ostype", ostype()],
        ["storage", storage()],
        ["rootfs", storage() + ":" + String(rootfsSize())],
        ["memory", String(memory())],
        ["swap", String(swap())],
        ["cores", String(cores())],
        ["net0", net0],
        ["ssh-public-keys", pubkey],
        ["unprivileged", "1"],
        ["features", "nesting=1"],
      ];
      const dns = dnsServers();
      if (dns.length > 0) {
        form.push(["nameserver", dns[0]]);
      }

      logInfo("proxmox: creating container " + vmid + " from " + ostemplate());
      const upid = apiCall("POST", apiPath("/lxc"), form);
      if (typeof upid !== "string" || upid === "") {
        throw new Error("proxmox create returned no task id");
      }
      logInfo("proxmox: create task " + upid);

      // Create and start are separate so a slow/hung boot is not folded into the
      // (filesystem-only) create task, and a stuck start is reported on its own.
      waitForTask(upid);
      logInfo("proxmox: starting container " + vmid);
      const startUpid = apiCall("POST", apiPath("/lxc/" + seg(vmid) + "/status/start"), []);
      if (typeof startUpid === "string" && startUpid !== "") {
        waitForTask(startUpid);
      }
      waitForRunning(vmid);
      logInfo("proxmox: container " + vmid + " is running");

      const ip = getContainerIP(vmid, ip4 === "" ? "" : stripCIDR(ip4));
      logInfo("proxmox: container " + vmid + " has address " + ip);

      // Confirm Proxmox agrees this VMID owns that address before the daemon
      // authenticates to it and hands the handle back to core.
      assertContainerAddress(vmid, ip);

      waitForSSH(ip, hostname);
      logInfo("proxmox: container " + vmid + " (" + hostname + ") ready at " + ip);

      return handleFor(vmid, hostname, ip, spec.work_dir);
    } catch (e) {
      // Roll back inline rather than through host.onFail: onFail carries only
      // an argv slice, and any argv that authenticates would put the API token
      // back on a command line. destroyVM goes through the same host.http path
      // as every other call (the token travels as a request header), and
      // returns the pooled address to core (a no-op when none was allocated).
      try {
        destroyVM(vmid, instanceID);
      } catch (cleanupErr) {
        // A failed rollback leaves a container (and possibly a reserved
        // address) behind. That is an operator-visible orphan, not a warning:
        // log it at Error so it is not lost among info lines.
        host.log(3, "proxmox: rollback of container " + vmid + " (" + hostname + ") failed; it may be left behind: " + str(cleanupErr));
      }
      throw e;
    }
  },

  destroy(handle: Handle): void {
    const hostname = str(handle.native_id);
    validateHostname(hostname);
    destroyVM(vmidFromHostname(hostname), hostname.replace(/^wsd-/, ""));
  },

  destroyByID(id: string): void {
    const hostname = str(id);
    validateHostname(hostname);
    destroyVM(vmidFromHostname(hostname), hostname.replace(/^wsd-/, ""));
  },

  // There is deliberately no destroyWorkspaceByID: the container's hostname is
  // derived from instance_id, which is random and independent of the workspace
  // id, so it cannot be recomputed from a workspace id. Core reaches this
  // resource through the state file (destroy/destroyByID) and, for a leftover
  // with no state entry, through cleanupOrphans.

  recover(nativeID: string, workDir: string): Handle {
    const hostname = str(nativeID);
    validateHostname(hostname);
    const vmid = vmidFromHostname(hostname);
    // Confirm the VMID still maps to this container before starting it or
    // handing back a handle that exec will use.
    assertContainerIdentity(vmid, hostname);
    const status = containerStatus(vmid);
    if (status === "") {
      throw new Error("container " + hostname + " not found");
    }
    if (status !== "running") {
      apiCall("POST", apiPath("/lxc/" + seg(vmid) + "/status/start"), []);
      waitForRunning(vmid);
    }
    const ip = getContainerIP(vmid, "");
    if (hasIPPool() && ip !== "") {
      host.ipam.reserve(hostname.replace(/^wsd-/, ""), ip);
    }
    return handleFor(vmid, hostname, ip, workDir);
  },

  cleanupOrphans(keep: string[]): number {
    const keepSet: Record<string, boolean> = {};
    for (const name of keep) {
      keepSet[name] = true;
    }
    // An unreadable container list is not an empty node: reporting 0 removed
    // after an auth failure would tell core there is nothing left to clean up.
    const res = apiTry("GET", apiPath("/lxc"), []);
    if (!res.ok) {
      throw new Error("cannot list containers to find orphans: " + res.error);
    }
    const list: any[] = Array.isArray(res.data) ? res.data : [];
    let removed = 0;
    for (let i = 0; i < list.length; i++) {
      const entry = list[i];
      const hostname = str(entry && entry.name);
      if (hostname.indexOf(hostnamePrefix) !== 0 || keepSet[hostname]) {
        continue;
      }
      const vmid = str(entry && entry.vmid);
      try {
        destroyVM(vmid, hostname.replace(/^wsd-/, ""));
        removed++;
      } catch (e) {
        host.log(1, "cleanupOrphans failed for " + hostname + ": " + str(e));
      }
    }
    return removed;
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], _opts: ExecArgsOptions): string[] {
    const fullEnv = ["PATH=" + guestPath].concat(env || []);
    const payload = remotePayload(str(handle.escalation), cmd, workDir, fullEnv);
    return sshArgv(str(handle.ip), num(handle.port, sshPort()), str(handle.username), str(handle.key_path), payload, 55);
  },

  bootstrapCmd(): string[] | null {
    const script = "apt-get update && apt-get install -y --no-install-recommends git ca-certificates && git config --system --add safe.directory '*'";
    return ["sh", "-c", script];
  },
};

// readPublicKey reads the daemon's SSH public key, injected into the container
// at creation time via the ssh-public-keys parameter.
function readPublicKey(): string {
  const res = host.run(["cat", sshPublicKeyPath()]);
  if (res.exit_code !== 0) {
    throw new Error("failed to read SSH public key " + sshPublicKeyPath() + ": " + res.stderr);
  }
  return str(res.stdout).trim();
}

module.exports = proxmoxLXCPlugin;
