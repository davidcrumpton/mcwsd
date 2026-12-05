/**
 * freebsd-jail/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost, type MockHostOptions } from "../mock-host";
import type { Host } from "../../types/mcwsd-runtime";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  os: string;
  isolation: string;
  binaries: string[];
  http_domains?: string[];
  options: { flag: string; type: string; default?: string }[];
  init: () => void;
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  destroy: (h: { native_id: string }) => void;
  destroyByID: (id: string) => void;
  destroyWorkspaceByID: (id: string) => void;
  recover: (id: string, workDir: string) => Record<string, unknown>;
  cleanupOrphans: (keep: string[]) => number;
  execArgs: (h: Record<string, unknown>, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
  setNetwork: (h: Record<string, unknown>, enabled: boolean) => void;
  bootstrapCmd: () => string[] | null;
};

interface RunCall {
  argv: string[];
  stdin?: string;
}

const jailPath = "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin";

// The workspace id is public; the instance id is the random per-instance
// identity core assigns. Every host-visible jail name derives from the latter.
const workspaceID = "ws-abc";
const instanceID = "ac-abc123";
const jailName = "wsd-" + instanceID;
const jailRoot = "/usr/local/jails/containers/" + jailName;

const defaultOptions: Record<string, unknown> = {
  "freebsd-release": "15.1-RELEASE",
  "freebsd-arch": "amd64",
  "freebsd-interface": "vtnet0",
  "freebsd-ip4-address": "192.168.122.100",
  "freebsd-network-mode": "shared",
  "freebsd-vnet-gateway": "",
  "ip-base-network": "",
  "ip-pool-size": 0,
  "freebsd-dns-servers": "",
  "escalation-command": "mdo",
  "jail-stop-timeout": 30,
  "base-template-url": "",
  "base-template-sha256": "",
  "base-template-user": "",
  "base-template-password-env": "",
  "base-template-header": "",
  "base-template-header-env": "",
  "verify-signature": false,
  "template-public-key": "",
};

/**
 * jlsGone answers `jls -j <name>` the way a host does once a jail has been
 * stopped: exit 1 with "unknown jail". destroyJail verifies the stop this way
 * instead of trusting the wording of jail -r's stderr, so every run stub has to
 * model it or destroy waits out its timeout.
 */
function jlsGone(argv: string[]): { stdout: string; stderr: string; exit_code: number } | null {
  const eff = argv[0] === "mdo" || argv[0] === "sudo" || argv[0] === "doas" ? argv.slice(1) : argv;
  if (eff[0] === "jls" && eff[1] === "-j") {
    return { stdout: "", stderr: "jls: unknown jail: " + String(eff[2]), exit_code: 1 };
  }
  return null;
}

/** installJailHost installs the mock host with the jls(8) model layered on. */
function installJailHost(options: MockHostOptions): Host {
  // Enforce the plugin's declared `binaries` list on every call, so a lifecycle
  // step that runs a binary the manifest does not declare fails here instead of
  // in production (that is how the undeclared `ls` in zones stayed invisible).
  const h = installMockHost({ binaries: plugin.binaries, ...options });
  const inner = h.run;
  h.run = (argv, opts) => {
    const gone = jlsGone(argv);
    return gone ?? inner(argv, opts);
  };
  return h;
}

