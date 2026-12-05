package script

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
	openpgp "github.com/ProtonMail/go-crypto/openpgp/v2"

	"github.com/davidcrumpton/mcwsd/internal"
)

// templateSigner generates a signing entity and writes its public key in both
// armored and binary form. The private key never leaves the test.
type templateSigner struct {
	entity   *openpgp.Entity
	armored  string
	binary   string
	keyIDStr string
}

func newTemplateSigner(t *testing.T, dir string) *templateSigner {
	t.Helper()
	entity, err := openpgp.NewEntity("mcwsd test", "template signing", "template@example.com", &packet.Config{})
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}

	armoredPath := filepath.Join(dir, "template-key.asc")
	armored, err := os.Create(armoredPath)
	if err != nil {
		t.Fatalf("create %s: %v", armoredPath, err)
	}
	if err := entity.Serialize(armored); err != nil {
		t.Fatalf("serialize public key: %v", err)
	}
	armored.Close()

	binaryPath := filepath.Join(dir, "template-key.gpg")
	binary, err := os.Create(binaryPath)
	if err != nil {
		t.Fatalf("create %s: %v", binaryPath, err)
	}
	if err := entity.Serialize(binary); err != nil {
		t.Fatalf("serialize public key: %v", err)
	}
	binary.Close()

	return &templateSigner{
		entity:   entity,
		armored:  armoredPath,
		binary:   binaryPath,
		keyIDStr: entity.PrimaryKey.KeyIdString(),
	}
}

// signDetached writes a detached signature over content to dir and returns its
// path. armored selects the ASCII-armored form.
func (s *templateSigner) signDetached(t *testing.T, dir, content string, armored bool) string {
	t.Helper()
	var buf bytes.Buffer
	if armored {
		if err := openpgp.ArmoredDetachSign(&buf, []*openpgp.Entity{s.entity}, strings.NewReader(content), nil); err != nil {
			t.Fatalf("ArmoredDetachSign: %v", err)
		}
	} else {
		if err := openpgp.DetachSign(&buf, []*openpgp.Entity{s.entity}, strings.NewReader(content), &packet.Config{}); err != nil {
			t.Fatalf("DetachSign: %v", err)
		}
	}
	path := filepath.Join(dir, "template.sig")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write signature: %v", err)
	}
	return path
}

// writeArchive writes the signed artifact and returns its path.
func writeArchive(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "base.txz")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	return path
}

func TestVerifyTemplate_Succeeds(t *testing.T) {
	tests := []struct {
		name    string
		armored bool
		binary  bool
	}{
		{name: "armored signature and armored keyring", armored: true},
		{name: "binary signature and binary keyring", binary: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			signer := newTemplateSigner(t, dir)
			keyPath := signer.armored
			if tt.binary {
				keyPath = signer.binary
			}
			archive := writeArchive(t, dir, "template contents")
			sig := signer.signDetached(t, dir, "template contents", tt.armored)

			if err := verifyTemplate(archive, sig, keyPath); err != nil {
				t.Fatalf("verifyTemplate: %v", err)
			}
		})
	}
}

// TestVerifyTemplate_RejectsWrongContent keeps the check honest: the logging
// added around verification must not turn a failure into a pass.
func TestVerifyTemplate_RejectsWrongContent(t *testing.T) {
	dir := t.TempDir()
	signer := newTemplateSigner(t, dir)
	archive := writeArchive(t, dir, "tampered contents")
	sig := signer.signDetached(t, dir, "original contents", false)

	err := verifyTemplate(archive, sig, signer.armored)
	if err == nil {
		t.Fatal("verifyTemplate accepted a signature over different content")
	}
	if !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestVerifyTemplate_RejectsUnknownSigner covers the failure an operator is most
// likely to hit — a keyring that does not contain the signing key — and asserts
// the keyring is not silently accepted.
func TestVerifyTemplate_RejectsUnknownSigner(t *testing.T) {
	dir := t.TempDir()
	signer := newTemplateSigner(t, dir)
	other := newTemplateSigner(t, t.TempDir())
	archive := writeArchive(t, dir, "template contents")
	sig := signer.signDetached(t, dir, "template contents", true)

	if err := verifyTemplate(archive, sig, other.armored); err == nil {
		t.Fatal("verifyTemplate accepted a signature from a key outside the keyring")
	}
}

func TestReadTemplateKey_RefusesPrivateKeys(t *testing.T) {
	dir := t.TempDir()
	signer := newTemplateSigner(t, dir)
	secretPath := filepath.Join(dir, "secret.asc")
	f, err := os.Create(secretPath)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := signer.entity.SerializePrivate(f, &packet.Config{}); err != nil {
		t.Fatalf("SerializePrivate: %v", err)
	}
	f.Close()

	if _, err := readTemplateKey(secretPath); err == nil {
		t.Fatal("readTemplateKey accepted a private key")
	} else if !strings.Contains(err.Error(), "not private keys") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestVerifyTemplate_LogsDebugEvents is the reason this file exists: template
// verification used to be silent, so a failed download left nothing in the log
// to explain which keyring was consulted. Debug events must name the artifacts
// and the signer, and must survive the logger's redaction rules (field names
// containing "key" are blanked out).
func TestVerifyTemplate_LogsDebugEvents(t *testing.T) {
	dir := t.TempDir()
	signer := newTemplateSigner(t, dir)
	archive := writeArchive(t, dir, "template contents")
	sig := signer.signDetached(t, dir, "template contents", true)

	out := captureTemplateLog(t, true, func() {
		if err := verifyTemplate(archive, sig, signer.armored); err != nil {
			t.Fatalf("verifyTemplate: %v", err)
		}
	})

	for _, want := range []string{
		"template_keyring_load_start",
		"template_keyring_loaded",
		"template_signature_verify_start",
		"template_signature_verified",
		// The signer must actually be identified, not redacted.
		"signer=" + signer.keyIDStr,
		"fingerprint=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("debug log is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "signer=[REDACTED]") {
		t.Errorf("the signer id was redacted:\n%s", out)
	}
}

// TestVerifyTemplate_LogsFailureAtWarnLevel asserts a failed verification is
// visible without --debug: silence is what made the original bug expensive.
func TestVerifyTemplate_LogsFailureAtWarnLevel(t *testing.T) {
	dir := t.TempDir()
	signer := newTemplateSigner(t, dir)
	other := newTemplateSigner(t, t.TempDir())
	archive := writeArchive(t, dir, "template contents")
	sig := signer.signDetached(t, dir, "template contents", true)

	out := captureTemplateLog(t, false, func() {
		if err := verifyTemplate(archive, sig, other.armored); err == nil {
			t.Fatal("verifyTemplate accepted a signature from an unknown signer")
		}
	})

	if !strings.Contains(out, "template_signature_verify_failed") {
		t.Errorf("failure was not logged:\n%s", out)
	}
	if !strings.Contains(out, "WARN") {
		t.Errorf("failure was not logged at warn level:\n%s", out)
	}
}

// captureTemplateLog runs fn with the daemon logger redirected into a pipe and
// returns everything it wrote. debug selects whether DEBUG events are emitted,
// which is what separates "always visible" failures from --debug-only tracing.
func captureTemplateLog(t *testing.T, debug bool, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	originalStderr := os.Stderr
	originalDebug := internal.Log.DebugEnabled()
	os.Stderr = w
	internal.Log.SetDebug(debug)
	defer func() {
		os.Stderr = originalStderr
		internal.Log.SetDebug(originalDebug)
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	return string(out)
}
