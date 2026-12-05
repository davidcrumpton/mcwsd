package script

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/spf13/pflag"
)

// newHTTPCall builds a callState whose host.http policy is derived from a
// manifest that references the given URL through the "api" option, which is how
// a real plugin grants itself access to an operator-configured endpoint.
func newHTTPCall(t *testing.T, apiURL string, methods ...string) *callState {
	t.Helper()
	r := &Runtime{Name: "httptest", HTTPDomains: []string{"$api"}, HTTPMethods: methods}
	allow := resolveHTTPAllow(r, map[string]interface{}{"api": apiURL})
	if !allow.enabled() {
		t.Fatalf("policy did not resolve a domain from %q", apiURL)
	}
	return &callState{ctx: context.Background(), http: allow}
}

func TestHTTPGateResolvesOptionDomainAndPort(t *testing.T) {
	allow := resolveHTTPAllow(
		&Runtime{Name: "p", HTTPDomains: []string{"$api"}},
		map[string]interface{}{"api": "https://pve.example:8006"},
	)
	if !allow.enabled() {
		t.Fatal("expected the option URL to grant a domain")
	}
	okURL, _ := url.Parse("https://pve.example:8006/api2/json/nodes")
	if err := allow.checkURL(okURL); err != nil {
		t.Fatalf("expected the configured endpoint to be allowed, got %v", err)
	}

	// The same host on a different port is a different service; it must not be
	// reachable just because the hostname matched.
	wrongPort, _ := url.Parse("https://pve.example:8007/api2/json")
	if err := allow.checkURL(wrongPort); err == nil {
		t.Fatal("expected port 8007 to be refused")
	}

	// Neither must the scheme default.
	defaultPort, _ := url.Parse("https://pve.example/api2/json")
	if err := allow.checkURL(defaultPort); err == nil {
		t.Fatal("expected port 443 to be refused when only 8006 was granted")
	}

	otherHost, _ := url.Parse("https://evil.example:8006/api2/json")
	if err := allow.checkURL(otherHost); err == nil {
		t.Fatal("expected a different host to be refused")
	}
}

func TestHTTPGateUnresolvableOptionFailsClosed(t *testing.T) {
	for _, value := range []string{"", "   ", "not a url / with spaces"} {
		allow := resolveHTTPAllow(
			&Runtime{Name: "p", HTTPDomains: []string{"$api"}},
			map[string]interface{}{"api": value},
		)
		if allow.enabled() {
			t.Fatalf("value %q should not grant a domain", value)
		}
	}
}

func TestHTTPGateLiteralHostDefaultsToStandardPorts(t *testing.T) {
	allow := resolveHTTPAllow(&Runtime{Name: "p", HTTPDomains: []string{"api.example"}}, nil)
	for _, raw := range []string{"https://api.example/x", "http://api.example/x", "https://sub.api.example/x"} {
		u, _ := url.Parse(raw)
		if err := allow.checkURL(u); err != nil {
			t.Fatalf("%s should be allowed: %v", raw, err)
		}
	}
	u, _ := url.Parse("https://api.example:8080/x")
	if err := allow.checkURL(u); err == nil {
		t.Fatal("expected a non-standard port to be refused")
	}
}

func TestHTTPRejectsNonHTTPScheme(t *testing.T) {
	allow := resolveHTTPAllow(&Runtime{Name: "p", HTTPDomains: []string{"api.example"}}, nil)
	for _, raw := range []string{"file:///etc/passwd", "ftp://api.example/x", "gopher://api.example/"} {
		u, _ := url.Parse(raw)
		if err := allow.checkURL(u); err == nil {
			t.Fatalf("%s should be refused", raw)
		}
	}
}

func TestHTTPMethodGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	cs := newHTTPCall(t, srv.URL, "GET")
	if _, err := cs.httpDo(httpRequest{method: http.MethodGet, url: srv.URL, timeout: httpDefaultTimeout}); err != nil {
		t.Fatalf("GET should be allowed: %v", err)
	}
	_, err := cs.httpDo(httpRequest{method: http.MethodPost, url: srv.URL, body: "{}", timeout: httpDefaultTimeout})
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("POST should be refused, got %v", err)
	}
}

func TestHTTPDisabledWithoutDomains(t *testing.T) {
	cs := &callState{ctx: context.Background()}
	if _, err := cs.httpDo(httpRequest{method: http.MethodGet, url: "https://api.example/"}); err == nil {
		t.Fatal("expected host.http to fail closed when the plugin declares no http_domains")
	}
}

func TestHTTPDoReturnsStatusHeadersAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer t0ken" {
			t.Errorf("Authorization = %q", got)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"a":1}` {
			t.Errorf("body = %q", string(body))
		}
		w.Header().Set("X-Test", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"data":{"ok":1}}`)
	}))
	defer srv.Close()

	cs := newHTTPCall(t, srv.URL)
	resp, err := cs.httpDo(httpRequest{
		method:  http.MethodPost,
		url:     srv.URL + "/api",
		headers: map[string]string{"Authorization": "Bearer t0ken"},
		body:    `{"a":1}`,
		timeout: httpDefaultTimeout,
	})
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp["status"] != int64(http.StatusCreated) {
		t.Fatalf("status = %v", resp["status"])
	}
	if resp["body"] != `{"data":{"ok":1}}` {
		t.Fatalf("body = %v", resp["body"])
	}
	headers, ok := resp["headers"].(map[string]interface{})
	if !ok || headers["X-Test"] == nil {
		t.Fatalf("headers = %#v", resp["headers"])
	}
}

func TestHTTPRedirectToAnotherHostIsRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "should never be reached")
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// "localhost" resolves to the same machine but is a different hostname
		// from the allow-listed 127.0.0.1, so the hop must be refused.
		http.Redirect(w, r, strings.Replace(target.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
	}))
	defer redirector.Close()

	cs := newHTTPCall(t, redirector.URL)
	_, err := cs.httpDo(httpRequest{method: http.MethodGet, url: redirector.URL, timeout: httpDefaultTimeout})
	if err == nil {
		t.Fatal("expected a cross-host redirect to be refused")
	}
	if !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("error should mention the redirect, got %v", err)
	}
}

func TestHTTPRedirectToAnotherPortIsRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "should never be reached")
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	cs := newHTTPCall(t, redirector.URL)
	_, err := cs.httpDo(httpRequest{method: http.MethodGet, url: redirector.URL, timeout: httpDefaultTimeout})
	if err == nil {
		t.Fatal("expected a redirect to another port to be refused")
	}
}

func TestHTTPInsecureTLSRequiresManifestDeclaration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()

	cs := newHTTPCall(t, srv.URL) // no http_insecure_tls in the manifest
	_, err := cs.httpDo(httpRequest{
		method: http.MethodGet, url: srv.URL, timeout: httpDefaultTimeout, insecureTLS: true,
	})
	if err == nil || !strings.Contains(err.Error(), "http_insecure_tls") {
		t.Fatalf("expected insecure_tls to be refused without a declaration, got %v", err)
	}
}

func TestHTTPRequestOptionsAreValidated(t *testing.T) {
	base := map[string]interface{}{"url": "https://api.example/x"}
	if _, err := httpRequestFromOptions(base); err != nil {
		t.Fatalf("minimal request should be valid: %v", err)
	}

	// An unknown key is an error, not silently ignored: a misspelled
	// "headers" would otherwise drop authentication without a word.
	withUnknown := map[string]interface{}{"url": "https://api.example/x", "header": map[string]interface{}{}}
	if _, err := httpRequestFromOptions(withUnknown); err == nil {
		t.Fatal("expected an unknown option to be rejected")
	}

	// The nested-headers footgun from the mcphe API is refused explicitly.
	nested := map[string]interface{}{
		"url":     "https://api.example/x",
		"headers": map[string]interface{}{"headers": map[string]interface{}{"A": "b"}},
	}
	if _, err := httpRequestFromOptions(nested); err == nil {
		t.Fatal("expected nested headers to be rejected")
	}

	noURL := map[string]interface{}{}
	if _, err := httpRequestFromOptions(noURL); err == nil {
		t.Fatal("expected a missing url to be rejected")
	}
}

func TestHTTPHeaderValuesCannotInjectNewlines(t *testing.T) {
	if _, err := headersFromOptions(map[string]interface{}{
		"X-Bad": "value\r\nInjected: yes",
	}); err == nil {
		t.Fatal("expected a newline in a header value to be rejected")
	}
	if _, err := headersFromOptions(map[string]interface{}{
		"X-Bad\r\nInjected": "value",
	}); err == nil {
		t.Fatal("expected a newline in a header name to be rejected")
	}
}

func TestHTTPBodyEncoding(t *testing.T) {
	obj, err := bodyToString(map[string]interface{}{"a": int64(1)})
	if err != nil || obj != `{"a":1}` {
		t.Fatalf("object body = %q, %v", obj, err)
	}
	arr, err := bodyToString([]interface{}{"x", "y"})
	if err != nil || arr != `["x","y"]` {
		t.Fatalf("array body = %q, %v", arr, err)
	}
	if s, _ := bodyToString("raw=1"); s != "raw=1" {
		t.Fatalf("string body = %q", s)
	}
	if s, _ := bodyToString(nil); s != "" {
		t.Fatalf("nil body = %q", s)
	}
}

