/**
 * kubernetes/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost } from "../mock-host";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  binaries: string[];
  options: { flag: string; type: string; default?: string }[];
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  init: () => void;
  destroyByID: (id: string) => void;
  recover: (id: string, workDir: string) => Record<string, unknown>;
  execArgs: (h: { native_id: string }, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
  setNetwork: (h: { native_id: string }, enabled: boolean) => void;
};

interface RunCall {
  argv: string[];
  stdin?: string;
}

beforeEach(() => {
  vi.clearAllMocks();
});

function captureHost(runs: RunCall[]) {
  return installMockHost({
    options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
    run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
      runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
      if (argv.includes("jsonpath={.status.phase}")) {
        return { stdout: "Running\n", stderr: "", exit_code: 0 };
      }
      return { stdout: "", stderr: "", exit_code: 0 };
    },
  });
}

// The workspace id is public; the instance id is the random per-instance
// identity core assigns. Pod names derive from the latter.
const instanceID = "ac-abc123";
const podName = "wsd-" + instanceID;

describe("kubernetes plugin", () => {
  it("declares its metadata and namespace options", () => {
    expect(plugin.name).toBe("kubernetes");
    expect(plugin.binaries).toContain("kubectl");
    expect(plugin.options.map((o) => o.flag)).toContain("kubernetes-namespace");
    expect(plugin.options.map((o) => o.flag)).toContain("kubernetes-kubeconfig");
  });

  it("maps a plain exec to a kubectl exec argv with sh -c", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
    });
    const argv = plugin.execArgs({ native_id: "wsd-ws" }, ["true"], "/w", [], { stdin: false, root: false });
    expect(argv).toEqual(["kubectl", "-n", "default", "exec", "wsd-ws", "--", "sh", "-c", "cd /w && true"]);
  });

  it("adds -i for a stdin file op", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
    });
    const argv = plugin.execArgs({ native_id: "wsd-ws" }, ["cat"], "", [], { stdin: true, root: true });
    expect(argv).toEqual(["kubectl", "-n", "default", "exec", "-i", "wsd-ws", "--", "sh", "-c", "cat"]);
  });

  it("renders env and quoted args into the remote command", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
    });
    const argv = plugin.execArgs(
      { native_id: "wsd-ws" },
      ["printf", "%s", "value with spaces; touch /tmp/nope"],
      "/workspace/repo with spaces",
      ["VALUE=two words"],
      { stdin: false, root: false },
    );
    expect(argv).toEqual([
      "kubectl",
      "-n",
      "default",
      "exec",
      "wsd-ws",
      "--",
      "sh",
      "-c",
      "cd '/workspace/repo with spaces' && env 'VALUE=two words' printf %s 'value with spaces; touch /tmp/nope'",
    ]);
  });

  it("omits --kubeconfig when empty and includes it when set", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "/home/u/.kube/config" },
    });
    const argv = plugin.execArgs({ native_id: "wsd-ws" }, ["true"], "/w", [], { stdin: false, root: false });
    expect(argv[0]).toBe("kubectl");
    expect(argv.slice(0, 5)).toEqual(["kubectl", "--kubeconfig", "/home/u/.kube/config", "-n", "default"]);
  });

  it("applies a pod manifest with the expected shape during provision", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine:latest", work_dir: "/workspace/repo" });
    expect(handle.native_id).toBe(podName);

    const apply = runs.find((r) => r.argv.includes("apply"));
    expect(apply).toBeTruthy();
    const manifest = JSON.parse(apply!.stdin!);
    expect(manifest.kind).toBe("Pod");
    expect(manifest.apiVersion).toBe("v1");
    expect(manifest.metadata.name).toBe(podName);
    // 64 bits (16 hex), not the old 32: a collision in this label applies one
    // workspace's NetworkPolicy to another workspace's pod. See L3.
    expect(manifest.metadata.labels["wsd.io/workspace-key"]).toMatch(/^[0-9a-f]{16}$/);
    expect(manifest.spec.restartPolicy).toBe("Never");
    expect(manifest.spec.containers[0].image).toBe("alpine:latest");
    expect(manifest.spec.containers[0].command).toEqual(["sleep", "infinity"]);
  });

  it("polls pod phase until Running during provision", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        if (argv.includes("jsonpath={.status.phase}")) {
          return { stdout: "Pending\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine", work_dir: "/w" })).toThrow(/timed out/);
    const gets = runs.filter((r) => r.argv.includes("jsonpath={.status.phase}"));
    expect(gets.length).toBe(120);
  });

  it("applies a deny-all NetworkPolicy when disabling the network", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.setNetwork({ native_id: "wsd-ws" }, false);
    const policyApply = runs.find((r) => r.argv.includes("apply"));
    expect(policyApply).toBeTruthy();
    const policy = JSON.parse(policyApply!.stdin!);
    expect(policy.kind).toBe("NetworkPolicy");
    expect(policy.metadata.name).toMatch(/^wsd-net-/);
    expect(policy.spec.policyTypes).toEqual(["Ingress", "Egress"]);
    expect(policy.spec.ingress).toEqual([]);
    expect(policy.spec.egress).toEqual([]);
  });

  it("enables network by deleting the deny-all policy", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.setNetwork({ native_id: "wsd-ws" }, true);
    const del = runs.find((r) => r.argv.includes("delete") && r.argv.includes("networkpolicy"));
    expect(del).toBeTruthy();
    expect(del!.argv).toContain("--ignore-not-found");
  });

  it("gives two workspaces distinct workspace-key labels (L3)", () => {
    // The workspace-key label is what binds a pod to its NetworkPolicy. A
    // collision applies one workspace's ingress/egress rules to another's pod,
    // so the two keys must differ — and each must be stable across calls, or
    // recover/destroy would target a policy that no longer matches.
    const keysFor = (id: string): { key: string; policyName: string } => {
      const runs: RunCall[] = [];
      captureHost(runs);
      plugin.setNetwork({ native_id: id }, false);
      const apply = runs.find((r) => r.argv.includes("apply"));
      expect(apply).toBeTruthy();
      const policy = JSON.parse(apply!.stdin!);
      return {
        key: policy.spec.podSelector.matchLabels["wsd.io/workspace-key"],
        policyName: policy.metadata.name,
      };
    };

    const a = keysFor("wsd-ws-aaaa11112222");
    const b = keysFor("wsd-ws-aaaa11112223");
    expect(a.key).toMatch(/^[0-9a-f]{16}$/);
    expect(a.key).not.toBe(b.key);
    expect(a.policyName).not.toBe(b.policyName);

    // Stable: same id, same key.
    const again = keysFor("wsd-ws-aaaa11112222");
    expect(again.key).toBe(a.key);
  });

  it("declares every binary its own paths invoke", () => {
    // Run a provision with the allow-list enforced: the double throws on any
    // argv[0] the plugin did not declare, so this fails if a path reaches for
    // an undeclared tool.
    installMockHost({
      binaries: plugin.binaries,
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
      run: (argv: string[]) => {
        if (argv.includes("jsonpath={.status.phase}")) {
          return { stdout: "Running\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() =>
      plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine", work_dir: "/w" }),
    ).not.toThrow();
    expect(() => plugin.setNetwork({ native_id: "wsd-ws-123" }, false)).not.toThrow();
    expect(() => plugin.destroyByID("wsd-ws-123")).not.toThrow();
  });

  it("rejects a pod name that starts with '-' before deleting", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    expect(() => plugin.destroyByID("--all")).toThrow(/invalid pod name/);
    expect(runs).toHaveLength(0);
  });

  // --- M8: "network off" is a NetworkPolicy, which is only a control if the
  // cluster's CNI enforces one ---

  it("refuses to start on a CNI that does not enforce NetworkPolicy", () => {
    // flannel in its default mode accepts the deny-all policy and ignores it,
    // so every workspace would keep full egress while the plugin reported
    // network as off. init() must refuse rather than silently trust it.
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
      run: (argv: string[]) => {
        if (argv.includes("name")) {
          return { stdout: "pod/kube-flannel-ds-abc12\npod/coredns-xyz\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.init()).toThrow(/does not appear to enforce one/);
  });

  it("refuses to start when no CNI can be identified", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
      run: (argv: string[]) => {
        if (argv.includes("name")) {
          return { stdout: "pod/coredns-xyz\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.init()).toThrow(/no policy-capable CNI/);
  });

  it("starts when the CNI enforces NetworkPolicy", () => {
    for (const cni of ["calico-node-abc12", "cilium-xyz", "antrea-agent-1", "ovnkube-node-2", "canal-3", "weave-net-4"]) {
      installMockHost({
        options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "" },
        run: (argv: string[]) => {
          if (argv.includes("name")) {
            return { stdout: "pod/" + cni + "\npod/coredns-xyz\n", stderr: "", exit_code: 0 };
          }
          return { stdout: "", stderr: "", exit_code: 0 };
        },
      });
      expect(() => plugin.init()).not.toThrow();
    }
  });

  it("honours --kubernetes-skip-cni-check for a cluster it cannot classify", () => {
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "", "kubernetes-skip-cni-check": true },
      run: (argv: string[]) => {
        if (argv.includes("name")) {
          return { stdout: "pod/kube-flannel-ds-abc12\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.init()).not.toThrow();
  });

  // --- M12: host-visible names come from instance_id ---

  it("names the pod after instance_id, not the public workspace id", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({
      workspace_id: "ws-123",
      instance_id: instanceID,
      image: "alpine:latest",
      work_dir: "/workspace/repo",
    });

    expect(handle.native_id).toBe(podName);
    expect(handle.native_id).not.toContain("ws-123");
    // `kubectl get pods` must not disclose another tenant's workspace id.
    const manifest = JSON.parse(runs.find((r) => r.argv.includes("apply"))!.stdin!);
    expect(manifest.metadata.name).not.toContain("ws-123");
  });

  it("refuses to provision without an instance_id", () => {
    captureHost([]);
    expect(() => plugin.provision({ workspace_id: "ws-123", image: "alpine", work_dir: "/w" })).toThrow(/instance_id/);
  });

  // --- Low findings ---

  // L3: provision now runs the same pod-name guard as destroy/destroyByID/
  // recover. requireInstanceID already restricts the shape, so the invariant to
  // hold is that the name provision builds is one every other entry point
  // accepts: an unusable name must be a clear rejection, never a kubectl error.
  it("builds a pod name that the destroy guard accepts (L3)", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine", work_dir: "/w" });
    const name = String(handle.native_id);
    expect(name).toMatch(/^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/);
    expect(name.length).toBeLessThanOrEqual(253);
    // The same name passes the destroy path without throwing.
    expect(() => plugin.destroyByID(name)).not.toThrow();
  });

  it("rejects a pod name that is not a DNS-1123 name (L3)", () => {
    captureHost([]);
    // A leading "-" is parsed by kubectl as a flag, so it must never reach argv.
    expect(() => plugin.destroyByID("-all")).toThrow(/invalid pod name/);
    expect(() => plugin.provision({ workspace_id: "ws-123", instance_id: "-bad", image: "alpine", work_dir: "/w" })).toThrow(
      /invalid instance id/,
    );
  });

  // L10: the Running wait was a fixed 120 x 1s with no way to accommodate a
  // slow first image pull.
  it("honours --kubernetes-boot-timeout (L10)", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "", "kubernetes-boot-timeout": 3, "kubernetes-poll-interval": 1 },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        if (argv.includes("jsonpath={.status.phase}")) {
          return { stdout: "Pending\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine", work_dir: "/w" })).toThrow(
      /timed out after 3s/,
    );
    const gets = runs.filter((r) => r.argv.includes("jsonpath={.status.phase}"));
    expect(gets.length).toBe(3);
  });

  it("reads a string-typed boot timeout (L10/L4)", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { "kubernetes-namespace": "default", "kubernetes-kubeconfig": "", "kubernetes-boot-timeout": "4", "kubernetes-poll-interval": "2" },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-123", instance_id: instanceID, image: "alpine", work_dir: "/w" })).toThrow(
      /timed out after 4s/,
    );
    const gets = runs.filter((r) => r.argv.includes("jsonpath={.status.phase}"));
    // 4s budget at a 2s poll is two attempts, not the 120-attempt default.
    expect(gets.length).toBe(2);
  });
});
