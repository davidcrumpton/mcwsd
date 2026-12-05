"use strict";
function str(v) {
  return typeof v === "string" ? v : v === void 0 || v === null ? "" : String(v);
}
function networkName() {
  return str(host.options["container-network"]) || "default";
}
function containerName(instanceID) {
  return "wsd-" + instanceID;
}
const containerRefRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;
function requireInstanceID(id) {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("apple-container requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!containerRefRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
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
const appleContainerPlugin = {
  name: "apple-container",
  description: "Apple OCI containers on macOS, driven through the container CLI",
  version: "1.0.1",
  os: "linux",
  isolation: "container",
  binaries: ["container", "mkdir"],
  options: [
    {
      flag: "container-network",
      type: "string",
      default: "default",
      usage: 'Apple container network attached at create time (use "none" for no network; attachment cannot be changed later)'
    }
  ],
  init() {
    const res = host.run(["container", "system", "status"]);
    if (res.exit_code !== 0) {
      throw new Error(
        "apple container service is unavailable (start it with `container system start`): " + str(res.stderr).trim()
      );
    }
  },
  provision(spec) {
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
      networkName()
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
    const id = str(created.stdout).trim() || name;
    validateContainerRef(id);
    host.onFail(["container", "delete", "--force", id]);
    const started = host.run(["container", "start", id]);
    if (started.exit_code !== 0) {
      throw new Error("failed to start container " + name + " (" + id + "): " + started.stderr);
    }
    return { native_id: id, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },
  destroy(handle) {
    validateContainerRef(str(handle.native_id));
    host.run(["container", "delete", "--force", handle.native_id]);
  },
  destroyByID(id) {
    validateContainerRef(str(id));
    host.run(["container", "delete", "--force", id]);
  },
  recover(nativeID, workDir) {
    validateContainerRef(str(nativeID));
    const res = host.run(["container", "inspect", nativeID]);
    if (res.exit_code !== 0) {
      throw new Error("container " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },
  // The attachment is fixed when the container is created. Keep the hook so the
  // contract is explicit; no host command can add or remove it later.
  setNetwork(_handle, _enabled) {
  },
  execArgs(handle, cmd, workDir, env, opts) {
    const args = ["container", "exec"];
    if (opts.stdin) args.push("-i");
    if (opts.root) args.push("--user", "0");
    args.push("--workdir", workDir);
    for (const e of env) args.push("--env", e);
    args.push(handle.native_id);
    let command = cmd;
    if (opts.root && cmd.length >= 2 && cmd[0] === "tar" && /^-x/.test(cmd[1])) {
      command = ["tar", "-o", "-m", "--no-same-permissions", "--strip-components=1"].concat(cmd.slice(1));
    }
    return args.concat(command);
  },
  bootstrapCmd() {
    return ["git", "config", "--system", "--add", "safe.directory", "*"];
  }
};
module.exports = appleContainerPlugin;
