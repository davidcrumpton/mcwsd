/**
 * podman/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost } from "../mock-host";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  binaries: string[];
  init: () => void;
  provision: (spec: Record<string, unknown>) => { native_id: string };
  destroyByID: (id: string) => void;
  recover: (id: string, workDir: string) => { native_id: string; work_dir: string };
  execArgs: (h: unknown, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
};

beforeEach(() => {
  vi.clearAllMocks();
});

describe("podman plugin", () => {
  it("has correct metadata", () => {
    expect(plugin.name).toBe("podman");
    expect(plugin.binaries).toContain("podman");
  });

  it("checks podman at startup", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.init();
    expect(runs[0]).toEqual(["podman", "info"]);
  });

  it("fails startup when podman is unavailable", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "cannot connect to Podman", exit_code: 125 }),
    });
    expect(() => plugin.init()).toThrow(/podman is unavailable/);
  });

  it("maps a plain exec to argv", () => {
    installMockHost();
    const handle = { native_id: "abc123" };
    const argv = plugin.execArgs(handle, ["ls", "/"], "/w", [], { stdin: false, root: false });
    expect(argv).toEqual(["podman", "exec", "--workdir", "/w", "abc123", "ls", "/"]);
  });

  it("adds -i and --user 0 for a privileged stdin file op", () => {
    installMockHost();
    const handle = { native_id: "abc123" };
    const argv = plugin.execArgs(handle, ["cat"], "", [], { stdin: true, root: true });
    expect(argv).toEqual(["podman", "exec", "-i", "--user", "0", "--workdir", "", "abc123", "cat"]);
  });

  it("propagates env and root flag", () => {
    installMockHost();
    const handle = { native_id: "abc123" };
    const argv = plugin.execArgs(handle, ["true"], "/w", ["A=B"], { stdin: false, root: true });
    expect(argv).toEqual(["podman", "exec", "--user", "0", "--workdir", "/w", "--env", "A=B", "abc123", "true"]);
  });

  it("recovers an existing container handle", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "", exit_code: 0 }),
    });
    const handle = plugin.recover("abc123", "/w");
    expect(handle.native_id).toBe("abc123");
    expect(handle.work_dir).toBe("/w");
  });

  it("throws when recovering a missing container", () => {
    installMockHost({
      run: () => ({ stdout: "", stderr: "no such container", exit_code: 125 }),
    });
    expect(() => plugin.recover("gone", "/w")).toThrow(/not found/);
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
    expect(runs).toHaveLength(0);
  });

  it("rejects a container id that starts with '-' before destroying", () => {
    const runs: string[][] = [];
    installMockHost({
      run: (argv: string[]) => {
        runs.push(argv);
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.destroyByID("--all")).toThrow(/invalid container id/);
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

    // `podman ps` and the filesystem must not disclose another tenant's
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
