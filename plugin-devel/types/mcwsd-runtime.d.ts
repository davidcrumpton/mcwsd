/**
 * mcwsd runtime plugin type definitions.
 *
 * A runtime plugin is a single CommonJS module exporting a RuntimePlugin. It is
 * compiled from TypeScript to a goja-compatible .js file (esbuild, cjs,
 * es2015). One plugin backs one daemon instance; the operator runs separate
 * instances in separate accounts/paths for separate runtimes.
 *
 * goja constraints:
 *   - No async/await. Every function is synchronous; host.* calls block.
 *   - No fetch / URL / Node.js builtins — use host.http, host.url, host.path,
 *     host.crypto, host.fetch and host.run.
 *   - transport functions (execArgs, setNetworkArgs, bootstrapCmd) must be
 *     pure: no host.run / host.sleep / host.onFail side effects. They map
 *     (handle, argv) -> host argv. Core runs the result and implements
 *     ReadFile/WriteFile/CopyDirIn/Bootstrap on top of execArgs.
 *   - lifecycle functions (provision, destroy, ...) may use the host API, but
 *     must not keep per-workspace state on module.exports — use the handle
 *     object and host.ipam (owned by core) instead.
 */

// ---------------------------------------------------------------------------
// Host API (the global `host`)
// ---------------------------------------------------------------------------

export interface CommandResult {
  stdout: string;
  stderr: string;
  exit_code: number;
  /** True when stdout or stderr hit the 8 MiB per-stream cap and the rest was
   *  dropped (the string then ends with a truncation marker). Core always sets
   *  it; optional so a hand-written mock need not. Check it before parsing
   *  output that could be large. */
  truncated?: boolean;
}

export interface HostIPAM {
  /** Allocate a pooled address for workspaceID, returned as "addr/prefix".
   *  THROWS when the pool is exhausted (the Go implementation returns a
   *  trailing error, which goja surfaces as an exception). Callers must not
   *  assume this returns "" on failure. */
  allocate(workspaceID: string): string;
  /** Return an address to the pool. A no-op for a workspace that holds none,
   *  so it is safe to call unconditionally on the destroy path. */
  release(workspaceID: string): void;
  /** Record that workspaceID owns addr (used on recover, when the in-memory
   *  map is empty after a daemon restart). THROWS on a conflicting or invalid
   *  reservation, like allocate. */
  reserve(workspaceID: string, addr: string): void;
  gateway(): string;
  network(): string;
}

export interface HostFS {
  /** Write a file under the per-call scratch root. THROWS on I/O failure.
   *  The path is always interpreted relative to the scratch root: a leading
   *  "/" is stripped, so "/etc/passwd" addresses "<scratch>/etc/passwd" and
   *  never the host file. This is a containment guarantee, not an error. */
  write(path: string, content: string): void;
  /** Read a file under the per-call scratch root (same path rules as write).
   *  THROWS when the file is missing or unreadable. */
  read(path: string): string;
}

/** The response every host.http call returns. `body` is always a string; use
 *  JSON.parse() for a JSON API. */
export interface HTTPResponse {
  status: number;
  headers: Record<string, string[]>;
  body: string;
}

export interface HTTPRequestOptions {
  url: string;
  /** Defaults to "GET". Must be in the plugin's `http_methods` if declared. */
  method?: string;
  /** FLAT object: { "Authorization": "Bearer x" }. A nested "headers" key is
   *  refused with an error rather than silently dropped. */
  headers?: Record<string, string>;
  /** A string is sent as-is; an object or array is JSON-encoded. */
  body?: string | Record<string, unknown> | unknown[];
  /** Whole-request timeout in seconds (default 30, clamped to 300). */
  timeout_seconds?: number;
  /** Skip certificate verification. Requires `http_insecure_tls: true` in the
   *  plugin manifest, so the operator's own option stays authoritative. */
  insecure_tls?: boolean;
}

/** In-process HTTP, replacing `curl` in the plugin's `binaries` list.
 *
 *  Every call is gated by the manifest's `http_domains` (and optional
 *  `http_methods`): the host, port and scheme of the URL — and of every
 *  redirect hop — must be allow-listed, or the call throws. A
 *  `"$flag"` entry in `http_domains` resolves to the host and port of that
 *  option's value, so a plugin can talk to whatever the operator configured
 *  without hardcoding a hostname. */
