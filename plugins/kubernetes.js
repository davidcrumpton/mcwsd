"use strict";
function str(v) {
  return typeof v === "string" ? v : v === void 0 || v === null ? "" : String(v);
}
function namespace() {
  return str(host.options["kubernetes-namespace"]) || "default";
}
function num(v, def) {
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
function bootTimeoutMs() {
  return num(host.options["kubernetes-boot-timeout"], 120) * 1e3;
}
function pollIntervalMs() {
  return num(host.options["kubernetes-poll-interval"], 1) * 1e3;
}
function kubeconfig() {
  return str(host.options["kubernetes-kubeconfig"]);
}
function podName(instanceID) {
  return "wsd-" + instanceID;
}
function requireInstanceID(id) {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("kubernetes requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (!/^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/.test(value) || value.length > 200) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}
function skipCNICheck() {
  const v = host.options["kubernetes-skip-cni-check"];
  return v === true || v === "true";
}
const policyCapableCNIRE = /^(calico-node|calico-typha|cilium|cilium-operator|antrea-agent|antrea-controller|weave-net|kube-router|ovnkube-node|ovnkube-master|canal)/;
const policyIncapableCNIRE = /^(kube-flannel-ds|flannel|aws-node)/;
function detectPolicyCapableCNI() {
  const res = host.run(kubectlArgs(["get", "pods", "-n", "kube-system", "-o", "name"]));
  if (res.exit_code !== 0) {
    return { enforcing: false, capable: [], incapable: [] };
  }
  const capable = [];
  const incapable = [];
  for (const raw of str(res.stdout).split("\n")) {
    const name = raw.trim().replace(/^pod\//, "");
    if (name === "") {
      continue;
    }
    if (policyCapableCNIRE.test(name)) {
      capable.push(name);
    } else if (policyIncapableCNIRE.test(name)) {
      incapable.push(name);
    }
  }
  return { enforcing: capable.length > 0, capable, incapable };
}
function verifyNetworkPolicyEnforcement() {
  if (skipCNICheck()) {
    host.log(1, "kubernetes: --kubernetes-skip-cni-check is set; assuming the cluster's CNI enforces NetworkPolicy");
    return;
  }
  const det = detectPolicyCapableCNI();
  if (det.enforcing) {
    host.log(2, "kubernetes: NetworkPolicy is enforced by the cluster's CNI (" + det.capable.slice(0, 3).join(", ") + ")");
    return;
  }
  const detail = det.incapable.length > 0 ? "detected a CNI without NetworkPolicy support: " + det.incapable.slice(0, 3).join(", ") : "no policy-capable CNI was found in kube-system";
  throw new Error(
    "refusing to run: this plugin turns network access off with a NetworkPolicy, and the cluster does not appear to enforce one (" + detail + "). Such a CNI accepts the deny-all policy and ignores it, so every workspace keeps full egress while the plugin reports network as off. Install a policy-capable CNI (Calico, Cilium, Antrea, Weave, OVN-Kubernetes, Canal), or set --kubernetes-skip-cni-check if you have verified enforcement another way."
  );
}
const podNameRE = /^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/;
function validatePodName(name) {
  if (name === "") {
    throw new Error("pod name is required");
  }
  if (name.length > 253 || !podNameRE.test(name)) {
    throw new Error("invalid pod name " + JSON.stringify(name));
  }
}
function kubectlArgs(args) {
  const out = ["kubectl"];
  const kc = kubeconfig();
  if (kc) out.push("--kubeconfig", kc);
  out.push("-n", namespace());
  return out.concat(args);
}
function fnv1a32(s, seed) {
  let h = seed >>> 0;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  return h >>> 0;
}
function fmix32(h) {
  h = h >>> 0;
  h ^= h >>> 16;
  h = Math.imul(h, 2246822507) >>> 0;
  h ^= h >>> 13;
  h = Math.imul(h, 3266489909) >>> 0;
  h ^= h >>> 16;
  return h >>> 0;
}
function hex8(n) {
  return ("00000000" + n.toString(16)).slice(-8);
}
function workspaceKey(name) {
  const a = fmix32(fnv1a32(name, 2166136261));
  const b = fmix32(fnv1a32(name, 2654435769) ^ a);
  return hex8(a) + hex8(b);
}
function quoteArg(arg) {
  if (arg === "") {
    return "''";
  }
  if (!/[\s"'\\$&|;<>()*?[\]{}!#~`]/.test(arg)) {
    return arg;
  }
  return "'" + arg.replace(/'/g, "'\\''") + "'";
}
function buildRemoteCommand(cmd, workDir, env) {
  const parts = cmd.map((arg) => quoteArg(arg));
  let cmdStr = parts.join(" ");
  if (cmdStr === "") {
    cmdStr = ":";
  }
  if (env.length > 0) {
    const assignments = env.map((assignment) => quoteArg(assignment));
    cmdStr = "env " + assignments.join(" ") + " " + cmdStr;
  }
  if (workDir !== "") {
    cmdStr = "cd " + quoteArg(workDir) + " && " + cmdStr;
  }
  return cmdStr;
}
function buildPodManifest(name, image, workDir, ns) {
  const container = {
    name: "workspace",
    image,
    command: ["sleep", "infinity"]
  };
  if (workDir !== "") {
    container.workingDir = workDir;
  }
  const manifest = {
    apiVersion: "v1",
    kind: "Pod",
    metadata: {
      name,
      namespace: ns,
      labels: { app: "wsd", "wsd.io/workspace-key": workspaceKey(name) }
    },
    spec: {
      restartPolicy: "Never",
      containers: [container]
    }
  };
  return JSON.stringify(manifest);
}
function buildNetworkPolicyManifest(name, pod, ns) {
  const metadata = {
    name,
    labels: { app: "wsd" }
  };
  if (ns !== "") {
    metadata.namespace = ns;
  }
  const manifest = {
    apiVersion: "networking.k8s.io/v1",
    kind: "NetworkPolicy",
    metadata,
    spec: {
      podSelector: {
        matchLabels: { "wsd.io/workspace-key": workspaceKey(pod) }
      },
      policyTypes: ["Ingress", "Egress"],
      ingress: [],
      egress: []
    }
  };
  return JSON.stringify(manifest);
}
function waitForRunning(name) {
  const interval = Math.max(1, pollIntervalMs());
  const budget = bootTimeoutMs();
  const maxAttempts = Math.max(1, Math.ceil(budget / interval));
  const deadline = Date.now() + budget;
  for (let i = 0; i < maxAttempts; i++) {
    const res = host.run(kubectlArgs(["get", "pod", name, "-o", "jsonpath={.status.phase}"]));
    if (res.exit_code === 0 && str(res.stdout).trim() === "Running") {
      return;
    }
    if (Date.now() > deadline) {
      break;
    }
    host.sleep(interval);
  }
  throw new Error("timed out after " + Math.round(budget / 1e3) + "s waiting for pod " + name + " to become Running (see --kubernetes-boot-timeout)");
}
const kubernetesPlugin = {
  name: "kubernetes",
  description: "Kubernetes pods, driven through the kubectl CLI. Network is switched off with a deny-all NetworkPolicy, so the cluster's CNI MUST enforce NetworkPolicy (Calico, Cilium, Antrea, Weave, OVN-Kubernetes, Canal); flannel in its default mode and the AWS VPC CNI do not, and init() refuses to start on them unless --kubernetes-skip-cni-check is set.",
  version: "1.0.0",
  os: "linux",
  isolation: "container",
  binaries: ["kubectl"],
  options: [
    {
      flag: "kubernetes-namespace",
      type: "string",
      default: "default",
      usage: "Kubernetes namespace pods and network policies are created in"
    },
    {
      flag: "kubernetes-kubeconfig",
      type: "string",
      default: "",
      usage: "Path to a kubeconfig file; empty uses kubectl's own KUBECONFIG resolution"
    },
    {
      flag: "kubernetes-skip-cni-check",
      type: "bool",
      default: "false",
      usage: "Skip the startup check that the cluster's CNI enforces NetworkPolicy; set only if you have verified enforcement another way"
    },
    {
      flag: "kubernetes-boot-timeout",
      type: "duration",
      default: "2m",
      usage: "How long to wait for a freshly created pod to reach phase Running; raise it when a first image pull is slow"
    },
    {
      flag: "kubernetes-poll-interval",
      type: "duration",
      default: "1s",
      usage: "How often to poll a starting pod's phase"
    }
  ],
  init() {
    const ns = namespace();
    const manifest = JSON.stringify({
      apiVersion: "v1",
      kind: "Namespace",
      metadata: { name: ns }
    });
    const res = host.run(kubectlArgs(["apply", "-f", "-"]), { stdin: manifest });
    if (res.exit_code !== 0) {
      throw new Error("failed to initialize namespace " + ns + ": " + res.stderr);
    }
    verifyNetworkPolicyEnforcement();
  },
  provision(spec) {
    if (!spec.workspace_id) {
      throw new Error("workspace ID must not be empty");
    }
    if (!spec.image) {
      throw new Error("image must be set in the provision spec or provisioner defaults");
    }
    const name = podName(requireInstanceID(str(spec.instance_id)));
    validatePodName(name);
    const manifest = buildPodManifest(name, spec.image, spec.work_dir, namespace());
    const applied = host.run(kubectlArgs(["apply", "-f", "-"]), { stdin: manifest });
    if (applied.exit_code !== 0) {
      throw new Error("failed to create pod " + name + ": " + applied.stderr);
    }
    host.onFail(kubectlArgs(["delete", "pod", name, "--grace-period=5", "--ignore-not-found"]));
    waitForRunning(name);
    return { native_id: name, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },
  destroy(handle) {
    validatePodName(str(handle.native_id));
    host.run(kubectlArgs(["delete", "pod", handle.native_id, "--grace-period=5", "--ignore-not-found"]));
  },
  destroyByID(id) {
    validatePodName(str(id));
    host.run(kubectlArgs(["delete", "pod", id, "--grace-period=5", "--ignore-not-found"]));
  },
  recover(nativeID, workDir) {
    validatePodName(str(nativeID));
    const res = host.run(kubectlArgs(["get", "pod", nativeID, "-o", "name"]));
    if (res.exit_code !== 0) {
      throw new Error("pod " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },
  setNetwork(handle, enabled) {
    const policyName = "wsd-net-" + workspaceKey(handle.native_id);
    if (enabled) {
      const res = host.run(kubectlArgs(["delete", "networkpolicy", policyName, "--ignore-not-found"]));
      if (res.exit_code !== 0) {
        throw new Error("failed to enable network for pod " + handle.native_id + ": " + res.stderr);
      }
    } else {
      const manifest = buildNetworkPolicyManifest(policyName, handle.native_id, namespace());
      const res = host.run(kubectlArgs(["apply", "-f", "-"]), { stdin: manifest });
      if (res.exit_code !== 0) {
        throw new Error("failed to disable network for pod " + handle.native_id + ": " + res.stderr);
      }
    }
  },
  execArgs(handle, cmd, workDir, env, opts) {
    const args = kubectlArgs(["exec"]);
    if (opts.stdin) args.push("-i");
    args.push(handle.native_id, "--", "sh", "-c", buildRemoteCommand(cmd, workDir, env));
    return args;
  }
};
module.exports = kubernetesPlugin;
