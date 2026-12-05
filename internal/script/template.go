package script

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
	openpgp "github.com/ProtonMail/go-crypto/openpgp/v2"

	"github.com/davidcrumpton/mcwsd/internal"
)

// fetchOpts carries the optional authentication and signature settings for a
// host.fetch call, mirroring the former FreeBSD jail template downloader.
// Credentials are referenced by environment-variable name (never embedded),
// matching the native provisioner's posture.
type fetchOpts struct {
	username    string
	passwordEnv string
	header      string
	headerEnv   string
	publicKey   string
	sha256      string
}

func strOpt(opts map[string]interface{}, key string) string {
	if opts == nil {
		return ""
	}
	if v, ok := opts[key].(string); ok {
		return v
	}
	return ""
}

func parseFetchOpts(opts map[string]interface{}) fetchOpts {
	return fetchOpts{
		username:    strOpt(opts, "username"),
		passwordEnv: strOpt(opts, "password_env"),
		header:      strOpt(opts, "header"),
		headerEnv:   strOpt(opts, "header_env"),
		publicKey:   strOpt(opts, "public_key"),
		sha256:      strOpt(opts, "sha256"),
	}
}

// fetchMaxBytes bounds one host.fetch download. Jail and zone template
// archives are large — a FreeBSD base.txz is a few hundred MiB — but not
// unbounded: the limit used to be "no limit", so a hostile or misconfigured URL
// could fill the daemon's disk through a single fetch.
const fetchMaxBytes int64 = 2 << 30 // 2 GiB

