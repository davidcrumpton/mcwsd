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
  validate: () => void;
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  destroy: (h: { native_id: string }) => void;
  destroyByID: (id: string) => void;
  destroyWorkspaceByID?: (id: string) => void;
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

// The workspace id is public and enumerable; the instance id is the random,
// per-instance identity core assigns. Every host-visible name is derived from
// the latter, so the tests assert names built from it.
const workspaceID = "ws-abc";
const instanceID = "ac-abc123";
const hostname = "wsd-" + instanceID;
const vmid = vmID(instanceID);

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

/**
 * ApiState is the mock node's container inventory: vmid -> hostname.
 *
 * The plugin now verifies a delete against the node's container list before it
 * releases the address, so a mock that reported a fixed list forever would make
 * every destroy look like a failed delete. Tracking the inventory is what makes
 * "deleted" mean deleted here, exactly as it does on a real node.
 */
interface ApiState {
  containers: Record<string, string>;
}

function newApiState(containers: Record<string, string> = {}): ApiState {
  return { containers };
}

// One inventory per test, reset in beforeEach, so a DELETE in one test cannot
// leak into another and every plain apiResponse() call sees the same node.
let defaultState: ApiState = newApiState();

/** apiResponse answers the plugin's API calls the way a real PVE node would. */
function apiResponse(o: HTTPRequestOptions, state: ApiState = defaultState): HTTPResponse {
  const path = pathOf(o.url);
  const method = (o.method ?? "GET").toUpperCase();
  const ok = (body: string): HTTPResponse => ({ status: 200, headers: {}, body });

  if (path.indexOf("/tasks/") !== -1) return ok('{"data":{"status":"stopped","exitstatus":"OK"}}');

  // Per-VMID endpoints answer from the inventory. A VMID that is not in it is
  // answered the way Proxmox answers a missing container: a 500 whose message
  // says the configuration does not exist (PVE does not use 404 for this).
  const perVM = /\/lxc\/(\d+)\/(config|status\/current|status\/stop|status\/start|interfaces)$/.exec(path);
  if (perVM) {
    const id = perVM[1];
    const name = state.containers[id];
    if (name === undefined) {
      return { status: 500, headers: {}, body: '{"data":null,"errors":{"config":"Configuration file does not exist"}}' };
    }
    switch (perVM[2]) {
      case "config":
        return ok('{"data":{"hostname":"' + name + '"}}');
      case "status/current":
        return ok('{"data":{"status":"running"}}');
      case "interfaces":
        return ok('{"data":[{"name":"eth0","inet":"192.168.1.99"}]}');
      case "status/stop":
        return ok('{"data":null}');
      default:
        return ok('{"data":"UPID:pve1:1:1:1:start:' + id + ':root@pam:"}');
    }
  }

  if (path === "/api2/json/nodes/" + node + "/lxc") {
    if (method === "POST") {
      return ok('{"data":"UPID:pve1:00002F9D:000DC5EA:start:' + vmid + ':root@pam:"}');
    }
    const rows: string[] = [];
    for (const id of Object.keys(state.containers)) {
      rows.push('{"vmid":' + id + ',"name":"' + state.containers[id] + '","status":"running","type":"lxc"}');
    }
    return ok('{"data":[' + rows.join(",") + "]}");
  }

  const del = /\/lxc\/(\d+)$/.exec(path);
  if (method === "DELETE" && del) {
    delete state.containers[del[1]];
    return ok('{"data":null}');
  }

  if (path.indexOf("/nodes/" + node + "/status") !== -1) return ok('{"data":{}}');
  return ok("{}");
}

