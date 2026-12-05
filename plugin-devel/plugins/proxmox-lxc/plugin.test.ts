/**
 * proxmox-lxc/plugin.test.ts
 *
 * The plugin talks to the Proxmox API through host.http rather than curl, so
 * these tests stub `host.http` (by URL and method) instead of a curl argv. The
 * mock host enforces the plugin's declared `http_domains`, so a call to an
 * undeclared host fails here rather than in production.
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost, type MockHostOptions } from "../mock-host";
import type { HTTPRequestOptions, HTTPResponse } from "../../types/mcwsd-runtime";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  os: string;
  isolation: string;
  binaries: string[];
  http_domains?: string[];
  http_insecure_tls?: boolean;
  net_allow?: string[];
  options: { flag: string; type: string; default?: string }[];
  init: () => void;
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  destroy: (h: { native_id: string }) => void;
  destroyByID: (id: string) => void;
  destroyWorkspaceByID: (id: string) => void;
  recover: (id: string, workDir: string) => Record<string, unknown>;
  cleanupOrphans: (keep: string[]) => number;
  execArgs: (h: Record<string, unknown>, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
  bootstrapCmd: () => string[] | null;
};

const node = "pve1";

const defaultOptions: Record<string, unknown> = {
  "proxmox-api-url": "https://pve.example:8006",
  "proxmox-node": node,
  "proxmox-token-env": "PVE_API_TOKEN",
  "proxmox-insecure-tls": true,
  "proxmox-storage": "local",
  "proxmox-ostemplate": "local:vztmpl/debian-12-standard_12.7-1_amd64.tar.zst",
  "proxmox-ostype": "debian",
  "proxmox-rootfs-size": 8,
  "proxmox-bridge": "vmbr0",
  "proxmox-ip-address": "",
  "proxmox-gateway": "",
  "proxmox-dns-servers": "",
  "ip-base-network": "",
  "ip-pool-size": 0,
  "proxmox-memory": 512,
  "proxmox-swap": 512,
  "proxmox-cores": 1,
  "proxmox-ssh-key": "/var/wsd/agent_ed25519",
  "proxmox-ssh-public-key": "/var/wsd/agent_ed25519.pub",
  "proxmox-ssh-port": 22,
  "proxmox-login-user": "root",
  "proxmox-guest-escalation-command": "sudo",
  "proxmox-boot-timeout": 300,
  "proxmox-poll-interval": 2,
  "proxmox-ssh-probe-timeout": 20,
};

// vmID mirrors the plugin's deterministic workspaceVMID so tests can assert
// the exact VMID without duplicating the plugin's hash through a string.
function vmID(workspaceID: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < workspaceID.length; i++) {
    h ^= workspaceID.charCodeAt(i);
    h = (h * 0x01000193) >>> 0;
  }
  return String(100 + (h % 999999900));
}

const vmid = vmID("ws-abc");

/** One recorded host.http call, normalised for assertions. */
interface HTTPCall {
  url: string;
  path: string;
  method: string;
  headers: Record<string, string>;
  body: string;
  insecure_tls: boolean;
}

interface RunCall {
  argv: string[];
  stdin?: string;
}

function pathOf(rawURL: string): string {
  try {
    return new URL(rawURL).pathname;
  } catch {
    return rawURL.split("?")[0];
  }
}

function queryOf(rawURL: string): string {
  try {
    return new URL(rawURL).search.replace(/^\?/, "");
  } catch {
    const q = rawURL.indexOf("?");
    return q === -1 ? "" : rawURL.slice(q + 1);
  }
}

function decodeComponent(s: string): string {
  return decodeURIComponent(s.replace(/\+/g, " "));
}

/**
 * formOf merges the query string (GET/DELETE parameters) and the urlencoded
 * body (POST/PUT parameters), which is how Proxmox receives them.
 */
function formOf(call: HTTPCall): Record<string, string> {
  const out: Record<string, string> = {};
  const add = (encoded: string): void => {
    for (const pair of encoded.split("&")) {
      if (pair === "") continue;
      const eq = pair.indexOf("=");
      if (eq === -1) continue;
      out[decodeComponent(pair.slice(0, eq))] = decodeComponent(pair.slice(eq + 1));
    }
  };
  add(queryOf(call.url));
  add(call.body);
  return out;
}

