package script

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestVerifySHA256StreamsTheFile pins the property that the digest is computed
// by streaming rather than by reading the whole artifact into memory. A jail or
// zone template can be gigabytes; os.ReadFile on it was the largest allocation
// the daemon ever made.
//
// The assertion is on cumulative allocation, not on peak: a streamed hash
// allocates one 32 KiB copy buffer, while reading a 32 MiB file allocates at
// least the file, so the two are three orders of magnitude apart and the
// threshold cannot be tripped by scheduler noise.
func TestVerifySHA256StreamsTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "template.img")

	const size = 32 << 20
	pattern := make([]byte, 64<<10)
	for i := range pattern {
		pattern[i] = byte(i * 7)
	}
	h := sha256.New()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for written := 0; written < size; written += len(pattern) {
		if _, err := f.Write(pattern); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, _ = h.Write(pattern)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	expected := hex.EncodeToString(h.Sum(nil))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	if err := verifySHA256(path, expected); err != nil {
		t.Fatalf("verifySHA256: %v", err)
	}

	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/4 {
		t.Fatalf("verifySHA256 allocated %d bytes hashing a %d-byte file; the digest must be streamed, not read whole", allocated, size)
	}
}

func TestVerifySHA256DetectsMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "artifact")
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	sum := sha256.Sum256([]byte("payload"))
	good := hex.EncodeToString(sum[:])

	if err := verifySHA256(path, good); err != nil {
		t.Fatalf("verifySHA256 with the right digest: %v", err)
	}
	// Case and surrounding whitespace are normalised before comparison.
	if err := verifySHA256(path, "  "+strings.ToUpper(good)+"\n"); err != nil {
		t.Fatalf("verifySHA256 should accept an upper-case, padded digest: %v", err)
	}
	if err := verifySHA256(path, hex.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatal("verifySHA256 accepted a wrong digest")
	}
	if err := verifySHA256(path, ""); err != nil {
		t.Fatalf("an empty digest means 'no checksum requested': %v", err)
	}
}
