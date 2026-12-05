package script

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
)

// verifySHA256 checks that the file at path matches the expected hex digest.
//
// The digest is computed by streaming the file through the hash: an artifact
// can be a multi-gigabyte jail or zone template, and reading it into the heap
// just to hash it would be the largest allocation the daemon ever makes.
func verifySHA256(path, expected string) error {
	expected = strings.TrimSpace(strings.ToLower(expected))
	if expected == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != expected {
		return fmt.Errorf("checksum mismatch: want %s, got %s", expected, got)
	}
	return nil
}