export interface HostHTTP {
  request(opts: HTTPRequestOptions): HTTPResponse;
  get(url: string, headers?: Record<string, string>): HTTPResponse;
  head(url: string, headers?: Record<string, string>): HTTPResponse;
  options(url: string, headers?: Record<string, string>): HTTPResponse;
  delete(url: string, headers?: Record<string, string>): HTTPResponse;
  post(url: string, headers: Record<string, string> | undefined, body?: string | Record<string, unknown> | unknown[]): HTTPResponse;
  put(url: string, headers: Record<string, string> | undefined, body?: string | Record<string, unknown> | unknown[]): HTTPResponse;
  patch(url: string, headers: Record<string, string> | undefined, body?: string | Record<string, unknown> | unknown[]): HTTPResponse;
}

/** The result of one host.net.tcpProbe. A refused or timed-out connect is a
 *  result (open: false), not a throw: the callers poll a booting guest. */
export interface TCPProbeResult {
  /** True when the TCP handshake completed. Nothing is sent or read. */
  open: boolean;
  /** The probed "ip:port", for logging. */
  address: string;
  elapsedMs: number;
  /** "" when open; otherwise "refused", "reset", "timeout",
   *  "host-unreachable", "network-unreachable" or "unreachable". */
  reason: string;
}

export interface TCPProbeOptions {
  /** Per-attempt timeout in milliseconds (default 3000, clamped to 30000). */
  timeoutMs?: number;
}

/** TCP reachability probes, replacing `nc -z` in the plugin's `binaries` list.
 *
 *  `host` must be a literal IP address: host.net does not resolve names.
 *  Destinations that are loopback, link-local (which covers the cloud metadata
 *  endpoints), multicast or unspecified are refused with a throw, and the
 *  manifest's optional `net_allow` CIDR list narrows the rest. */
export interface HostNet {
  tcpProbe(host: string, port: number, opts?: TCPProbeOptions): TCPProbeResult;
}

/** URLSearchParams. get() returns null when the name is absent. */
export interface HostURLSearchParams {
  get(name: string): string | null;
  getAll(name: string): string[];
  has(name: string): boolean;
  keys(): string[];
  set(name: string, value: string): void;
  append(name: string, value: string): void;
  delete(name: string): void;
  /** Encoded query string, no leading "?". */
  toString(): string;
  size: number;
}

export interface HostURLObject {
  href: string;
  origin: string;
  protocol: string;
  username: string;
  password: string;
  /** hostname:port */
  host: string;
  hostname: string;
  port: string;
  pathname: string;
  /** "?a=1", or "" */
  search: string;
  /** "#frag", or "" */
  hash: string;
  searchParams: HostURLSearchParams;
  toString(): string;
}

/** Pure URL helpers (no network access, so no allow-list). */
export interface HostURL {
  /** THROWS when href is not an absolute URL (unless a base is given). */
  parse(href: string, base?: string): HostURLObject;
  canParse(href: string, base?: string): boolean;
  resolve(base: string, relative: string): string;
  searchParams(init: string): HostURLSearchParams;
  /** Percent-encodes one query-string / form component (space becomes "+"). */
  encode(s: string): string;
  decode(s: string): string;
  /** Renders [[name, value], ...] as an encoded query string, no "?". */
  buildQuery(pairs: string[][]): string;
}

/** Pure path algebra. */
export interface HostPath {
  join(...parts: string[]): string;
  dirname(p: string): string;
  basename(p: string): string;
  extname(p: string): string;
  normalize(p: string): string;
  resolve(...parts: string[]): string;
  isAbs(p: string): boolean;
}

/** Hashing, HMAC, randomness and base64 (no I/O). */
export interface HostCrypto {
  /** n random bytes as a 2n-character lower-case hex string. */
  randomBytes(n: number): string;
  sha256(data: string): string;
  sha512(data: string): string;
  hmacSha256(key: string, data: string): string;
  base64Encode(data: string): string;
  base64Decode(data: string): string;
  base64UrlEncode(data: string): string;
  base64UrlDecode(data: string): string;
}

