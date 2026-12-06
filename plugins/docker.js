"use strict";
function str(v) {
  return typeof v === "string" ? v : v === void 0 || v === null ? "" : String(v);
}
function networkName() {
  return str(host.options["docker-network"]) || "bridge";
}
const imageRefRE = /^[A-Za-z0-9][A-Za-z0-9._\/:@+-]*$/;
function validateImage(image) {
  if (image === "") {
    throw new Error("workspace image is required");
  }
  if (image.length > 512) {
    throw new Error("workspace image reference is too long (" + image.length + " characters)");
  }
  if (!imageRefRE.test(image)) {
    throw new Error(
      "invalid workspace image " + JSON.stringify(image) + " (expected a registry/repository:tag reference)"
    );
  }
}
const containerRefRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;
function requireInstanceID(id) {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("docker requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!containerRefRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}
function validateContainerRef(id) {
  if (id === "") {
    throw new Error("container id is required");
  }
  if (!containerRefRE.test(id)) {
    throw new Error("invalid container id " + JSON.stringify(id));
  }
}
const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;
function validateWorkspaceID(id) {
  if (str(id).trim() === "") {
    throw new Error("workspace id is required");
  }
  if (id.indexOf("..") !== -1 || id.indexOf("/") !== -1 || id.indexOf("\\") !== -1 || !safeNameRE.test(id)) {
    throw new Error("invalid workspace id " + JSON.stringify(id));
  }
}
const dockerPlugin = {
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
      usage: "Docker network containers attach to for provisioning and exec network access"
    }
  ],
  init() {
    const res = host.run(["docker", "info"]);
    if (res.exit_code !== 0) {
      throw new Error("docker is unavailable (is the Docker daemon running and accessible?): " + str(res.stderr).trim());
    }
  },
  provision(spec) {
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
  destroy(handle) {
    validateContainerRef(str(handle.native_id));
    host.run(["docker", "rm", "-f", handle.native_id]);
  },
  destroyByID(id) {
    validateContainerRef(str(id));
    host.run(["docker", "rm", "-f", id]);
  },
  recover(nativeID, workDir) {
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
  isRunning(handle) {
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
  setNetwork(handle, enabled) {
    const net = networkName();
    if (enabled) {
      const res = host.run(["docker", "network", "connect", net, handle.native_id]);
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
  execArgs(handle, cmd, workDir, env, opts) {
    const args = ["docker", "exec"];
    if (opts.stdin) args.push("-i");
    if (opts.root) args.push("--user", "0");
    args.push("--workdir", workDir);
    for (const e of env) args.push("--env", e);
    args.push(handle.native_id);
    return args.concat(cmd);
  },
  bootstrapCmd() {
    return ["git", "config", "--system", "--add", "safe.directory", "*"];
  }
};
module.exports = dockerPlugin;
