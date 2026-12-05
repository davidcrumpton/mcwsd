/**
 * zones/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost } from "../mock-host";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  os: string;
  isolation: string;
  binaries: string[];
  options: { flag: string; type: string; default?: string }[];
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  destroy: (h: { native_id: string }) => void;
  destroyByID: (id: string) => void;
  recover: (id: string, workDir: string) => Record<string, unknown>;
  cleanupOrphans: (keep: string[]) => number;
  execArgs: (h: Record<string, unknown>, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean; op?: string; path?: string }) => string[] | { argv: string[]; stdin?: string };
  setNetwork: (h: Record<string, unknown>, enabled: boolean) => void;
  bootstrapCmd: () => string[] | null;
};

interface RunCall {
  argv: string[];
  stdin?: string;
}

const zonesPath = "/usr/sbin:/usr/bin:/sbin:/bin:/usr/local/sbin:/usr/local/bin";

const defaultOptions: Record<string, unknown> = {
  "zones-zonepath": "/rpool1/zones",
  "zones-brand": "ipkg",
  "zones-base-zone": "",
  "zones-network-mode": "shared",
  "zones-interface": "net0",
  "zones-ip-address": "192.168.1.50/24",
  "zones-defrouter": "192.168.1.1",
  "ip-base-network": "",
  "ip-pool-size": 0,
  "zones-dns-servers": "192.168.1.1",
  "zones-escalation": "pfexec",
  "zones-boot-timeout": 1,
  "zones-poll-interval": 0.001,
};

function captureHost(runs: RunCall[], overrides: Record<string, unknown> = {}) {
  return installMockHost({
    // The declared binaries gate every host.run: an undeclared binary is a test
    // failure, not a silent no-op.
    binaries: plugin.binaries,
    options: { ...defaultOptions, ...overrides },
    run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
      runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
      const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
      if (eff[0] === "zoneadm" && eff[1] === "list" && eff[2] === "-pc") {
        return { stdout: "0:global:running:/::ipkg:shared\n1:wsd-ac-ztest:running:/x:u:ipkg:shared\n", stderr: "", exit_code: 0 };
      }
      if (eff[0] === "ipadm" && eff[1] === "show-addr") {
        return { stdout: "192.168.1.10/24\n127.0.0.1/8\n", stderr: "", exit_code: 0 };
      }
      if (eff[0] === "zonecfg" && eff.indexOf("info") !== -1) {
        return { stdout: "net:\n", stderr: "", exit_code: 0 };
      }
      if (eff[0] === "dladm" && eff[1] === "show-link") {
        return { stdout: "net0\n", stderr: "", exit_code: 0 };
      }
      if (eff[0] === "dladm" && eff[1] === "show-vnic") {
        return { stdout: "", stderr: "", exit_code: 0 };
      }
      return { stdout: "", stderr: "", exit_code: 0 };
    },
  });
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("zones plugin", () => {
  it("declares metadata and the zone tools", () => {
    expect(plugin.name).toBe("zones");
    expect(plugin.os).toBe("illumos");
    expect(plugin.isolation).toBe("zone");
    for (const b of ["zoneadm", "zonecfg", "zlogin", "zfs", "dladm", "ipadm", "pfexec"]) {
      expect(plugin.binaries).toContain(b);
    }
  });

  it("declares the zones-* and reserved ip-* options", () => {
    const flags = plugin.options.map((o) => o.flag);
    for (const want of ["zones-zonepath", "zones-brand", "zones-base-zone", "zones-network-mode", "zones-interface", "ip-base-network", "ip-pool-size", "zones-escalation", "zones-boot-timeout"]) {
      expect(flags).toContain(want);
    }
  });

  it("streams a plain exec through zlogin sh -s on stdin", () => {
    installMockHost({ options: { ...defaultOptions } });
    const handle = { native_id: "wsd-ac-ztest", vnic: "" };
    const r = plugin.execArgs(handle, ["git", "status"], "/workspace/repo", ["FOO=bar"], { stdin: false, root: false }) as { argv: string[]; stdin: string };
    expect(r.argv).toEqual(["pfexec", "zlogin", "wsd-ac-ztest", "sh", "-s"]);
    expect(r.stdin).toContain("cd /workspace/repo &&");
    expect(r.stdin).toContain("env PATH=" + zonesPath);
    expect(r.stdin).toContain("FOO=bar");
    expect(r.stdin).toContain("git status");
  });

  it("maps WriteFile to zlogin tee and CopyDirIn to zlogin tar", () => {
    installMockHost({ options: { ...defaultOptions } });
    const handle = { native_id: "wsd-ac-ztest", vnic: "" };
    // The argv core actually sends for WriteFile: a temp-file-and-rename script
    // whose last argument is the MODE, not the path. Regression guard: taking
    // the destination from the last argv element wrote every file to a file
    // named "0" in the zone's home directory and still returned success.
    const write = plugin.execArgs(
      handle,
      ["sh", "-c", 'set -e\ntarget=$1\nmode=$2\ncat > "$tmp"', "sh", "/w/file", "0"],
      "",
      [],
      { stdin: true, root: true, op: "write_file", path: "/w/file" },
    ) as string[];
    expect(write).toEqual(["pfexec", "zlogin", "wsd-ac-ztest", "tee", "/w/file"]);

    const tar = plugin.execArgs(handle, ["tar", "-xf", "-", "-C", "/w"], "", [], { stdin: true, root: true, op: "copy_in", path: "/w" }) as string[];
    expect(tar).toEqual(["pfexec", "zlogin", "wsd-ac-ztest", "tar", "-xf", "-", "-C", "/w"]);
  });

  it("refuses a streamed write with no destination path", () => {
    installMockHost({ options: { ...defaultOptions } });
    const handle = { native_id: "wsd-ac-ztest", vnic: "" };
    expect(() =>
      plugin.execArgs(handle, ["sh", "-c", "cat > \"$1\"", "sh", "/w/file", "0"], "", [], { stdin: true, root: true, op: "write_file" }),
    ).toThrow(/no destination path/);
  });

  it("omits escalation when none is configured", () => {
    installMockHost({ options: { ...defaultOptions, "zones-escalation": "" } });
    const handle = { native_id: "wsd-ac-ztest", vnic: "" };
    const r = plugin.execArgs(handle, ["true"], "", [], { stdin: false, root: false }) as { argv: string[] };
    expect(r.argv).toEqual(["zlogin", "wsd-ac-ztest", "sh", "-s"]);
  });

  it("returns the zones bootstrap script", () => {
    installMockHost({ options: { ...defaultOptions } });
    const cmd = plugin.bootstrapCmd()!;
    expect(cmd[0]).toBe("sh");
    expect(cmd[2]).toContain("pkg install git");
    expect(cmd[2]).toContain("safe.directory");
  });

  it("is a no-op for shared-IP networking", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.setNetwork({ native_id: "wsd-ac-ztest", vnic: "" }, true);
    plugin.setNetwork({ native_id: "wsd-ac-ztest", vnic: "" }, false);
    expect(runs.length).toBe(0);
  });

  it("toggles exclusive-IP networking via zlogin ifconfig", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "zones-network-mode": "exclusive" },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.setNetwork({ native_id: "wsd-ac-ztest", vnic: "wsdws0" }, false);
    plugin.setNetwork({ native_id: "wsd-ac-ztest", vnic: "wsdws0" }, true);
    expect(runs[0].argv).toEqual(["pfexec", "zlogin", "wsd-ac-ztest", "ifconfig", "wsdws0", "down"]);
    expect(runs[1].argv).toEqual(["pfexec", "zlogin", "wsd-ac-ztest", "ifconfig", "wsdws0", "up"]);
  });

  it("provisions a shared-IP zone and writes the expected zonecfg", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/workspace/repo", workspace_base_path: "/srv/wsd", cache_mount_path: "/cache" });

    expect(handle.native_id).toBe("wsd-ac-ztest");
    expect(handle.os).toBe("illumos");

    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].startsWith("/tmp/wsd-zonecfg-"))!;
    expect(tee).toBeTruthy();
    const cfg = tee.stdin ?? "";
    expect(cfg).toContain("create\n");
    expect(cfg).toContain("set brand=ipkg");
    expect(cfg).toContain("set zonepath=/rpool1/zones/wsd-ac-ztest");
    expect(cfg).toContain("set ip-type=shared");
    expect(cfg).toContain("set physical=net0");
    expect(cfg).toContain("set address=192.168.1.50/24");
    expect(cfg).toContain("set defrouter=192.168.1.1");
    expect(cfg).toContain("set dir=/workspace/repo");
    expect(cfg).toContain("set special=/srv/wsd/ac-ztest");
    expect(cfg).toContain("set dir=/cache");
    expect(cfg).toContain("commit");

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest install") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest boot") !== -1)).toBe(true);
  });

  it("clones a golden zone and strips its net/fs resources", () => {
    const runs: RunCall[] = [];
    captureHost(runs, { "zones-base-zone": "wsd-golden" });
    plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/workspace/repo" });

    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].startsWith("/tmp/wsd-zonecfg-"))!;
    const cfg = tee.stdin ?? "";
    expect(cfg).toContain("create -t wsd-golden");
    expect(cfg).toContain("remove net");
    expect(cfg).toContain("remove fs");

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest clone -X wsd-golden") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest unmount") !== -1)).toBe(true);
  });

  it("configures exclusive-IP zones with a VNIC and no address", () => {
    const runs: RunCall[] = [];
    captureHost(runs, { "zones-network-mode": "exclusive", "zones-interface": "e1000g0" });
    plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/workspace/repo" });

    const tee = runs.find((r) => r.argv[0] === "tee" && r.argv[1].startsWith("/tmp/wsd-zonecfg-"))!;
    const cfg = tee.stdin ?? "";
    expect(cfg).toContain("set ip-type=exclusive");
    expect(cfg).not.toContain("set address=");

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("pfexec dladm create-vnic -l e1000g0") !== -1)).toBe(true);
  });

  it("destroys a zone: halt, uninstall, delete, and release the VNIC", () => {
    const runs: RunCall[] = [];
    captureHost(runs, { "zones-network-mode": "exclusive" });
    plugin.destroyByID("wsd-ac-ztest");
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest halt") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("pfexec zoneadm -z wsd-ac-ztest uninstall -F") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("pfexec zonecfg -z wsd-ac-ztest delete -F") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("pfexec dladm delete-vnic") !== -1)).toBe(true);
  });

  it("treats an already-unmounted zone as a benign teardown step", () => {
    // After `zoneadm halt` the root is already unmounted, so the following
    // `zoneadm unmount` fails with "must be mounted before unmount". That is
    // not a problem worth a warning on every destroy: the warning buried real
    // failures in the daemon log.
    const runs: RunCall[] = [];
    const host = installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "zoneadm" && eff.indexOf("unmount") !== -1) {
          return {
            stdout: "",
            stderr: "zoneadm: zone 'wsd-ac-ztest': must be mounted before unmount.",
            exit_code: 1,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    expect(() => plugin.destroyByID("wsd-ac-ztest")).not.toThrow();
    expect(host.log).not.toHaveBeenCalled();
  });

  it("still reports a teardown failure that is not benign", () => {
    const runs: RunCall[] = [];
    const host = installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "zoneadm" && eff.indexOf("unmount") !== -1) {
          return { stdout: "", stderr: "zoneadm: permission denied", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    plugin.destroyByID("wsd-ac-ztest");
    expect(host.log).toHaveBeenCalled();
  });

  it("rejects an invalid network mode", () => {
    installMockHost({ options: { ...defaultOptions, "zones-network-mode": "vnet" } });
    expect(() => plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/w" })).toThrow(/network mode/);
  });

  it("releases the pooled address when a zone is destroyed", () => {
    const runs: RunCall[] = [];
    const ipam = {
      allocate: vi.fn(() => "192.168.1.200/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    const host = captureHost(runs, { "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 });
    (host as unknown as { ipam: unknown }).ipam = ipam;

    plugin.destroyByID("wsd-ac-ztest");

    expect(ipam.release).toHaveBeenCalledWith("ac-ztest");
  });

  it("re-reserves the pooled address when a zone is recovered", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.200/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installMockHost({
      options: { ...defaultOptions, "ip-base-network": "192.168.1.200/24", "ip-pool-size": 50 },
      run: (argv: string[]) => {
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "zoneadm" && eff[1] === "list") {
          return { stdout: "1:wsd-ac-ztest:running:/x:u:ipkg:shared\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "zonecfg" && eff.indexOf("info") !== -1) {
          return { stdout: "net:\n\tphysical: net0\n\taddress: 192.168.1.50\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    plugin.recover("wsd-ac-ztest", "/w");

    expect(ipam.reserve).toHaveBeenCalledWith("ac-ztest", "192.168.1.50");
  });

  it("returns the pooled address when a zone provision fails", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.202/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installMockHost({
      options: {
        ...defaultOptions,
        "zones-ip-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: (argv: string[]) => {
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "zoneadm" && eff[1] === "-z" && eff[3] === "boot") {
          return { stdout: "", stderr: "boot failed", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() => plugin.provision({ workspace_id: "zfail", instance_id: "ac-zfail", work_dir: "/workspace/repo" })).toThrow();
    expect(ipam.release).toHaveBeenCalledWith("ac-zfail");
  });

  // The test above fails at `zoneadm boot`, which is inside the try. The two
  // below fail *before* it — in the address/interface validation that sits
  // between ipam.allocate() and the zonecfg step — which is the region where a
  // throw used to leak the pooled address permanently.
  it("returns the pooled address when an agent-supplied interface fails validation", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.202/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installMockHost({
      options: {
        ...defaultOptions,
        "zones-ip-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: () => ({ stdout: "", stderr: "", exit_code: 0 }),
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() =>
      plugin.provision({ workspace_id: "ziface", instance_id: "ac-ziface", work_dir: "/workspace/repo", interface: "net 0" }),
    ).toThrow(/invalid zones network interface/);
    expect(ipam.allocate).toHaveBeenCalledWith("ac-ziface");
    expect(ipam.release).toHaveBeenCalledWith("ac-ziface");
  });

  it("returns the pooled address when the workspace host directory is rejected after allocation", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.202/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installMockHost({
      options: {
        ...defaultOptions,
        "zones-ip-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: () => ({ stdout: "", stderr: "", exit_code: 0 }),
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() =>
      plugin.provision({ workspace_id: "zbase", instance_id: "ac-zbase", work_dir: "/workspace/repo", workspace_base_path: "relative/path" }),
    ).toThrow(/must be absolute for zones/);
    expect(ipam.allocate).toHaveBeenCalledWith("ac-zbase");
    expect(ipam.release).toHaveBeenCalledWith("ac-zbase");
  });

  it("does not release an address it never allocated", () => {
    const ipam = {
      allocate: vi.fn(() => "192.168.1.202/24"),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    installMockHost({
      options: {
        ...defaultOptions,
        "zones-ip-address": "",
        "ip-base-network": "192.168.1.200/24",
        "ip-pool-size": 50,
      },
      run: () => ({ stdout: "", stderr: "", exit_code: 0 }),
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    // A failure before the allocation must not touch the pool at all.
    expect(() => plugin.provision({ workspace_id: "ws bad", work_dir: "/workspace/repo" })).toThrow(
      /invalid workspace id/,
    );
    expect(ipam.allocate).not.toHaveBeenCalled();
    expect(ipam.release).not.toHaveBeenCalled();
  });

  it("surfaces an exhausted pool instead of silently reusing an address", () => {
    // allocate() throwing is the only signal that the pool is full. A plugin
    // that swallowed it would hand two workspaces the same address.
    const ipam = {
      allocate: vi.fn(() => {
        throw new Error("ip pool exhausted");
      }),
      release: vi.fn(),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "zones-ip-address": "", "ip-base-network": "192.168.1.200/24", "ip-pool-size": 1 },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;

    expect(() => plugin.provision({ workspace_id: "ws-full", instance_id: "ac-full", work_dir: "/workspace/repo" })).toThrow(/exhausted/);
    // Nothing was created, so nothing needs releasing, and no zonecfg ran.
    expect(ipam.release).not.toHaveBeenCalled();
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("zonecfg") !== -1)).toBe(false);
  });

  it("completes a full provision/destroy cycle poolSize+1 times", () => {
    // Every destroy must release, or the pool drains and the (poolSize+1)th
    // provision fails. This is the end-to-end shape of the H2 defect.
    const poolSize = 3;
    const free: string[] = [];
    for (let i = 0; i < poolSize; i++) {
      free.push("192.168.1." + (200 + i) + "/24");
    }
    const ipam = {
      allocate: vi.fn(() => {
        const addr = free.shift();
        if (!addr) throw new Error("ip pool exhausted");
        return addr;
      }),
      release: vi.fn((_id: string) => {
        free.push("192.168.1." + (200 + free.length) + "/24");
      }),
      reserve: vi.fn(),
      gateway: vi.fn(() => "192.168.1.1"),
      network: vi.fn(() => "192.168.1.0/24"),
    };

    for (let i = 0; i < poolSize + 1; i++) {
      const id = "ws-cycle" + i;
      const instance = "ac-cycle" + i;
      const zoneName = "wsd-" + instance;
      installMockHost({
        options: { ...defaultOptions, "zones-ip-address": "", "ip-base-network": "192.168.1.200/24", "ip-pool-size": poolSize },
        run: (argv: string[]) => {
          const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
          if (eff[0] === "zoneadm" && eff[1] === "list") {
            return { stdout: "0:global:running:/::ipkg:shared\n1:" + zoneName + ":running:/x:u:ipkg:shared\n", stderr: "", exit_code: 0 };
          }
          return { stdout: "", stderr: "", exit_code: 0 };
        },
      });
      (globalThis as unknown as { host: { ipam: unknown } }).host.ipam = ipam;
      expect(() => plugin.provision({ workspace_id: id, instance_id: instance, work_dir: "/workspace/repo" })).not.toThrow();
      plugin.destroyByID(zoneName);
    }
    expect(ipam.allocate).toHaveBeenCalledTimes(poolSize + 1);
    expect(ipam.release).toHaveBeenCalledTimes(poolSize + 1);
  });

  // --- M4: the zonecfg script is parsed as root, so its staging area must not
  // be writable by any other local account ---

  it("stages the zonecfg script in a fresh 0700 directory, not a predictable /tmp path", () => {
    // Every other workspace on this host is an unprivileged local account that
    // can write to /tmp. A fixed name there let one pre-create the file, or win
    // the race between the write and the escalated zonecfg, and have root parse
    // attacker-chosen directives.
    const runs: RunCall[] = [];
    captureHost(runs);
    plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/workspace/repo" });

    const mkdir = runs.find((r) => r.argv[0] === "mkdir" && r.argv[1] === "-m" && r.argv[2] === "700")!;
    expect(mkdir).toBeTruthy();
    const dir = mkdir.argv[3];
    // 128 bits of randomness: unpredictable, so it cannot be pre-created.
    expect(dir).toMatch(/^\/tmp\/wsd-zonecfg-[0-9a-f]{32}$/);

    // The script lives inside that directory, and zonecfg is handed that path.
    const tee = runs.find((r) => r.argv[0] === "tee")!;
    expect(tee.argv[1]).toBe(dir + "/zonecfg");
    const zonecfg = runs.find((r) => r.argv.indexOf("zonecfg") !== -1 && r.argv.indexOf("-f") !== -1)!;
    expect(zonecfg.argv[zonecfg.argv.indexOf("-f") + 1]).toBe(dir + "/zonecfg");

    // mkdir runs before the write, and the directory is cleaned up afterwards.
    expect(runs.indexOf(mkdir)).toBeLessThan(runs.indexOf(tee));
    expect(runs.some((r) => r.argv[0] === "rm" && r.argv.indexOf("-rf") !== -1 && r.argv.indexOf(dir) !== -1)).toBe(true);
  });

  it("refuses a staging directory it did not create", () => {
    // mkdir (without -p) fails on an existing path, including a symlink, so
    // losing a race refuses the operation instead of adopting the directory.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions },
      run: (argv: string[], opts?: { stdin?: string; input?: string }) => {
        runs.push({ argv, stdin: opts?.stdin ?? opts?.input });
        if (argv[0] === "mkdir" && argv[1] === "-m") {
          return { stdout: "", stderr: "mkdir: /tmp/wsd-zonecfg-x: File exists", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    expect(() =>
      plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/workspace/repo" }),
    ).toThrow(/private zonecfg directory/);
    // No zonecfg ran against a directory we do not own.
    expect(runs.some((r) => r.argv.indexOf("zonecfg") !== -1 && r.argv.indexOf("-f") !== -1)).toBe(false);
  });

  // --- M11: zonecfg is line-oriented; a control character in a value would end
  // the directive and let the rest be parsed as a new subcommand ---

  it("rejects a control character in a zonecfg value instead of quoting it", () => {
    captureHost(runs(), { "zones-ip-address": "", "ip-base-network": "192.168.1.200/24", "ip-pool-size": 4 });
    expect(() =>
      plugin.provision({
        workspace_id: "ws-test",
        instance_id: "ac-ztest",
        work_dir: "/workspace/repo",
        cache_mount_path: "/cache\nadd fs\nset special=/",
      }),
    ).toThrow(/control character/);
  });

  it("rejects a brand or base zone that is not a plain name", () => {
    // These reach zonecfg as bare tokens (`set brand=`, `create -t`) that cannot
    // be quoted, and a base zone is also a ZFS dataset path.
    for (const bad of ["ipkg\nset brand=x", "ipkg;reboot", "../evil", "ip kg"]) {
      installMockHost({ options: { ...defaultOptions, "zones-brand": bad } });
      expect(() =>
        plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/w" }),
      ).toThrow(/invalid zones brand/);
    }
    for (const bad of ["wsd-golden\nadd fs", "wsd/golden", ".."]) {
      installMockHost({ options: { ...defaultOptions, "zones-base-zone": bad } });
      expect(() =>
        plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/w" }),
      ).toThrow(/invalid zones base zone/);
    }
  });

  // --- M12: host-visible names come from instance_id, not the public
  // workspace id ---

  it("names the zone, dataset and host directory after instance_id", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({
      workspace_id: "ws-test",
      instance_id: "ac-ztest",
      work_dir: "/workspace/repo",
      workspace_base_path: "/srv/wsd",
    });

    expect(handle.native_id).toBe("wsd-ac-ztest");
    expect(handle.native_id).not.toContain("ws-test");
    const joined = runs.map((r) => r.argv.join(" "));
    // Nothing host-visible embeds the workspace id.
    expect(joined.some((c) => c.indexOf("ws-test") !== -1)).toBe(false);
    expect(joined.some((c) => c.indexOf("/srv/wsd/ac-ztest") !== -1)).toBe(true);
  });

  it("refuses to provision without an instance_id", () => {
    captureHost(runs());
    expect(() => plugin.provision({ workspace_id: "ws-test", work_dir: "/w" })).toThrow(/instance_id/);
    expect(() => plugin.provision({ workspace_id: "ws-test", instance_id: "", work_dir: "/w" })).toThrow(/instance_id/);
  });

  it("does not export destroyWorkspaceByID", () => {
    const p = plugin as unknown as { destroyWorkspaceByID?: unknown };
    expect(p.destroyWorkspaceByID).toBeUndefined();
  });

  // --- Low findings ---

  // L2: cleanupOrphans shells out to ls(1). With "ls" undeclared the strict
  // binaries gate refused it, host.run threw, and orphan discovery by zonepath
  // was dead code that no test noticed.
  it("finds orphan zones through the zonepath listing (L2)", () => {
    const runs: RunCall[] = [];
    captureHost(runs, { "zones-zonepath": "/rpool1/zones" });
    const removed = plugin.cleanupOrphans([]);
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c === "ls -1 /rpool1/zones")).toBe(true);
    expect(joined.some((c) => c.indexOf("zoneadm -z wsd-ac-ztest uninstall -F") !== -1)).toBe(true);
    expect(removed).toBeGreaterThanOrEqual(1);
  });

  it("skips a truncated zonepath listing instead of acting on it (L5)", () => {
    const runs: RunCall[] = [];
    installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions, "zones-zonepath": "/rpool1/zones" },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "ls" && eff[1] === "-1") {
          return { stdout: "wsd-ac-half", stderr: "", exit_code: 0, truncated: true };
        }
        if (eff[0] === "zoneadm" && eff[1] === "list" && eff[2] === "-pc") {
          return { stdout: "", stderr: "", exit_code: 0, truncated: true };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(plugin.cleanupOrphans([])).toBe(0);
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("uninstall") !== -1)).toBe(false);
  });

  // L4: durations arrive as float64 seconds, but a string-typed default must
  // still be read rather than silently replaced by the built-in fallback.
  it("reads poll-interval delivered as a string (L4)", () => {
    let zlogins = 0;
    const host = installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions, "zones-poll-interval": "5", "zones-boot-timeout": "600" },
      run: (argv: string[]) => {
        const eff = argv[0] === "pfexec" ? argv.slice(1) : argv;
        if (eff[0] === "zoneadm" && eff[1] === "list" && eff[2] === "-pc") {
          return { stdout: "0:global:running:/::ipkg:shared\n1:wsd-ac-ztest:running:/x:u:ipkg:shared\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "ipadm" && eff[1] === "show-addr") {
          return { stdout: "192.168.1.10/24\n127.0.0.1/8\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "zonecfg" && eff.indexOf("info") !== -1) {
          return { stdout: "net:\n", stderr: "", exit_code: 0 };
        }
        if (eff[0] === "dladm" && eff[1] === "show-link") {
          return { stdout: "net0\n", stderr: "", exit_code: 0 };
        }
        // The readiness probe fails once, so the loop polls and sleeps once.
        if (eff[0] === "zlogin" && eff[2] === "true") {
          zlogins++;
          return { stdout: "", stderr: "", exit_code: zlogins === 1 ? 1 : 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: "ws-test", instance_id: "ac-ztest", work_dir: "/w" });
    // 5000ms is the parsed "5"; the built-in fallback would have been 2000.
    const sleeps = (host.sleep as unknown as { mock: { calls: number[][] } }).mock.calls.map((c) => c[0]);
    expect(sleeps).toEqual([5000]);
  });

  // L6: "--zones-escalation 'pfexec -a'" is a command plus a flag.
  it("splits a multi-word escalator into argv (L6)", () => {
    captureHost(runs(), { "zones-escalation": "pfexec -a" });
    const res = plugin.execArgs({ native_id: "wsd-ac-ztest" }, ["echo", "hi"], "", [], { stdin: false, root: false }) as {
      argv: string[];
    };
    expect(res.argv[0]).toBe("pfexec");
    expect(res.argv[1]).toBe("-a");
    expect(res.argv[2]).toBe("zlogin");
  });
});

// Local helper: a throwaway run recorder for tests that do not inspect argv.
function runs(): RunCall[] {
  return [];
}
