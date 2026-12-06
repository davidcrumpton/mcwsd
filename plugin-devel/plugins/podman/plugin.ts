/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * Podman runtime plugin: drives rootless Podman entirely through the podman
 * CLI. This is the reference port of the former native podman backend.
 *
 * Binaries: podman (lifecycle + exec), mkdir (the per-workspace host bind-mount
 * source must exist before `podman create -v`).
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

// validateImage rejects anything that is not a plain image reference.
//
// spec.image is agent-influenced (a per-request env override, or a
// devcontainer.json committed in the workspace repo, neither of which is
// validated upstream). It is appended as a positional, but podman parses a
// leading "-" as an option, so "--volume=/:/host" is consumed as a flag and the
// next positional shifts into the image slot. Requiring an alphanumeric first
// character rules out that whole class. Mirrors the docker plugin.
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

// validateContainerRef guards a container id/name before a destructive podman
// subcommand, where a leading "-" would be parsed as an option.
const containerRefRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

function validateContainerRef(id: string): void {
  if (id === "") {
    throw new Error("container id is required");
  }
  if (!containerRefRE.test(id)) {
    throw new Error("invalid container id " + JSON.stringify(id));
  }
}

// requireInstanceID returns the per-instance identity core assigns. The
// container name and the host workspace directory are visible to every other
// tenant (`podman ps`, the filesystem), so they are derived from this rather
// than from the public workspace id.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("podman requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!containerRefRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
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

const podmanPlugin: RuntimePlugin = {
  name: "podman",
  description: "Podman rootless OCI runtime, driven through the podman CLI",
  version: "1.0.2",
  os: "linux",
  isolation: "container",
  binaries: ["podman", "mkdir"],
  options: [],

  init(): void {
    const res = host.run(["podman", "info"]);
    if (res.exit_code !== 0) {
      throw new Error("podman is unavailable: " + str(res.stderr).trim());
    }
  },

  provision(spec: ProvisionSpec): Handle {
    validateWorkspaceID(str(spec.workspace_id));
    validateImage(spec.image);
    const instanceID = requireInstanceID(str(spec.instance_id));
    const name = "wsd-" + instanceID;

    const pull = host.run(["podman", "pull", spec.image]);
    if (pull.exit_code !== 0) {
      throw new Error("failed to pull image " + spec.image + ": " + pull.stderr);
    }

    const args = ["podman", "create", "--name", name, "--workdir", spec.work_dir];
    if (spec.cache_mount_path) {
      args.push("-v", spec.cache_mount_path + ":/cache");
    }
    if (spec.workspace_base_path) {
      const hostDir = spec.workspace_base_path + "/" + instanceID;
      const mk = host.run(["mkdir", "-p", hostDir]);
      if (mk.exit_code !== 0) {
        throw new Error("failed to create workspace dir " + hostDir + ": " + mk.stderr);
      }
      args.push("-v", hostDir + ":" + spec.work_dir);
    }
    args.push(spec.image, "sleep", "infinity");

    const created = host.run(args);
    if (created.exit_code !== 0) {
      throw new Error("failed to create container " + name + ": " + created.stderr);
    }
    const id = str(created.stdout).trim();

    const started = host.run(["podman", "start", id]);
    if (started.exit_code !== 0) {
      host.onFail(["podman", "rm", "-f", id]);
      throw new Error("failed to start container " + name + " (" + id + "): " + started.stderr);
    }

    return { native_id: id, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },

  destroy(handle: Handle): void {
    validateContainerRef(str(handle.native_id));
    host.run(["podman", "rm", "-f", handle.native_id]);
  },

  destroyByID(id: string): void {
    validateContainerRef(str(id));
    host.run(["podman", "rm", "-f", id]);
  },

  recover(nativeID: string, workDir: string): Handle {
    validateContainerRef(str(nativeID));
    const res = host.run(["podman", "inspect", nativeID]);
    if (res.exit_code !== 0) {
      throw new Error("container " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },

  // isRunning backs the status endpoint; see docker/plugin.ts for the reasoning
  // about treating only "no such container" as definitively stopped.
  isRunning(handle: Handle): boolean {
    validateContainerRef(str(handle.native_id));
    const res = host.run(["podman", "inspect", "-f", "{{.State.Running}}", handle.native_id]);
    if (res.exit_code !== 0) {
      if (/no such (object|container)/i.test(str(res.stderr))) {
        return false;
      }
      throw new Error("podman inspect failed: " + str(res.stderr));
    }
    return str(res.stdout).trim() === "true";
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], opts: ExecArgsOptions): string[] {
    const args = ["podman", "exec"];
    if (opts.stdin) args.push("-i");
    if (opts.root) args.push("--user", "0");
    args.push("--workdir", workDir);
    for (const e of env) args.push("--env", e);
    args.push(handle.native_id);
    return args.concat(cmd);
  },
};

module.exports = podmanPlugin;
