// host_net.go
//
// host.net: an in-process TCP reachability probe for runtime plugins.
//
// Two plugins waited for a guest to boot by running nc(1):
//
//	host.run(["nc", "-z", "-w", "3", ip, "22"])
//
// That is three problems in one line. nc is not installed by default on every
// supported host (a Debian minimal image ships neither netcat-openbsd nor
// netcat-traditional), the flags differ between the BSD, OpenBSD, nmap-ncat and
// BusyBox implementations (-z is absent from some, -w takes seconds in most and
// milliseconds in one), and the exit code conflates "refused" with "not
// allowed" with "binary missing". A plugin that reads only exit_code cannot
// tell a booting guest from a typo in its own binaries list.
//
// host.net.tcpProbe replaces it with a single gated path. It connects, closes,
// and exchanges no bytes in either direction: it is a reachability check, not a
// channel. That distinction is what the policy is built around.
//
// The gate is deliberately different from host.http's. host.http carries data,
// so an allow-listed host is a place a plugin can *send* something, and the
// allow-list must name it. A probe can only ask "is something listening here?",
// and the addresses a plugin legitimately probes are the ones the daemon itself
// just handed out: an IPAM allocation, a vmd(8) local-interface address derived
// from a VM id, an address Proxmox reported for a container it just created.
// None of those are statically declarable, so the gate cannot be "list every
// destination" without breaking the plugins it exists to serve. Instead:
//
//   - the destination must be a literal IP address (no DNS: resolution is a
//     network round trip to an attacker-chosen server, and every caller here
//     already has an address in hand);
//   - loopback, link-local, multicast, unspecified and broadcast destinations
//     are refused unconditionally, so a probe cannot map the daemon's own
//     listeners or reach a cloud metadata endpoint on 169.254.169.254;
//   - an optional `net_allow` CIDR list narrows it further, and every plugin
//     that can name its addresses does.
package script

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// netDefaultProbeTimeout matches the "-w 3" the plugins passed to nc(1).
	netDefaultProbeTimeout = 3 * time.Second

	// netMaxProbeTimeout caps a plugin-requested timeout. A probe holds the
	// plugin VM and a socket; a two-minute connect attempt is a bug, not a use
	// case, and the callers poll in a loop with their own deadline anyway.
	netMaxProbeTimeout = 30 * time.Second

	// netMinPort and netMaxPort bound the port argument.
	netMinPort = 1
	netMaxPort = 65535
)

// netAllow is the resolved destination policy for one plugin, computed once
// from the manifest and the operator's option values.
type netAllow struct {
	// cidrs are the permitted destination networks. An empty slice with
	// unrestricted true means "any address that is not denied outright".
	cidrs []*net.IPNet

	// unrestricted records that the plugin declared no net_allow list at all,
	// so only the unconditional denials apply. A declared list whose option is
	// unset is not unrestricted: it permits nothing.
	unrestricted bool
}

// validateNetManifest checks a plugin's net_allow declarations at load time, so
// a typo is a startup error instead of a probe that fails closed mid-provision.
func (r *Runtime) validateNetManifest() error {
	declared := make(map[string]bool, len(r.Options))
	for _, o := range r.Options {
		declared[o.Flag] = true
	}
	for _, ref := range r.NetAllow {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return fmt.Errorf("plugin %s: net_allow contains an empty entry", r.Name)
		}
		flag, isRef := strings.CutPrefix(ref, "$")
		if isRef {
			if !declared[flag] {
				return fmt.Errorf(
					"plugin %s: net_allow entry %q references option %q, which the plugin does not declare",
					r.Name, ref, flag,
				)
			}
			continue
		}
		if _, _, err := net.ParseCIDR(ref); err != nil {
			if net.ParseIP(ref) == nil {
				return fmt.Errorf(
					"plugin %s: net_allow entry %q is not a CIDR (10.0.0.0/24) or an IP address",
					r.Name, ref,
				)
			}
		}
	}
	return nil
}

// resolveNetAllow turns the manifest list plus the operator's option values into
// the policy a call is checked against. An option that is unset contributes
// nothing, which fails closed: a plugin that declared net_allow but whose option
// is empty is left with no permitted destination, not with all of them.
func resolveNetAllow(r *Runtime, options map[string]interface{}) *netAllow {
	allow := &netAllow{}
	declared := 0
	for _, ref := range r.NetAllow {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		declared++
		if flag, ok := strings.CutPrefix(ref, "$"); ok {
			raw, _ := options[flag].(string)
			for _, field := range splitCIDRList(raw) {
				allow.add(field)
			}
			continue
		}
		allow.add(ref)
	}
	allow.unrestricted = declared == 0
	return allow
}

