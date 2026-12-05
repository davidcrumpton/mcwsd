/**
 * openbsd-vmd/plugin.test.ts
 */

import { describe, it, expect, beforeEach, vi } from "vitest";
import { installMockHost } from "../mock-host";

import * as pluginModule from "./plugin";
const plugin = pluginModule as unknown as {
  name: string;
  os: string;
  isolation: string;
  binaries: string[];
  net_allow?: string[];
  options: { flag: string; type: string; default?: string }[];
  provision: (spec: Record<string, unknown>) => Record<string, unknown>;
  destroy: (h: { native_id: string }) => void;
  destroyByID: (id: string) => void;
  init: () => void;
  validate: () => void;
  destroyWorkspaceByID?: (id: string) => void;
  recover: (id: string, workDir: string) => Record<string, unknown>;
  cleanupOrphans: (keep: string[]) => number;
  execArgs: (h: Record<string, unknown>, cmd: string[], wd: string, env: string[], o: { stdin: boolean; root: boolean }) => string[];
  setNetwork: (h: Record<string, unknown>, enabled: boolean) => void;
};

interface RunCall {
  argv: string[];
}

// The workspace id is public; the instance id is the random per-instance
// identity core assigns. Every host-visible VM name derives from the latter.
const instanceID = "ac-abc123";
const vmName = "wsd-" + instanceID;

// These tests are about the argv the plugin builds, not boot timing, so every
// readiness probe reports the port open.
function probeOpen(host: string, port: number) {
  return { open: true, address: host + ":" + String(port), elapsedMs: 1, reason: "" };
}

const defaultOptions = {
  "openbsd-vm-root": "/var/wsd/vms/openbsd",
  "openbsd-master-image": "/var/wsd/vms/openbsd/disk-master.qcow2",
  "openbsd-memory": "1G",
  "openbsd-processors": 1,
  "openbsd-login-user": "root",
  "openbsd-ssh-key": "/var/wsd/agent_ed25519",
  "openbsd-ssh-port": 22,
  "openbsd-guest-os": "openbsd",
  "openbsd-escalation-command": "doas",
  "openbsd-guest-escalation-command": "doas",
  "openbsd-boot-timeout": 300,
  "openbsd-ssh-probe-timeout": 20,
};