function captureHost(runs: RunCall[], overrides: Record<string, unknown> = {}) {
  return installJailHost({
    options: { ...defaultOptions, ...overrides },
    run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
      runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
      return { stdout: "", stderr: "", exit_code: 0 };
    },
  });
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("freebsd-jail plugin", () => {
  it("declares metadata and the jail/jexec/mdo binaries", () => {
    expect(plugin.name).toBe("freebsd-jail");
    expect(plugin.os).toBe("freebsd");
    expect(plugin.isolation).toBe("jail");
    for (const b of ["jail", "jexec", "jls", "tar", "chroot", "mdo", "tee", "cp"]) {
      expect(plugin.binaries).toContain(b);
    }
    // fetch(1) is gone: the base archive now downloads through host.fetch, so
    // the http_domains gate actually covers the root filesystem.
    expect(plugin.binaries).not.toContain("fetch");
  });

  // host.fetch is gated by http_domains. Both downloads (the operator's
  // template directory and the default base.txz) go through it now, so the
  // declaration has to name both — otherwise it is a promise the plugin does
  // not keep, or the default path fails closed.
  it("gates host.fetch to the template host and the default FreeBSD mirror", () => {
    expect(plugin.http_domains).toEqual(["$base-template-url", "download.freebsd.org"]);
  });

  it("declares the freebsd-* and reserved ip-* options", () => {
    const flags = plugin.options.map((o) => o.flag);
    for (const want of ["freebsd-release", "freebsd-interface", "freebsd-network-mode", "ip-base-network", "ip-pool-size", "escalation-command", "base-template-url", "verify-signature"]) {
      expect(flags).toContain(want);
    }
  });

  it("maps an exec to a jexec argv with PATH and escalation", () => {
    installJailHost({ options: { ...defaultOptions } });
    const handle = { native_id: "wsd-ws-abc", vnet_interface: "" };
    const argv = plugin.execArgs(handle, ["echo", "hi"], "/w", ["A=1"], { stdin: false, root: false });
    expect(argv).toEqual(["mdo", "jexec", "-d", "/w", "wsd-ws-abc", "env", "PATH=" + jailPath, "A=1", "echo", "hi"]);
  });

  it("omits escalation when no escalator is configured", () => {
    installJailHost({ options: { ...defaultOptions, "escalation-command": "" } });
    const handle = { native_id: "wsd-ws-abc" };
    const argv = plugin.execArgs(handle, ["true"], "", [], { stdin: false, root: false });
    expect(argv).toEqual(["jexec", "wsd-ws-abc", "env", "PATH=" + jailPath, "true"]);
  });

  it("returns the jail bootstrap script", () => {
    installJailHost({ options: { ...defaultOptions } });
    const cmd = plugin.bootstrapCmd()!;
    expect(cmd[0]).toBe("sh");
    expect(cmd[1]).toBe("-c");
    const script = cmd[2];
    expect(script.indexOf("certctl rehash")).toBeLessThan(script.indexOf("pkg bootstrap"));
    expect(script).toContain("pkg install -y git");
    expect(script).toContain("safe.directory");
  });

  it("toggles shared-stack networking via jail -m name=", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "" }, true);
    plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "" }, false);
    expect(runs[0].argv).toEqual(["mdo", "jail", "-m", "name=wsd-ws-abc", "ip4=inherit"]);
    expect(runs[1].argv).toEqual(["mdo", "jail", "-m", "name=wsd-ws-abc", "ip4=disable"]);
  });

  it("toggles VNET networking via jexec ifconfig", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions, "freebsd-network-mode": "vnet" },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "e0b_wswsabc" }, true);
    expect(runs[0].argv).toEqual(["mdo", "jexec", "wsd-ws-abc", "ifconfig", "e0b_wswsabc", "up"]);
  });

  // Shared-IP teardown is a policy change on the host's stack, so the only
  // evidence that it worked is the jail's address list. Verify it rather than
  // reporting a clean disconnect for a jail that is still reachable.
  it("verifies that ip4=disable removed the jail's address", () => {
    const runs: RunCall[] = [];
    installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "" }, false);
    expect(runs[1].argv).toEqual(["mdo", "jls", "-j", "wsd-ws-abc", "-n", "ip4.addr"]);
  });

  it("fails the teardown when the jail still has an IPv4 address", () => {
    installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "jls") {
          return { stdout: "ip4.addr=192.168.122.100\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "" }, false)).toThrow(
      /still has IPv4 address 192\.168\.122\.100/,
    );
  });

  it("does not invent a teardown failure from a jls that cannot report", () => {
    installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "jls") {
          return { stdout: "", stderr: "jls: unknown jail: wsd-ws-abc", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.setNetwork({ native_id: "wsd-ws-abc", vnet_interface: "" }, false)).not.toThrow();
  });

  it("warns at startup that shared-mode jails keep established connections", () => {
    const h = captureHost([]);
    plugin.init();
    const logged = (h.log as unknown as { mock: { calls: [number, string][] } }).mock.calls.map(([, msg]) => msg);
    expect(logged.some((msg) => msg.includes("cannot drop established connections"))).toBe(true);
  });

  it("stays quiet about established connections in VNET mode", () => {
    const h = captureHost([], { "freebsd-network-mode": "vnet", "freebsd-dns-servers": "192.168.122.1" });
    plugin.init();
    const logged = (h.log as unknown as { mock: { calls: [number, string][] } }).mock.calls.map(([, msg]) => msg);
    expect(logged.some((msg) => msg.includes("cannot drop established connections"))).toBe(false);
  });

  it("generates a shared-stack jail.conf with the expected mounts", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({
      workspace_id: workspaceID, instance_id: instanceID,
      work_dir: "/workspace/repo",
      cache_mount_path: "/host/cache",
      workspace_base_path: "/srv/wsd",
    });

    expect(handle.native_id).toBe(jailName);
    expect(handle.work_dir).toBe("/workspace/repo");
    expect(handle.os).toBe("freebsd");

    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!;
    expect(tee).toBeTruthy();
    const config = tee.stdin ?? "";
    expect(config).toContain('interface = "vtnet0";');
    expect(config).toContain('ip4.addr += "192.168.122.100";');
    expect(config).toContain("mount.devfs;");
    expect(config).toContain("/host/cache " + jailRoot + "/cache nullfs rw 0 0");
    expect(config).toContain("/srv/wsd/" + instanceID + " " + jailRoot + "/workspace/repo nullfs rw 0 0");
    expect(config).toContain("allow.sysvipc;");
    expect(config).not.toContain("allow.sysvshm");

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("mdo jail -c -f") !== -1)).toBe(true);
  });

  it("uses DHCP (ip4 = inherit) when no address is configured", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions, "freebsd-ip4-address": "" },
      run: (argv: string[], opts?: { stdin?: string }) => {
        runs.push({ argv, stdin: opts?.stdin });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: "dhcp", instance_id: "ac-dhcp", work_dir: "/w" });
    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!;
    expect(tee.stdin).toContain("ip4 = inherit;");
    expect(tee.stdin).not.toContain("ip4.addr");
  });

  it("auto-assigns an IP from the pool for VNET", () => {
    const runs: RunCall[] = [];
    const ipam = {
      allocate: vi.fn(() => "192.168.1.200/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installJailHost({
      options: {
        ...defaultOptions,
        "freebsd-network-mode": "vnet",
        "freebsd-ip4-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
        "freebsd-dns-servers": "192.168.1.1",
      },
      run: (argv: string[], opts?: { stdin?: string }) => {
        runs.push({ argv, stdin: opts?.stdin });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    // Override the mock host's ipam with our capturing double.
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/w" });

    expect(ipam.allocate).toHaveBeenCalledWith(instanceID);
    expect(ipam.gateway).toHaveBeenCalled();
    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!;
    expect(tee.stdin).toContain("/sbin/ifconfig e0b_acabc123 192.168.1.200/24 up");
    expect(tee.stdin).toContain("/sbin/route add default 192.168.1.1");
  });

  it("destroys a jail: stop, remove config, unmount, remove root, release IP", () => {
    const runs: RunCall[] = [];
    const released: string[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) => released.push(id);

    plugin.destroyByID(jailName);
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("mdo jail -r " + jailName) !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("rm -f /etc/jail.conf.d/" + jailName + ".conf") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("mdo rm -rf " + jailRoot) !== -1)).toBe(true);
    expect(released).toContain(instanceID);
  });

  // Regression: a jail provisioned by this release has no host-/tmp mount, and
  // a shared-mode jail with no workspace mount has no nullfs at all — only
  // devfs. umount(8) therefore answers "not a file system root directory" for
  // most of unmountJailRoot's fixed list, and destroy used to turn that into
  // "refusing to remove the jail root": the root, its devfs mount and its
  // address were left behind on every single destroy.
  it("destroys a jail whose candidate mount points are not mounted", () => {
    const runs: RunCall[] = [];
    const released: string[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" || argv[0] === "sudo" || argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "umount") {
          // Only the workspace nullfs is real; /tmp, /cache and /dev are not
          // mount points for this jail.
          if (eff[2] === jailRoot + "/workspace/repo") {
            return { stdout: "", stderr: "", exit_code: 0 };
          }
          return {
            stdout: "",
            stderr: "umount: " + eff[2] + ": not a file system root directory",
            exit_code: 1,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) => released.push(id);

    expect(() => plugin.destroyByID(jailName)).not.toThrow();
    // Every candidate was still attempted, including /dev after the earlier
    // "failures", so no mount outlives the root it belongs to.
    const umounts = runs.map((r) => r.argv.join(" ")).filter((c) => c.indexOf("umount -f") !== -1);
    expect(umounts).toContain("mdo umount -f " + jailRoot + "/tmp");
    expect(umounts).toContain("mdo umount -f " + jailRoot + "/dev");
    expect(runs.some((r) => r.argv.join(" ") === "mdo rm -rf " + jailRoot)).toBe(true);
    expect(released).toContain(instanceID);
  });

  // Regression: the base template ships FreeBSD's schg flags (ld-elf.so.1),
  // tar -xp restores them, and rm -rf cannot unlink an immutable file even as
  // root. destroy used to fail with EPERM there, after the jail was stopped,
  // leaving the root, the state entry and the address behind.
  it("clears immutable flags and retries when rm cannot unlink the jail root", () => {
    const runs: RunCall[] = [];
    const released: string[] = [];
    let flagsCleared = false;
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" || argv[0] === "sudo" || argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "chflags") {
          flagsCleared = true;
          return { stdout: "", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "rm" && eff[1] === "-rf" && eff[2] === jailRoot && !flagsCleared) {
          return {
            stdout: "",
            stderr: "rm: " + jailRoot + "/libexec/ld-elf.so.1: Operation not permitted",
            exit_code: 1,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) => released.push(id);

    expect(() => plugin.destroyByID(jailName)).not.toThrow();
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined).toContain("mdo chflags -R 0 " + jailRoot);
    // The retry comes after the flag clear, and it is what makes the root go.
    expect(joined.lastIndexOf("mdo rm -rf " + jailRoot)).toBeGreaterThan(joined.indexOf("mdo chflags -R 0 " + jailRoot));
    expect(released).toContain(instanceID);
  });

  it("does not run chflags when the jail root removes cleanly", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.destroyByID(jailName);
    expect(runs.some((r) => r.argv.includes("chflags"))).toBe(false);
  });

  it("refuses to remove a jail root whose mount will not unmount", () => {
    const runs: RunCall[] = [];
    const released: string[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" || argv[0] === "sudo" || argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "umount" && eff[2] === jailRoot + "/workspace/repo") {
          return { stdout: "", stderr: "umount: " + eff[2] + ": Device busy", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: { release: (id: string) => void } } }).host.ipam.release = (id) => released.push(id);

    expect(() => plugin.destroyByID(jailName)).toThrow(/refusing to remove the jail root/);
    // The root is a live mount of tenant data: it must not be rm -rf'd, and its
    // address must not be handed to the next workspace.
    expect(runs.some((r) => r.argv.join(" ") === "mdo rm -rf " + jailRoot)).toBe(false);
    expect(released).not.toContain(instanceID);
  });

  it("never runs bare 'mount' during destroy (L2)", () => {
    // unmountJailRoot used to call host.run(["mount"]) and discard the output.
    // Nothing read it, so it was a privileged no-op on every destroy; "mount"
    // was in the binaries allow-list only for that line.
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.destroyByID(jailName);
    expect(runs.some((r) => r.argv[0] === "mount")).toBe(false);
    expect(plugin.binaries).not.toContain("mount");
    // umount is still there — that is the call that does the work.
    expect(plugin.binaries).toContain("umount");
    expect(runs.some((r) => r.argv.includes("umount"))).toBe(true);
  });

  it("recovers a jail and reserves its recorded IP", () => {
    const reserved: Array<[string, string]> = [];
    installJailHost({
      options: { ...defaultOptions, "ip-base-network": "192.168.1.200/24", "ip-pool-size": 8 },
      run: (argv: string[]) => {
        if (argv[0] === "cat") {
          return { stdout: 'ip4.addr += "192.168.1.201/24";\n', stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: { reserve: (id: string, addr: string) => void } } }).host.ipam.reserve = (id, addr) => reserved.push([id, addr]);

    const handle = plugin.recover(jailName, "/workspace/repo");
    expect(handle.native_id).toBe(jailName);
    expect(reserved).toContainEqual([instanceID, "192.168.1.201"]);
  });

  it("rejects an invalid release", () => {
    installJailHost({ options: { ...defaultOptions, "freebsd-release": "../etc" } });
    expect(() => plugin.provision({ workspace_id: "bad", instance_id: "ac-bad", work_dir: "/w" })).toThrow(/release/);
  });

  it("provisions a shared-mode jail from the IP pool (CIDR address)", () => {
    const runs: RunCall[] = [];
    const ipam = {
      allocate: vi.fn(() => "192.168.1.200/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installJailHost({
      options: {
        ...defaultOptions,
        "freebsd-ip4-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() => plugin.provision({ workspace_id: "pooled", instance_id: "ac-pooled", work_dir: "/workspace/repo" })).not.toThrow();

    // The pool hands out "addr/prefix"; shared mode must emit it verbatim.
    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"));
    expect(tee?.stdin).toContain('ip4.addr += "192.168.1.200/24";');
    expect(ipam.release).not.toHaveBeenCalled();
  });

  it("returns the pooled address when a jail provision fails", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.201/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installJailHost({
      options: {
        ...defaultOptions,
        "freebsd-ip4-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: (argv: string[]) => {
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "jail" && eff[1] === "-c") {
          return { stdout: "", stderr: "jail: cannot start", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() => plugin.provision({ workspace_id: "failing", instance_id: "ac-failing", work_dir: "/workspace/repo" })).toThrow(/failed to start jail/);
    expect(ipam.release).toHaveBeenCalledWith("ac-failing");
  });

  // --- M6: a jail is only removed once jls(8) says it is gone ---

  it("refuses to delete the jail root while jls still lists the jail", () => {
    // "not found" in jail -r's stderr is not proof the jail stopped: a missing
    // mount or a wrapper's own error produces the same text. Deleting the root
    // of a live jail corrupts a running tenant.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "jail-stop-timeout": 0 },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "jail" && eff[1] === "-r") {
          return { stdout: "", stderr: "jail: " + jailName + ": not found", exit_code: 1 };
        }
        if (eff[0] === "jls" && eff[1] === "-j") {
          return { stdout: jailName, stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    const release = vi.fn();
    (globalThis as unknown as { host: { ipam: { release: unknown } } }).host.ipam.release = release;

    expect(() => plugin.destroyByID(jailName)).toThrow(/still running/);

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("rm -rf") !== -1)).toBe(false);
    expect(joined.some((c) => c.indexOf("rm -f /etc/jail.conf.d/") !== -1)).toBe(false);
    // The address is not recycled while the jail may still hold it.
    expect(release).not.toHaveBeenCalled();
  });

  it("propagates a failed root removal instead of recycling the address", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "rm" && eff[1] === "-rf") {
          return { stdout: "", stderr: "rm: /usr/local/jails/containers/x: Device busy", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    const release = vi.fn();
    (globalThis as unknown as { host: { ipam: { release: unknown } } }).host.ipam.release = release;

    expect(() => plugin.destroyByID(jailName)).toThrow(/failed to remove jail root/);
    expect(release).not.toHaveBeenCalled();
  });

  // --- M10: jail.conf is parsed by jail -c as root ---

  it("rejects a quote or newline in a jail.conf mount input", () => {
    // A quote closes the quoted mount line and the remainder is parsed as fresh
    // directives — including exec.prestart, which runs as root on the host.
    for (const bad of ['/w"\nexec.prestart = "/bin/sh -c id";', "/w\nadd fs", "/w\r"]) {
      captureHost([]);
      expect(() =>
        plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: bad }),
      ).toThrow(/quote or control character/);
    }
  });

  it("rejects a '..' segment in a jail mount path", () => {
    // The mount target is the jail root joined with work_dir; ".." escapes it.
    captureHost([]);
    expect(() =>
      plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/../../etc" }),
    ).toThrow(/'\.\.' segment/);
  });

  // --- M5: the base archive is a root filesystem ---

  it("downloads the base archive through host.fetch, not the fetch binary", () => {
    const runs: RunCall[] = [];
    // Nothing is cached: `test -s` fails so the download path is taken.
    const h = installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        if (argv[0] === "test") return { stdout: "", stderr: "", exit_code: 1 };
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });

    // host.fetch is gated by http_domains and can verify a digest; fetch(1) is
    // invisible to that gate, which made the manifest's egress declaration a
    // promise the plugin did not keep.
    expect(h.fetch).toHaveBeenCalled();
    expect((h.fetch as unknown as { mock: { calls: unknown[][] } }).mock.calls[0][0]).toBe(
      "https://download.freebsd.org/releases/amd64/amd64/15.1-RELEASE/base.txz",
    );
    expect(runs.some((r) => r.argv[0] === "fetch")).toBe(false);
  });

  it("passes a pinned sha256 to host.fetch when one is configured", () => {
    const digest = "a".repeat(64);
    const h = installJailHost({
      options: { ...defaultOptions, "base-template-sha256": digest },
      run: (argv: string[]) => {
        if (argv[0] === "test") return { stdout: "", stderr: "", exit_code: 1 };
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    const opts = (h.fetch as unknown as { mock: { calls: unknown[][] } }).mock.calls[0][1] as Record<string, unknown>;
    expect(opts.sha256).toBe(digest);
  });

  it("rejects an architecture it cannot build a download URL for", () => {
    for (const bad of ["amd64/../../etc", "riscv64", "amd64 arm64"]) {
      installJailHost({ options: { ...defaultOptions, "freebsd-arch": bad } });
      expect(() => plugin.init()).toThrow(/invalid freebsd arch/);
    }
  });

  // --- M12: host-visible names come from instance_id ---

  it("names the jail after instance_id, not the public workspace id", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({
      workspace_id: workspaceID,
      instance_id: instanceID,
      work_dir: "/workspace/repo",
      workspace_base_path: "/srv/wsd",
    });

    expect(handle.native_id).toBe(jailName);
    expect(handle.native_id).not.toContain(workspaceID);
    const joined = runs.map((r) => r.argv.join(" "));
    // `jls`, /etc/jail.conf.d and the filesystem must not reveal the workspace id.
    expect(joined.some((c) => c.indexOf(workspaceID) !== -1)).toBe(false);
  });

  it("refuses to provision without an instance_id", () => {
    captureHost([]);
    expect(() => plugin.provision({ workspace_id: workspaceID, work_dir: "/w" })).toThrow(/instance_id/);
    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: "", work_dir: "/w" })).toThrow(/instance_id/);
  });

  it("does not export destroyWorkspaceByID", () => {
    const p = plugin as unknown as { destroyWorkspaceByID?: unknown };
    expect(p.destroyWorkspaceByID).toBeUndefined();
  });

  // --- Low findings ---

  // L1: bootstrapCmd's argv is the *in-jail* command. Core hands it to
  // execArgs, so the host argv[0] is jexec (or the escalator) and both are
  // declared. Asserting that under the strict gate is what makes the manifest
  // claim true rather than assumed.
  it("runs the bootstrap argv through the declared binaries (L1)", () => {
    installJailHost({ options: { ...defaultOptions }, binaries: plugin.binaries });
    const cmd = plugin.bootstrapCmd()!;
    expect(cmd[0]).toBe("sh");
    const argv = plugin.execArgs({ native_id: jailName }, cmd, "/workspace/repo", [], { stdin: false, root: true });
    expect(argv[0]).toBe("mdo");
    expect(argv.slice(0, 2)).toEqual(["mdo", "jexec"]);
    expect(plugin.binaries).toContain(argv[0]);
  });

  // L4: num()/boolVal() must read the string spellings. A bool delivered as
  // "true" used to read as false, which silently skipped template signature
  // verification; a string "50" pool size used to disable the pool entirely.
  it("reads verify-signature delivered as the string \"true\" (L4)", () => {
    installJailHost({ options: { ...defaultOptions, "verify-signature": "true" } });
    expect(() => plugin.init()).toThrow(/verify-signature requires template-public-key/);
  });

  it("reads ip-pool-size delivered as a string (L4)", () => {
    const ipam = { allocate: vi.fn(() => "192.168.1.201/24"), release: vi.fn(), reserve: vi.fn(), gateway: vi.fn(() => "192.168.1.1"), network: vi.fn(() => "192.168.1.0/24") };
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions, "freebsd-ip4-address": "", "ip-base-network": "192.168.1.200/24", "ip-pool-size": "50" },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    expect(ipam.allocate).toHaveBeenCalled();
  });

  // L5: a truncated read must not be parsed. A partial jail.conf would drop the
  // ip4.addr line and skip ipam.reserve.
  it("refuses to recover from a truncated jail.conf (L5)", () => {
    installJailHost({
      options: { ...defaultOptions, "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
      run: (argv: string[]) => {
        if (argv[0] === "cat") {
          return { stdout: 'ip4.addr += "192.168.1.7/24"', stderr: "", exit_code: 0, truncated: true };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.recover(jailName, "/workspace/repo")).toThrow(/truncated/);
  });

  it("does not act on a truncated containers listing in cleanupOrphans (L5)", () => {
    const runs: RunCall[] = [];
    const h = installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        if (argv[0] === "ls" && argv[1] === "-1") {
          return { stdout: "wsd-ac-orphan\nwsd-ac-orph", stderr: "", exit_code: 0, truncated: true };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(plugin.cleanupOrphans([])).toBe(0);
    expect(runs.some((r) => r.argv.join(" ").indexOf("wsd-ac-orphan") !== -1)).toBe(false);
    expect(h.log).toHaveBeenCalled();
  });

  it("discovers and destroys orphan jails by jail root (L2/L5 shape)", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "ls" && eff[1] === "-1") {
          return { stdout: "wsd-ac-orphan\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "jls" && eff[1] === "-j") {
          return { stdout: "", stderr: "jls: unknown jail", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(plugin.cleanupOrphans([])).toBe(1);
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf") !== -1)).toBe(true);
  });

  // L6: "--escalation-command 'doas -n'" is a command plus a flag.
  it("splits a multi-word escalator into argv (L6)", () => {
    installJailHost({ options: { ...defaultOptions, "escalation-command": "doas -n" } });
    const argv = plugin.execArgs({ native_id: jailName }, ["echo", "hi"], "", [], { stdin: false, root: false });
    expect(argv.slice(0, 3)).toEqual(["doas", "-n", "jexec"]);
  });

  // L13: the host's /tmp must not be mounted into the jail, and raw sockets
  // must not be granted to a shared-IP jail by default.
  it("does not share the host's /tmp with the jail (L13)", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    const config = runs.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!.stdin ?? "";
    expect(config).not.toContain("/tmp " + jailRoot + "/tmp");
    expect(config).not.toContain("allow.raw_sockets");
  });

  it("grants raw sockets to VNET jails and to shared jails only on request (L13)", () => {
    const vnetRuns: RunCall[] = [];
    captureHost(vnetRuns, {
      "freebsd-network-mode": "vnet",
      "freebsd-ip4-address": "192.168.122.100/24",
      "freebsd-vnet-gateway": "192.168.122.1",
      "freebsd-dns-servers": "192.168.122.1",
    });
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    const vnet = vnetRuns.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!.stdin ?? "";
    expect(vnet).toContain("allow.raw_sockets = 1;");

    const sharedRuns: RunCall[] = [];
    captureHost(sharedRuns, { "freebsd-shared-raw-sockets": true });
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    const shared = sharedRuns.find((r) => r.argv[0] === "tee" && r.argv[1].endsWith(".conf"))!.stdin ?? "";
    expect(shared).toContain("allow.raw_sockets = 1;");
  });

  // L15: an unmarked non-empty directory is somebody else's data.
  it("refuses to wipe a non-empty jail root it did not create (L15)", () => {
    const runs: RunCall[] = [];
    installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "ls" && eff[1] === "-A") {
          return { stdout: "important-data\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "test" && eff[1] === "-e") {
          // neither bin/sh nor the marker exists
          return { stdout: "", stderr: "", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" })).toThrow(/was not created by this plugin/);
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf") !== -1)).toBe(false);
  });

  it("rebuilds a marked jail root and records the removal (L15)", () => {
    const runs: RunCall[] = [];
    const h = installJailHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "mdo" ? argv.slice(1) : argv;
        if (eff[0] === "ls" && eff[1] === "-A") {
          return { stdout: ".wsd-jail-root\npartial\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "test" && eff[1] === "-e") {
          const exists = eff[2] === jailRoot + "/.wsd-jail-root";
          return { stdout: "", stderr: "", exit_code: exists ? 0 : 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: workspaceID, instance_id: instanceID, work_dir: "/workspace/repo" });
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf " + jailRoot) !== -1)).toBe(true);
    // The wipe is registered with host.onFail, so a later failure replays it.
    const undo = (h.onFail as unknown as { mock: { calls: string[][][] } }).mock.calls.map((c) => c[0].join(" "));
    expect(undo.some((c) => c.indexOf("rm -rf " + jailRoot) !== -1)).toBe(true);
  });
});
