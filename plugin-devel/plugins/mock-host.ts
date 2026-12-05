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
 *  - pass `httpDomains: plugin.http_domains` and `host.http` applies the same
 *    host/port gate the Go host does, so "the plugin called an endpoint it
 *    never declared" fails here instead of in production;
 *  - `http` throws unless a handler is supplied, so a test that forgot to stub
 *    the API fails loudly instead of receiving an empty response;
 *  - `ipam.allocate` hands out a *distinct* address per workspace id and the
 *    same address for repeat calls with the same id, so a cross-workspace
 *    address collision is visible instead of being masked by one constant;
 *  - `fetch` returns a plausible host path rather than "", so a plugin that
 *    blindly hands it to `cp` does not silently "succeed";
 *  - `env` reads from a supplied map, so credential paths (e.g. the proxmox
 *    API token) can actually be exercised.
 *
 * host.url / host.path / host.crypto are real implementations backed by Node's
 * modules, with Go-compatible semantics where the two differ (see queryEscape),
 * so a plugin test asserts the same strings production produces.
 */

import { vi } from "vitest";
import * as nodeCrypto from "node:crypto";
import * as nodePath from "node:path";
import type {
  CommandResult,
  Host,
  HTTPRequestOptions,
  HTTPResponse,
  HostURLObject,
  HostURLSearchParams,
} from "../types/mcwsd-runtime";

export interface MockHostOptions {
  options?: Record<string, unknown>;
  /**
   * The plugin's declared `binaries` allow-list. When supplied, `host.run`
   * throws if argv[0] is not in it. Defaults to no enforcement (undefined),
   * which is only appropriate for tests that are not about the allow-list.
   */
  binaries?: string[];
  run?: (argv: string[], opts?: { stdin?: string; input?: string }) => CommandResult;
  /**
   * The plugin's declared `http_domains`. When supplied, host.http refuses a
   * request whose host/port is not allowed, exactly as the Go host does.
   */
  httpDomains?: string[];
  /** Handler for host.http. When omitted, every host.http call throws. */
  http?: (opts: HTTPRequestOptions) => HTTPResponse;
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

/**
 * queryEscape mirrors Go's url.QueryEscape, which is what host.url.encode does
 * in production: alphanumerics and -_.~ pass through, a space becomes "+", and
 * everything else is percent-encoded. encodeURIComponent is NOT equivalent — it
 * leaves !*'() alone — so using it here would let a test pass on a URL that
 * production encodes differently.
 */
export function queryEscape(s: string): string {
  let out = "";
  for (const byte of Buffer.from(s, "utf8")) {
    const c = String.fromCharCode(byte);
    if (/[A-Za-z0-9\-_.~]/.test(c)) {
      out += c;
    } else if (byte === 0x20) {
      out += "+";
    } else {
      out += "%" + (byte < 16 ? "0" : "") + byte.toString(16).toUpperCase();
    }
  }
  return out;
}

/** Resolve `http_domains` entries to host/port sets, mirroring the Go host. */
function resolveHTTPGate(
  domains: string[],
  options: Record<string, unknown>,
): { hosts: Set<string>; ports: Set<string> } {
  const hosts = new Set<string>();
  const ports = new Set<string>();
  const addTarget = (raw: string): void => {
    const value = raw.trim();
    if (value === "") return;
    let host = "";
    let port = "";
    try {
      const u = new URL(value);
      host = u.hostname.toLowerCase();
      port = u.port !== "" ? u.port : u.protocol === "http:" ? "80" : "443";
    } catch {
      const colon = value.lastIndexOf(":");
      if (colon > 0) {
        host = value.slice(0, colon).toLowerCase();
        port = value.slice(colon + 1);
      } else {
        host = value.toLowerCase();
        port = "443";
      }
    }
    if (host !== "") {
      hosts.add(host);
      ports.add(port);
    }
  };

  for (const entry of domains) {
    const ref = entry.trim();
    if (ref === "") continue;
    if (ref.startsWith("$")) {
      const value = options[ref.slice(1)];
      if (typeof value === "string") addTarget(value);
      continue;
    }
    if (/:\d+$/.test(ref)) {
      addTarget(ref);
    } else {
      hosts.add(ref.toLowerCase());
      ports.add("80");
      ports.add("443");
    }
  }
  return { hosts, ports };
}

function urlObject(u: URL): HostURLObject {
  const searchParams: HostURLSearchParams = {
    get: (name) => u.searchParams.get(name),
    getAll: (name) => u.searchParams.getAll(name),
    has: (name) => u.searchParams.has(name),
    keys: () => Array.from(new Set(Array.from(u.searchParams.keys()))),
    set: (name, value) => u.searchParams.set(name, value),
    append: (name, value) => u.searchParams.append(name, value),
    delete: (name) => u.searchParams.delete(name),
    toString: () => u.searchParams.toString(),
    get size() {
      return new Set(Array.from(u.searchParams.keys())).size;
    },
  };
  return {
    href: u.href,
    origin: u.origin === "null" ? "" : u.origin,
    protocol: u.protocol,
    username: u.username,
    password: u.password,
    host: u.host,
    hostname: u.hostname,
    port: u.port,
    pathname: u.pathname === "" ? "/" : u.pathname,
    search: u.search,
    hash: u.hash,
    searchParams,
    toString: () => u.href,
  };
}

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