func TestHTTPTimeoutIsBounded(t *testing.T) {
	if d, err := timeoutFromJS(int64(0)); err != nil || d != httpDefaultTimeout {
		t.Fatalf("0 seconds should fall back to the default, got %v %v", d, err)
	}
	if d, _ := timeoutFromJS(int64(3600)); d != httpMaxTimeout {
		t.Fatalf("an oversized timeout should be clamped, got %v", d)
	}
	if d, _ := timeoutFromJS(int64(5)); d.Seconds() != 5 {
		t.Fatalf("5 seconds = %v", d)
	}
	if _, err := timeoutFromJS("five"); err == nil {
		t.Fatal("expected a non-numeric timeout to be rejected")
	}
}

func TestHTTPResponseCapIsEnforced(t *testing.T) {
	endless := io.LimitReader(zeroReader{}, httpMaxResponseBytes+1024)
	if _, err := readBounded(endless); err == nil {
		t.Fatal("expected an oversized body to be reported as an error, not truncated")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestValidateHTTPManifest(t *testing.T) {
	opts := []Option{{Flag: "api-url", Type: "string"}}

	bad := []*Runtime{
		{Name: "p", HTTPDomains: []string{"$nope"}, Options: opts},
		{Name: "p", HTTPDomains: []string{"https://api.example"}, Options: opts},
		{Name: "p", HTTPDomains: []string{"*"}, Options: opts},
		{Name: "p", HTTPDomains: []string{"api.example/path"}, Options: opts},
		{Name: "p", HTTPDomains: []string{""}, Options: opts},
		{Name: "p", HTTPMethods: []string{" "}, Options: opts},
	}
	for _, r := range bad {
		if err := r.validateHTTPManifest(); err == nil {
			t.Fatalf("manifest %+v should be rejected", r)
		}
	}

	good := &Runtime{
		Name:        "p",
		Options:     opts,
		HTTPDomains: []string{"$api-url", "api.example", "other.example:8006"},
		HTTPMethods: []string{"GET", "POST"},
	}
	if err := good.validateHTTPManifest(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
}

// httpNamespacePluginJS exercises every new namespace from inside a real goja
// VM. The unit tests above call the Go functions directly, which would not
// catch a value goja cannot convert (a nested JS array into [][]string, a JS
// number into int, an object into map[string]interface{}).
const httpNamespacePluginJS = `
module.exports = {
  name: "httpns",
  description: "namespace probe",
  version: "0.0.0",
  os: "linux",
  isolation: "container",
  binaries: [],
  http_domains: ["$api-url"],
  options: [{ flag: "api-url", type: "string", default: "", usage: "API base URL" }],

  provision: function (spec) {
    var res = host.http.request({
      url: host.options["api-url"] + "/echo",
      method: "POST",
      headers: { "X-Probe": "yes" },
      body: { hello: "world" },
      timeout_seconds: 5
    });
    return {
      native_id: host.crypto.sha256("abc").slice(0, 12),
      work_dir: host.path.join("/a", "b"),
      username: host.url.buildQuery([["a", "1 2"], ["b", "x&y"]]),
      privilege: "root",
      status: res.status,
      body: res.body,
      parsed: host.url.parse("https://api.example:8006/p?k=v#f").hostname
    };
  },
  execArgs: function () { return ["true"]; },
  destroy: function () {},
  destroyByID: function () {},
};
`

func TestHostNamespacesThroughGoja(t *testing.T) {
	var gotHeader, gotBody, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Probe")
		gotMethod = r.Method
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "httpns.js")
	if err := os.WriteFile(path, []byte(httpNamespacePluginJS), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	fs := pflag.NewFlagSet("d", pflag.ContinueOnError)
	vals, err := BindFlags(fs, r.Options)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse([]string{"--api-url", srv.URL}); err != nil {
		t.Fatal(err)
	}
	p, err := r.NewProvisioner(vals)
	if err != nil {
		t.Fatal(err)
	}
	if !p.http.enabled() {
		t.Fatal("the $api-url reference did not resolve to a domain")
	}

	handle, err := p.Provision(context.Background(), runtime.ProvisionSpec{
		WorkspaceID: "ws-1", WorkDir: "/workspace/repo",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}

	// The request reached the server with the plugin's header and JSON body.
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q", gotMethod)
	}
	if gotHeader != "yes" {
		t.Fatalf("X-Probe = %q", gotHeader)
	}
	if gotBody != `{"hello":"world"}` {
		t.Fatalf("body = %q", gotBody)
	}

	// host.crypto.sha256("abc") = ba7816bf8f01cfea...
	if handle.NativeID != "ba7816bf8f01" {
		t.Fatalf("native_id = %q", handle.NativeID)
	}
	// host.path.join
	if handle.WorkDir != "/a/b" {
		t.Fatalf("work_dir = %q", handle.WorkDir)
	}
	// host.url.buildQuery encodes a space as "+" and "&"/"=" as escapes.
	if handle.Username != "a=1+2&b=x%26y" {
		t.Fatalf("username = %q", handle.Username)
	}
}