export interface Host {
  /** Run argv on the host. argv[0] must be in the plugin's `binaries` list.
   *  A non-zero exit is returned in exit_code; a start failure throws, as does
   *  cancellation (the whole process group is killed, so nothing is left
   *  running behind a cancelled call). Each stream is capped at 8 MiB. */
  run(argv: string[], opts?: { stdin?: string; input?: string }): CommandResult;
  /** Sleep for ms milliseconds, honoring request cancellation (throws on cancel). */
  sleep(ms: number): void;
  /** Emit a log line. Level mapping is level <= 1 -> Warn, 2 -> Info,
   *  level >= 3 -> Error. There is no debug level: 4 logs at Error, not debug. */
  log(level: number, msg: string): void;
  /** Read a variable from the DAEMON's environment (os.Getenv). There is no
   *  per-plugin allow-list, so this can read control-plane secrets; only use it
   *  for names the operator configured. The same applies to `fetch`'s
   *  password_env / header_env. */
  env(name: string): string;
  /** Register an undo step: argv is replayed (in reverse) if provision fails. */
  onFail(argv: string[]): void;
  /** Resolved plugin options (from --help flags), keyed by flag name. */
  options: Record<string, unknown>;
  ipam: HostIPAM;
  /** Download a URL to a scratch file, returning its absolute path.
   *  opts may carry sha256 (verify digest), username/password_env (HTTP Basic),
   *  header/header_env (custom auth header), and public_key (verify the
   *  detached OpenPGP signature at url+".sig"). Credentials are referenced by
   *  environment-variable name, never embedded.
   *
   *  Gated by the manifest's `http_domains` — the same allow-list host.http
   *  uses, including the port and every redirect hop — so a plugin that
   *  downloads from an operator-configured directory declares that option
   *  (`http_domains: ["$template-url"]`). With no `http_domains` this throws.
   *  One download is capped at 2 GiB. */
  fetch(
    url: string,
    opts?: {
      sha256?: string;
      username?: string;
      password_env?: string;
      header?: string;
      header_env?: string;
      public_key?: string;
      timeout_seconds?: number;
    },
  ): string;
  /** File I/O confined to a per-call scratch root (never the host root). */
  fs: HostFS;
  /** In-process HTTP, gated by the manifest's http_domains. */
  http: HostHTTP;
  /** In-process TCP reachability probes, gated by net_allow. */
  net: HostNet;
  url: HostURL;
  path: HostPath;
  crypto: HostCrypto;
}

// ---------------------------------------------------------------------------
// Plugin shape
// ---------------------------------------------------------------------------

export interface PluginOption {
  /** Long flag name without leading dashes, e.g. "docker-network". */
  flag: string;
  type: "string" | "int" | "bool" | "duration";
  default?: string;
  usage: string;
}

export interface ProvisionSpec {
  workspace_id: string;
  /** Opaque, randomly generated identity for this runtime instance,
   *  independent of workspace_id. Use this for any host-visible resource name
   *  (account, jail, zone, ...) so a workspace cannot learn another
   *  workspace's public ID by enumerating the host. */
  instance_id: string;
  image: string;
  work_dir: string;
  cache_mount_path: string;
  workspace_base_path: string;
  /** reserved word is fine as an object key in ES5+. */
  interface: string;
  ip4_address: string;
}

export interface Handle {
  native_id: string;
  work_dir: string;
  username: string;
  privilege: "root" | "user";
  /** Plugins may carry extra per-workspace connection details here (ip, port,
   *  user, keyPath, networkMode, vnic, ...). They are passed back verbatim to
   *  execArgs / setNetworkArgs / bootstrapCmd. */
  [key: string]: unknown;
}

export interface ExecArgsOptions {
  stdin: boolean;
  /** true when core is running its own privileged file I/O (ReadFile/
   *  WriteFile/CopyDirIn), so the plugin can run those as root while leaving
   *  user commands at the image default user. */
  root: boolean;
  /** Which core operation produced this call: "exec" (an agent command),
   *  "write_file", "read_file" or "copy_in". */
  op: "exec" | "write_file" | "read_file" | "copy_in";
  /** Destination path of a "write_file" or "read_file" operation; "" for the
   *  other operations. A plugin that cannot pass core's argv straight through
   *  (zlogin re-parses it through a shell, so it writes file content with
   *  tee(1) instead) must take the destination from here rather than guess it
   *  from an argv element: core's write command is an implementation detail
   *  whose shape has already changed once. */
  path: string;
}

