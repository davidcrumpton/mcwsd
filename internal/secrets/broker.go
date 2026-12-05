// Package secrets brokers short-lived credentials to exec calls.
//
// The daemon never accepts a secret *value* over the API: a caller names a
// secret reference and the broker resolves it from the daemon's own
// environment for the duration of one exec call. That keeps the value out of
// request bodies, out of the workspace, and out of disk, and it means a
// compromised client cannot ask for an arbitrary host environment variable —
// only names carrying the configured prefix resolve at all.
package secrets

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
)

// DefaultEnvPrefix is the daemon-environment prefix that marks a variable as
// available to the broker. A request for secret reference "GITLAB_TOKEN"
// resolves MCWSD_SECRET_GITLAB_TOKEN.
//
// The prefix is what makes the broker safe to expose to an agent: the daemon's
// own credentials (MCWSD_TOKEN, MCWSD_GITLAB_TOKEN, PATH, ...) do not carry it,
// so they can never be requested by name.
const DefaultEnvPrefix = "MCWSD_SECRET_"

// maxSecretRefLen bounds a reference; it only ever names an environment
// variable, so anything longer is a mistake.
const maxSecretRefLen = 128

// Broker manages short-lived secrets for exec calls.
type Broker struct {
	envPrefix string
	secrets   map[string]map[string]*secretEntry // workspaceID -> secretRef -> entry
	mu        sync.RWMutex
}

type secretEntry struct {
	value     string
	expiresAt time.Time
	timer     *time.Timer
}

// NewBroker creates a new secret broker. envPrefix is the environment-variable
// prefix secret references are resolved under; an empty prefix selects
// DefaultEnvPrefix.
func NewBroker(envPrefix string) *Broker {
	if envPrefix == "" {
		envPrefix = DefaultEnvPrefix
	}
	return &Broker{
		envPrefix: envPrefix,
		secrets:   make(map[string]map[string]*secretEntry),
	}
}

// validSecretRef reports whether ref may be used as an environment-variable
// name. Refs reach the child's environment as "REF=value", so anything that is
// not a plain identifier (notably "=" or a NUL) is rejected rather than
// silently mangled into a different variable.
func validSecretRef(ref string) bool {
	if ref == "" || len(ref) > maxSecretRefLen {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// Grant resolves a secret reference from the daemon environment and stores it
// for the duration of one exec call (or until ttl elapses, when ttl > 0).
//
// An unknown reference is an error, not a placeholder: Exec fails closed so a
// caller can never mistake "no such secret" for "the secret was delivered".
func (b *Broker) Grant(ctx context.Context, workspaceID string, secretRef string, ttl time.Duration) error {
	if !validSecretRef(secretRef) {
		return fmt.Errorf("invalid secret reference %q: must match [A-Za-z_][A-Za-z0-9_]*", secretRef)
	}

	// Resolve at grant time so a rotated environment value is picked up by the
	// next call, and so the value is held only for as long as the grant.
	envName := b.envPrefix + secretRef
	value := os.Getenv(envName)
	if value == "" {
		return fmt.Errorf("unknown secret reference %q: %s is not set in the daemon environment", secretRef, envName)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.secrets[workspaceID] == nil {
		b.secrets[workspaceID] = make(map[string]*secretEntry)
	}
	// Re-granting the same ref replaces the entry; stop the old timer so it
	// cannot revoke the new grant early.
	if old, ok := b.secrets[workspaceID][secretRef]; ok && old.timer != nil {
		old.timer.Stop()
	}

	entry := &secretEntry{value: value}
	// A non-positive TTL means "for the duration of the call": the caller
	// revokes it when the exec finishes. Scheduling a timer for 0 (or a
	// negative duration) would revoke the secret before it could be used.
	if ttl > 0 {
		entry.expiresAt = time.Now().Add(ttl)
		entry.timer = time.AfterFunc(ttl, func() {
			// A secret that fails to revoke outlives its TTL, so surface the
			// error instead of dropping it; there is no caller to return to.
			if err := b.Revoke(context.Background(), workspaceID, secretRef); err != nil {
				internal.Log.Error("secret_revoke_failed",
					"workspace_id", workspaceID, "secret_ref", secretRef, "error", err)
			}
		})
	}

	b.secrets[workspaceID][secretRef] = entry
	// Never log the value; the reference and the TTL are enough to audit.
	internal.Log.Debug("secret_granted", "workspace_id", workspaceID, "secret_ref", secretRef, "ttl", ttl)
	return nil
}

// Revoke removes a secret from the workspace.
func (b *Broker) Revoke(ctx context.Context, workspaceID string, secretRef string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if ws, ok := b.secrets[workspaceID]; ok {
		if entry, ok := ws[secretRef]; ok {
			if entry.timer != nil {
				entry.timer.Stop()
			}
			delete(ws, secretRef)
			internal.Log.Debug("secret_revoked", "workspace_id", workspaceID, "secret_ref", secretRef)
		}
	}
	return nil
}

// GetValue returns the secret value for injection into exec environment.
// This is called internally by the backend during exec.
func (b *Broker) GetValue(workspaceID, secretRef string) (string, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if ws, ok := b.secrets[workspaceID]; ok {
		if entry, ok := ws[secretRef]; ok {
			// A zero expiresAt means the secret is valid until explicitly
			// revoked (the duration-of-call case).
			if entry.expiresAt.IsZero() || time.Now().Before(entry.expiresAt) {
				return entry.value, true
			}
		}
	}
	return "", false
}

// RevokeAll removes every secret granted to a workspace and stops their
// timers. Called when the workspace is destroyed so the broker does not retain
// per-workspace entries forever.
func (b *Broker) RevokeAll(workspaceID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ws, ok := b.secrets[workspaceID]
	if !ok {
		return
	}
	for _, entry := range ws {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	delete(b.secrets, workspaceID)
}
