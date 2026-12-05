/// <reference path="../../types/mcwsd-runtime.d.ts" />
import type { RuntimePlugin, ProvisionSpec, Handle, ExecArgsOptions } from "../../types/mcwsd-runtime";
"use strict";

/**
 * Kubernetes runtime plugin: drives one Pod per workspace entirely through the
 * kubectl CLI, matching the other runtimes (which all shell out rather than
 * link a client library). This replaces the former native kubectl backend.
 *
 * Options:
 *   --kubernetes-namespace   namespace pods and network policies live in.
 *   --kubernetes-kubeconfig  path to a kubeconfig; empty means kubectl's own
 *                            resolution (KUBECONFIG / ~/.kube/config).
 *
 * Like the native backend, exec has no `--workdir`/`--env` equivalent on the
 * kubectl CLI, so the command is rendered into a single shell string
 * (cd + env + quoted argv) and run as `kubectl exec <pod> -- sh -c '<payload>'`.
 * That shell quoting is the hard-won quirk this port keeps; core still owns
 * ReadFile/WriteFile/CopyDirIn on top of execArgs.
 */

function str(v: unknown): string {
  return typeof v === "string" ? v : v === undefined || v === null ? "" : String(v);
}

function namespace(): string {
  return str(host.options["kubernetes-namespace"]) || "default";
}

// num accepts a number or a numeric string, and falls back to `def` only when
// the value is neither. Durations arrive as float64 seconds from the option
// binder; reading only `typeof v === "number"` would make a string-typed
// default collapse to the built-in default.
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

function bootTimeoutMs(): number {
  return num(host.options["kubernetes-boot-timeout"], 120) * 1000;
}
function pollIntervalMs(): number {
  return num(host.options["kubernetes-poll-interval"], 1) * 1000;
}

function kubeconfig(): string {
  return str(host.options["kubernetes-kubeconfig"]);
}

function podName(instanceID: string): string {
  return "wsd-" + instanceID;
}

