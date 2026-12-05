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
 *   - No fetch / URL / Node.js builtins — use host.fetch / host.run.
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

export interface Host {
  /** Run argv on the host. argv[0] must be in the plugin's `binaries` list.
   *  A non-zero exit is returned in exit_code; a start failure throws. */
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
   *  environment-variable name, never embedded. */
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
