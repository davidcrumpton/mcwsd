/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * Apple `container` runtime plugin: drives Apple's OCI container CLI on macOS.
 *
 * The CLI is intentionally Docker-shaped, so this port follows the docker and
 * podman plugins closely:
 *   - pull, create, start, and delete are separate commands;
 *   - exec takes `--workdir`, `--env`, `--user`, and `-i`;
 *   - the workspace directory is a host bind mount.
 *
 * Apple container fixes a container's network attachments when the container is
 * created. Unlike docker/podman there is no `network connect`/`disconnect`, so
 * setNetwork() cannot change an existing container. `--container-network`
 * therefore selects the attachment at provision time (default "default"; set it
 * to "none" to create network-less workspaces). The daemon's network requests
 * are still accepted, but once the attachment is chosen it is left as-is.
 *
 * Options:
 *   --container-network   network attached at create time (default "default").
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

function networkName(): string {
  return str(host.options["container-network"]) || "default";
}

function containerName(instanceID: string): string {
  return "wsd-" + instanceID;
}

// requireInstanceID returns the per-instance identity core assigns. The
// container name and the host workspace directory are visible to every other
// tenant (`container ls`, the filesystem), so they are derived from this rather
// than from the public workspace id.
const containerRefRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("apple-container requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!containerRefRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

// validateImage rejects anything that is not a plain image reference.
//
// spec.image is agent-influenced (a per-request env override, or a
// devcontainer.json committed in the workspace repo, neither of which is
// validated upstream). It is appended as a positional, but the container CLI
// parses a leading "-" as an option, so "--volume=/:/host" is consumed as a flag
// and the next positional shifts into the image slot. Requiring an alphanumeric
// first character rules out that whole class. Mirrors docker/podman.
const imageRefRE = /^[A-Za-z0-9][A-Za-z0-9._\/:@+-]*$/;

function validateImage(image: string): void {
  if (image === "") {
    throw new Error("workspace image is required");
  }
  if (image.length > 512) {
    throw new Error("workspace image reference is too long (" + image.length + " characters)");
  }
  if (!imageRefRE.test(image)) {
    throw new Error(
      "invalid workspace image " + JSON.stringify(image) + " (expected a registry/repository:tag reference)",
    );
  }
}

// validateContainerRef guards a container id/name before a destructive
// `container delete`, where a leading "-" would be parsed as an option.
function validateContainerRef(id: string): void {
  if (id === "") {
    throw new Error("container id is required");
  }
  if (!containerRefRE.test(id)) {
    throw new Error("invalid container id " + JSON.stringify(id));
  }
}

// validateWorkspaceID guards the workspace id. Nothing in this plugin derives a
// host-visible name from it (those come from instance_id), so this is defence
// in depth: the contract requires a plugin to validate every id it is handed,
// and a future change that puts the id back into a name or a path would
// otherwise inherit no check at all.
const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

function validateWorkspaceID(id: string): void {
  if (str(id).trim() === "") {
    throw new Error("workspace id is required");
  }
  if (id.indexOf("..") !== -1 || id.indexOf("/") !== -1 || id.indexOf("\\") !== -1 || !safeNameRE.test(id)) {
    throw new Error("invalid workspace id " + JSON.stringify(id));
  }
}

const appleContainerPlugin: RuntimePlugin = {
  name: "apple-container",
  description: "Apple OCI containers on macOS, driven through the container CLI",
  version: "1.0.2",
  os: "linux",
  isolation: "container",
  binaries: ["container", "mkdir"],
  options: [
    {
      flag: "container-network",
      type: "string",
      default: "default",
      usage:
        "Apple container network attached at create time (use \"none\" for no network; attachment cannot be changed later)",
    },
  ],

  init(): void {
    const res = host.run(["container", "system", "status"]);
    if (res.exit_code !== 0) {
      throw new Error(
        "apple container service is unavailable (start it with `container system start`): " + str(res.stderr).trim(),
      );
    }
  },

  provision(spec: ProvisionSpec): Handle {
    validateWorkspaceID(str(spec.workspace_id));
    validateImage(spec.image);
    const instanceID = requireInstanceID(str(spec.instance_id));
    const name = containerName(instanceID);

    const pull = host.run(["container", "image", "pull", spec.image]);
    if (pull.exit_code !== 0) {
      throw new Error("failed to pull image " + spec.image + ": " + pull.stderr);
    }

    const args = [
      "container",
      "create",
      "--name",
      name,
      "--workdir",
      spec.work_dir,
      "--network",
      networkName(),
    ];
    if (spec.cache_mount_path) {
      args.push("--volume", spec.cache_mount_path + ":/cache");
    }
    if (spec.workspace_base_path) {
      const hostDir = spec.workspace_base_path + "/" + instanceID;
      const mk = host.run(["mkdir", "-p", hostDir]);
      if (mk.exit_code !== 0) {
        throw new Error("failed to create workspace dir " + hostDir + ": " + mk.stderr);
      }
      args.push("--volume", hostDir + ":" + spec.work_dir);
    }
    args.push(spec.image, "sleep", "infinity");

    const created = host.run(args);
    if (created.exit_code !== 0) {
      throw new Error("failed to create container " + name + ": " + created.stderr);
    }
    // `container create` prints the new container's id, which becomes both the
    // handle's native_id and the target of the failure-path delete. It goes
    // through the same ref check as every other id, and so does the name
    // fallback used when the CLI prints nothing: an unvalidated value here ends
    // up as an argument to `container delete --force`.
    const id = str(created.stdout).trim() || name;
    validateContainerRef(id);
    host.onFail(["container", "delete", "--force", id]);

    const started = host.run(["container", "start", id]);
    if (started.exit_code !== 0) {
      throw new Error("failed to start container " + name + " (" + id + "): " + started.stderr);
    }

    return { native_id: id, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },

  destroy(handle: Handle): void {
    validateContainerRef(str(handle.native_id));
    host.run(["container", "delete", "--force", handle.native_id]);
  },

  destroyByID(id: string): void {
    validateContainerRef(str(id));
    host.run(["container", "delete", "--force", id]);
  },

  recover(nativeID: string, workDir: string): Handle {
    validateContainerRef(str(nativeID));
    const res = host.run(["container", "inspect", nativeID]);
    if (res.exit_code !== 0) {
      throw new Error("container " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },

  // The attachment is fixed when the container is created. Keep the hook so the
  // contract is explicit; no host command can add or remove it later.
  setNetwork(_handle: Handle, _enabled: boolean): void {},

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], opts: ExecArgsOptions): string[] {
    const args = ["container", "exec"];
    if (opts.stdin) args.push("-i");
    if (opts.root) args.push("--user", "0");
    args.push("--workdir", workDir);
    for (const e of env) args.push("--env", e);
    args.push(handle.native_id);

    // Core copies the repo in by streaming a tar archive rooted at "." to
    // `tar -xf -` as root. On Apple container's virtiofs workspace mount the
    // guest root cannot restore the archive's host uid/gid, mtime, or mode on
    // the mount root, so tar exits non-zero. Skip those restores and strip the
    // "." entry; these flags work with both GNU tar (buildpack-deps) and
    // BusyBox tar (alpine), unlike GNU's --no-overwrite-dir.
    let command = cmd;
    if (opts.root && cmd.length >= 2 && cmd[0] === "tar" && /^-x/.test(cmd[1])) {
      command = ["tar", "-o", "-m", "--no-same-permissions", "--strip-components=1"].concat(cmd.slice(1));
    }
    return args.concat(command);
  },

  bootstrapCmd(): string[] | null {
    // The workspace repo is a host bind mount, and git inside the container may
    // run as a different uid than the host owner.
    return ["git", "config", "--system", "--add", "safe.directory", "*"];
  },
};

module.exports = appleContainerPlugin;