  const gate = options.httpDomains
    ? resolveHTTPGate(options.httpDomains, options.options ?? {})
    : undefined;
  const httpImpl = options.http;
  const httpRequest = (opts: HTTPRequestOptions): HTTPResponse => {
    if (!httpImpl) {
      throw new Error(
        "mock-host: host.http was called but no `http` handler was supplied to buildMockHost/installMockHost",
      );
    }
    if (gate) {
      let u: URL;
      try {
        u = new URL(opts.url);
      } catch {
        throw new Error("mock-host: host.http given an invalid URL " + JSON.stringify(opts.url));
      }
      if (!gate.hosts.has(u.hostname.toLowerCase())) {
        throw new Error(
          "mock-host: host.http refused undeclared host " +
            JSON.stringify(u.hostname) +
            "; declared: " +
            JSON.stringify(options.httpDomains),
        );
      }
      const port = u.port !== "" ? u.port : u.protocol === "http:" ? "80" : "443";
      if (!gate.ports.has(port)) {
        throw new Error("mock-host: host.http refused port " + port + " on " + JSON.stringify(u.hostname));
      }
    }
    return httpImpl(opts);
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
    http: {
      request: httpRequest,
      get: (url, headers) => httpRequest({ url, method: "GET", headers }),
      head: (url, headers) => httpRequest({ url, method: "HEAD", headers }),
      options: (url, headers) => httpRequest({ url, method: "OPTIONS", headers }),
      delete: (url, headers) => httpRequest({ url, method: "DELETE", headers }),
      post: (url, headers, body) => httpRequest({ url, method: "POST", headers, body }),
      put: (url, headers, body) => httpRequest({ url, method: "PUT", headers, body }),
      patch: (url, headers, body) => httpRequest({ url, method: "PATCH", headers, body }),
    },
    url: {
      parse: (href, base) => urlObject(new URL(href, base)),
      canParse: (href, base) => {
        try {
          new URL(href, base);
          return true;
        } catch {
          return false;
        }
      },
      resolve: (base, relative) => new URL(relative, base).href,
      searchParams: (init) => urlObject(new URL("https://x/?" + init.replace(/^\?/, ""))).searchParams,
      encode: queryEscape,
      decode: (s) => decodeURIComponent(s.replace(/\+/g, " ")),
      buildQuery: (pairs) =>
        pairs
          .filter((p) => p.length === 2)
          .map((p) => queryEscape(p[0]) + "=" + queryEscape(p[1]))
          .join("&"),
    },
    path: {
      join: (...parts) => nodePath.join(...parts),
      dirname: (p) => nodePath.dirname(p),
      basename: (p) => nodePath.basename(p),
      extname: (p) => nodePath.extname(p),
      normalize: (p) => nodePath.normalize(p),
      resolve: (...parts) => nodePath.resolve(...parts),
      isAbs: (p) => nodePath.isAbsolute(p),
    },
    crypto: {
      randomBytes: (n) => nodeCrypto.randomBytes(n).toString("hex"),
      sha256: (data) => nodeCrypto.createHash("sha256").update(data, "utf8").digest("hex"),
      sha512: (data) => nodeCrypto.createHash("sha512").update(data, "utf8").digest("hex"),
      hmacSha256: (key, data) =>
        nodeCrypto.createHmac("sha256", key).update(data, "utf8").digest("hex"),
      base64Encode: (data) => Buffer.from(data, "utf8").toString("base64"),
      base64Decode: (data) => Buffer.from(data, "base64").toString("utf8"),
      base64UrlEncode: (data) => Buffer.from(data, "utf8").toString("base64url"),
      base64UrlDecode: (data) => Buffer.from(data, "base64url").toString("utf8"),
    },
  };
}

export function installMockHost(options?: MockHostOptions): Host {
  const mockHost = buildMockHost(options);
  // @ts-expect-error — injecting the goja host global for plugin tests
  globalThis.host = mockHost;
  return mockHost;
}