function captureHost(runs: RunCall[], probes: Array<{ host: string; port: number }> = []) {
  return installMockHost({
    // The declared binaries gate every host.run: an undeclared binary is a test
    // failure, not a silent no-op.
    binaries: plugin.binaries,
    options: { ...defaultOptions },
    netAllow: plugin.net_allow,
    tcpProbe: (host: string, port: number) => {
      probes.push({ host, port });
      return { open: true, address: host + ":" + String(port), elapsedMs: 1, reason: "" };
    },
    run: (argv: string[]) => {
      runs.push({ argv });
      const joined = argv.join(" ");
      if (joined.indexOf("vmctl start") !== -1) {
        return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
      }
      if (joined.indexOf("arp -an") !== -1) {
        return { stdout: "? (100.64.6.3) at 00:00:00:00:00:00 on tap0\n", stderr: "", exit_code: 0 };
      }
      if (argv[0] === "ssh") {
        return { stdout: "", stderr: "", exit_code: 0 };
      }
      return { stdout: "", stderr: "", exit_code: 0 };
    },
  });
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("openbsd-vmd plugin", () => {
  it("declares metadata and the vmctl/ssh binaries", () => {
    expect(plugin.name).toBe("openbsd-vmd");
    expect(plugin.os).toBe("openbsd");
    expect(plugin.isolation).toBe("vm");
    expect(plugin.binaries).toContain("vmctl");
    expect(plugin.binaries).toContain("ssh");
    expect(plugin.binaries).toContain("doas");
  });

  it("declares the openbsd-* options", () => {
    const flags = plugin.options.map((o) => o.flag);
    for (const want of ["openbsd-vm-root", "openbsd-master-image", "openbsd-login-user", "openbsd-ssh-key", "openbsd-escalation-command", "openbsd-boot-timeout"]) {
      expect(flags).toContain(want);
    }
  });

  it("maps an exec to an ssh argv with a PATH and cd payload", () => {
    installMockHost({ options: { ...defaultOptions } });
    const handle = {
      native_id: "wsd-ws-abc",
      ip: "100.64.6.3",
      port: 22,
      username: "root",
      key_path: "/var/wsd/agent_ed25519",
      escalation: "",
    };
    const argv = plugin.execArgs(handle, ["echo", "hi"], "/workspace/repo", [], { stdin: false, root: false });
    expect(argv[0]).toBe("ssh");
    expect(argv).toContain("-o");
    expect(argv).toContain("StrictHostKeyChecking=no");
    expect(argv).toContain("BatchMode=yes");
    expect(argv).toContain("-i");
    expect(argv).toContain("/var/wsd/agent_ed25519");
    expect(argv).toContain("-p");
    expect(argv).toContain("22");
    expect(argv).toContain("root@100.64.6.3");
    const payload = argv[argv.length - 1];
    expect(payload).toContain("cd /workspace/repo && PATH=");
    expect(payload).toContain("echo hi");
  });

  it("wraps the payload in doas sh -c for a non-root login user", () => {
    installMockHost({ options: { ...defaultOptions } });
    const handle = {
      native_id: "wsd-ws-abc",
      ip: "100.64.6.3",
      port: 22,
      username: "wsd",
      key_path: "/var/wsd/agent_ed25519",
      escalation: "doas",
    };
    const argv = plugin.execArgs(handle, ["echo", "hi"], "/w", [], { stdin: false, root: false });
    const payload = argv[argv.length - 1];
    expect(payload).toContain("doas sh -c");
    expect(payload).toContain("cd /w && PATH=");
    expect(payload).toContain("echo hi");
  });

  it("omits -i when no key is configured", () => {
    installMockHost({ options: { ...defaultOptions, "openbsd-ssh-key": "" } });
    const handle = {
      native_id: "wsd-ws-abc",
      ip: "100.64.6.3",
      port: 22,
      username: "root",
      key_path: "",
      escalation: "",
    };
    const argv = plugin.execArgs(handle, ["true"], "", [], { stdin: false, root: false });
    expect(argv).not.toContain("-i");
  });

  it("provisions a VM: mkdir, clone, start, then waits for SSH", () => {
    const runs: RunCall[] = [];
    const probes: Array<{ host: string; port: number }> = [];
    captureHost(runs, probes);
    const handle = plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/workspace/repo" });

    expect(handle.native_id).toBe(vmName);
    expect(handle.ip).toBe("100.64.6.3");
    expect(handle.os).toBe("openbsd");

    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("mkdir -p /var/wsd/vms/openbsd/" + vmName) !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("doas vmctl create -b") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("doas vmctl start -L -B disk") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("arp -an") !== -1)).toBe(true);
    expect(runs.some((r) => r.argv[0] === "ssh")).toBe(true);
    // The TCP readiness check is a host.net probe against the guest's vmd(8)
    // local-interface address, not an nc(1) invocation.
    expect(probes).toContainEqual({ host: "100.64.6.3", port: 22 });
    expect(runs.some((r) => r.argv[0] === "nc")).toBe(false);
  });

  it("declares no netcat dependency and a net_allow covering vmd local interfaces", () => {
    // nc is not installed on every supported host and its -z/-w flags differ
    // between implementations; host.net.tcpProbe replaces it.
    expect(plugin.binaries).not.toContain("nc");
    expect(plugin.net_allow).toEqual(["100.64.0.0/10"]);
  });

  it("does not accept a substring ARP match for a different guest address", () => {
    // ws-abc's guest address is 100.64.6.3; an ARP entry for 100.64.6.30
    // contains that string, and a substring test would wrongly treat the wait
    // as satisfied. The guest would then be reached at the wrong address.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-boot-timeout": 0.02 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl start") !== -1) {
          return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
        }
        if (joined.indexOf("arp -an") !== -1) {
          return { stdout: "? (100.64.6.30) at 00:00:00:00:00:00 on tap0\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/w" })).toThrow(/ARP table/);
  });

  it("accepts the table shape arp -an prints on OpenBSD 7.6 and later", () => {
    // Observed on OpenBSD 7.9 (openwsd, 2026-12-05): `arp -an` prints a table
    // under a header, with no parentheses. Matching only the classic
    // "? (ip) at mac ..." line made every provision wait out the boot timeout
    // on a guest that was already reachable and already answering SSH.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-boot-timeout": 1 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl start") !== -1) {
          return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
        }
        if (joined.indexOf("arp -an") !== -1) {
          return {
            stdout:
              "Host                                 Ethernet Address    Netif Expire    Flags\n" +
              "100.64.6.3                           fe:e1:bb:d1:07:63    tap0 17m0s     \n",
            stderr: "",
            exit_code: 0,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    const handle = plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/w" });
    expect(handle.ip).toBe("100.64.6.3");
  });

  it("does not accept a table-shape entry for a neighbouring address", () => {
    // Same exactness rule as the classic shape: 100.64.6.30 must not satisfy a
    // wait for 100.64.6.3 just because it starts with it.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-boot-timeout": 0.02 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl start") !== -1) {
          return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
        }
        if (joined.indexOf("arp -an") !== -1) {
          return {
            stdout:
              "Host                                 Ethernet Address    Netif Expire    Flags\n" +
              "100.64.6.30                          fe:e1:bb:d1:07:63    tap0 17m0s     \n",
            stderr: "",
            exit_code: 0,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/w" })).toThrow(/ARP table/);
  });

  it("adds -p only when processors > 1", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-processors": 4 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl start") !== -1) {
          return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
        }
        if (joined.indexOf("arp -an") !== -1) {
          return { stdout: "? (100.64.6.3) at 00:00:00:00:00:00\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/w" });
    const start = runs.find((r) => r.argv.join(" ").indexOf("vmctl start") !== -1)!;
    expect(start.argv).toContain("-p");
    expect(start.argv).toContain("4");
  });

  it("does not add -p when processors is 1", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-processors": 1 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl start") !== -1) {
          return { stdout: "", stderr: "vmctl: started vm 6 successfully, tty /dev/ttyp3\n", exit_code: 0 };
        }
        if (joined.indexOf("arp -an") !== -1) {
          return { stdout: "? (100.64.6.3) at 00:00:00:00:00:00\n", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/w" });
    const start = runs.find((r) => r.argv.join(" ").indexOf("vmctl start") !== -1)!;
    expect(start.argv).not.toContain("-p");
  });

  it("recovers a VM from vmctl status and derives the guest address", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl status") !== -1) {
          return {
            stdout: "   ID   PID VCPUS  MAXMEM  CURMEM     TTY        OWNER    STATE NAME\n" +
              "    7 23456     1    1.0G    200M     ttyp4       root   running wsd-ws-abc\n",
            stderr: "",
            exit_code: 0,
          };
        }
        if (joined.indexOf("test -d") !== -1) {
          return { stdout: "", stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    const handle = plugin.recover("wsd-ws-abc", "/workspace/repo");
    expect(handle.native_id).toBe("wsd-ws-abc");
    expect(handle.ip).toBe("100.64.7.3");
  });

  it("destroys a VM: stop then remove the disk directory", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.destroyByID("wsd-ws-abc");
    const joined = runs.map((r) => r.argv.join(" "));
    expect(joined.some((c) => c.indexOf("doas vmctl stop -f wsd-ws-abc") !== -1)).toBe(true);
    expect(joined.some((c) => c.indexOf("doas rm -rf /var/wsd/vms/openbsd/wsd-ws-abc") !== -1)).toBe(true);
  });

  it("cleanupOrphans removes untracked disk directories only", () => {
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        const joined = argv.join(" ");
        if (joined === "ls -1 /var/wsd/vms/openbsd") {
          return { stdout: "wsd-orphan\nwsd-live\nunrelated\ndisk-master.qcow2\n", stderr: "", exit_code: 0 };
        }
        if (joined.indexOf("test -f /var/wsd/vms/openbsd/wsd-orphan/disk.qcow2") !== -1) {
          return { stdout: "", stderr: "", exit_code: 0 };
        }
        if (joined.indexOf("test -f /var/wsd/vms/openbsd/unrelated/disk.qcow2") !== -1) {
          return { stdout: "", stderr: "", exit_code: 1 };
        }
        if (joined.indexOf("test -f /var/wsd/vms/openbsd/disk-master.qcow2/disk.qcow2") !== -1) {
          return { stdout: "", stderr: "", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    const removed = plugin.cleanupOrphans(["wsd-live"]);
    expect(removed).toBe(1);
  });

  it("refuses to rm -rf an ls field that is not a valid VM name (L1)", () => {
    // `ls -1` output is host state, not a value this plugin generated. destroy()
    // validates the name before it becomes an rm -rf path and a vmctl argument;
    // cleanupOrphans must apply the same rule rather than trusting the listing.
    // Each of these starts with "wsd-" (so the prefix filter passes) but fails
    // validateVMName, and must therefore be skipped untouched.
    const hostile = ["wsd-..", "wsd-a b", "wsd-x;rm", "wsd-$HOME"];
    const runs: string[][] = [];
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push(argv);
        const joined = argv.join(" ");
        if (joined === "ls -1 /var/wsd/vms/openbsd") {
          // A newline-separated listing, as `ls -1` produces.
          return { stdout: hostile.join("\n") + "\n", stderr: "", exit_code: 0 };
        }
        // Claim every candidate looks like one of ours, so only the name
        // validation can stop the removal.
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    expect(plugin.cleanupOrphans([])).toBe(0);

    const joined = runs.map((r) => r.join(" "));
    expect(joined.some((c) => c.indexOf("rm -rf") !== -1)).toBe(false);
    expect(joined.some((c) => c.indexOf("vmctl stop") !== -1)).toBe(false);
  });

  // --- M7: the status check must parse the table, and the disk removal must be
  // gated on a verified stop ---

  it("does not treat an error message quoting STATE and NAME as a working vmd", () => {
    // vmctlStatusReachable used to accept any output containing both words, so
    // an error that quotes the VM name and its state made an unreachable vmd
    // look healthy and skipped validate()'s check entirely.
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        if (argv.join(" ").indexOf("vmctl status") !== -1) {
          return {
            stdout: "vmctl: connect: /var/run/vmd.sock: No such file or directory (STATE NAME)\n",
            stderr: "vmctl: vmd is not running",
            exit_code: 1,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.validate()).toThrow(/vmctl status failed/);
  });

  it("accepts a real (empty) table from a non-zero vmctl status", () => {
    // The normal startup state: no VMs, so vmctl exits non-zero but still
    // prints the header. That must not be reported as a failure.
    installMockHost({
      options: { ...defaultOptions },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        if (argv.join(" ").indexOf("vmctl status") !== -1) {
          return {
            stdout: "   ID   PID VCPUS  MAXMEM  CURMEM     TTY        OWNER    STATE NAME\n",
            stderr: "",
            exit_code: 1,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.validate()).not.toThrow();
  });

  it("refuses to delete the disk of a VM that is still listed as running", () => {
    // "not running" in vmctl stop's stderr is not proof the VM is down; a
    // wrapper or a disk-path problem says the same thing. Deleting the disk of a
    // live VM destroys a running tenant.
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-vm-stop-timeout": 0 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        const joined = argv.join(" ");
        if (joined.indexOf("vmctl stop") !== -1) {
          return { stdout: "", stderr: "vmctl: " + vmName + ": not running", exit_code: 1 };
        }
        if (joined.indexOf("vmctl status") !== -1) {
          return {
            stdout: "   ID   PID VCPUS  MAXMEM  CURMEM     TTY        OWNER    STATE NAME\n" +
              "    7 23456     1    1.0G    200M     ttyp4       root   running " + vmName + "\n",
            stderr: "",
            exit_code: 0,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    expect(() => plugin.destroyByID(vmName)).toThrow(/still running/);
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf") !== -1)).toBe(false);
  });

  it("refuses to delete the disk when the stop cannot be verified", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-vm-stop-timeout": 0 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        if (argv.join(" ").indexOf("vmctl status") !== -1) {
          return { stdout: "", stderr: "vmctl: vmd is not running", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    expect(() => plugin.destroyByID(vmName)).toThrow(/could not confirm/);
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf") !== -1)).toBe(false);
  });

  // --- M12: host-visible names come from instance_id ---

  it("names the VM and its disk directory after instance_id", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const handle = plugin.provision({ workspace_id: "ws-abc", instance_id: instanceID, work_dir: "/workspace/repo" });

    expect(handle.native_id).toBe(vmName);
    expect(handle.native_id).not.toContain("ws-abc");
    const joined = runs.map((r) => r.argv.join(" "));
    // `vmctl status` and the vm root must not reveal the workspace id.
    expect(joined.some((c) => c.indexOf("ws-abc") !== -1)).toBe(false);
  });

  it("refuses to provision without an instance_id", () => {
    captureHost([]);
    expect(() => plugin.provision({ workspace_id: "ws-abc", work_dir: "/w" })).toThrow(/instance_id/);
    expect(() => plugin.provision({ workspace_id: "ws-abc", instance_id: "", work_dir: "/w" })).toThrow(/instance_id/);
  });

  it("does not export destroyWorkspaceByID", () => {
    expect(plugin.destroyWorkspaceByID).toBeUndefined();
  });

  // --- Low findings ---

  // L5: a truncated `vmctl status` may have cut the row for the VM being looked
  // for, which reads as "gone" and would let destroy remove a live VM's disk.
  it("treats a truncated vmctl status as unknown, not as an absent VM (L5)", () => {
    const runs: RunCall[] = [];
    installMockHost({
      options: { ...defaultOptions, "openbsd-vm-stop-timeout": 0 },
      tcpProbe: probeOpen,
      run: (argv: string[]) => {
        runs.push({ argv });
        if (argv.join(" ").indexOf("vmctl status") !== -1) {
          return {
            stdout: "   ID   PID VCPUS  MAXMEM  CURMEM     TTY        OWNER    STATE NAME\n    6     0     2     1G      0B   ttyp0       root    running wsd-ac-",
            stderr: "",
            exit_code: 0,
            truncated: true,
          };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.destroyByID(vmName)).toThrow(/could not confirm/);
    expect(runs.some((r) => r.argv.join(" ").indexOf("rm -rf") !== -1)).toBe(false);
  });

  // L6: "--openbsd-escalation-command 'doas -n'" is a command plus a flag.
  it("splits a multi-word escalator into argv (L6)", () => {
    const runs: RunCall[] = [];
    captureHost(runs);
    const host = installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions, "openbsd-escalation-command": "doas -n" },
      run: (argv: string[]) => {
        runs.push({ argv });
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    plugin.validate();
    const status = runs.find((r) => r.argv.join(" ").indexOf("vmctl status") !== -1)!;
    expect(status.argv.slice(0, 3)).toEqual(["doas", "-n", "vmctl"]);
    expect(host).toBeTruthy();
  });

  // L9: a failed startup probe has two possible causes, and the old message
  // asserted the wrong one ("the escalator is unavailable") for both. The
  // message now names both and carries the escalator's own stderr.
  it("names both possible causes when the startup probe fails (L9)", () => {
    installMockHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        const eff = argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "vmctl") {
          return { stdout: "", stderr: "vmctl: connect: /var/run/vmd.sock: No such file or directory", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.init()).toThrow(/is not permitted to run vmctl as root, or vmd\(8\) is not running/);
    // The raw escalator stderr is included, so the actual cause is visible.
    expect(() => plugin.init()).toThrow(/vmd.sock/);
    // And it no longer claims to know which one it is.
    expect(() => plugin.init()).not.toThrow(/is unavailable/);
  });

  it("does not create the VM root as a side effect of validate() (L9)", () => {
    const runs: RunCall[] = [];
    const root = "/var/wsd/vms/openbsd";
    installMockHost({
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "test" && eff[1] === "-d" && eff[2] === root) {
          return { stdout: "", stderr: "", exit_code: 1 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
    expect(() => plugin.validate()).not.toThrow();
    expect(runs.some((r) => r.argv[0] === "mkdir" && r.argv.join(" ").indexOf(root) !== -1)).toBe(false);
    // The nearest existing ancestor was checked for writability instead.
    expect(runs.some((r) => r.argv.join(" ") === "test -w /var/wsd/vms")).toBe(true);
  });

  // --- network teardown -----------------------------------------------------
  //
  // The daemon's own channel to a VM is ssh(1) over the very network it is
  // isolating, so teardown has to happen on the host side of the link: the
  // tap(4) interface vmd(8) created for the VM. Bringing the guest's interface
  // down instead would be a one-way trip (re-enabling it would need the network
  // that was just cut).

  it("declares that its transport needs the network, and ifconfig", () => {
    expect((plugin as unknown as { transport_needs_network?: boolean }).transport_needs_network).toBe(true);
    expect(plugin.binaries).toContain("ifconfig");
  });

  /** ifconfig-a output for the given interface descriptions. */
  function ifconfigOutput(descriptions: Record<string, string>): string {
    const blocks: string[] = [];
    for (const iface of Object.keys(descriptions)) {
      blocks.push(
        iface + ": flags=8842<BROADCAST,RUNNING,SIMPLEX,MULTICAST> mtu 1500",
        "\tlladdr fe:e1:ba:d8:50:d1",
        "\tdescription: " + descriptions[iface],
        "\tindex 15 priority 0 llprio 3",
        "\tgroups: tap",
        "\tstatus: active",
      );
    }
    return blocks.join("\n") + "\n";
  }

  function installNetworkHost(descriptions: Record<string, string>, runs: RunCall[]) {
    return installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "ifconfig" && eff[1] === "-a") {
          return { stdout: ifconfigOutput(descriptions), stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });
  }

  it("takes the VM's host tap down and back up", () => {
    const runs: RunCall[] = [];
    installNetworkHost({ tap3: "vm6-if0-" + vmName }, runs);

    plugin.setNetwork({ native_id: vmName, vm_id: 6 }, false);
    plugin.setNetwork({ native_id: vmName, vm_id: 6 }, true);

    const ifconfigCalls = runs.filter((r) => r.argv.join(" ").indexOf("ifconfig tap3") !== -1);
    expect(ifconfigCalls.map((r) => r.argv)).toEqual([
      ["doas", "ifconfig", "tap3", "down"],
      ["doas", "ifconfig", "tap3", "up"],
    ]);
  });

  it("brings down every NIC the VM has", () => {
    const runs: RunCall[] = [];
    installNetworkHost({ tap3: "vm6-if0-" + vmName, tap4: "vm6-if1-" + vmName }, runs);

    plugin.setNetwork({ native_id: vmName, vm_id: 6 }, false);

    const touched = runs
      .map((r) => r.argv.join(" "))
      .filter((a) => a.indexOf("ifconfig tap") !== -1 && a.indexOf("-a") === -1);
    expect(touched).toEqual(["doas ifconfig tap3 down", "doas ifconfig tap4 down"]);
  });

  // vm1 vs vm10, and this VM's name vs another VM's, are exactly the collisions
  // a prefix test would get wrong — and getting it wrong cuts a live guest's
  // network.
  it("ignores taps whose description belongs to another VM", () => {
    const runs: RunCall[] = [];
    installNetworkHost({ tap1: "vm60-if0-" + vmName, tap2: "vm6-if0-other-vm" }, runs);

    expect(() => plugin.setNetwork({ native_id: vmName, vm_id: 6 }, false)).toThrow(/no host tap interface/);
    expect(runs.some((r) => r.argv.join(" ").indexOf("ifconfig tap") !== -1 && r.argv.indexOf("-a") === -1)).toBe(false);
  });

  it("asks vmctl status for the id when the handle does not carry one", () => {
    const runs: RunCall[] = [];
    installMockHost({
      binaries: plugin.binaries,
      options: { ...defaultOptions },
      run: (argv: string[]) => {
        runs.push({ argv });
        const eff = argv[0] === "doas" ? argv.slice(1) : argv;
        if (eff[0] === "vmctl" && eff[1] === "status") {
          return {
            stdout: "   ID   PID VCPUS MAXMEM CURMEM TTY OWNER NAME\n    6 12345     1   1.0G    64M ttyp3  root " + vmName + "\n",
            stderr: "",
            exit_code: 0,
          };
        }
        if (eff[0] === "ifconfig" && eff[1] === "-a") {
          return { stdout: ifconfigOutput({ tap3: "vm6-if0-" + vmName }), stderr: "", exit_code: 0 };
        }
        return { stdout: "", stderr: "", exit_code: 0 };
      },
    });

    plugin.setNetwork({ native_id: vmName }, false);

    expect(runs.some((r) => r.argv.join(" ") === "doas vmctl status")).toBe(true);
    expect(runs.some((r) => r.argv.join(" ") === "doas ifconfig tap3 down")).toBe(true);
  });
});