// splitCIDRList accepts the separators an operator is likely to type in a
// single option value: commas, spaces, and the newlines of a YAML list folded
// into a string.
func splitCIDRList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// add records one CIDR or bare address. Anything unparseable is skipped: the
// manifest validator already rejected literal junk, so a bad entry here came
// from an option value, and an operator typo must not widen the policy.
func (a *netAllow) add(entry string) {
	if ip, network, err := net.ParseCIDR(entry); err == nil {
		// Normalize to the network address so a host-bits entry ("10.0.0.5/24")
		// behaves the way it reads.
		network.IP = ip.Mask(network.Mask)
		a.cidrs = append(a.cidrs, network)
		return
	}
	if ip := net.ParseIP(entry); ip != nil {
		bits := 128
		if v4 := ip.To4(); v4 != nil {
			ip, bits = v4, 32
		}
		a.cidrs = append(a.cidrs, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
}

// checkDestination applies the policy to one literal address. The unconditional
// denials come first: they hold even for a plugin that declared a net_allow
// entry covering them, because "the operator wrote 0.0.0.0/0" is not consent to
// port-scan the daemon host.
func (a *netAllow) checkDestination(ip net.IP) error {
	if ip.IsLoopback() {
		return fmt.Errorf("destination %s is a loopback address; host.net will not probe the daemon's own host", ip)
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("destination %s is a link-local address (this covers the cloud metadata endpoints)", ip)
	}
	if ip.IsMulticast() {
		return fmt.Errorf("destination %s is a multicast address", ip)
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("destination %s is the unspecified address", ip)
	}
	if ip.Equal(net.IPv4bcast) {
		return fmt.Errorf("destination %s is the broadcast address", ip)
	}
	if a == nil || a.unrestricted {
		return nil
	}
	for _, network := range a.cidrs {
		if network.Contains(ip) {
			return nil
		}
	}
	return fmt.Errorf("destination %s is outside this plugin's net_allow list", ip)
}

// netNamespace builds the host.net object handed to a plugin.
func (c *callState) netNamespace() map[string]interface{} {
	return map[string]interface{}{
		// tcpProbe(host, port [, opts]) -> {open, address, elapsedMs, reason}
		//
		// host must be a literal IP address. A refused, timed-out or
		// unreachable destination is a result with open:false, not an error:
		// the callers poll in a loop, and a booting guest is the normal case.
		// Only a policy violation, a malformed argument or a cancelled call is
		// thrown.
		"tcpProbe": func(host string, port int, opts map[string]interface{}) (map[string]interface{}, error) {
			return c.tcpProbe(host, port, opts)
		},
	}
}

// dialProbeHook is the connect implementation tcpProbe uses. It exists as a
// variable so a lifecycle test can drive the readiness stage of a deployed
// plugin without a guest actually listening on the derived address; production
// never reassigns it.
var dialProbeHook = dialProbe

// tcpProbe is the single gated path behind host.net.tcpProbe.
func (c *callState) tcpProbe(host string, port int, opts map[string]interface{}) (map[string]interface{}, error) {
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return nil, fmt.Errorf("tcpProbe: %q is not a literal IP address (host.net does not resolve names)", host)
	}
	if port < netMinPort || port > netMaxPort {
		return nil, fmt.Errorf("tcpProbe: port %d is out of range (%d-%d)", port, netMinPort, netMaxPort)
	}
	if err := c.netAllowPolicy().checkDestination(ip); err != nil {
		return nil, fmt.Errorf("tcpProbe: %w", err)
	}
	timeout, err := netProbeTimeout(opts)
	if err != nil {
		return nil, err
	}

	address := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	elapsed, reason, open, err := dialProbeHook(c.requestContext(), address, timeout)
	if err != nil {
		// A cancelled call is not a probe result; surface it so the plugin's
		// loop unwinds instead of spinning against a dead context.
		return nil, fmt.Errorf("tcpProbe: %w", err)
	}
	return map[string]interface{}{
		"open":      open,
		"address":   address,
		"elapsedMs": elapsed.Milliseconds(),
		"reason":    reason,
	}, nil
}

// dialProbe performs the connect-and-close that host.net.tcpProbe is. It is
// separated from the gate so the network behaviour can be tested against a
// loopback listener that the gate itself would (correctly) refuse.
//
// A refused or timed-out connect is a result, not an error: the caller is
// usually polling a booting guest. Only a cancelled context is returned as an
// error.
func dialProbe(ctx context.Context, address string, timeout time.Duration) (time.Duration, string, bool, error) {
	started := time.Now()
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	elapsed := time.Since(started)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return elapsed, "", false, ctxErr
		}
		return elapsed, probeFailureReason(err), false, nil
	}
	// Nothing is sent or read. Closing immediately keeps the peer's accept
	// backlog free and makes the probe's cost one SYN.
	_ = conn.Close()
	return elapsed, "", true, nil
}

// unrestrictedNetAllow is the policy for a plugin that declared no net_allow.
// Only the unconditional denials apply.
var unrestrictedNetAllow = &netAllow{unrestricted: true}

// netAllowPolicy returns the call's policy, treating a missing one as "no
// net_allow declared" rather than a nil dereference.
func (c *callState) netAllowPolicy() *netAllow {
	if c.net == nil {
		return unrestrictedNetAllow
	}
	return c.net
}

// netProbeTimeout reads the optional timeoutMs from the call options.
func netProbeTimeout(opts map[string]interface{}) (time.Duration, error) {
	if opts == nil {
		return netDefaultProbeTimeout, nil
	}
	raw, ok := opts["timeoutMs"]
	if !ok || raw == nil {
		return netDefaultProbeTimeout, nil
	}
	ms, err := probeInt64(raw)
	if err != nil {
		return 0, fmt.Errorf("tcpProbe: timeoutMs: %w", err)
	}
	if ms <= 0 {
		return netDefaultProbeTimeout, nil
	}
	timeout := time.Duration(ms) * time.Millisecond
	if timeout > netMaxProbeTimeout {
		timeout = netMaxProbeTimeout
	}
	return timeout, nil
}

// probeFailureReason classifies a dial error into the small vocabulary a
// plugin's retry loop actually branches on. The exit code from nc(1) could not
// do this: it reported every one of these as a non-zero status.
func probeFailureReason(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "host-unreachable"
	case errors.Is(err, syscall.ENETUNREACH):
		return "network-unreachable"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "unreachable"
}

// probeInt64 converts the numeric shapes goja hands a host callback. A JS number
// arrives as int64 when it is integral and float64 when it is not; a plugin
// that computed a timeout with arithmetic produces the latter.
func probeInt64(v interface{}) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case float64:
		return int64(n), nil
	case float32:
		return int64(n), nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number", n)
		}
		return parsed, nil
	}
	return 0, fmt.Errorf("%v is not a number", v)
}
