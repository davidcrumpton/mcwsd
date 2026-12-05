/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * NetBSD account runtime plugin: provisions each workspace as a local user
 * account on the host instead of a jail, VM, or container. This is the first
 * "process"-isolation runtime and the first whose transport *drops* privileges
 * (to the workspace account) rather than escalating.
 *
 * Model:
 *   - The daemon runs non-root (as _wsd) and reaches root only through the
 *     configured escalator (sudo/doas) for the account lifecycle commands
 *     (useradd/groupadd/userdel/...).
 *   - The workspace account has no escalation of its own. Every exec -- user
 *     commands and core's privileged file I/O alike -- runs as the account via
 *     "<escalator> -u <account> sh -c ...". Core's opts.root is deliberately
 *     ignored: in this model there is no sandbox root to act as, and writing
 *     files as the account is what keeps them editable by the workspace.
 *   - The account's home directory IS the workspace. The account is named
 *     after a random instance id core assigns, *not* the public workspace id,
 *     so /home and /etc/passwd do not reveal other workspaces' IDs. Core's
 *     fixed in-runtime path "/workspace" is remapped onto the account's home,
 *     so the repo lands at <home>/repo and is owned by the account.
 *
 * Options:
 *   --account-home-base     base dir for workspace accounts (default /home)
 *   --account-login-class   NetBSD login class applied to accounts (empty = default)
 *   --account-shell         login shell for accounts (default /sbin/nologin)
 *   --escalation-command    sudo or doas (default sudo; empty is rejected)
 *
 * Security posture (documented in NETBSD-SETUP.md): process isolation gives no
 * filesystem/network/uid sandbox -- the account shares the host's network, /tmp,
 * and readable /etc/passwd. Login classes bound resources only, and only when
 * the escalator applies setusercontext(3). Workspace accounts are not granted
 * any escalation.
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

// workspacePath is exported for every command run as the workspace account.
// NetBSD's pkgsrc binaries live under /usr/pkg, and sudo's secure_path does not
// include them, so a full PATH is set explicitly on the remote shell.
const workspacePath = "/sbin:/bin:/usr/sbin:/usr/bin:/usr/pkg/sbin:/usr/pkg/bin:/usr/local/bin";

// accountNameRE matches the opaque names this plugin creates ("ac-" + 12
// lowercase hex, from core's random instance id) and the legacy "ws-" accounts
// earlier releases named after the workspace id, so cleanupOrphans only ever
// touches our accounts.
const accountNameRE = /^(ac-[0-9a-f]{12}|ws-[0-9a-f]{9,12})$/;
const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

// core's fixed in-runtime workspace path, remapped onto the account home.
const workspacePrefix = "/workspace";

// --- options ---

function homeBase(): string {
  return str(host.options["account-home-base"]) || "/home";
}
function loginClassOpt(): string {
  return str(host.options["account-login-class"]);
}
// groupNameRE matches a NetBSD group name. accountGroup() is operator-supplied
// and reaches two places where its shape matters: a grep(1) pattern
// ("^<group>:") and `useradd -G <group>`, where a leading "-" would be read as
// an option. It is validated at the accessor so no use site can miss it,
// exactly as loginClassOpt() is validated before its grep.
const groupNameRE = /^[A-Za-z0-9_][A-Za-z0-9_.-]*$/;

function accountGroup(): string {
  const value = str(host.options["account-group"]) || "wsd";
  if (!groupNameRE.test(value)) {
    throw new Error("invalid shared group name " + JSON.stringify(value) + " (--account-group)");
  }
  return value;
}
function accountShell(): string {
  return str(host.options["account-shell"]) || "/sbin/nologin";
}
function escalator(): string {
  return str(host.options["escalation-command"]);
}

// escalatorArgv splits --escalation-command into argv. "sudo -n" is a command
// plus a flag, not a single binary whose name contains a space: prepending it
// whole produced an argv[0] that cannot exist, and the failure surfaced as
// "the escalator cannot reach root" rather than as the config mistake it is.
// The value is operator-supplied, so splitting on whitespace is enough; there
// is no quoting syntax to honour.
function escalatorArgv(): string[] {
  const esc = escalator();
  if (esc === "") {
    return [];
  }
  return esc.split(/\s+/).filter((part) => part !== "");
}

