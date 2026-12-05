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
import * as nodeNet from "node:net";
import * as nodePath from "node:path";
import type {
  CommandResult,
  Host,
  HTTPRequestOptions,
  HTTPResponse,
  HostURLObject,
  HostURLSearchParams,
  TCPProbeResult,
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
  /**
   * The plugin's declared `net_allow` list. When supplied, host.net.tcpProbe
   * refuses a destination outside it and refuses the addresses the Go host
   * always refuses (loopback, link-local, multicast, unspecified), exactly as
   * production does.
   */
  netAllow?: string[];
  /**
   * Handler for host.net.tcpProbe. When omitted, every probe reports
   * `open: false` with reason "unreachable", so a plugin's retry loop keeps
   * looping and its deadline is what the test observes — not a silent success
   * that would hide a missing stub.
   */
  tcpProbe?: (host: string, port: number, opts?: { timeoutMs?: number }) => TCPProbeResult;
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

/** True when the string is a literal IPv4 or IPv6 address. host.net accepts
 *  nothing else: it never resolves a name, in the mock or in production. */
export function isLiteralIP(value: string): boolean {
  const v = value.trim();
  if (nodeNet.isIP(v) !== 0) return true;
  // net.isIP rejects a bracketed IPv6 literal, which a plugin may pass through
  // from a URL's hostname component.
  const bracketed = /^\[(.+)]$/.exec(v);
  return bracketed !== null && nodeNet.isIP(bracketed[1]) === 6;
}

/** The unconditional denials, mirroring netAllow.checkDestination in Go. They
 *  hold even when net_allow covers the address, because "0.0.0.0/0" is not
 *  consent to probe the daemon's own listeners or a metadata endpoint. */
export function deniedDestination(value: string): string {
  const v = value.trim().replace(/^\[(.+)]$/, "$1");
  const ip = nodeNet.isIP(v);
  if (ip === 0) return "not an IP address";
  const addr = v.toLowerCase();
  if (ip === 4) {
    const [a, b] = addr.split(".").map((n) => Number(n));
    if (a === 127) return "loopback";
    if (a === 169 && b === 254) return "link-local";
    if (a >= 224 && a <= 239) return "multicast";
    if (a === 255 && b === 255) return "broadcast";
    if (a === 0) return "unspecified";
    return "";
  }
  if (addr === "::1") return "loopback";
  if (addr === "::") return "unspecified";
  if (/^fe[89ab]/.test(addr)) return "link-local";
  if (/^ff/.test(addr)) return "multicast";
  return "";
}

/** Parse "10.0.0.0/24", "10.0.0.7" or "::1" into a range test. */
function cidrTest(entry: string): ((addr: string) => boolean) | undefined {
  const value = entry.trim();
  if (value === "") return undefined;
  const slash = value.indexOf("/");
  if (slash < 0) {
    const want = normalizeIP(value);
    if (want === "") return undefined;
    return (addr) => normalizeIP(addr) === want;
  }
  const base = normalizeIP(value.slice(0, slash));
  const bits = Number(value.slice(slash + 1));
  if (base === "" || !Number.isInteger(bits)) return undefined;
  const width = nodeNet.isIP(base) === 4 ? 32 : 128;
  if (bits < 0 || bits > width) return undefined;
  const baseNum = ipToBigInt(base);
  const one = BigInt(1);
  const mask = ((one << BigInt(bits)) - one) << BigInt(width - bits);
  return (addr) => {
    const norm = normalizeIP(addr);
    if (norm === "" || nodeNet.isIP(norm) !== nodeNet.isIP(base)) return false;
    return (ipToBigInt(norm) & mask) === (baseNum & mask);
  };
}

function normalizeIP(value: string): string {
  const v = value.trim().replace(/^\[(.+)]$/, "$1");
  return nodeNet.isIP(v) === 0 ? "" : v;
}

function ipToBigInt(addr: string): bigint {
  const buf = nodeNet.isIP(addr) === 4 ? Buffer.from(addr.split(".").map((n) => Number(n))) : ipv6Bytes(addr);
  let out = BigInt(0);
  for (const byte of buf) out = (out << BigInt(8)) | BigInt(byte);
  return out;
}

/** Expand a canonical IPv6 address to its 16 bytes. net.isIP has already
 *  validated the shape, so this only has to handle "::" compression. */
function ipv6Bytes(addr: string): Buffer {
  const [head, tail = ""] = addr.split("::");
  const left = head === "" ? [] : head.split(":");
  const right = tail === "" ? [] : tail.split(":");
  const groups = [...left, ...new Array(8 - left.length - right.length).fill("0"), ...right];
  const bytes = Buffer.alloc(16);
  groups.forEach((group, i) => {
    const n = parseInt(group === "" ? "0" : group, 16);
    bytes.writeUInt16BE(n, i * 2);
  });
  return bytes;
}

/** Resolve `net_allow` entries against the operator's options, mirroring the Go
 *  host: a declared list whose option is unset permits nothing. */
function resolveNetGate(
  entries: string[],
  options: Record<string, unknown>,
): { contains: (addr: string) => boolean } {
  const tests: Array<(addr: string) => boolean> = [];
  const addValue = (raw: string): void => {
    for (const field of raw.split(/[,\s]+/)) {
      const test = cidrTest(field);
      if (test) tests.push(test);
    }
  };
  for (const entry of entries) {
    const ref = entry.trim();
    if (ref === "") continue;
    if (ref.startsWith("$")) {
      const value = options[ref.slice(1)];
      if (typeof value === "string") addValue(value);
      continue;
    }
    addValue(ref);
  }
  return { contains: (addr) => tests.some((t) => t(addr)) };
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
  const defaultRun = (): CommandResult => ({ stdout: "", stderr: "", exit_code: 0, truncated: false });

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

  const netGate = options.netAllow ? resolveNetGate(options.netAllow, options.options ?? {}) : undefined;
  const probeImpl = options.tcpProbe;
  const tcpProbe = (host: string, port: number, opts?: { timeoutMs?: number }): TCPProbeResult => {
    if (!isLiteralIP(host)) {
      throw new Error(
        "mock-host: host.net.tcpProbe requires a literal IP address (host.net does not resolve names), got " +
          JSON.stringify(host),
      );
    }
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      throw new Error("mock-host: host.net.tcpProbe port out of range: " + String(port));
    }
    const denied = deniedDestination(host);
    if (denied !== "") {
      throw new Error("mock-host: host.net.tcpProbe refused " + host + ": " + denied);
    }
    if (netGate && !netGate.contains(host)) {
      throw new Error(
        "mock-host: host.net.tcpProbe refused " +
          host +
          ", which is outside the declared net_allow list " +
          JSON.stringify(options.netAllow),
      );
    }
    if (!probeImpl) {
      throw new Error(
        "mock-host: host.net.tcpProbe(" +
          JSON.stringify(host) +
          ", " +
          String(port) +
          ") was called but no `tcpProbe` handler was supplied to buildMockHost/installMockHost",
      );
    }
    return probeImpl(host, port, opts);
  };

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
    net: {
      tcpProbe,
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
