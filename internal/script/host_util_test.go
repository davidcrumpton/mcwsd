package script

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestURLCryptoAndPathNamespaces(t *testing.T) {
	urls := urlNamespace()

	// encode must produce a valid application/x-www-form-urlencoded component:
	// a space becomes "+", and "&", "=", "/" are escaped.
	if got := urls["encode"].(func(string) string)("a b&c=d/e"); got != "a+b%26c%3Dd%2Fe" {
		t.Fatalf("url.encode = %q", got)
	}
	decoded, err := urls["decode"].(func(string) (string, error))("a+b%26c")
	if err != nil || decoded != "a b&c" {
		t.Fatalf("url.decode = %q, %v", decoded, err)
	}

	buildQuery := urls["buildQuery"].(func([][]string) string)
	if got := buildQuery([][]string{{"a", "1 2"}, {"b", "x&y"}}); got != "a=1+2&b=x%26y" {
		t.Fatalf("url.buildQuery = %q", got)
	}

	parsed, err := urls["parse"].(func(...string) (map[string]interface{}, error))("https://api.example:8006/path?a=1&a=2#frag")
	if err != nil {
		t.Fatalf("url.parse: %v", err)
	}
	if parsed["hostname"] != "api.example" || parsed["port"] != "8006" {
		t.Fatalf("hostname/port = %v/%v", parsed["hostname"], parsed["port"])
	}
	if parsed["search"] != "?a=1&a=2" || parsed["hash"] != "#frag" {
		t.Fatalf("search/hash = %v/%v", parsed["search"], parsed["hash"])
	}
	sp := parsed["searchParams"].(map[string]interface{})
	if got := sp["getAll"].(func(string) []string)("a"); len(got) != 2 || got[1] != "2" {
		t.Fatalf("searchParams.getAll(a) = %v", got)
	}
	if _, err := urls["parse"].(func(...string) (map[string]interface{}, error))("/relative"); err == nil {
		t.Fatal("expected a relative URL to be rejected")
	}

	crypto := cryptoNamespace()
	// Known-answer test: sha256("abc").
	if got := crypto["sha256"].(func(string) string)("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("sha256 = %q", got)
	}
	// Known-answer test: HMAC-SHA256(key="key", data="The quick brown fox...").
	if got := crypto["hmacSha256"].(func(string, string) string)("key", "The quick brown fox jumps over the lazy dog"); got != "f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8" {
		t.Fatalf("hmacSha256 = %q", got)
	}
	enc := crypto["base64Encode"].(func(string) string)("hi\x00there")
	dec, err := crypto["base64Decode"].(func(string) (string, error))(enc)
	if err != nil || dec != "hi\x00there" {
		t.Fatalf("base64 round trip = %q, %v", dec, err)
	}
	if _, err := crypto["base64Decode"].(func(string) (string, error))("not base64!!"); err == nil {
		t.Fatal("expected invalid base64 to be rejected")
	}
	urlEnc := crypto["base64UrlEncode"].(func(string) string)("\xff\xfe?>")
	if strings.ContainsAny(urlEnc, "+/=") {
		t.Fatalf("url-safe base64 = %q", urlEnc)
	}
	if raw, _ := base64.RawURLEncoding.DecodeString(urlEnc); string(raw) != "\xff\xfe?>" {
		t.Fatalf("url-safe base64 did not round trip: %q", urlEnc)
	}

	// randomBytes returns hex, so the result is always valid UTF-8 and exactly
	// 2n characters long.
	random := crypto["randomBytes"].(func(int) (string, error))
	hexOut, err := random(32)
	if err != nil || len(hexOut) != 64 {
		t.Fatalf("randomBytes(32) = %q, %v", hexOut, err)
	}
	if _, err := random(-1); err == nil {
		t.Fatal("expected a negative length to be rejected")
	}
	if _, err := random(cryptoMaxRandomBytes + 1); err == nil {
		t.Fatal("expected an oversized length to be rejected")
	}

	paths := pathNamespace()
	if got := paths["join"].(func(...string) string)("/a", "b", "c"); got != "/a/b/c" {
		t.Fatalf("path.join = %q", got)
	}
	if got := paths["dirname"].(func(string) string)("/a/b/c.txt"); got != "/a/b" {
		t.Fatalf("path.dirname = %q", got)
	}
	if got := paths["extname"].(func(string) string)("/a/b/c.tar.gz"); got != ".gz" {
		t.Fatalf("path.extname = %q", got)
	}
	if got := paths["normalize"].(func(string) string)("/a/./b/../c"); got != "/a/c" {
		t.Fatalf("path.normalize = %q", got)
	}
}
