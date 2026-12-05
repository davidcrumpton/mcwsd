/**
 * mock-host.ts — test double for the mcwsd runtime plugin host global.
 * Injected as globalThis.host before each test via installMockHost.
 *
 * The double is deliberately strict where a permissive default would hide a
 * defect:
 *
 *  - pass `binaries: plugin.binaries` and `host.run` throws for any argv[0] the
 *    plugin did not declare, so "the plugin ran a binary it does not list" is a
 *    test failure rather than a silent success;
 *  - `ipam.allocate` hands out a *distinct* address per workspace id and the
 *    same address for repeat calls with the same id, so a cross-workspace
 *    address collision is visible instead of being masked by one constant;
 *  - `fetch` returns a plausible host path rather than "", so a plugin that
 *    blindly hands it to `cp` does not silently "succeed";
 *  - `env` reads from a supplied map, so credential paths (e.g. the proxmox
 *    API token) can actually be exercised.
 */

import { vi } from "vitest";
import type { CommandResult, Host } from "../types/mcwsd-runtime";

export interface MockHostOptions {
  options?: Record<string, unknown>;
  /**
   * The plugin's declared `binaries` allow-list. When supplied, `host.run`
   * throws if argv[0] is not in it. Defaults to no enforcement (undefined),
   * which is only appropriate for tests that are not about the allow-list.
   */
  binaries?: string[];
  run?: (argv: string[], opts?: { stdin?: string; input?: string }) => CommandResult;
  /** Override the per-workspace address allocation. */
  allocate?: (id: string) => string;
  /** Body returned by host.fetch. Defaults to a plausible archive path. */
  fetch?: string;
  /** Environment visible to host.env. Unlisted keys read as "". */
  env?: Record<string, string>;
  gateway?: string;
  network?: string;
}

const DEFAULT_FETCH = "/var/wsd/cache/base-template.tar.xz";

export function buildMockHost(options: MockHostOptions = {}): Host {
  const defaultRun = (): CommandResult => ({ stdout: "", stderr: "", exit_code: 0 });

  const binaries = options.binaries;
  const allowed: Record<string, boolean> = {};
  if (binaries) {
    for (const b of binaries) {
      allowed[b] = true;
    }
  }

  const runImpl = options.run ?? defaultRun;
  const run = (argv: string[], opts?: { stdin?: string; input?: string }): CommandResult => {
    if (binaries) {
      const bin = argv.length > 0 ? argv[0] : "";
      if (!allowed[bin]) {
        throw new Error(
          "mock-host: plugin ran undeclared binary " +
            JSON.stringify(bin) +
            " (argv: " +
            JSON.stringify(argv) +
            "); declared: " +
            JSON.stringify(binaries),
        );
      }
    }
    return runImpl(argv, opts);
  };

  // Distinct, stable address per workspace id: two ids never share one, and a
  // repeat call for the same id returns the same address (as real IPAM does).
  const assigned: Record<string, string> = {};
  let nextOctet = 10;
  const allocate = vi.fn((id: string): string => {
    if (options.allocate) {
      return options.allocate(id);
    }
    const key = id === undefined ? "" : String(id);
    if (assigned[key]) {
      return assigned[key];
    }
    if (nextOctet > 254) {
      nextOctet = 10;
    }
    const addr = "192.168.1." + nextOctet + "/24";
    nextOctet++;
    assigned[key] = addr;
    return addr;
  });

  const envMap = options.env ?? {};
  const fetchBody = options.fetch === undefined ? DEFAULT_FETCH : options.fetch;

  return {
    run,
    sleep: vi.fn(() => {}),
    log: vi.fn(() => {}),
    env: vi.fn((key: string) => (envMap[key] === undefined ? "" : envMap[key])),
    onFail: vi.fn(() => {}),
    options: options.options ?? {},
    ipam: {
      allocate,
      release: vi.fn(() => {}),
      reserve: vi.fn(() => {}),
      gateway: vi.fn(() => options.gateway ?? "192.168.1.1"),
      network: vi.fn(() => options.network ?? "192.168.1.0/24"),
    },
    fetch: vi.fn(() => fetchBody),
    fs: {
      write: vi.fn(() => {}),
      read: vi.fn(() => ""),
    },
  };
}

export function installMockHost(options?: MockHostOptions): Host {
  const mockHost = buildMockHost(options);
  // @ts-expect-error — injecting the goja host global for plugin tests
  globalThis.host = mockHost;
  return mockHost;
}
