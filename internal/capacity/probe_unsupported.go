//go:build !linux && !freebsd && !darwin

package capacity

type unsupportedProbe struct{}

func defaultProbe() Probe { return unsupportedProbe{} }

// Stats is not implemented on this platform.
func (unsupportedProbe) Stats() (Stats, error) {
	return Stats{}, ErrUnsupported
}

// Filesystem is not implemented on this platform.
func (unsupportedProbe) Filesystem(string) (FSStats, error) {
	return FSStats{}, ErrUnsupported
}

// Unsupported reports that no check can be enforced on this platform, so the
// daemon disables every configured threshold at startup rather than failing
// each provision.
func (unsupportedProbe) Unsupported() []Capability {
	return []Capability{CapabilityStats, CapabilityFilesystem}
}