export interface RuntimePlugin {
  name: string;
  description: string;
  version: string;
  os: string;
  isolation: string;
  options: PluginOption[];
  /** Host binaries this plugin may execute (reviewable gate). */
  binaries: string[];
  /** Hosts this plugin may reach through host.http. Entries are literal
   *  hostnames ("pve.example"), "host:port", or "$flag" references resolved
   *  against that option's value at startup (so an operator-configured
   *  endpoint is allowed without hardcoding it). Omitting this disables
   *  host.http entirely. */
  http_domains?: string[];
  /** Narrow the permitted HTTP methods; omitted means the standard set. */
  http_methods?: string[];
  /** Permit requests to pass `insecure_tls: true` (self-signed endpoints such
   *  as the Proxmox API on :8006). Without this, such a request throws. */
  http_insecure_tls?: boolean;
  /** Destinations host.net.tcpProbe may reach. Entries are CIDRs
   *  ("100.64.0.0/10"), bare addresses, or "$flag" references resolved against
   *  that option's value (which may hold a comma-separated list). Omitting this
   *  leaves the default policy: any unicast address except loopback,
   *  link-local, multicast and unspecified, which are refused regardless. A
   *  declared list whose option is unset permits nothing. */
  net_allow?: string[];
  /** Declare that this plugin's transport reaches the workspace over the
   *  network (ssh(1) to a VM), so `setNetwork(handle, false)` also cuts the
   *  daemon's own control channel. Core then reattaches the network around
   *  every transport operation (exec, file reads and writes, copy-in) instead
   *  of assuming a detached network only affects the workspace. Omit it for
   *  transports that reach the runtime locally (docker exec, jexec). */
  transport_needs_network?: boolean;

  init?(): void;
  validate?(): void;

  provision(spec: ProvisionSpec): Handle;
  destroy(handle: Handle): void;
  /** Remove the resource named by a NATIVE id (a handle.native_id recorded in
   *  the daemon's state file), e.g. a container id or pod name. */
  destroyByID(id: string): void;
  /** Remove the resource for a WORKSPACE id. Unlike destroyByID, `id` here is
   *  an agent-supplied value taken from the `DELETE /workspaces/{id}` path
   *  segment, so it MUST be validated before it reaches any argv: reject
   *  anything that is not a plain workspace id (in particular a leading "-",
   *  which a CLI would parse as an option). */
  destroyWorkspaceByID?(id: string): void;
  recover?(nativeID: string, workDir: string): Handle;
  /** Report whether the environment behind `handle` is still running, for the
   *  daemon's status endpoint. Return false only when it is definitively gone
   *  or stopped; throw when liveness cannot be determined (e.g. the container
   *  runtime is unreachable), so the daemon treats it as unknown rather than
   *  dead. Omit the hook if the runtime offers no cheap probe. */
  isRunning?(handle: Handle): boolean;
  /** Remove every resource this plugin owns whose native id is not in `keep`.
   *  `keep` holds NATIVE ids of live workspaces (not workspace ids), so compare
   *  it against native ids; anything else you own is an orphan. */
  cleanupOrphans?(keep: string[]): number;

  /** Map (handle, cmd, workDir, env) to the host argv that runs cmd. Pure.
   *  May instead return { argv, stdin } to stream the command script on stdin
   *  (used by runtimes whose transport mangles argv, e.g. zlogin `sh -s`). */
  execArgs(
    handle: Handle,
    cmd: string[],
    workDir: string,
    env: string[],
    opts: ExecArgsOptions,
  ): string[] | { argv: string[]; stdin?: string };
  /** Toggle network access. May use host.run (this is a lifecycle function,
   *  not a pure argv mapping) so it can tolerate idempotency quirks. */
  setNetwork?(handle: Handle, enabled: boolean): void;
  /** Return the in-runtime argv to run once after provision, or null. Pure. */
  bootstrapCmd?(handle: Handle, workDir: string): string[] | null;
}

// ---------------------------------------------------------------------------
// Globals injected by the mcwsd loader
// ---------------------------------------------------------------------------

declare global {
  const host: Host;
}