// requireInstanceID returns the per-instance identity core assigns. Pod names
// are visible to every tenant in the namespace via `kubectl get pods`, so they
// are derived from this rather than from the public workspace id.
function requireInstanceID(id: string): string {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("kubernetes requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  // Kubernetes object names are DNS-1123 labels/subdomains.
  if (!/^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/.test(value) || value.length > 200) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}

function skipCNICheck(): boolean {
  const v = host.options["kubernetes-skip-cni-check"];
  return v === true || v === "true";
}

// --- NetworkPolicy enforcement check ---------------------------------------
//
// "Network off" is a deny-all NetworkPolicy. That is only a control if the
// cluster's CNI actually implements NetworkPolicy: flannel in its default mode
// and the AWS VPC CNI accept the object and ignore it, leaving the pod with
// full egress while the plugin believes it is isolated. Nothing else in the
// plugin can detect that, so init() checks once, up front, and refuses rather
// than silently trusting a policy that may be inert.

// policyCapableCNIRE matches the pod-name prefixes of CNIs known to enforce
// NetworkPolicy. Canal runs Calico's policy engine over flannel, so it counts.
const policyCapableCNIRE = /^(calico-node|calico-typha|cilium|cilium-operator|antrea-agent|antrea-controller|weave-net|kube-router|ovnkube-node|ovnkube-master|canal)/;

// policyIncapableCNIRE matches CNIs known NOT to enforce NetworkPolicy on their
// own. AWS VPC CNI is the notable managed one.
const policyIncapableCNIRE = /^(kube-flannel-ds|flannel|aws-node)/;

function detectPolicyCapableCNI(): { enforcing: boolean; capable: string[]; incapable: string[] } {
  const res = host.run(kubectlArgs(["get", "pods", "-n", "kube-system", "-o", "name"]));
  if (res.exit_code !== 0) {
    return { enforcing: false, capable: [], incapable: [] };
  }
  const capable: string[] = [];
  const incapable: string[] = [];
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

function verifyNetworkPolicyEnforcement(): void {
  if (skipCNICheck()) {
    host.log(1, "kubernetes: --kubernetes-skip-cni-check is set; assuming the cluster's CNI enforces NetworkPolicy");
    return;
  }
  const det = detectPolicyCapableCNI();
  if (det.enforcing) {
    host.log(2, "kubernetes: NetworkPolicy is enforced by the cluster's CNI (" + det.capable.slice(0, 3).join(", ") + ")");
    return;
  }
  const detail =
    det.incapable.length > 0
      ? "detected a CNI without NetworkPolicy support: " + det.incapable.slice(0, 3).join(", ")
      : "no policy-capable CNI was found in kube-system";
  throw new Error(
    "refusing to run: this plugin turns network access off with a NetworkPolicy, and the cluster does not appear to enforce one (" +
      detail +
      "). Such a CNI accepts the deny-all policy and ignores it, so every workspace keeps full egress while the plugin reports network as off. " +
      "Install a policy-capable CNI (Calico, Cilium, Antrea, Weave, OVN-Kubernetes, Canal), or set --kubernetes-skip-cni-check if you have verified enforcement another way.",
  );
}

// validatePodName guards a pod name before it is passed to kubectl. Pod names
// are state-fed today, but kubectl parses a leading "-" as a flag, so
// `delete pod --all` or `exec -it ...` would change meaning. Kubernetes object
// names are already restricted to this charset, so the check only rejects
// values that were never a valid name to begin with.
const podNameRE = /^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/;

function validatePodName(name: string): void {
  if (name === "") {
    throw new Error("pod name is required");
  }
  if (name.length > 253 || !podNameRE.test(name)) {
    throw new Error("invalid pod name " + JSON.stringify(name));
  }
}

// kubectlArgs prepends the shared kubeconfig/-n flags. The kubeconfig flag is
// omitted when empty so kubectl falls back to its own KUBECONFIG resolution.
function kubectlArgs(args: string[]): string[] {
  const out = ["kubectl"];
  const kc = kubeconfig();
  if (kc) out.push("--kubeconfig", kc);
  out.push("-n", namespace());
  return out.concat(args);
}

// --- stable host-visible identifiers ---------------------------------------
//
// fnv1a32 is FNV-1a performed exactly. The original port wrote
// `h = (h * 0x01000193) >>> 0`, which is not FNV-1a at all: the product of a
// 32-bit h and the 24-bit prime reaches 2^56, past float64's 53-bit mantissa,
// so the low bits were rounded away (for h = 0xffffffff the exact product ends
// in ...677, the float64 version in ...680 — every input differed).
// Math.imul does the 32-bit multiply exactly.
function fnv1a32(s: string, seed: number): number {
  let h = seed >>> 0;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h >>> 0;
}

// fmix32 is the murmur3 finaliser. Raw FNV state has weak low bits, so taking a
// prefix of it keeps a biased subset; avalanching first makes every prefix
// usable, which is what lets the digest be truncated safely.
function fmix32(h: number): number {
  h = h >>> 0;
  h ^= h >>> 16;
  h = Math.imul(h, 0x85ebca6b) >>> 0;
  h ^= h >>> 13;
  h = Math.imul(h, 0xc2b2ae35) >>> 0;
  h ^= h >>> 16;
  return h >>> 0;
}

function hex8(n: number): string {
  return ("00000000" + n.toString(16)).slice(-8);
}

// workspaceKey maps a pod name to a fixed-width hex string valid as a
// Kubernetes label value. It is the wsd.io/workspace-key selector that binds a
// pod to its per-workspace NetworkPolicy, so a collision means one workspace's
// ingress/egress rules apply to another's pod — either granting network the
// agent should not have or cutting it off.
//
// This used 32 bits, which is the one place the width really was too small:
// collisions go as N^2/2^33, i.e. ~1% at 10,000 workspaces (measured 0.9-1.2%
// over random workspace ids). 64 bits puts it at ~3e-12, below the 48-bit
// entropy of the workspace id itself, so the id is now the floor and further
// widening would buy nothing. Label values allow 63 characters, so it fits.
function workspaceKey(name: string): string {
  const a = fmix32(fnv1a32(name, 0x811c9dc5));
  const b = fmix32(fnv1a32(name, 0x9e3779b9) ^ a);
  return hex8(a) + hex8(b);
}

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
// interpreted by the container's shell rather than the local one. Mirrors the
// native transport's helper of the same name.
function buildRemoteCommand(cmd: string[], workDir: string, env: string[]): string {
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

function buildPodManifest(name: string, image: string, workDir: string, ns: string): string {
  const container: Record<string, unknown> = {
    name: "workspace",
    image: image,
    command: ["sleep", "infinity"],
  };
  if (workDir !== "") {
    container.workingDir = workDir;
  }
  const manifest = {
    apiVersion: "v1",
    kind: "Pod",
    metadata: {
      name: name,
      namespace: ns,
      labels: { app: "wsd", "wsd.io/workspace-key": workspaceKey(name) },
    },
    spec: {
      restartPolicy: "Never",
      containers: [container],
    },
  };
  return JSON.stringify(manifest);
}

function buildNetworkPolicyManifest(name: string, pod: string, ns: string): string {
  const metadata: Record<string, unknown> = {
    name: name,
    labels: { app: "wsd" },
  };
  if (ns !== "") {
    metadata.namespace = ns;
  }
  const manifest = {
    apiVersion: "networking.k8s.io/v1",
    kind: "NetworkPolicy",
    metadata: metadata,
    spec: {
      podSelector: {
        matchLabels: { "wsd.io/workspace-key": workspaceKey(pod) },
      },
      policyTypes: ["Ingress", "Egress"],
      ingress: [],
      egress: [],
    },
  };
  return JSON.stringify(manifest);
}

// waitForRunning polls pod phase the same way the native provisioner did:
// there is no blocking "create and wait" verb in kubectl itself. host.sleep
// honors request cancellation, so a cancelled provision aborts the loop.
//
// The bound is an operator option, not a constant: a first pull of a large
// image can take far longer than two minutes, and failing provisioning at a
// hard-coded deadline leaves no way to accommodate a slow registry. The attempt
// count is derived from the same two options so the loop is still bounded when
// host.sleep returns immediately (as a test double's does).
function waitForRunning(name: string): void {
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
  throw new Error("timed out after " + Math.round(budget / 1000) + "s waiting for pod " + name + " to become Running (see --kubernetes-boot-timeout)");
}

const kubernetesPlugin: RuntimePlugin = {
  name: "kubernetes",
  description:
    "Kubernetes pods, driven through the kubectl CLI. Network is switched off with a deny-all NetworkPolicy, so the cluster's CNI MUST enforce NetworkPolicy (Calico, Cilium, Antrea, Weave, OVN-Kubernetes, Canal); flannel in its default mode and the AWS VPC CNI do not, and init() refuses to start on them unless --kubernetes-skip-cni-check is set.",
  version: "1.0.0",
  os: "linux",
  isolation: "container",
  binaries: ["kubectl"],
  options: [
    {
      flag: "kubernetes-namespace",
      type: "string",
      default: "default",
      usage: "Kubernetes namespace pods and network policies are created in",
    },
    {
      flag: "kubernetes-kubeconfig",
      type: "string",
      default: "",
      usage: "Path to a kubeconfig file; empty uses kubectl's own KUBECONFIG resolution",
    },
    {
      flag: "kubernetes-skip-cni-check",
      type: "bool",
      default: "false",
      usage: "Skip the startup check that the cluster's CNI enforces NetworkPolicy; set only if you have verified enforcement another way",
    },
    {
      flag: "kubernetes-boot-timeout",
      type: "duration",
      default: "2m",
      usage: "How long to wait for a freshly created pod to reach phase Running; raise it when a first image pull is slow",
    },
    {
      flag: "kubernetes-poll-interval",
      type: "duration",
      default: "1s",
      usage: "How often to poll a starting pod's phase",
    },
  ],

  init(): void {
    const ns = namespace();
    const manifest = JSON.stringify({
      apiVersion: "v1",
      kind: "Namespace",
      metadata: { name: ns },
    });
    const res = host.run(kubectlArgs(["apply", "-f", "-"]), { stdin: manifest });
    if (res.exit_code !== 0) {
      throw new Error("failed to initialize namespace " + ns + ": " + res.stderr);
    }
    // Refuse to run if "network off" would be a no-op on this cluster.
    verifyNetworkPolicyEnforcement();
  },

  provision(spec: ProvisionSpec): Handle {
    if (!spec.workspace_id) {
      throw new Error("workspace ID must not be empty");
    }
    if (!spec.image) {
      throw new Error("image must be set in the provision spec or provisioner defaults");
    }

    const name = podName(requireInstanceID(str(spec.instance_id)));
    // The same guard every other lifecycle entry point uses. Provision used to
    // skip it, so an unusable name surfaced as an opaque `kubectl apply` error
    // (or, worse, was accepted into a manifest) instead of a clear rejection.
    validatePodName(name);
    const manifest = buildPodManifest(name, spec.image, spec.work_dir, namespace());

    const applied = host.run(kubectlArgs(["apply", "-f", "-"]), { stdin: manifest });
    if (applied.exit_code !== 0) {
      throw new Error("failed to create pod " + name + ": " + applied.stderr);
    }
    // Undo the apply if anything downstream (the Running wait) fails.
    host.onFail(kubectlArgs(["delete", "pod", name, "--grace-period=5", "--ignore-not-found"]));

    waitForRunning(name);

    return { native_id: name, work_dir: spec.work_dir, username: "root", privilege: "root" };
  },

  destroy(handle: Handle): void {
    validatePodName(str(handle.native_id));
    host.run(kubectlArgs(["delete", "pod", handle.native_id, "--grace-period=5", "--ignore-not-found"]));
  },

  destroyByID(id: string): void {
    validatePodName(str(id));
    host.run(kubectlArgs(["delete", "pod", id, "--grace-period=5", "--ignore-not-found"]));
  },

  recover(nativeID: string, workDir: string): Handle {
    validatePodName(str(nativeID));
    const res = host.run(kubectlArgs(["get", "pod", nativeID, "-o", "name"]));
    if (res.exit_code !== 0) {
      throw new Error("pod " + nativeID + " not found: " + res.stderr);
    }
    return { native_id: nativeID, work_dir: workDir, username: "root", privilege: "root" };
  },

  setNetwork(handle: Handle, enabled: boolean): void {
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

  execArgs(handle: Handle, cmd: string[], workDir: string, env: string[], opts: ExecArgsOptions): string[] {
    const args = kubectlArgs(["exec"]);
    if (opts.stdin) args.push("-i");
    args.push(handle.native_id, "--", "sh", "-c", buildRemoteCommand(cmd, workDir, env));
    return args;
  },
};

module.exports = kubernetesPlugin;
