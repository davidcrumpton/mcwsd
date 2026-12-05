/**
 * mock-host.test.ts
 *
 * The double is only worth having if it can fail. These tests assert that it
 * rejects an undeclared binary, that it hands out distinct IPAM addresses, and
 * that it does not return empty strings where a plugin would silently carry on.
 */

import { describe, it, expect } from "vitest";
import { buildMockHost, installMockHost, queryEscape } from "./mock-host";

describe("mock-host", () => {
  it("throws when a plugin runs a binary it did not declare", () => {
    const host = buildMockHost({ binaries: ["jail", "jexec"] });
    expect(() => host.run(["jail", "-c"])).not.toThrow();
    expect(() => host.run(["rm", "-rf", "/x"])).toThrow(/undeclared binary "rm"/);
  });

  it("enforces the allow-list for an empty argv too", () => {
    const host = buildMockHost({ binaries: ["jail"] });
    expect(() => host.run([])).toThrow(/undeclared binary/);
  });

  it("does not enforce an allow-list when none is supplied", () => {
    const host = buildMockHost();
    expect(() => host.run(["anything"])).not.toThrow();
  });

  it("allocates a distinct address per workspace id", () => {
    const host = buildMockHost();
    const a = host.ipam.allocate("ws-aaaa");
    const b = host.ipam.allocate("ws-bbbb");
    expect(a).not.toBe(b);
    // Same id, same address: real IPAM is stable, so recover/destroy match.
    expect(host.ipam.allocate("ws-aaaa")).toBe(a);
  });

  it("lets a test supply its own allocation, including a collision", () => {
    const host = buildMockHost({ allocate: () => "192.168.1.10/24" });
    expect(host.ipam.allocate("ws-aaaa")).toBe(host.ipam.allocate("ws-bbbb"));
  });

  it("returns a non-empty path from fetch by default", () => {
    const host = buildMockHost();
    expect(host.fetch("https://example.invalid/base.tar.xz")).not.toBe("");
  });

  it("reads env from a supplied map and returns '' for anything else", () => {
    const host = buildMockHost({ env: { PVE_TOKEN: "secret-value" } });
    expect(host.env("PVE_TOKEN")).toBe("secret-value");
    expect(host.env("NOT_SET")).toBe("");
  });

  it("installs itself as the host global", () => {
    const host = installMockHost({ binaries: ["ls"] });
    expect((globalThis as unknown as { host: unknown }).host).toBe(host);
  });

  it("throws from host.http when no handler is supplied", () => {
    const host = buildMockHost();
    expect(() => host.http.get("https://api.example/x")).toThrow(/no `http` handler/);
  });

  it("enforces http_domains, including the port", () => {
    const host = buildMockHost({
      httpDomains: ["api.example"],
      http: () => ({ status: 200, headers: {}, body: "ok" }),
    });
    expect(host.http.get("https://api.example/x").body).toBe("ok");
    expect(() => host.http.get("https://evil.example/x")).toThrow(/undeclared host/);
    expect(() => host.http.get("https://api.example:8080/x")).toThrow(/refused port 8080/);
  });

  it("resolves a $flag http_domains entry from the option values", () => {
    const host = buildMockHost({
      options: { "api-url": "https://pve.example:8006" },
      httpDomains: ["$api-url"],
      http: () => ({ status: 200, headers: {}, body: "ok" }),
    });
    expect(host.http.get("https://pve.example:8006/api2/json").status).toBe(200);
    // The scheme default is not granted when the option names :8006.
    expect(() => host.http.get("https://pve.example/api2/json")).toThrow(/refused port 443/);
  });

  it("throws from host.net.tcpProbe when no handler is supplied", () => {
    const host = buildMockHost();
    expect(() => host.net.tcpProbe("10.0.0.5", 22)).toThrow(/no `tcpProbe` handler/);
  });

  it("refuses a hostname, because host.net does not resolve names", () => {
    const host = buildMockHost({ tcpProbe: () => ({ open: true, address: "", elapsedMs: 0, reason: "" }) });
    expect(() => host.net.tcpProbe("guest.example", 22)).toThrow(/literal IP address/);
    expect(() => host.net.tcpProbe("10.0.0.5", 22)).not.toThrow();
    expect(() => host.net.tcpProbe("fd00::5", 22)).not.toThrow();
  });

  it("refuses the destinations the Go host always refuses", () => {
    const host = buildMockHost({ tcpProbe: () => ({ open: true, address: "", elapsedMs: 0, reason: "" }) });
    for (const addr of ["127.0.0.1", "127.9.9.9", "::1", "169.254.169.254", "fe80::1", "224.0.0.1", "0.0.0.0"]) {
      expect(() => host.net.tcpProbe(addr, 22)).toThrow(/refused/);
    }
    expect(() => host.net.tcpProbe("203.0.113.9", 22)).not.toThrow();
  });

  it("enforces net_allow, including a $flag entry", () => {
    const host = buildMockHost({
      options: { pool: "10.20.0.0/24, 192.168.5.0/24" },
      netAllow: ["$pool"],
      tcpProbe: () => ({ open: true, address: "", elapsedMs: 0, reason: "" }),
    });
    expect(host.net.tcpProbe("10.20.0.7", 22).open).toBe(true);
    expect(host.net.tcpProbe("192.168.5.9", 22).open).toBe(true);
    expect(() => host.net.tcpProbe("8.8.8.8", 53)).toThrow(/outside the declared net_allow list/);
  });

  it("permits nothing when a declared net_allow option is unset", () => {
    const host = buildMockHost({
      options: { pool: "" },
      netAllow: ["$pool"],
      tcpProbe: () => ({ open: true, address: "", elapsedMs: 0, reason: "" }),
    });
    expect(() => host.net.tcpProbe("10.20.0.7", 22)).toThrow(/outside the declared net_allow list/);
  });

  it("queryEscape matches Go's url.QueryEscape, not encodeURIComponent", () => {
    // A space is "+" and "!" is escaped; encodeURIComponent would leave "!".
    expect(queryEscape("a b")).toBe("a+b");
    expect(queryEscape("a!b")).toBe("a%21b");
    expect(queryEscape("~-_.A9")).toBe("~-_.A9");
    expect(queryEscape("x&y=z")).toBe("x%26y%3Dz");
  });
});