// escalate prepends the host escalator (sudo/doas) to a host argv. Account
// lifecycle commands (useradd/groupadd/userdel/...) require root and the
// daemon is non-root, so they always go through the escalator.
function escalate(argv: string[]): string[] {
  return escalatorArgv().concat(argv);
}

// dropAs runs argv as the given user: "<escalator> -u <user> ...". Both sudo
// and doas accept -u with the same shape.
function dropAs(user: string, argv: string[]): string[] {
  const esc = escalatorArgv();
  return esc.length === 0 ? argv : esc.concat(["-u", user], argv);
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

function validateAccountName(name: string): void {
  validateWorkspaceID(name);
  if (!isWorkspaceAccount(name)) {
    throw new Error("account name " + JSON.stringify(name) + " is not managed by this plugin");
  }
}

function isWorkspaceAccount(name: string): boolean {
  return accountNameRE.test(name);
}

function isBenignUserError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  return s.indexOf("no such user") !== -1 || s.indexOf("does not exist") !== -1;
}

function isBenignGroupError(stderr: string): boolean {
  const s = str(stderr).toLowerCase();
  return s.indexOf("no such group") !== -1 || s.indexOf("does not exist") !== -1;
}

// --- path mapping ---

// cleanRelative resolves "." and ".." in a relative path lexically, without
// touching the filesystem. It returns null if the path climbs above its own
// root, which is the case that must not be rewritten into something wider.
function cleanRelative(rel: string): string | null {
  const out: string[] = [];
  const parts = rel.split("/");
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i];
    if (part === "" || part === ".") continue;
    if (part === "..") {
      if (out.length === 0) return null;
      out.pop();
      continue;
    }
    out.push(part);
  }
  return out.join("/");
}

// remapPath translates core's fixed in-runtime "/workspace" onto the account's
// home directory, so "/workspace/repo" resolves to "<home>/repo". It is applied
// to both the working directory and to path arguments inside the command argv
// (CopyDirIn's mkdir/tar, ReadFile/WriteFile's cat/chmod, ...).
//
// The remainder is lexically cleaned before it is joined: without that,
// "/workspace/../../etc/passwd" became "<home>/../../etc/passwd" — i.e.
// /etc/passwd relative to the account's home. That bought an agent nothing
// (it runs as the unprivileged account, and core's resolveWorkspacePath
// rejects such a path before the transport sees it), but a lexical rewrite that
// leaves ".." intact is still a rewrite that widens a path instead of confining
// it.
//
// A remainder that climbs above the home directory is left *untranslated*
// rather than clamped or rejected: clamping would silently redirect the
// operation to a different file inside the home, and throwing would break the
// legitimate case where an agent passes such a string as an ordinary argv
// element (remapPath is applied to every argument, not just to paths). Leaving
// it alone is the conservative option — the remap never produces a path wider
// than the one it was given.
function remapPath(p: string, home: string): string {
  if (p === workspacePrefix) {
    return home;
  }
  if (p.indexOf(workspacePrefix + "/") !== 0) {
    return p;
  }
  const rel = cleanRelative(p.slice(workspacePrefix.length));
  if (rel === null) {
    return p;
  }
  if (rel === "") {
    return home;
  }
  return home + "/" + rel;
}

// --- transport (shell quoting, ported from the openbsd-vmd plugin) ---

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
// interpreted by the workspace account's shell (the outer "sh -c" we hand to
// the escalator) rather than the daemon's shell.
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

// --- handle ---

// handleFor builds the per-workspace handle. The work_dir is reported as its
// real host path (the account's home + /repo) rather than core's fixed
// "/workspace/repo": the account model has no sandbox root, so the agent is
// told where the repo actually lives and file tools (ListFiles, which bakes
// the path into a `find` command) resolve correctly. execArgs still remaps the
// "/workspace" prefix so core's provision-time CopyDirIn/install (which pass
// the fixed path) land in the same place.
function handleFor(account: string, workDir: string): Handle {
  const home = homeBase() + "/" + account;
  return {
    native_id: account,
    work_dir: remapPath(workDir, home),
    username: account,
    privilege: "user",
    home: home,
  };
}

