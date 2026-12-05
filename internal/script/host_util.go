// host_util.go
//
// Pure helpers exposed to plugins as host.url, host.path and host.crypto.
//
// goja gives a plugin no URL, no Buffer, no crypto and no path module, so
// plugins have historically re-implemented them in JavaScript. Two of those
// re-implementations are worth naming because they were wrong in ways that
// mattered:
//
//   - the proxmox plugin hand-rolled a percent-encoder ("goja may not expose
//     encodeURIComponent") for query strings and form bodies;
//   - the freebsd-jail and zones plugins hand-rolled FNV-1a plus a murmur3
//     finaliser to derive a stable digest for resource names, and an earlier
//     version of that hash was silently rounded by float64 arithmetic.
//
// None of these functions touch the network or the filesystem, so they need no
// allow-list and cannot be used to escape the sandbox. They are exposed so a
// plugin does not have to get the details right twice.
package script

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// cryptoMaxRandomBytes caps one randomBytes() call. The length comes from
// plugin JS, and make([]byte, n) panics for a negative or absurd n; a Go panic
// in a host callback is re-panicked by goja rather than turned into a JS throw,
// and the goroutine is not net/http's, so the daemon would die.
const cryptoMaxRandomBytes = 1 << 20 // 1 MiB

// urlNamespace implements the subset of the WHATWG URL API a plugin needs:
// parse, canParse, resolve, searchParams, encode, decode.
func urlNamespace() map[string]interface{} {
	return map[string]interface{}{
		// parse(href [, base]) -> URL object, or an error for an invalid URL.
		"parse": func(args ...string) (map[string]interface{}, error) {
			if len(args) == 0 {
				return nil, fmt.Errorf("url.parse requires at least one argument")
			}
			href := args[0]
			if len(args) >= 2 && args[1] != "" {
				base, err := url.Parse(args[1])
				if err != nil {
					return nil, fmt.Errorf("url.parse: invalid base %q: %w", args[1], err)
				}
				ref, err := url.Parse(href)
				if err != nil {
					return nil, fmt.Errorf("url.parse: invalid href %q: %w", href, err)
				}
				return parsedURLMap(base.ResolveReference(ref)), nil
			}
			u, err := url.Parse(href)
			if err != nil {
				return nil, fmt.Errorf("url.parse: invalid URL %q: %w", href, err)
			}
			if u.Scheme == "" || u.Host == "" {
				return nil, fmt.Errorf("url.parse: %q is not an absolute URL", href)
			}
			return parsedURLMap(u), nil
		},

		// canParse(href [, base]) -> bool
		"canParse": func(args ...string) bool {
			if len(args) == 0 {
				return false
			}
			href := args[0]
			u, err := url.Parse(href)
			if err != nil {
				return false
			}
			if len(args) >= 2 && args[1] != "" {
				base, err := url.Parse(args[1])
				if err != nil {
					return false
				}
				resolved := base.ResolveReference(u)
				return resolved.Scheme != "" && resolved.Host != ""
			}
			return u.Scheme != "" && u.Host != ""
		},

		// resolve(base, relative) -> href string
		"resolve": func(base, relative string) (string, error) {
			b, err := url.Parse(base)
			if err != nil {
				return "", fmt.Errorf("url.resolve: invalid base %q: %w", base, err)
			}
			r, err := url.Parse(relative)
			if err != nil {
				return "", fmt.Errorf("url.resolve: invalid relative %q: %w", relative, err)
			}
			return b.ResolveReference(r).String(), nil
		},

		// searchParams(init) -> URLSearchParams object
		"searchParams": func(init string) map[string]interface{} {
			return searchParamsMap(init)
		},

		// encode(str) percent-encodes one query-string or
		// application/x-www-form-urlencoded component. A space becomes "+",
		// which is what both a query string and a form body expect.
		"encode": func(s string) string {
			return url.QueryEscape(s)
		},

		// decode(str) reverses encode.
		"decode": func(s string) (string, error) {
			out, err := url.QueryUnescape(s)
			if err != nil {
				return "", fmt.Errorf("url.decode: %w", err)
			}
			return out, nil
		},

		// buildQuery(pairs) renders [[name, value], ...] as an encoded query
		// string with no leading "?". This is the shape every plugin builds by
		// hand today; getting it from the host means the encoding is done once.
		"buildQuery": func(pairs [][]string) string {
			parts := make([]string, 0, len(pairs))
			for _, pair := range pairs {
				if len(pair) != 2 {
					continue
				}
				parts = append(parts, url.QueryEscape(pair[0])+"="+url.QueryEscape(pair[1]))
			}
			return strings.Join(parts, "&")
		},
	}
}

