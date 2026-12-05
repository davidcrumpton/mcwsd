package secrets

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestGrantThenGetValue(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"MY_SECRET", "s3cret-value")
	b := NewBroker("")
	ctx := context.Background()

	err := b.Grant(ctx, "ws-1", "MY_SECRET", time.Minute)
	if err != nil {
		t.Fatalf("Grant: %v", err)
	}

	val, ok := b.GetValue("ws-1", "MY_SECRET")
	if !ok {
		t.Fatal("GetValue: expected hit after Grant, got miss")
	}
	if val != "s3cret-value" {
		t.Errorf("GetValue: want the daemon environment value, got %q", val)
	}
}

func TestGrantUnknownRefFailsClosed(t *testing.T) {
	b := NewBroker("")
	ctx := context.Background()

	err := b.Grant(ctx, "ws-2", "NOT_IN_ENV", time.Minute)
	if err == nil {
		t.Fatal("Grant: expected an error for a reference with no environment value")
	}
	if !strings.Contains(err.Error(), DefaultEnvPrefix+"NOT_IN_ENV") {
		t.Errorf("Grant: error should name the missing environment variable, got %v", err)
	}
	if _, ok := b.GetValue("ws-2", "NOT_IN_ENV"); ok {
		t.Error("GetValue: a failed grant must not store an entry")
	}
}

func TestGrantRejectsNonIdentifierRefs(t *testing.T) {
	b := NewBroker("")
	ctx := context.Background()

	for _, ref := range []string{"", "1ABC", "A=B", "A B", "A\nB", strings.Repeat("A", maxSecretRefLen+1)} {
		if err := b.Grant(ctx, "ws-x", ref, time.Minute); err == nil {
			t.Errorf("Grant(%q): expected an error, got nil", ref)
		}
	}
}

func TestGrantHonoursCustomPrefix(t *testing.T) {
	t.Setenv("WSD_TEST_TOKEN", "custom")
	b := NewBroker("WSD_TEST_")
	ctx := context.Background()

	if err := b.Grant(ctx, "ws-3", "TOKEN", time.Minute); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	val, ok := b.GetValue("ws-3", "TOKEN")
	if !ok || val != "custom" {
		t.Fatalf("GetValue = %q, %v; want %q, true", val, ok, "custom")
	}

	// The default prefix must not resolve under a custom prefix.
	if err := b.Grant(ctx, "ws-3", "TOKEN2", time.Minute); err == nil {
		t.Error("Grant: expected an error for a ref outside the configured prefix")
	}
}

func TestRevoke_RemovesEntry(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"API_KEY", "v")
	b := NewBroker("")
	ctx := context.Background()

	_ = b.Grant(ctx, "ws-3", "API_KEY", time.Minute)
	if err := b.Revoke(ctx, "ws-3", "API_KEY"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	_, ok := b.GetValue("ws-3", "API_KEY")
	if ok {
		t.Error("GetValue: expected miss after Revoke, got hit")
	}
}

func TestRevoke_Nonexistent_NoError(t *testing.T) {
	b := NewBroker("")
	ctx := context.Background()

	// Revoking a secret that was never granted must not return an error.
	if err := b.Revoke(ctx, "ws-x", "GHOST_KEY"); err != nil {
		t.Errorf("Revoke nonexistent: want nil error, got %v", err)
	}
}

func TestGetValue_UnknownWorkspace(t *testing.T) {
	b := NewBroker("")
	val, ok := b.GetValue("no-such-ws", "KEY")
	if ok {
		t.Error("GetValue: expected miss for unknown workspace")
	}
	if val != "" {
		t.Errorf("GetValue: expected empty string, got %q", val)
	}
}

func TestGetValue_UnknownSecretRef(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"KNOWN_KEY", "v")
	b := NewBroker("")
	ctx := context.Background()

	_ = b.Grant(ctx, "ws-4", "KNOWN_KEY", time.Minute)

	val, ok := b.GetValue("ws-4", "UNKNOWN_KEY")
	if ok {
		t.Error("GetValue: expected miss for unknown ref")
	}
	if val != "" {
		t.Errorf("GetValue: expected empty string, got %q", val)
	}
}

func TestTTLExpiry(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"SHORT_LIVED", "v")
	b := NewBroker("")
	ctx := context.Background()

	// Grant with an extremely short TTL.
	_ = b.Grant(ctx, "ws-5", "SHORT_LIVED", 50*time.Millisecond)

	// Should be present immediately.
	_, ok := b.GetValue("ws-5", "SHORT_LIVED")
	if !ok {
		t.Fatal("GetValue: expected hit immediately after Grant")
	}

	// Wait for the TTL to expire.
	time.Sleep(150 * time.Millisecond)

	_, ok = b.GetValue("ws-5", "SHORT_LIVED")
	if ok {
		t.Error("GetValue: expected miss after TTL expired, got hit")
	}
}

func TestMultipleWorkspaces_Isolated(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"KEY", "shared")
	b := NewBroker("")
	ctx := context.Background()

	_ = b.Grant(ctx, "ws-a", "KEY", time.Minute)
	_ = b.Grant(ctx, "ws-b", "KEY", time.Minute)

	valA, okA := b.GetValue("ws-a", "KEY")
	valB, okB := b.GetValue("ws-b", "KEY")

	if !okA || !okB {
		t.Fatal("expected hits for both workspaces")
	}
	// Both resolve the same daemon environment variable.
	if valA != valB {
		t.Errorf("values differ between workspaces: ws-a=%q ws-b=%q", valA, valB)
	}

	// Revoking from ws-a should not affect ws-b.
	_ = b.Revoke(ctx, "ws-a", "KEY")
	if _, ok := b.GetValue("ws-b", "KEY"); !ok {
		t.Error("Revoke in ws-a incorrectly removed KEY from ws-b")
	}
}

func TestRevokeAll_StopsTimers(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"KEY", "v")
	b := NewBroker("")

	_ = b.Grant(context.Background(), "ws-c", "KEY", time.Minute)
	b.RevokeAll("ws-c")

	if _, ok := b.GetValue("ws-c", "KEY"); ok {
		t.Error("GetValue: expected miss after RevokeAll")
	}
	if _, ok := b.secrets["ws-c"]; ok {
		t.Error("RevokeAll left the workspace entry behind")
	}
}