// --- lifecycle ---

function destroyAccount(account: string, home: string): void {
  validateAccountName(account);
  // The home directory is derived from the validated account, never taken from
  // a caller-supplied value. It becomes the argument of an escalated
  // `rm -rf`, so a corrupted or hand-edited state file carrying home="/" would
  // otherwise reach `sudo rm -rf /`. The plugin only ever creates
  // homeBase() + "/" + account, so deriving it here loses nothing.
  const expectedHome = homeBase() + "/" + account;
  if (home !== "" && home !== expectedHome) {
    host.log(1, "netbsd-account: ignoring handle home " + JSON.stringify(home) + " for " + account + "; using " + expectedHome);
  }

  const ud = host.run(escalate(["userdel", "-r", account]));
  if (ud.exit_code !== 0 && !isBenignUserError(ud.stderr)) {
    throw new Error("failed to remove account " + account + ": " + str(ud.stderr).trim());
  }

  const gd = host.run(escalate(["groupdel", account]));
  if (gd.exit_code !== 0 && !isBenignGroupError(gd.stderr)) {
    throw new Error("failed to remove group " + account + ": " + str(gd.stderr).trim());
  }

  // userdel -r removes the home, but a partially provisioned account (useradd
  // failed after the home was created) has no passwd entry to clean up.
  host.run(escalate(["rm", "-rf", expectedHome]));
}

