package script

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/spf13/pflag"
)

// netCall builds a callState whose host.net policy comes from a manifest that
// narrows to the given net_allow entries, resolved against the "pool" option
// the way a real plugin references an operator value.
func netCall(t *testing.T, netAllow []string, pool string) *callState {
	t.Helper()
	r := &Runtime{Name: "nettest", NetAllow: netAllow}
	return &callState{
		ctx: context.Background(),
		net: resolveNetAllow(r, map[string]interface{}{"pool": pool}),
	}
}

func TestNetGateCIDRAndOptionReference(t *testing.T) {
	// A "$flag" entry resolves to whatever the operator configured, including a
	// comma-separated list of networks.
	c := netCall(t, []string{"$pool"}, "10.20.0.0/24, 192.168.5.0/24")
	for _, addr := range []string{"10.20.0.7", "192.168.5.9"} {
		if err := c.net.checkDestination(net.ParseIP(addr)); err != nil {
			t.Fatalf("%s should be allowed: %v", addr, err)
		}
	}
	for _, addr := range []string{"10.21.0.7", "8.8.8.8"} {
		if err := c.net.checkDestination(net.ParseIP(addr)); err == nil {
			t.Fatalf("%s should be refused", addr)
		}
	}
}

func TestNetGateUnsetOptionFailsClosed(t *testing.T) {
	// The option is unset, so the plugin declared a policy that resolves to no
	// networks at all: every destination is refused.
	for _, value := range []string{"", "   ", "not-a-cidr"} {
		c := netCall(t, []string{"$pool"}, value)
		if c.net.unrestricted {
			t.Fatalf("pool %q should not leave the policy unrestricted", value)
		}
		if err := c.net.checkDestination(net.ParseIP("10.20.0.7")); err == nil {
			t.Fatalf("pool %q should refuse 10.20.0.7", value)
		}
	}
}

func TestNetGateLiteralEntries(t *testing.T) {
	// A bare address is treated as a single-host network, and an entry with host
	// bits set ("10.20.0.99/24") is normalized to its network so it behaves the
	// way it reads rather than allowing only one host.
	c := netCall(t, []string{"10.20.0.99/24", "172.16.4.4"}, "")
	for _, addr := range []string{"10.20.0.1", "10.20.0.250", "172.16.4.4"} {
		if err := c.net.checkDestination(net.ParseIP(addr)); err != nil {
			t.Fatalf("%s should be allowed: %v", addr, err)
		}
	}
	if err := c.net.checkDestination(net.ParseIP("172.16.4.5")); err == nil {
		t.Fatal("a bare address must allow only itself")
	}
}

func TestNetGateRefusesHostileDestinations(t *testing.T) {
	// Even a plugin that declares the whole IPv4 space may not probe the
	// daemon's own listeners or a cloud metadata endpoint: "0.0.0.0/0" is not
	// consent to port-scan localhost.
	c := netCall(t, []string{"0.0.0.0/0", "::/0"}, "")
	for _, addr := range []string{
		"127.0.0.1",       // loopback
		"127.9.9.9",       // the rest of the loopback /8
		"::1",             // IPv6 loopback
		"169.254.169.254", // cloud metadata, link-local unicast
		"fe80::1",         // IPv6 link-local
		"0.0.0.0",         // unspecified
		"::",              // IPv6 unspecified
		"224.0.0.1",       // multicast
		"ff02::1",         // IPv6 multicast
		"255.255.255.255", // broadcast
	} {
		if err := c.net.checkDestination(net.ParseIP(addr)); err == nil {
			t.Fatalf("%s must be refused regardless of net_allow", addr)
		}
	}
	// An ordinary address is still fine under the same policy.
	if err := c.net.checkDestination(net.ParseIP("203.0.113.9")); err != nil {
		t.Fatalf("203.0.113.9 should be allowed: %v", err)
	}
}

func TestNetGateAbsentPolicyAllowsUnicastOnly(t *testing.T) {
	// No net_allow declared: the unconditional denials still apply.
	c := &callState{ctx: context.Background()}
	if err := c.netAllowPolicy().checkDestination(net.ParseIP("203.0.113.9")); err != nil {
		t.Fatalf("an undeclared policy should still allow unicast: %v", err)
	}
	if err := c.netAllowPolicy().checkDestination(net.ParseIP("127.0.0.1")); err == nil {
		t.Fatal("an undeclared policy must still refuse loopback")
	}
}

func TestValidateNetManifest(t *testing.T) {
	opts := []Option{{Flag: "pool", Type: "string"}}

	bad := []*Runtime{
		{Name: "p", NetAllow: []string{"$nope"}, Options: opts},
		{Name: "p", NetAllow: []string{"10.0.0.0/33"}, Options: opts},
		{Name: "p", NetAllow: []string{"example.com"}, Options: opts},
		{Name: "p", NetAllow: []string{""}, Options: opts},
	}
	for _, r := range bad {
		if err := r.validateNetManifest(); err == nil {
			t.Fatalf("manifest %+v should be rejected", r)
		}
	}

	good := &Runtime{
		Name:     "p",
		Options:  opts,
		NetAllow: []string{"$pool", "100.64.0.0/10", "10.20.0.7"},
	}
	if err := good.validateNetManifest(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
}

func TestTCPProbeReportsOpenAndRefused(t *testing.T) {
	// dialProbe is the network half of tcpProbe, split out so it can be tested
	// against a loopback listener that the gate itself refuses.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	_, reason, open, err := dialProbe(context.Background(), ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !open || reason != "" {
		t.Fatalf("expected the listener to be open, got open=%v reason=%q", open, reason)
	}

	// The same port after the listener closes: a probe result, not an error.
	addr := ln.Addr().String()
	ln.Close()
	_, reason, open, err = dialProbe(context.Background(), addr, time.Second)
	if err != nil {
		t.Fatalf("a refused connect must not be an error: %v", err)
	}
	if open {
		t.Fatal("expected the closed port to report open=false")
	}
	if reason != "refused" {
		t.Fatalf("reason = %q, want %q", reason, "refused")
	}
}

func TestTCPProbeCancellationIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// TEST-NET-1 is guaranteed unroutable; with an already-cancelled context the
	// dial returns immediately.
	if _, _, _, err := dialProbe(ctx, "192.0.2.1:22", time.Second); err == nil {
		t.Fatal("a cancelled call must surface an error, not a probe result")
	}
}

func TestNetProbeTimeout(t *testing.T) {
	if got, _ := netProbeTimeout(nil); got != netDefaultProbeTimeout {
		t.Fatalf("default = %v", got)
	}
	// A JS number computed with arithmetic arrives as float64.
	if got, _ := netProbeTimeout(map[string]interface{}{"timeoutMs": float64(1500)}); got != 1500*time.Millisecond {
		t.Fatalf("float64 timeoutMs = %v", got)
	}
	if got, _ := netProbeTimeout(map[string]interface{}{"timeoutMs": int64(2000)}); got != 2*time.Second {
		t.Fatalf("int64 timeoutMs = %v", got)
	}
	// Zero or negative falls back to the default rather than disabling the bound.
	if got, _ := netProbeTimeout(map[string]interface{}{"timeoutMs": int64(0)}); got != netDefaultProbeTimeout {
		t.Fatalf("zero timeoutMs = %v", got)
	}
	// An absurd value is clamped, not honoured.
	if got, _ := netProbeTimeout(map[string]interface{}{"timeoutMs": int64(3_600_000)}); got != netMaxProbeTimeout {
		t.Fatalf("clamped timeoutMs = %v", got)
	}
	if _, err := netProbeTimeout(map[string]interface{}{"timeoutMs": "soon"}); err == nil {
		t.Fatal("a non-numeric timeoutMs should be an error")
	}
}

// netNamespacePluginJS exercises host.net from inside a real goja VM, including
// the gate, which the unit tests above only reach through Go.
const netNamespacePluginJS = `
module.exports = {
  name: "netns",
  description: "namespace probe",
  version: "0.0.0",
  os: "linux",
  isolation: "container",
  binaries: [],
  net_allow: ["$pool"],
  options: [{ flag: "pool", type: "string", default: "", usage: "CIDR the plugin may probe" }],

  provision: function (spec) {
    var allowed = host.net.tcpProbe(spec.ip4_address, 22, { timeoutMs: 1500 });
    var denied = "none";
    try {
      host.net.tcpProbe("127.0.0.1", 22);
    } catch (e) {
      denied = String(e.message).indexOf("loopback") >= 0 ? "loopback" : "other";
    }
    var outOfPolicy = "none";
    try {
      host.net.tcpProbe("8.8.8.8", 53);
    } catch (e) {
      outOfPolicy = "refused";
    }
    var byName = "none";
    try {
      host.net.tcpProbe("localhost", 22);
    } catch (e) {
      byName = "refused";
    }
    return {
      native_id: String(allowed.open) + "/" + allowed.reason + "/" + allowed.address,
      work_dir: denied,
      username: outOfPolicy + "+" + byName,
      privilege: "root",
    };
  },
  execArgs: function () { return ["true"]; },
  destroy: function () {},
  destroyByID: function () {},
};
`

func TestHostNetThroughGoja(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "netns.js")
	if err := os.WriteFile(path, []byte(netNamespacePluginJS), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	// A closed port on a documentation address inside the allowed range: the
	// probe is permitted by the gate and fails at the network, which is the
	// result a polling loop expects.
	fs := pflag.NewFlagSet("d", pflag.ContinueOnError)
	vals, err := BindFlags(fs, r.Options)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse([]string{"--pool", "192.0.2.0/24"}); err != nil {
		t.Fatal(err)
	}
	p, err := r.NewProvisioner(vals)
	if err != nil {
		t.Fatal(err)
	}

	handle, err := p.Provision(context.Background(), runtime.ProvisionSpec{
		WorkspaceID: "ws-1",
		WorkDir:     "/workspace/repo",
		IP4Address:  "192.0.2.10",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}

	parts := strings.SplitN(handle.NativeID, "/", 3)
	if len(parts) != 3 {
		t.Fatalf("native_id = %q", handle.NativeID)
	}
	if parts[0] != "false" {
		t.Fatalf("expected open=false for an unroutable probe, got %q", handle.NativeID)
	}
	if parts[1] == "" {
		t.Fatalf("expected a failure reason, got %q", handle.NativeID)
	}
	if parts[2] != "192.0.2.10:"+strconv.Itoa(22) {
		t.Fatalf("address = %q", parts[2])
	}
	if handle.WorkDir != "loopback" {
		t.Fatalf("loopback denial = %q", handle.WorkDir)
	}
	if handle.Username != "refused+refused" {
		t.Fatalf("out-of-policy and hostname probes = %q", handle.Username)
	}
}
