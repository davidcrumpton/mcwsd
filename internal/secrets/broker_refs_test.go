package secrets

import (
	"context"
	"testing"
	"time"
)

// TestGrantIsReferenceCounted is the L11 regression: two concurrent execs can
// grant the same reference, and the first one to finish must not revoke the
// secret out from under the second.
func TestGrantIsReferenceCounted(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"SHARED", "v")
	b := NewBroker("")
	ctx := context.Background()

	if err := b.Grant(ctx, "ws-1", "SHARED", 0); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	if err := b.Grant(ctx, "ws-1", "SHARED", 0); err != nil {
		t.Fatalf("second grant: %v", err)
	}

	if err := b.Revoke(ctx, "ws-1", "SHARED"); err != nil {
		t.Fatalf("first revoke: %v", err)
	}
	if _, ok := b.GetValue("ws-1", "SHARED"); !ok {
		t.Fatal("the first caller's Revoke removed a secret the second caller still holds")
	}

	if err := b.Revoke(ctx, "ws-1", "SHARED"); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if _, ok := b.GetValue("ws-1", "SHARED"); ok {
		t.Fatal("the secret survived its last revoke")
	}
	if _, ok := b.secrets["ws-1"]; ok {
		t.Fatal("the workspace entry was left behind after the last revoke")
	}
}

// TestStaleTimerDoesNotRevokeNewerGrant is the other half of L11: re-granting
// the same reference used to leave the previous timer armed, so it fired later
// and revoked the *current* grant.
func TestStaleTimerDoesNotRevokeNewerGrant(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"ROTATING", "v")
	b := NewBroker("")
	ctx := context.Background()

	if err := b.Grant(ctx, "ws-2", "ROTATING", 40*time.Millisecond); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	// A second caller asks for the same secret for much longer. The entry must
	// live for as long as any grant is entitled to it.
	if err := b.Grant(ctx, "ws-2", "ROTATING", time.Hour); err != nil {
		t.Fatalf("second grant: %v", err)
	}

	time.Sleep(120 * time.Millisecond)

	if _, ok := b.GetValue("ws-2", "ROTATING"); !ok {
		t.Fatal("the first grant's timer expired a grant that was still live")
	}
}

// TestExpiryStillWorks checks the TTL is not now dead: a single grant with a
// short TTL still disappears.
func TestExpiryStillWorks(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"BRIEF", "v")
	b := NewBroker("")
	if err := b.Grant(context.Background(), "ws-3", "BRIEF", 30*time.Millisecond); err != nil {
		t.Fatalf("grant: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, ok := b.GetValue("ws-3", "BRIEF"); ok {
		t.Fatal("a grant outlived its TTL")
	}
	if _, ok := b.secrets["ws-3"]; ok {
		t.Fatal("the expired workspace entry was left behind")
	}
}

// TestRevokeAllDropsEveryReference pins that destroying a workspace still
// clears the whole entry, however many grants are outstanding.
func TestRevokeAllDropsEveryReference(t *testing.T) {
	t.Setenv(DefaultEnvPrefix+"K", "v")
	b := NewBroker("")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := b.Grant(ctx, "ws-4", "K", time.Hour); err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
	}
	b.RevokeAll("ws-4")
	if _, ok := b.GetValue("ws-4", "K"); ok {
		t.Fatal("RevokeAll left a secret behind")
	}
}