const netbsdAccountPlugin: RuntimePlugin = {
  name: "netbsd-account",
  description: "NetBSD workspace accounts (process isolation), driven through useradd(8) and sudo/doas",
  version: "1.0.1",
  os: "netbsd",
  isolation: "process",
  binaries: [
    "sudo", "doas", "useradd", "userdel", "groupadd", "groupdel", "userinfo",
    "chown", "rm", "mkdir", "cat", "test", "grep", "sh",
  ],
  options: [
    {
      flag: "account-home-base",
      type: "string",
      default: "/home",
      usage: "Base directory under which workspace accounts get their home directories",
    },
    {
      flag: "account-login-class",
      type: "string",
      default: "",
      usage: "NetBSD login class applied to workspace accounts (must be defined in /etc/login.conf)",
    },
    {
      flag: "account-group",
      type: "string",
      default: "wsd",
      usage: "Shared secondary group workspace accounts join; also authorizes the daemon's down-escalation via sudoers (%<group>)",
    },
    {
      flag: "account-shell",
      type: "string",
      default: "/sbin/nologin",
      usage: "Login shell assigned to workspace accounts",
    },
    {
      flag: "escalation-command",
      type: "string",
      default: "sudo",
      usage: "Privilege escalation command for account lifecycle and running commands as the workspace account (sudo or doas)",
    },
  ],

  init(): void {
    const esc = escalatorArgv();
    const argv = esc.concat(["userinfo", "root"]);
    const res = host.run(argv);
    if (res.exit_code !== 0) {
      throw new Error("userinfo(8) is unavailable through " + (esc.length > 0 ? escalator() : "the host") + ": " + str(res.stderr).trim());
    }
  },

  validate(): void {
    const esc = escalator();
    if (esc === "") {
      throw new Error("netbsd-account requires --escalation-command (sudo or doas); the daemon must run non-root");
    }
    // /etc/master.passwd is root-only on NetBSD, so reading it proves the
    // escalator actually reaches root (userinfo alone would not).
    const res = host.run(escalatorArgv().concat(["test", "-r", "/etc/master.passwd"]));
    if (res.exit_code !== 0) {
      throw new Error("escalator " + esc + " cannot reach root (test -r /etc/master.passwd): " + str(res.stderr).trim());
    }

    const cls = loginClassOpt();
    if (cls !== "") {
      if (!/^[A-Za-z0-9_.-]+$/.test(cls)) {
        throw new Error("invalid login class name " + JSON.stringify(cls));
      }
      const g = host.run(["grep", "-q", "^" + cls + ":", "/etc/login.conf"]);
      if (g.exit_code !== 0) {
        throw new Error("login class " + cls + " is not defined in /etc/login.conf");
      }
    }

    // The shared group must exist so accounts can be added to it with useradd
    // -G, and so the sudoers runas rule "(%<group>)" can authorize the
    // daemon's down-escalation. Create it once in setup (see NETBSD-SETUP.md).
    const grp = accountGroup();
    const gg = host.run(["grep", "-q", "^" + grp + ":", "/etc/group"]);
    if (gg.exit_code !== 0) {
      throw new Error("shared group " + grp + " does not exist (run: groupadd " + grp + ")");
    }
  },

  provision(spec: ProvisionSpec): Handle {
    const account = str(spec.instance_id);
    if (account === "") {
      throw new Error("netbsd-account requires core to provide a non-empty instance_id");
    }
    validateAccountName(account);

    const home = homeBase() + "/" + account;
    const shell = accountShell();
    const cls = loginClassOpt();

    const ga = host.run(escalate(["groupadd", account]));
    if (ga.exit_code !== 0) {
      throw new Error("failed to create group " + account + ": " + str(ga.stderr).trim());
    }
    host.onFail(escalate(["groupdel", account]));

    const ua = ["useradd", "-d", home, "-m", "-M", "700", "-g", account, "-G", accountGroup(), "-s", shell];
    if (cls !== "") {
      ua.push("-L", cls);
    }
    ua.push(account);
    const u = host.run(escalate(ua));
    if (u.exit_code !== 0) {
      throw new Error("failed to create account " + account + ": " + str(u.stderr).trim());
    }
    host.onFail(escalate(["userdel", "-r", account]));
    host.onFail(escalate(["rm", "-rf", home]));

    // Belt-and-suspenders: useradd -m -M 700 should already do this, but an
    // admin-built skeleton or a class override could leave ownership off.
    const ch = host.run(escalate(["chown", "-R", account + ":" + account, home]));
    if (ch.exit_code !== 0) {
      host.log(1, "chown home failed for " + account + ": " + str(ch.stderr).trim());
    }

    return handleFor(account, str(spec.work_dir));
  },

  destroy(handle: Handle): void {
    // handle.home is deliberately ignored: destroyAccount derives the home from
    // the validated account so a tampered state file cannot redirect an
    // escalated rm -rf.
    destroyAccount(str(handle.native_id), str(handle.home));
  },

  destroyByID(id: string): void {
    destroyAccount(id, homeBase() + "/" + id);
  },

  recover(nativeID: string, workDir: string): Handle {
    validateAccountName(nativeID);
    const res = host.run(escalate(["userinfo", nativeID]));
    if (res.exit_code !== 0) {
      throw new Error("account " + nativeID + " not found: " + str(res.stderr).trim());
    }
    return handleFor(nativeID, workDir);
  },

  cleanupOrphans(keep: string[]): number {
    const keepSet: Record<string, boolean> = {};
    for (const name of keep) {
      keepSet[name] = true;
    }
    const res = host.run(["cat", "/etc/passwd"]);
    if (res.exit_code !== 0) {
      return 0;
    }
    let removed = 0;
    const lines = str(res.stdout).split("\n");
    for (const raw of lines) {
      const name = raw.split(":")[0].trim();
      if (!isWorkspaceAccount(name) || keepSet[name]) {
        continue;
      }
      try {
        destroyAccount(name, homeBase() + "/" + name);
        removed++;
      } catch (e) {
        host.log(1, "cleanupOrphans failed for " + name + ": " + str(e));
      }
    }
    return removed;
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], _opts: ExecArgsOptions): string[] {
    const user = str(handle.username);
    const home = str(handle.home);

    const mappedCmd = (cmd || []).map((a) => remapPath(a, home));
    const mappedWorkDir = remapPath(workDir, home);
    const fullEnv = ["PATH=" + workspacePath, "HOME=" + home].concat(env || []);
    const payload = buildRemoteCommand(mappedCmd, mappedWorkDir, fullEnv);
    return dropAs(user, ["sh", "-c", payload]);
  },
};

module.exports = netbsdAccountPlugin;