// searchParamsMap converts a query string into the JS URLSearchParams shape.
// Every method is a Go closure so goja sees a callable.
func searchParamsMap(raw string) map[string]interface{} {
	values, _ := url.ParseQuery(strings.TrimPrefix(raw, "?"))
	if values == nil {
		values = url.Values{}
	}
	return map[string]interface{}{
		"get": func(name string) interface{} {
			vals := values[name]
			if len(vals) == 0 {
				return nil
			}
			return vals[0]
		},
		"getAll": func(name string) []string {
			if vals := values[name]; vals != nil {
				return vals
			}
			return []string{}
		},
		"has": func(name string) bool {
			_, ok := values[name]
			return ok
		},
		"keys": func() []string {
			keys := make([]string, 0, len(values))
			for k := range values {
				keys = append(keys, k)
			}
			return keys
		},
		"set": func(name, value string) { values.Set(name, value) },
		"append": func(name, value string) {
			values.Add(name, value)
		},
		"delete": func(name string) { values.Del(name) },
		"toString": func() string {
			return values.Encode()
		},
		"size": int64(len(values)),
	}
}

// parsedURLMap renders a parsed URL as the JS URL object.
func parsedURLMap(u *url.URL) map[string]interface{} {
	origin := ""
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ftp":
		origin = u.Scheme + "://" + u.Host
	}
	username, password := "", ""
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}
	pathname := u.Path
	if pathname == "" {
		pathname = "/"
	}
	search := ""
	if u.RawQuery != "" {
		search = "?" + u.RawQuery
	}
	hash := ""
	if u.Fragment != "" {
		hash = "#" + u.Fragment
	}
	return map[string]interface{}{
		"href":         u.String(),
		"origin":       origin,
		"protocol":     u.Scheme + ":",
		"username":     username,
		"password":     password,
		"host":         u.Host,
		"hostname":     u.Hostname(),
		"port":         u.Port(),
		"pathname":     pathname,
		"search":       search,
		"hash":         hash,
		"searchParams": searchParamsMap(u.RawQuery),
		"toString":     func() string { return u.String() },
	}
}

// pathNamespace exposes the path algebra plugins currently do with string
// concatenation and indexOf("/").
func pathNamespace() map[string]interface{} {
	return map[string]interface{}{
		"join": func(parts ...string) string {
			return filepath.Join(parts...)
		},
		"dirname":  func(p string) string { return filepath.Dir(p) },
		"basename": func(p string) string { return filepath.Base(p) },
		"extname":  func(p string) string { return filepath.Ext(p) },
		"normalize": func(p string) string {
			return filepath.Clean(p)
		},
		"resolve": func(parts ...string) string {
			return filepath.Clean(filepath.Join(parts...))
		},
		"isAbs": func(p string) bool { return filepath.IsAbs(p) },
	}
}

// cryptoNamespace exposes hashing, HMAC, randomness and base64 so a plugin does
// not have to shell out to sha256sum/base64 or re-implement them in JS.
func cryptoNamespace() map[string]interface{} {
	return map[string]interface{}{
		// randomBytes(n) returns n random bytes as a lower-case hex string, so
		// the result is always valid UTF-8. Returning raw bytes would be
		// corrupted by goja's string conversion: invalid UTF-8 becomes U+FFFD,
		// which is neither uniform nor the length asked for.
		"randomBytes": func(n int) (string, error) {
			if n < 0 || n > cryptoMaxRandomBytes {
				return "", fmt.Errorf("randomBytes: length must be between 0 and %d, got %d", cryptoMaxRandomBytes, n)
			}
			b := make([]byte, n)
			if _, err := rand.Read(b); err != nil {
				return "", err
			}
			return hex.EncodeToString(b), nil
		},
		"sha256": func(data string) string {
			sum := sha256.Sum256([]byte(data))
			return hex.EncodeToString(sum[:])
		},
		"sha512": func(data string) string {
			sum := sha512.Sum512([]byte(data))
			return hex.EncodeToString(sum[:])
		},
		"hmacSha256": func(key, data string) string {
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write([]byte(data))
			return hex.EncodeToString(mac.Sum(nil))
		},
		"base64Encode": func(data string) string {
			return base64.StdEncoding.EncodeToString([]byte(data))
		},
		"base64Decode": func(data string) (string, error) {
			out, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return "", fmt.Errorf("base64Decode: %w", err)
			}
			return string(out), nil
		},
		// The URL-safe variants are what a JWT segment or an opaque cursor uses;
		// they are raw (unpadded) so they can be concatenated safely.
		"base64UrlEncode": func(data string) string {
			return base64.RawURLEncoding.EncodeToString([]byte(data))
		},
		"base64UrlDecode": func(data string) (string, error) {
			out, err := base64.RawURLEncoding.DecodeString(data)
			if err != nil {
				return "", fmt.Errorf("base64UrlDecode: %w", err)
			}
			return string(out), nil
		},
	}
}