/** apiResponse answers the plugin's API calls the way a real PVE node would. */
function apiResponse(o: HTTPRequestOptions): HTTPResponse {
  const path = pathOf(o.url);
  const method = (o.method ?? "GET").toUpperCase();
  const ok = (body: string): HTTPResponse => ({ status: 200, headers: {}, body });

  if (path.indexOf("/tasks/") !== -1) return ok('{"data":{"status":"stopped","exitstatus":"OK"}}');
  if (path.indexOf("/lxc/" + vmid + "/status/current") !== -1) return ok('{"data":{"status":"running"}}');
  if (path.indexOf("/lxc/" + vmid + "/interfaces") !== -1) return ok('{"data":[{"name":"eth0","inet":"192.168.1.99"}]}');
  if (path.indexOf("/lxc/" + vmid + "/config") !== -1) return ok('{"data":{"hostname":"wsd-ws-abc"}}');
  if (path.indexOf("/lxc/" + vmid + "/status/stop") !== -1) return ok('{"data":null}');
  if (path.indexOf("/lxc/" + vmid + "/status/start") !== -1) {
    return ok('{"data":"UPID:pve1:1:1:1:start:' + vmid + ':root@pam:"}');
  }
  if (path === "/api2/json/nodes/" + node + "/lxc") {
    if (method === "POST") {
      return ok('{"data":"UPID:pve1:00002F9D:000DC5EA:start:' + vmid + ':root@pam:"}');
    }
    return ok('{"data":[{"vmid":' + vmid + ',"name":"wsd-ws-abc","status":"running","type":"lxc"}]}');
  }
  if (method === "DELETE" && path.indexOf("/lxc/" + vmid) !== -1) return ok('{"data":null}');
  if (path.indexOf("/nodes/" + node + "/status") !== -1) return ok('{"data":{}}');
  return ok("{}");
}

// sshResponse emulates the guest: it answers the `hostname` identity probe with
// the container name the plugin created, and produces no output for the plain
// `true` readiness probe.
function sshResponse(argv: string[]): { stdout: string; stderr: string; exit_code: number } {
  const payload = argv[argv.length - 1];
  return {
    stdout: /(^|[^a-z])hostname([^a-z]|$)/.test(payload) ? "wsd-ws-abc\n" : "",
    stderr: "",
    exit_code: 0,
  };
}

interface Setup {
  calls: HTTPCall[];
  runs: RunCall[];
  probes: Array<{ host: string; port: number }>;
}

/**
 * setup installs a mock host wired to the plugin's real manifest declarations.
 * `http` overrides a single API response, and `overrides` patches the options.
 */