// sshResponse emulates the guest: it answers the `hostname` identity probe with
// the container name the plugin created, and produces no output for the plain
// `true` readiness probe.
function sshResponse(argv: string[]): { stdout: string; stderr: string; exit_code: number } {
  const payload = argv[argv.length - 1];
  return {
    stdout: /(^|[^a-z])hostname([^a-z]|$)/.test(payload) ? hostname + "\n" : "",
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
  defaultState = newApiState({ [vmid]: hostname });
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
      native_id: hostname,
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
      native_id: hostname,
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
    const handle = plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });

    expect(handle.native_id).toBe(hostname);
    expect(handle.ip).toBe("192.168.1.99");
    expect(handle.os).toBe("linux");

    const create = findCall(calls, "POST", "/api2/json/nodes/pve1/lxc");
    expect(create).toBeTruthy();
    // POST parameters travel as an x-www-form-urlencoded body, not a query.
    expect(queryOf(create!.url)).toBe("");
    expect(create!.headers["Content-Type"]).toBe("application/x-www-form-urlencoded");
    const form = formOf(create!);
    expect(form.vmid).toBe(vmid);
    expect(form.hostname).toBe(hostname);
    expect(form.net0).toBe("name=eth0,bridge=vmbr0,ip=dhcp");
    expect(form["ssh-public-keys"]).toContain("ssh-ed25519");
    expect(form.unprivileged).toBe("1");
    expect(form.features).toBe("nesting=1");

    expect(callsTo(calls, "/interfaces").length).toBeGreaterThan(0);
    expect(runs.some((r) => r.argv[0] === "ssh")).toBe(true);
  });

  it("names the container after instance_id, never the workspace id", () => {
    // The hostname and the derived VMID are visible to every other tenant
    // (`pct list`, the PVE API). Deriving them from the public workspace id
    // published it, and made workspace-id -> VMID a pure function.
    const { calls } = setup();
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });

    const form = formOf(findCall(calls, "POST", "/api2/json/nodes/pve1/lxc")!);
    expect(form.hostname).toBe("wsd-" + instanceID);
    expect(form.hostname).not.toContain(workspaceID);
    expect(form.vmid).toBe(vmID(instanceID));
    expect(form.vmid).not.toBe(vmID(workspaceID));
  });

  it("refuses to provision without an instance_id", () => {
    // Falling back to the workspace id would silently restore the disclosure.
    setup();
    expect(() => plugin.provision({ workspace_id: workspaceID, work_dir: "/w" })).toThrow(/instance_id/);
    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: "", work_dir: "/w" })).toThrow(/instance_id/);
  });

  it("does not export destroyWorkspaceByID", () => {
    // The resource name is derived from instance_id, which cannot be recovered
    // from a workspace id; core reaches it through the state file and
    // cleanupOrphans instead.
    expect(plugin.destroyWorkspaceByID).toBeUndefined();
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
    const handle = plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });
    expect(handle.native_id).toBe(hostname);
  });

  it("uses a static address from the option when set", () => {
    const { calls } = setup({
      overrides: { "proxmox-ip-address": "192.168.1.50/24", "proxmox-gateway": "192.168.1.1" },
    });
    const handle = plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });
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

    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });

    expect(ipam.allocate).toHaveBeenCalledWith(instanceID);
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
      plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w", ip4_address: "10.20.30.40/24" }),
    ).toThrow(/outside every declared network/);
    expect(calls).toHaveLength(0);
    expect(probes).toHaveLength(0);
  });

  it("refuses an agent-supplied address when no network is declared to check it against", () => {
    const { calls } = setup();

    expect(() =>
      plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w", ip4_address: "192.168.1.5/24" }),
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
            body: '{"data":{"hostname":"' + hostname + '","net0":"name=eth0,bridge=vmbr0,ip=192.168.1.202/24"}}',
          };
        }
        return apiResponse(o);
      },
    });

    const handle = plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w", ip4_address: "192.168.1.202/24" });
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
            body: '{"data":{"hostname":"' + hostname + '","net0":"name=eth0,bridge=vmbr0,ip=192.168.1.240/24"}}',
          };
        }
        return apiResponse(o);
      },
    });

    expect(() =>
      plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w", ip4_address: "192.168.1.202/24" }),
    ).toThrow(/net0 address/);
    // The mismatch is caught before ssh(1) is ever pointed at the address.
    expect(runs.some((r) => r.argv[0] === "ssh")).toBe(false);
  });

  it("destroys a container: stop, delete, and release the pooled IP", () => {
    const { calls } = setup();
    const released: string[] = [];
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) =>
      released.push(id);

    plugin.destroyByID(hostname);

    expect(callsTo(calls, "/status/stop").length).toBeGreaterThan(0);

    // DELETE parameters must be URL query params, not a form body: Proxmox
    // rejects a body on DELETE with "Unexpected content for method 'DELETE'".
    const del = findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/" + vmid)!;
    expect(del).toBeTruthy();
    expect(del.body).toBe("");
    expect(del.url).toContain("?force=1&purge=1&destroy-unreferenced-disks=1");
    expect(released).toContain(instanceID);
  });

  it("refuses to destroy when the container identity cannot be read", () => {
    // The guard used to read the config through a helper that returned null on
    // every error, so a rotated token, a 5xx or a proxy 502 turned it into a
    // no-op. It must fail closed instead: the container is still listed, so we
    // know it exists and we could not verify it.
    const { calls } = setup({
      http: (o) => {
        const path = pathOf(o.url);
        if (path.indexOf("/lxc/" + vmid + "/config") !== -1) {
          return { status: 500, headers: {}, body: '{"data":null,"errors":{"config":"internal error"}}' };
        }
        return apiResponse(o);
      },
    });

    expect(() => plugin.destroyByID(hostname)).toThrow(/cannot verify that container/);

    // Nothing destructive ran: no stop, no DELETE, no address released.
    expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0);
    expect(callsTo(calls, "/status/stop")).toHaveLength(0);
    expect((globalThis as unknown as { host: { ipam: { release: unknown } } }).host.ipam.release).not.toHaveBeenCalled();
  });

  it("refuses to destroy when neither the config nor the container list can be read", () => {
    setup({
      http: (o) => {
        const path = pathOf(o.url);
        if (path.indexOf("/config") !== -1) {
          return { status: 401, headers: {}, body: '{"data":null}' };
        }
        if (path === "/api2/json/nodes/pve1/lxc") {
          return { status: 401, headers: {}, body: '{"data":null}' };
        }
        return apiResponse(o);
      },
    });

    // "We could not ask" is never read as "it is not there".
    expect(() => plugin.destroyByID(hostname)).toThrow(/cannot verify that container/);
    expect(() => plugin.destroyByID(hostname)).toThrow(/container list could not be read/);
  });

  it("still destroys idempotently when the config read fails but the container is gone", () => {
    // Proxmox answers a missing container with a 500, not a 404, so absence has
    // to be confirmed out of band rather than by status code alone. The node's
    // list is authoritative and is what decides this.
    const state = newApiState({});
    setup({ http: (o) => apiResponse(o, state) });
    const released: string[] = [];
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) =>
      released.push(id);

    expect(() => plugin.destroyByID(hostname)).not.toThrow();
    expect(released).toContain(instanceID);
  });

  it("does not treat an error body carrying `data` as a successful call", () => {
    // A 500 whose body is a valid `{"data":...}` envelope — a proxy's error
    // page, or a half-applied PVE response — must not be returned as success.
    setup({
      http: (o) => {
        const path = pathOf(o.url);
        if ((o.method ?? "GET").toUpperCase() === "POST" && path === "/api2/json/nodes/pve1/lxc") {
          return { status: 500, headers: {}, body: '{"data":"UPID:pve1:1:1:1:create:100:root@pam:"}' };
        }
        return apiResponse(o);
      },
    });

    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" })).toThrow(
      /returned HTTP 500/,
    );
  });

  it("does not release the address when the delete fails", () => {
    // Releasing here would hand the same address to the next workspace while
    // this container still holds it: two containers on one IP.
    const { calls } = setup({
      http: (o) => {
        if ((o.method ?? "GET").toUpperCase() === "DELETE") {
          return { status: 500, headers: {}, body: '{"data":null,"errors":{"delete":"storage busy"}}' };
        }
        return apiResponse(o);
      },
    });
    const release = vi.fn();
    (globalThis as unknown as { host: { ipam: { release: unknown } } }).host.ipam.release = release;

    expect(() => plugin.destroyByID(hostname)).toThrow(/failed to remove container/);
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/" + vmid)).toBeTruthy();
    expect(release).not.toHaveBeenCalled();
  });

  it("does not release the address while the container is still listed", () => {
    // The DELETE is accepted but the container is still there: a stuck or
    // queued PVE task. The address is not returned to the pool.
    setup({
      http: (o) => {
        if ((o.method ?? "GET").toUpperCase() === "DELETE") {
          return { status: 200, headers: {}, body: '{"data":null}' };
        }
        return apiResponse(o);
      },
      overrides: { "proxmox-boot-timeout": 0 },
    });
    const release = vi.fn();
    (globalThis as unknown as { host: { ipam: { release: unknown } } }).host.ipam.release = release;

    expect(() => plugin.destroyByID(hostname)).toThrow(/still present after the delete/);
    expect(release).not.toHaveBeenCalled();
  });

  it("recovers a container, reserving its reported IP", () => {
    setup({ overrides: { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 8 } });
    const reserved: Array<[string, string]> = [];
    (globalThis as unknown as { host: { ipam: { reserve: (id: string, addr: string) => void } } }).host.ipam.reserve = (
      id,
      addr,
    ) => reserved.push([id, addr]);

    const handle = plugin.recover(hostname, "/workspace/repo");
    expect(handle.native_id).toBe(hostname);
    expect(handle.ip).toBe("192.168.1.99");
    expect(reserved).toContainEqual([instanceID, "192.168.1.99"]);
  });

  it("cleanupOrphans deletes untracked wsd- containers only", () => {
    // The mock node holds three containers and no others, so the orphan sweep
    // sees exactly the inventory a real node would report.
    const state = newApiState({ "600": "wsd-live", "601": "wsd-orphan", "602": "unrelated" });
    const { calls } = setup({ http: (o) => apiResponse(o, state) });

    const removed = plugin.cleanupOrphans(["wsd-live"]);
    expect(removed).toBe(1);
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/601")).toBeTruthy();
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/600")).toBeUndefined();
    // The unrelated container is not ours and is left alone.
    expect(findCall(calls, "DELETE", "/api2/json/nodes/pve1/lxc/602")).toBeUndefined();
  });

  it("refuses to report orphans when the container list cannot be read", () => {
    // An auth failure must not be reported to core as "nothing left to clean":
    // that would strand every orphan on the node.
    setup({
      http: (o) => {
        if (pathOf(o.url) === "/api2/json/nodes/pve1/lxc") {
          return { status: 401, headers: {}, body: '{"data":null}' };
        }
        return apiResponse(o);
      },
    });
    expect(() => plugin.cleanupOrphans([])).toThrow(/cannot list containers/);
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

    expect(() => plugin.destroyByID(hostname)).toThrow(/refusing to act on container/);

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

    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });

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

    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" })).toThrow();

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

    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" })).toThrow();
    expect(ipam.allocate).toHaveBeenCalledWith(instanceID);
    expect(ipam.release).toHaveBeenCalledWith(instanceID);
  });

  // --- Low findings ---

  // L7: the bridge is interpolated into the net0 property string, which is a
  // comma-separated list, so a value carrying ",ip=" appends settings of its own.
  it("rejects a bridge name that could rewrite the net0 property string (L7)", () => {
    // validateConfig() runs before any API call, so this needs no stub.
    for (const bad of ["vmbr0,ip=10.0.0.9/24", "vmbr0,gw=10.0.0.1", "vm br0", "-vmbr0"]) {
      setup({ overrides: { "proxmox-bridge": bad } });
      expect(() => plugin.validate()).toThrow(/invalid proxmox bridge name/);
    }
  });

  // L8: path segments are built through apiPath(), which percent-encodes the
  // node name; a node name needing encoding is also rejected outright.
  it("rejects a node name that is not a single path segment (L8)", () => {
    for (const bad of ["pve1/../../access", "pve1?x=1", "pve 1"]) {
      setup({ overrides: { "proxmox-node": bad } });
      expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" })).toThrow(
        /invalid proxmox node name/,
      );
    }
  });

  it("does not send a DELETE for a VMID that is not numeric (L8)", () => {
    // The VMID comes straight out of the container list; anything but a number
    // is a malformed answer, not an address to delete.
    const calls: HTTPCall[] = [];
    const state = '{"data":[{"vmid":"601?x=1","name":"wsd-orphan","status":"running","type":"lxc"}]}';
    setup({
      http: (o) => {
        calls.push({ url: o.url, path: pathOf(o.url), method: (o.method ?? "GET").toUpperCase(), headers: o.headers ?? {}, body: "", insecure_tls: false });
        if (pathOf(o.url) === "/api2/json/nodes/pve1/lxc" && (o.method ?? "GET").toUpperCase() === "GET") {
          return { status: 200, headers: {}, body: state };
        }
        return apiResponse(o);
      },
    });
    expect(plugin.cleanupOrphans([])).toBe(0);
    expect(calls.some((c) => c.method === "DELETE")).toBe(false);
  });

  it("does not put an unvalidated task id into a path (L8)", () => {
    // A UPID is "UPID:node:pid:..." — the colons are structural, so the value is
    // validated rather than encoded. A malformed one must not be fetched.
    const calls: HTTPCall[] = [];
    setup({
      http: (o) => {
        calls.push({ url: o.url, path: pathOf(o.url), method: (o.method ?? "GET").toUpperCase(), headers: o.headers ?? {}, body: "", insecure_tls: false });
        if (pathOf(o.url) === "/api2/json/nodes/pve1/lxc" && (o.method ?? "GET").toUpperCase() === "POST") {
          return { status: 200, headers: {}, body: '{"data":"UPID:pve1:1:1:1:start:100:root@pam:/../../access"}' };
        }
        return apiResponse(o);
      },
    });
    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" })).toThrow(
      /invalid proxmox task id/,
    );
    expect(calls.some((c) => c.path.indexOf("access") !== -1)).toBe(false);
  });

  // L4: durations arrive as float64 seconds, but a string-typed value must be
  // read rather than replaced by the built-in fallback.
  it("reads poll-interval delivered as a string (L4)", () => {
    let taskPolls = 0;
    setup({
      overrides: { "proxmox-poll-interval": "7" },
      http: (o) => {
        if (pathOf(o.url).indexOf("/tasks/") !== -1 && pathOf(o.url).endsWith("/status")) {
          taskPolls++;
          // Running once, so the task wait polls, sleeps, then completes.
          const body = taskPolls === 1 ? '{"data":{"status":"running"}}' : '{"data":{"status":"stopped","exitstatus":"OK"}}';
          return { status: 200, headers: {}, body };
        }
        return apiResponse(o);
      },
    });
    try {
      plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    } catch {
      // The rest of the provision is not what this test is about.
    }
    const sleeps = (
      globalThis as unknown as { host: { sleep: { mock: { calls: number[][] } } } }
    ).host.sleep.mock.calls.map((c) => c[0]);
    // 7000ms is the parsed "7"; the built-in fallback would have been 2000.
    expect(sleeps).toContain(7000);
  });
});
