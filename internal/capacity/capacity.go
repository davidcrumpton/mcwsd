// Package capacity provides pre-provisioning host capacity checks.
//
// Before the daemon provisions a new workspace (container, jail, VM, or
// plain directory), it can verify that host memory, swap, CPU, and
// filesystem usage are within configured thresholds and fail fast when they
// are not. The point is to stop a burst of workspace requests from driving
// the host into swap or filling a pool: refusing one request is far cheaper
// than an unresponsive host.
//
// A zero percentage disables that particular check, so the zero value of
// Config performs no checks at all and is safe to leave unset.
package capacity

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// FilesystemRule pairs a host path with the maximum percentage of that
// filesystem's space that may be in use before provisioning is refused.
// Multiple rules are allowed, so an operator can gate root, a jail pool, and
// a workspace pool independently.
type FilesystemRule struct {
	// Path is any path on the host; the rule applies to the filesystem
	// containing it (its mount), not to the path itself. It does not need
	// to exist for configuration to be valid, but it must exist when the
	// check runs.
	Path string

	// MaxPercent is the usage percentage at or above which provisioning is
	// refused. 0 disables the rule.
	MaxPercent float64
}

// Config describes the capacity thresholds that gate provisioning.
type Config struct {
	// MemoryPercent refuses provisioning when host memory usage (total
	// minus available) is at or above this percentage. 0 disables.
	MemoryPercent float64

	// SwapPercent refuses provisioning when host swap usage is at or above
	// this percentage. 0 disables. If the host has no swap configured the
	// check is skipped (there is nothing to fill).
	SwapPercent float64

	// CPUPercent refuses provisioning when host CPU usage, sampled over a
	// short window, is at or above this percentage. 0 disables.
	CPUPercent float64

	// Filesystems holds the per-filesystem rules.
	Filesystems []FilesystemRule
}

// Enabled reports whether any capacity check is configured.
func (c Config) Enabled() bool {
	return c.MemoryPercent > 0 || c.SwapPercent > 0 || c.CPUPercent > 0 || len(c.Filesystems) > 0
}

// validPercent reports whether p is a usable percentage. NaN compares false
// against every bound, so a bare range check lets it through and the limit it
// configures is then never met — a silently disabled check. Infinities are
// rejected for the same reason: they are never a sane threshold.
func validPercent(p float64) bool {
	return !math.IsNaN(p) && !math.IsInf(p, 0) && p >= 0 && p <= 100
}

// Validate rejects nonsensical thresholds (negative, above 100 percent, NaN or
// infinite) and filesystem rules with no path.
func (c Config) Validate() error {
	for name, pct := range map[string]float64{
		"memory": c.MemoryPercent,
		"swap":   c.SwapPercent,
		"cpu":    c.CPUPercent,
	} {
		if !validPercent(pct) {
			return fmt.Errorf("capacity %s percent must be between 0 and 100, got %g", name, pct)
		}
	}
	for _, rule := range c.Filesystems {
		if strings.TrimSpace(rule.Path) == "" {
			return fmt.Errorf("capacity filesystem rule is missing a path")
		}
		if !validPercent(rule.MaxPercent) {
			return fmt.Errorf("capacity filesystem %q percent must be between 0 and 100, got %g", rule.Path, rule.MaxPercent)
		}
	}
	return nil
}

// Stats is a snapshot of host resource usage. Sizes are in bytes.
type Stats struct {
	MemoryTotalBytes uint64
	MemoryUsedBytes  uint64
	SwapTotalBytes   uint64
	SwapUsedBytes    uint64

	// CPUPercent is the fraction of CPU time that was busy over the probe's
	// sampling window, 0-100.
	CPUPercent float64
}

// FSStats is a snapshot of a single filesystem's usage. Sizes are in bytes.
type FSStats struct {
	TotalBytes uint64
	UsedBytes  uint64
}