function setup(
  opts: {
    overrides?: Record<string, unknown>;
    http?: (o: HTTPRequestOptions) => HTTPResponse;
  } = {},
): Setup {
  const calls: HTTPCall[] = [];
  const runs: RunCall[] = [];
  const probes: Array<{ host: string; port: number }> = [];

  const mockOptions: MockHostOptions = {
    options: { ...defaultOptions, ...(opts.overrides ?? {}) },
    binaries: plugin.binaries,
    httpDomains: plugin.http_domains,
    netAllow: plugin.net_allow,
    tcpProbe: (host: string, port: number) => {
      probes.push({ host, port });
      return { open: true, address: host + ":" + String(port), elapsedMs: 1, reason: "" };
    },
    http: (o) => {
      calls.push({
        url: o.url,
        path: pathOf(o.url),
        method: (o.method ?? "GET").toUpperCase(),
        headers: o.headers ?? {},
        body: typeof o.body === "string" ? o.body : "",
        insecure_tls: o.insecure_tls === true,
      });
      return opts.http ? opts.http(o) : apiResponse(o);
    },
    run: (argv: string[], runOpts?: { stdin?: string; input?: string }) => {
      runs.push({ argv, stdin: runOpts?.stdin ?? runOpts?.input });
      if (argv[0] === "cat") {
        return { stdout: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA test key\n", stderr: "", exit_code: 0 };
      }
      if (argv[0] === "ssh") return sshResponse(argv);
      return { stdout: "", stderr: "", exit_code: 0 };
    },
  };
  installMockHost(mockOptions);
  return { calls, runs, probes };
}

function findCall(calls: HTTPCall[], method: string, path: string): HTTPCall | undefined {
  return calls.find((c) => c.method === method && c.path === path);
}

function callsTo(calls: HTTPCall[], fragment: string): HTTPCall[] {
  return calls.filter((c) => c.path.indexOf(fragment) !== -1);
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("proxmox-lxc plugin", () => {
  it("declares metadata and its binaries, with no curl", () => {
    expect(plugin.name).toBe("proxmox-lxc");
    expect(plugin.os).toBe("linux");
    expect(plugin.isolation).toBe("container");
    for (const b of ["ssh", "cat", "test"]) {
      expect(plugin.binaries).toContain(b);
    }
    // nc(1) is gone: the SSH readiness check is host.net.tcpProbe, which needs
    // no binary and no implementation-specific -z/-w flags.
    expect(plugin.binaries).not.toContain("nc");
    // The API is reached in-process; curl must not be in the allow-list any
    // more, so the daemon cannot be made to spawn it.
    expect(plugin.binaries).not.toContain("curl");
  });

  it("declares an http allow-list derived from the operator's API URL", () => {
    // "$proxmox-api-url" resolves to that option's host and port, so the
    // allow-list follows the operator's configuration instead of a hardcoded
    // hostname.
    expect(plugin.http_domains).toEqual(["$proxmox-api-url"]);
    expect(plugin.http_insecure_tls).toBe(true);
  });

  it("declares the proxmox-* and reserved ip-* options", () => {
    const flags = plugin.options.map((o) => o.flag);
    for (const want of [
      "proxmox-api-url",
      "proxmox-node",
      "proxmox-token-env",
      "proxmox-ostemplate",
      "proxmox-ip-address",
      "ip-base-network",
      "ip-pool-size",
      "proxmox-ssh-key",
      "proxmox-boot-timeout",
    ]) {
      expect(flags).toContain(want);
    }
  });

  it("checks the Proxmox API at startup", () => {
    const { calls } = setup();
    expect(() => plugin.init()).not.toThrow();
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe("GET");
    expect(calls[0].url).toBe("https://pve.example:8006/api2/json/nodes/pve1/status");
    expect(calls[0].headers.Authorization).toMatch(/^PVEAPIToken=/);
  });

  it("fails startup when the Proxmox API is unreachable", () => {
    setup({ http: () => { throw new Error("connect: connection refused"); } });
    expect(() => plugin.init()).toThrow(/failed/);
  });

  it("maps an exec to an ssh argv with a PATH and cd payload", () => {
    setup();
    const handle = {
      native_id: "wsd-ws-abc",
      ip: "192.168.1.50",
      port: 22,
      username: "root",
      key_path: "/var/wsd/agent_ed25519",
      escalation: "",
    };
    const argv = plugin.execArgs(handle, ["echo", "hi"], "/workspace/repo", [], { stdin: false, root: false });
    expect(argv[0]).toBe("ssh");
    expect(argv).toContain("-i");
    expect(argv).toContain("/var/wsd/agent_ed25519");
    expect(argv).toContain("root@192.168.1.50");
    const payload = argv[argv.length - 1];
    expect(payload).toContain("cd /workspace/repo && PATH=");
    expect(payload).toContain("echo hi");
  });

  it("wraps the payload in sudo sh -c for a non-root login user", () => {
    setup();
    const handle = {
      native_id: "wsd-ws-abc",
      ip: "192.168.1.50",
      port: 22,
      username: "wsd",
      key_path: "/var/wsd/agent_ed25519",
      escalation: "sudo",
    };
    const argv = plugin.execArgs(handle, ["echo", "hi"], "/w", [], { stdin: false, root: false });
    expect(argv[argv.length - 1]).toContain("sudo sh -c");
  });

  it("returns the apt bootstrap script", () => {
    setup();
    const cmd = plugin.bootstrapCmd()!;
    expect(cmd[0]).toBe("sh");
    expect(cmd[2]).toContain("apt-get install -y");
    expect(cmd[2]).toContain("safe.directory");
  });

  it("provisions a DHCP container: create, wait, read the IP, then SSH", () => {
    const { calls, runs } = setup();
    const handle = plugin.provision({ workspace_id: "ws-abc", work_dir: "/workspace/repo" });

    expect(handle.native_id).toBe("wsd-ws-abc");
    expect(handle.ip).toBe("192.168.1.99");
    expect(handle.os).toBe("linux");

    const create = findCall(calls, "POST", "/api2/json/nodes/pve1/lxc");
    expect(create).toBeTruthy();
    // POST parameters travel as an x-www-form-urlencoded body, not a query.
    expect(queryOf(create!.url)).toBe("");
    expect(create!.headers["Content-Type"]).toBe("application/x-www-form-urlencoded");
    const form = formOf(create!);
    expect(form.vmid).toBe(vmid);
    expect(form.hostname).toBe("wsd-ws-abc");
    expect(form.net0).toBe("name=eth0,bridge=vmbr0,ip=dhcp");
    expect(form["ssh-public-keys"]).toContain("ssh-ed25519");
    expect(form.unprivileged).toBe("1");
    expect(form.features).toBe("nesting=1");

    expect(callsTo(calls, "/interfaces").length).toBeGreaterThan(0);
    expect(runs.some((r) => r.argv[0] === "ssh")).toBe(true);
  });

  it("treats a task that exits with WARNINGS as success", () => {
    setup({
      http: (o) => {
        if (pathOf(o.url).indexOf("/tasks/") !== -1) {
          return { status: 200, headers: {}, body: '{"data":{"status":"stopped","exitstatus":"WARNINGS"}}' };
        }
        return apiResponse(o);
      },
    });
    const handle = plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" });
    expect(handle.native_id).toBe("wsd-ws-abc");
  });

  it("uses a static address from the option when set", () => {
    const { calls } = setup({
      overrides: { "proxmox-ip-address": "192.168.1.50/24", "proxmox-gateway": "192.168.1.1" },
    });
    const handle = plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" });
    expect(handle.ip).toBe("192.168.1.50");

    const create = findCall(calls, "POST", "/api2/json/nodes/pve1/lxc")!;
    expect(formOf(create).net0).toBe("name=eth0,bridge=vmbr0,ip=192.168.1.50/24,gw=192.168.1.1");
    // Static address is known up front, so the interfaces endpoint is not polled.
    expect(callsTo(calls, "/interfaces")).toHaveLength(0);
  });

  it("auto-assigns an IP from the shared pool and uses the pool gateway", () => {
    const { calls, probes } = setup({
      overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
    });
    const ipam = {
      allocate: vi.fn(() => "192.168.1.200/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" });

    expect(ipam.allocate).toHaveBeenCalledWith("ws-abc");
    expect(ipam.gateway).toHaveBeenCalled();
    const create = findCall(calls, "POST", "/api2/json/nodes/pve1/lxc")!;
    expect(formOf(create).net0).toBe("name=eth0,bridge=vmbr0,ip=192.168.1.200/24,gw=192.168.1.1");
    // Readiness is a host.net probe of the address just assigned, not nc(1).
    expect(probes).toContainEqual({ host: "192.168.1.200", port: 22 });
  });

  it("refuses an agent-supplied address outside the operator's network", () => {
    // The address becomes the destination of the daemon's ssh call, so an
    // address the operator never declared is refused before anything is created
    // or probed.
    const { calls, probes } = setup({
      overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
    });

    expect(() =>
      plugin.provision({ workspace_id: "ws-abc", work_dir: "/w", ip4_address: "10.20.30.40/24" }),
    ).toThrow(/outside every declared network/);
    expect(calls).toHaveLength(0);
    expect(probes).toHaveLength(0);
  });

  it("refuses an agent-supplied address when no network is declared to check it against", () => {
    const { calls } = setup();

    expect(() =>
      plugin.provision({ workspace_id: "ws-abc", work_dir: "/w", ip4_address: "192.168.1.5/24" }),
    ).toThrow(/no --ip-base-network or --proxmox-ip-address/);
    expect(calls).toHaveLength(0);
  });

  it("accepts an agent-supplied address inside the declared pool", () => {
    const { calls } = setup({
      overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
      http: (o) => {
        if (pathOf(o.url).indexOf("/lxc/" + vmid + "/config") !== -1) {
          return {
            status: 200,
            headers: {},
            body: '{"data":{"hostname":"wsd-ws-abc","net0":"name=eth0,bridge=vmbr0,ip=192.168.1.202/24"}}',
          };
        }
        return apiResponse(o);
      },
    });

    const handle = plugin.provision({ workspace_id: "ws-abc", work_dir: "/w", ip4_address: "192.168.1.202/24" });
    expect(handle.ip).toBe("192.168.1.202");
    const create = findCall(calls, "POST", "/api2/json/nodes/pve1/lxc")!;
    expect(formOf(create).net0).toBe("name=eth0,bridge=vmbr0,ip=192.168.1.202/24");
  });

  it("refuses to use a container whose configured address is not the one it would SSH to", () => {
    // A VMID collision or a stale mapping: Proxmox says this VMID owns a
    // different address than the one the daemon was about to authenticate to.
    const { runs } = setup({
      overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
      http: (o) => {
        if (pathOf(o.url).indexOf("/lxc/" + vmid + "/config") !== -1) {
          return {
            status: 200,
            headers: {},
            body: '{"data":{"hostname":"wsd-ws-abc","net0":"name=eth0,bridge=vmbr0,ip=192.168.1.240/24"}}',
          };
        }
        return apiResponse(o);
      },
    });

    expect(() =>
      plugin.provision({ workspace_id: "ws-abc", work_dir: "/w", ip4_address: "192.168.1.202/24" }),
    ).toThrow(/net0 address/);
    // The mismatch is caught before ssh(1) is ever pointed at the address.
    expect(runs.some((r) => r.argv[0] === "ssh")).toBe(false);
  });

  it("destroys a container: stop, delete, and release the pooled IP", () => {
    const { calls } = setup();
    const released: string[] = [];
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) =>
      released.push(id);

    plugin.destroyByID("wsd-ws-abc");

    expect(callsTo(calls, "/status/stop").length).toBeGreaterThan(0);

    // DELETE parameters must be URL query params, not a form body: Proxmox
    // rejects a body on DELETE with "Unexpected content for method 'DELETE'".
    const del = findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/" + vmid)!;
    expect(del).toBeTruthy();
    expect(del.body).toBe("");
    expect(del.url).toContain("?force=1&purge=1&destroy-unreferenced-disks=1");
    expect(released).toContain("ws-abc");
  });

  it("recovers a container, reserving its reported IP", () => {
    setup({ overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 8 } });
    const reserved: Array<[string, string]> = [];
    (globalThis as unknown as { host: { ipam: { reserve: (id: string, addr: string) => void } } }).host.ipam.reserve = (
      id,
      addr,
    ) => reserved.push([id, addr]);

    const handle = plugin.recover("wsd-ws-abc", "/workspace/repo");
    expect(handle.native_id).toBe("wsd-ws-abc");
    expect(handle.ip).toBe("192.168.1.99");
    expect(reserved).toContainEqual(["ws-abc", "192.168.1.99"]);
  });

  it("cleanupOrphans deletes untracked wsd- containers only", () => {
    const { calls } = setup({
      http: (o) => {
        const path = pathOf(o.url);
        if (path === "/api2/json/nodes/pve1/lxc") {
          return {
            status: 200,
            headers: {},
            body:
              '{"data":[{"vmid":600,"name":"wsd-live","status":"running"},' +
              '{"vmid":601,"name":"wsd-orphan","status":"running"},' +
              '{"vmid":602,"name":"unrelated","status":"running"}]}',
          };
        }
        return apiResponse(o);
      },
    });

    const removed = plugin.cleanupOrphans(["wsd-live"]);
    expect(removed).toBe(1);
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/601")).toBeTruthy();
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/600")).toBeUndefined();
  });

  it("rejects an invalid ip-address", () => {
    setup({ overrides: { "proxmox-ip-address": "not-a-cidr" } });
    expect(() => plugin.provision({ workspace_id: "bad", work_dir: "/w" })).toThrow(/CIDR|invalid/);
  });

  it("verifies TLS by default and only disables it when explicitly enabled", () => {
    // The declared default is what an operator gets without passing the flag.
    const opt = plugin.options.find((o) => o.flag === "proxmox-insecure-tls")!;
    expect(opt.default).toBe("false");

    const insecureFor = (value: unknown): boolean => {
      const { calls } = setup({ overrides: { "proxmox-insecure-tls": value } });
      plugin.init();
      return calls[0].insecure_tls;
    };

    // Unset, and explicitly false: certificate validation stays on.
    expect(insecureFor(undefined)).toBe(false);
    expect(insecureFor(false)).toBe(false);
    // Opt-in only.
    expect(insecureFor(true)).toBe(true);
  });

  it("refuses to destroy a container whose configured hostname does not match", () => {
    const { calls } = setup({
      http: (o) => {
        if (pathOf(o.url).indexOf("/config") !== -1) {
          // The VMID resolves to a container belonging to another workspace.
          return { status: 200, headers: {}, body: '{"data":{"hostname":"wsd-someone-else"}}' };
        }
        return apiResponse(o);
      },
    });

    expect(() => plugin.destroyByID("wsd-ws-abc")).toThrow(/refusing to act on container/);

    // Nothing destructive ran: no stop, no DELETE.
    const destructive = calls.filter(
      (c) => c.method === "DELETE" || c.path.indexOf("/status/stop") !== -1,
    );
    expect(destructive).toHaveLength(0);
  });

  it("rejects a container name that is not a wsd- hostname before destroying", () => {
    const { calls, runs } = setup();
    expect(() => plugin.destroyByID("--force")).toThrow(/must start with/);
    expect(runs).toHaveLength(0);
    expect(calls).toHaveLength(0);
  });

  it("sends the API token as a request header and never on a command line", () => {
    const token = "root@pam!wsd=super-secret-token";
    const { calls, runs } = setup({ overrides: { "proxmox-ip-address": "192.168.1.50/24" } });
    (globalThis as unknown as { host: { env: unknown } }).host.env = (name: string) =>
      name === "PVE_API_TOKEN" ? token : "";

    plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" });

    expect(calls.length).toBeGreaterThan(0);
    for (const c of calls) {
      expect(c.headers.Authorization).toBe("PVEAPIToken=" + token);
    }
    // No child process ever sees the token, and nothing spawns curl.
    for (const r of runs) {
      expect(r.argv.join(" ")).not.toContain(token);
      expect(r.argv[0]).not.toBe("curl");
    }
  });

  it("rolls back a failed provision without registering a token-bearing undo step", () => {
    const token = "root@pam!wsd=super-secret-token";
    const onFail = vi.fn();
    const { calls } = setup({
      overrides: { "proxmox-ip-address": "192.168.1.50/24" },
      http: (o) => {
        // Every task reports failure, so provision throws downstream of create.
        if (pathOf(o.url).indexOf("/tasks/") !== -1) {
          return { status: 200, headers: {}, body: '{"data":{"status":"stopped","exitstatus":"ERROR"}}' };
        }
        return apiResponse(o);
      },
    });
    (globalThis as unknown as { host: { env: unknown; onFail: unknown } }).host.env = (name: string) =>
      name === "PVE_API_TOKEN" ? token : "";
    (globalThis as unknown as { host: { onFail: unknown } }).host.onFail = onFail;

    expect(() => plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" })).toThrow();

    // No undo step, so core's unwind can never replay a token-bearing argv.
    expect(onFail).not.toHaveBeenCalled();
    // The rollback still ran, authenticated by header.
    const deletes = calls.filter((c) => c.method === "DELETE");
    expect(deletes.length).toBeGreaterThan(0);
    for (const d of deletes) {
      expect(d.headers.Authorization).toBe("PVEAPIToken=" + token);
    }
  });

  it("returns the pooled address when the create call itself fails", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.210/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    setup({
      overrides: {
        "proxmox-ip-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      http: (o) => {
        // The container-creation POST never reaches the API.
        if ((o.method ?? "GET").toUpperCase() === "POST" && pathOf(o.url) === "/api2/json/nodes/pve1/lxc") {
          throw new Error("connect: connection refused");
        }
        return apiResponse(o);
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() => plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" })).toThrow();
    expect(ipam.allocate).toHaveBeenCalledWith("ws-abc");
    expect(ipam.release).toHaveBeenCalledWith("ws-abc");
  });
});
