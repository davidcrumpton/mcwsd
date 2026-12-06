/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * Docker runtime plugin: drives the Docker Engine through the docker CLI
 * (matching the other runtimes, which all shell out). This replaces the
 * former native Docker Engine SDK backend, dropping ~30 transitive deps and
 * the moby replace shim from go.mod.
 *
 * Options:
 *   --docker-network   network containers attach to (provision + exec network).
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

function networkName(): string {
  return str(host.options["docker-network"]) || "bridge";
}

// validateImage rejects anything that is not a plain image reference.
//
// spec.image is agent-influenced: it comes from a per-request env override or
// from a devcontainer.json committed in the workspace repo, and neither route
// validates it. It is appended to argv as a *positional*, but docker parses any
// leading "-" as an option, so "--volume=/:/host" is consumed as a flag and the
// following positional shifts into the image slot. That is not a host escape
// (one token cannot be both a flag and a valid image reference), but it turns a
// provision into a confusing failure, and it becomes an escape the moment a
// second agent-controlled field is appended after the image. Requiring an
// alphanumeric first character rules out the whole option-injection class.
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

// validateContainerRef guards a container id/name before it is passed to a
// destructive docker subcommand. These ids are state-fed today, but a leading
// "-" would be parsed as an option by `docker rm`, so the value is validated
// here rather than relying on the caller.
const containerRefRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

// requireInstanceID returns the per-instance identity core assigns. The
// container name and the host workspace directory are visible to every other
// tenant (`docker ps`, the filesystem), so they are derived from this rather
// than from the public workspace id.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("docker requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!containerRefRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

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

const dockerPlugin: RuntimePlugin = {
  name: "docker",
  description: "Docker Engine runtime, driven through the docker CLI",
  version: "1.0.1",
  os: "linux",
  isolation: "container",
  binaries: ["docker", "mkdir"],
  options: [
    {
      flag: "docker-network",
      type: "string",
      default: "bridge",
      usage: "Docker network containers attach to for provisioning and exec network access",
    },
  ],

  init(): void {
    const res = host.run(["docker", "info"]);
    if (res.exit_code !== 0) {
      throw new Error("docker is unavailable (is the Docker daemon running and accessible?): " + str(res.stderr).trim());
    }
  },

  provision(spec: ProvisionSpec): Handle {
    validateWorkspaceID(str(spec.workspace_id));
    validateImage(spec.image);
    const instanceID = requireInstanceID(str(spec.instance_id));
    const name = "wsd-" + instanceID;

    const pull = host.run(["docker", "pull", spec.image]);
    if (pull.exit_code !== 0) {
      throw new Error("failed to pull image " + spec.image + ": " + pull.stderr);
    }

    const args = ["docker", "create", "--name", name, "--workdir", spec.work_dir];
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

    const started = host.run(["docker", "start", id]);
    if (started.exit_code !== 0) {
      host.onFail(["docker", "rm", "-f", id]);
      throw new Error("failed to start container " + name + " (" + id + "): " + started.stderr);
    }

    return { native_id: id, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },

  destroy(handle: Handle): void {
    validateContainerRef(str(handle.native_id));
    host.run(["docker", "rm", "-f", handle.native_id]);
  },

  destroyByID(id: string): void {
    validateContainerRef(str(id));
    host.run(["docker", "rm", "-f", id]);
  },

  recover(nativeID: string, workDir: string): Handle {
    validateContainerRef(str(nativeID));
    const res = host.run(["docker", "inspect", nativeID]);
    if (res.exit_code !== 0) {
      throw new Error("container " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },

  // isRunning backs the status endpoint. A container stopped or removed outside
  // the daemon must not be reported alive. A failed inspect is only "not
  // running" when the container is genuinely gone; any other failure (daemon
  // unreachable) throws so the caller treats liveness as unknown.
  isRunning(handle: Handle): boolean {
    validateContainerRef(str(handle.native_id));
    const res = host.run(["docker", "inspect", "-f", "{{.State.Running}}", handle.native_id]);
    if (res.exit_code !== 0) {
      if (/no such (object|container)/i.test(str(res.stderr))) {
        return false;
      }
      throw new Error("docker inspect failed: " + str(res.stderr));
    }
    return str(res.stdout).trim() === "true";
  },

  setNetwork(handle: Handle, enabled: boolean): void {
    const net = networkName();
    if (enabled) {
      const res = host.run(["docker", "network", "connect", net, handle.native_id]);
      // "already attached" is the desired end state, not an error.
      if (res.exit_code !== 0 && !/already exists in network/i.test(res.stderr)) {
        throw new Error("docker network connect failed: " + res.stderr);
      }
    } else {
      const res = host.run(["docker", "network", "disconnect", net, handle.native_id]);
      if (res.exit_code !== 0 && !/not connected to network/i.test(res.stderr)) {
        throw new Error("docker network disconnect failed: " + res.stderr);
      }
    }
  },

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], opts: ExecArgsOptions): string[] {
    const args = ["docker", "exec"];
    if (opts.stdin) args.push("-i");
    if (opts.root) args.push("--user", "0");
    args.push("--workdir", workDir);
    for (const e of env) args.push("--env", e);
    args.push(handle.native_id);
    return args.concat(cmd);
  },

  bootstrapCmd(): string[] | null {
    // Same reason as the other runtimes: the workspace repo is a bind mount of
    // a host directory, and git inside the container runs as a different uid.
    return ["git", "config", "--system", "--add", "safe.directory", "*"];
  },
};

module.exports = dockerPlugin;
