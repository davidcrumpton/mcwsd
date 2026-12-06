/**
 * docker/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost } from "../mock-host";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  binaries: string[];
  options: { flag: string }[];
  init: () => void;
  provision: (spec: Record<string, unknown>) => { native_id: string };
  destroyByID: (id: string) => void;
  recover: (id: string, workDir: string) => { native_id: string; work_dir: string };
  isRunning: (h: { native_id: string }) => boolean;
  execArgs: (h: unknown, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
  setNetwork: (h: { native_id: string }, enabled: boolean) => void;
  bootstrapCmd: () => string[] | null;
};

beforeEach(() => {
  vi.clearAllMocks();
});

describe("docker plugin", () => {
  it("declares the docker-network option for --help", () => {
    expect(plugin.options.map((o) => o.flag)).toContain("docker-network");
  });

  it("checks the Docker daemon at startup", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.init();
    expect(runs[0]).toEqual(["docker", "info"]);
  });

  it("fails startup when Docker is unavailable", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "Cannot connect to the Docker daemon", exit_code: 1 }),
    });
    expect(() => plugin.init()).toThrow(/docker is unavailable/);
  });

  it("maps a plain exec to argv", () => {
    installMockHost();
    const argv = plugin.execArgs({ native_id: "abc" }, ["true"], "/w", [], { stdin: false, root: false });
    expect(argv).toEqual(["docker", "exec", "--workdir", "/w", "abc", "true"]);
  });

  it("connects and disconnects the configured network", () => {
    const runs: string[][] = [];
    const host = installMockHost({
      options: { "docker-network": "mybridge" },
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(host).toBeTruthy();

    plugin.setNetwork({ native_id: "abc" }, true);
    plugin.setNetwork({ native_id: "abc" }, false);

    expect(runs[0]).toEqual(["docker", "network", "connect", "mybridge", "abc"]);
    expect(runs[1]).toEqual(["docker", "network", "disconnect", "mybridge", "abc"]);
  });

  it("tolerates an already-attached connect error", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "endpoint with name abc already exists in network bridge", exit_code: 1 }),
    });
    expect(() => plugin.setNetwork({ native_id: "abc" }, true)).not.toThrow();
  });

  it("returns the git safe.directory bootstrap", () => {
    installMockHost();
    expect(plugin.bootstrapCmd()).toEqual(["git", "config", "--system", "--add", "safe.directory", "*"]);
  });

  it("recovers an existing container handle", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "", exit_code: 0 }),
    });
    const handle = plugin.recover("abc", "/w");
    expect(handle.native_id).toBe("abc");
    expect(handle.work_dir).toBe("/w");
  });

  it("throws when recovering a missing container", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "No such container", exit_code: 1 }),
    });
    expect(() => plugin.recover("gone", "/w")).toThrow(/not found/);
  });

  it("reports a running container as alive", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "true\n", stderr: "", exit_code: 0 };
      },
    });
    expect(plugin.isRunning({ native_id: "abc" })).toBe(true);
    expect(runs[0]).toEqual(["docker", "inspect", "-f", "{{.State.Running}}", "abc"]);
  });

  it("reports a stopped container as not running", () => {
    installMockHost({
      run: () => ({ stdout: "false\n", stderr: "", exit_code: 0 }),
    });
    expect(plugin.isRunning({ native_id: "abc" })).toBe(false);
  });

  it("treats a removed container as not running", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "Error: No such object: abc", exit_code: 1 }),
    });
    expect(plugin.isRunning({ native_id: "abc" })).toBe(false);
  });

  it("throws (unknown) when the daemon is unreachable", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "Cannot connect to the Docker daemon", exit_code: 1 }),
    });
    expect(() => plugin.isRunning({ native_id: "abc" })).toThrow(/inspect failed/);
  });

  it("rejects an image that starts with '-' (option injection)", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "cid123", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-abc", instance_id: "ac-abc123", image: "--volume=/:/host", work_dir: "/w" })).toThrow(
      /invalid workspace image/,
    );
    // Rejected before any docker command runs, so nothing was pulled or created.
    expect(runs).toHaveLength(0);
  });

  it("accepts a normal registry/repository:tag reference", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "cid123", stderr: "", exit_code: 0 };
      },
    });
    expect(() =>
      plugin.provision({ workspace_id: "ws-abc", instance_id: "ac-abc123", image: "ghcr.io/acme/dev:24.04", work_dir: "/w" }),
    ).not.toThrow();
    expect(runs[0]).toEqual(["docker", "pull", "ghcr.io/acme/dev:24.04"]);
  });

  it("rejects a container id that starts with '-' before destroying", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.destroyByID("--force")).toThrow(/invalid container id/);
    expect(runs).toHaveLength(0);
  });

  // --- M12: host-visible names come from instance_id ---

  it("names the container and host directory after instance_id", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "cid123", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({
      workspace_id: "ws-abc",
      instance_id: "ac-abc123",
      image: "alpine",
      work_dir: "/workspace/repo",
      workspace_base_path: "/srv/wsd",
    });

    // `docker ps` and the filesystem must not disclose another tenant's
    // workspace id.
    const joined = runs.map((r) => r.join(" "));
    expect(joined.some((c) => c.indexOf("ws-abc") !== -1)).toBe(false);
    expect(runs[1]).toEqual(["mkdir", "-p", "/srv/wsd/ac-abc123"]);
    expect(runs.find((r) => r.includes("--name"))).toContain("wsd-ac-abc123");
  });

  it("refuses to provision without an instance_id", () => {
    installMockHost({ run: () => ({ stdout: "", stderr: "", exit_code: 0 }) });
    expect(() => plugin.provision({ workspace_id: "ws-abc", image: "alpine", work_dir: "/w" })).toThrow(/instance_id/);
  });

  // --- Low findings ---

  // L11: none of the three container plugins derives a host-visible name from
  // the workspace id any more, so this is defence in depth — but the contract
  // requires the id to be validated, and a future change that puts it back into
  // a name or a path must not silently inherit no check at all.
  it("rejects a workspace id that is not a safe name (L11)", () => {
    installMockHost({ run: () => ({ stdout: "", stderr: "", exit_code: 0 }) });
    for (const bad of ["../etc", "ws/abc", "ws\\abc", "-ws", "", "  "]) {
      expect(() => plugin.provision({ workspace_id: bad, instance_id: "ac-abc123", image: "alpine", work_dir: "/w" })).toThrow(
        /workspace id/,
      );
    }
  });
});