// download retrieves source to dest, applying optional HTTP Basic or header
// authentication. The URL and every redirect hop must pass the plugin's
// allow-list (allow may not be nil: fetch fails closed without one), and
// redirects are additionally pinned to the original origin and capped. A
// download that yields an empty body — or exceeds limit when limit > 0 — is an
// error.
func download(ctx context.Context, source, dest string, opts fetchOpts, limit int64, allow *httpAllow) error {
	if !allow.enabled() {
		return errors.New("fetch: no network allow-list is configured for this plugin")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	if err := allow.checkURL(req.URL); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	if opts.username != "" {
		req.SetBasicAuth(opts.username, os.Getenv(opts.passwordEnv))
	}
	if opts.header != "" {
		req.Header.Set(opts.header, os.Getenv(opts.headerEnv))
	}
	client := &http.Client{
		Timeout: 30 * time.Minute,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 || next.URL.Scheme != req.URL.Scheme || next.URL.Host != req.URL.Host {
				return errors.New("redirects must stay on the same origin and use fewer than ten hops")
			}
			if err := allow.checkURL(next.URL); err != nil {
				return fmt.Errorf("redirect to %q is not allowed: %w", next.URL.Host, err)
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("fetch request failed; check connectivity, TLS, and same-origin redirects")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch returned HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("fetch open destination: %w", err)
	}
	reader := io.Reader(resp.Body)
	if limit > 0 {
		reader = io.LimitReader(reader, limit+1)
	}
	n, copyErr := io.Copy(f, reader)
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("fetch write: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("fetch close: %w", closeErr)
	}
	if n == 0 || (limit > 0 && n > limit) {
		return errors.New("fetch download is empty or exceeds its size limit")
	}
	return nil
}

// readTemplateKey loads and validates an OpenPGP public key, refusing private
// keys.
//
// Log field names here deliberately avoid the word "key": the logger redacts any
// field whose name contains it (see sanitizeLogValue), which would hide the very
// identifiers that make a verification failure diagnosable. Key ids and
// fingerprints are public values, so they are logged as signer/issuer/
// fingerprint instead.
func readTemplateKey(path string) (openpgp.EntityList, error) {
	internal.Log.Debug("template_keyring_load_start", "pubring", path)
	data, err := os.ReadFile(path)
	if err != nil {
		internal.Log.Warn("template_keyring_load_failed", "pubring", path, "error", err)
		return nil, fmt.Errorf("read template public key: %w", err)
	}
	armored := bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----"))
	var keys openpgp.EntityList
	if armored {
		keys, err = openpgp.ReadArmoredKeyRing(bytes.NewReader(bytes.TrimSpace(data)))
	} else {
		keys, err = openpgp.ReadKeyRing(bytes.NewReader(data))
	}
	if err != nil {
		internal.Log.Warn("template_keyring_parse_failed", "pubring", path, "armored", armored, "error", err)
		return nil, fmt.Errorf("parse template public key: %w", err)
	}
	if len(keys) == 0 {
		internal.Log.Warn("template_keyring_empty", "pubring", path)
		return nil, errors.New("template public key file contains no keys")
	}
	for _, key := range keys {
		if key.PrivateKey != nil {
			internal.Log.Warn("template_keyring_is_private", "pubring", path, "signer", key.PrimaryKey.KeyIdString())
			return nil, errors.New("template verification requires public keys, not private keys")
		}
		for _, subkey := range key.Subkeys {
			if subkey.PrivateKey != nil {
				internal.Log.Warn("template_keyring_is_private",
					"pubring", path,
					"signer", key.PrimaryKey.KeyIdString(),
					"sub_fingerprint", hex.EncodeToString(subkey.PublicKey.Fingerprint))
				return nil, errors.New("template verification requires public keys, not private subkeys")
			}
		}
	}
	for _, key := range keys {
		internal.Log.Debug("template_keyring_loaded",
			"pubring", path,
			"signer", key.PrimaryKey.KeyIdString(),
			"fingerprint", hex.EncodeToString(key.PrimaryKey.Fingerprint),
			"armored", armored,
			"entries", len(keys))
	}
	return keys, nil
}

// verifyTemplate verifies an armored or binary detached OpenPGP signature over
// archive using the public key at publicKey.
func verifyTemplate(archive, signature, publicKey string) error {
	internal.Log.Debug("template_signature_verify_start",
		"archive", archive, "signature", signature, "pubring", publicKey)
	keys, err := readTemplateKey(publicKey)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(signature)
	if err != nil {
		internal.Log.Warn("template_signature_read_failed", "signature", signature, "error", err)
		return fmt.Errorf("read template signature: %w", err)
	}
	f, err := os.Open(archive)
	if err != nil {
		internal.Log.Warn("template_archive_open_failed", "archive", archive, "error", err)
		return fmt.Errorf("open template archive: %w", err)
	}
	defer f.Close()
	armored := bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN PGP SIGNATURE-----"))
	config := &packet.Config{}
	var sig *packet.Signature
	var signer *openpgp.Entity
	if armored {
		sig, signer, err = openpgp.VerifyArmoredDetachedSignature(keys, f, bytes.NewReader(bytes.TrimSpace(data)), config)
	} else {
		sig, signer, err = openpgp.VerifyDetachedSignature(keys, f, bytes.NewReader(data), config)
	}
	if err != nil {
		// A failed verification is security-relevant: the reason (unknown
		// issuer, bad signature, expired signing key) is what tells an operator
		// whether the keyring or the artifact is at fault.
		internal.Log.Warn("template_signature_verify_failed",
			"archive", archive, "signature", signature, "pubring", publicKey,
			"armored", armored, "entries", len(keys), "error", err)
		return fmt.Errorf("template OpenPGP signature verification failed: %w", err)
	}
	attrs := []interface{}{
		"archive", archive,
		"signature", signature,
		"pubring", publicKey,
		"armored", armored,
		"entries", len(keys),
	}
	if signer != nil {
		attrs = append(attrs, "signer", signer.PrimaryKey.KeyIdString())
	}
	if sig != nil && sig.IssuerKeyId != nil {
		attrs = append(attrs, "issuer", fmt.Sprintf("%016X", *sig.IssuerKeyId))
	}
	internal.Log.Debug("template_signature_verified", attrs...)
	return nil
}