// Probe reads host resource usage. It exists as an interface so the check
// logic can be exercised deterministically in tests without depending on
// the real host.
type Probe interface {
	// Stats returns a snapshot of memory, swap, and CPU usage. It may
	// return ErrUnsupported on platforms where these cannot be read.
	Stats() (Stats, error)

	// Filesystem returns usage for the filesystem containing path.
	Filesystem(path string) (FSStats, error)
}

// ErrUnsupported is returned by a Probe for a resource it cannot read on the
// current platform.
var ErrUnsupported = fmt.Errorf("resource usage not supported on this platform")

// Capability names a group of checks that a Probe can enforce as a unit.
type Capability string

const (
	// CapabilityStats covers the memory, swap and CPU thresholds, which all
	// come from a single Probe.Stats call.
	CapabilityStats Capability = "memory/swap/cpu"

	// CapabilityFilesystem covers the per-filesystem rules.
	CapabilityFilesystem Capability = "filesystem"
)

// capableProbe is implemented by probes that know, without doing any I/O, which
// check groups they cannot enforce. A probe that does not implement it is
// assumed to support every check (and to report ErrUnsupported per call).
type capableProbe interface {
	Unsupported() []Capability
}

// Unsupported reports the check groups the host probe cannot enforce on this
// platform (e.g. host memory and CPU on macOS). The daemon asks once at
// startup: a configured check that can never run would otherwise fail every
// provision at request time, which is a far worse outcome than starting with
// that check disabled and logging why.
func Unsupported() []Capability {
	if probe, ok := defaultProbe().(capableProbe); ok {
		return probe.Unsupported()
	}
	return nil
}

// DisableUnsupported zeroes every threshold this platform cannot enforce and
// returns a human-readable list of what was disabled (empty when nothing that
// was configured is affected). The receiver is left usable: what remains is
// exactly the set of checks that will actually run.
func (c *Config) DisableUnsupported() []string {
	return c.disable(Unsupported())
}

// disable is DisableUnsupported with the platform capabilities supplied, so the
// policy can be tested on any host.
func (c *Config) disable(caps []Capability) []string {
	if len(caps) == 0 {
		return nil
	}
	dropStats, dropFilesystems := false, false
	for _, cap := range caps {
		switch cap {
		case CapabilityStats:
			dropStats = true
		case CapabilityFilesystem:
			dropFilesystems = true
		}
	}

	var disabled []string
	if dropStats {
		for name, pct := range map[string]float64{
			"memory": c.MemoryPercent,
			"swap":   c.SwapPercent,
			"cpu":    c.CPUPercent,
		} {
			if pct > 0 {
				disabled = append(disabled, name)
			}
		}
		// Sorted so the log line is stable: map iteration is not.
		sort.Strings(disabled)
		c.MemoryPercent, c.SwapPercent, c.CPUPercent = 0, 0, 0
	}
	if dropFilesystems {
		for _, rule := range c.Filesystems {
			if rule.MaxPercent > 0 {
				disabled = append(disabled, "filesystem "+rule.Path)
			}
		}
		c.Filesystems = nil
	}
	return disabled
}

// Checker evaluates a Config against a Probe.
type Checker struct {
	cfg   Config
	probe Probe
}

// NewChecker returns a Checker backed by the host probe for the current
// platform. A nil Checker (or one with no thresholds configured) never
// fails a check.
func NewChecker(cfg Config) *Checker {
	return &Checker{cfg: cfg, probe: defaultProbe()}
}

// NewCheckerWithProbe returns a Checker backed by the supplied Probe. It is
// intended for tests.
func NewCheckerWithProbe(cfg Config, probe Probe) *Checker {
	return &Checker{cfg: cfg, probe: probe}
}

