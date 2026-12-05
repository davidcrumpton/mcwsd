/**
 * mock-host.test.ts
 *
 * The double is only worth having if it can fail. These tests assert that it
 * rejects an undeclared binary, that it hands out distinct IPAM addresses, and
 * that it does not return empty strings where a plugin would silently carry on.
 */

import { describe, it, expect } from "vitest";
import { buildMockHost, installMockHost } from "./mock-host";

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
});