// Check evaluates every configured threshold and returns an error describing
// all violations if any is met or exceeded. It returns nil when no
// thresholds are configured or all are within limits.
//
// A resource the platform probe cannot read (ErrUnsupported) is skipped rather
// than treated as a violation: failing every provision because the host cannot
// report its own memory would make the daemon unusable. The daemon disables such
// checks at startup and logs which ones (see Unsupported), so an operator who
// asked for enforcement still learns it is not happening.
func (c *Checker) Check() error {
	if c == nil || !c.cfg.Enabled() {
		return nil
	}

	var violations []string

	if c.cfg.MemoryPercent > 0 || c.cfg.SwapPercent > 0 || c.cfg.CPUPercent > 0 {
		stats, err := c.probe.Stats()
		switch {
		case errors.Is(err, ErrUnsupported):
			// Skip: nothing to compare against on this platform.
		case err != nil:
			return fmt.Errorf("capacity check: %w", err)
		default:
			if c.cfg.MemoryPercent > 0 {
				pct := percent(stats.MemoryUsedBytes, stats.MemoryTotalBytes)
				if pct >= c.cfg.MemoryPercent {
					violations = append(violations, fmt.Sprintf(
						"memory usage %.1f%% >= %.1f%% limit (%s used of %s)",
						pct, c.cfg.MemoryPercent, humanBytes(stats.MemoryUsedBytes), humanBytes(stats.MemoryTotalBytes)))
				}
			}
			if c.cfg.SwapPercent > 0 && stats.SwapTotalBytes > 0 {
				pct := percent(stats.SwapUsedBytes, stats.SwapTotalBytes)
				if pct >= c.cfg.SwapPercent {
					violations = append(violations, fmt.Sprintf(
						"swap usage %.1f%% >= %.1f%% limit (%s used of %s)",
						pct, c.cfg.SwapPercent, humanBytes(stats.SwapUsedBytes), humanBytes(stats.SwapTotalBytes)))
				}
			}
			if c.cfg.CPUPercent > 0 {
				if stats.CPUPercent >= c.cfg.CPUPercent {
					violations = append(violations, fmt.Sprintf(
						"cpu usage %.1f%% >= %.1f%% limit", stats.CPUPercent, c.cfg.CPUPercent))
				}
			}
		}
	}

	for _, rule := range c.cfg.Filesystems {
		if rule.MaxPercent <= 0 {
			continue
		}
		fs, err := c.probe.Filesystem(rule.Path)
		if errors.Is(err, ErrUnsupported) {
			continue
		}
		if err != nil {
			return fmt.Errorf("capacity check: filesystem %s: %w", rule.Path, err)
		}
		pct := percent(fs.UsedBytes, fs.TotalBytes)
		if pct >= rule.MaxPercent {
			violations = append(violations, fmt.Sprintf(
				"filesystem %s usage %.1f%% >= %.1f%% limit (%s used of %s)",
				rule.Path, pct, rule.MaxPercent, humanBytes(fs.UsedBytes), humanBytes(fs.TotalBytes)))
		}
	}

	if len(violations) > 0 {
		return fmt.Errorf("provisioning refused: %s", strings.Join(violations, "; "))
	}
	return nil
}

// ParseFilesystemRules parses a comma-separated list of "path=percent" rules,
// e.g. "/=90,/var=85,/usr/local/jails=95". Whitespace around entries is
// ignored. An empty string yields no rules.
func ParseFilesystemRules(s string) ([]FilesystemRule, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}

	var rules []FilesystemRule
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		path, pctStr, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("invalid capacity filesystem rule %q: expected path=percent", entry)
		}
		path = strings.TrimSpace(path)
		if path == "" {
			return nil, fmt.Errorf("invalid capacity filesystem rule %q: path is empty", entry)
		}
		pct, err := strconv.ParseFloat(strings.TrimSpace(pctStr), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid capacity filesystem rule %q: bad percent %q", entry, pctStr)
		}
		if !validPercent(pct) {
			return nil, fmt.Errorf("invalid capacity filesystem rule %q: percent must be between 0 and 100", entry)
		}
		rules = append(rules, FilesystemRule{Path: path, MaxPercent: pct})
	}
	return rules, nil
}

// percent returns used/total as a percentage, guarding against a zero total.
func percent(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

// humanBytes renders a byte count in the largest binary unit that keeps it
// readable, for use in error messages.
func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
