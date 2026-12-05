package script

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// fetchCall builds a callState whose fetch policy comes from a manifest that
// grants the host of the "templates" option, which is how a real plugin scopes
// host.fetch to the operator-configured template directory.
func fetchCall(t *testing.T, templateURL string) *callState {
	t.Helper()
	r := &Runtime{Name: "fetchtest", HTTPDomains: []string{"$templates"}}
	allow := resolveHTTPAllow(r, map[string]interface{}{"templates": templateURL})
	return &callState{
		ctx:         context.Background(),
		http:        allow,
		scratchRoot: t.TempDir(),
	}
}

// TestFetchRequiresAllowList is the regression test for M3: host.fetch used to
// be a second, ungated egress path, so a plugin that declared http_domains
// could still fetch from anywhere. With no declaration it must refuse.
func TestFetchRequiresAllowList(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the server must not be reached when no allow-list is configured")
	}))
	defer ts.Close()

	c := &callState{ctx: context.Background(), scratchRoot: t.TempDir()}
	_, err := c.fetch(ts.URL+"/base.txz", nil)
	if err == nil {
		t.Fatal("host.fetch without http_domains should fail")
	}
	if !strings.Contains(err.Error(), "http_domains") {
		t.Errorf("error = %v, want it to explain that http_domains is required", err)
	}
}

// TestFetchRejectsHostOutsideAllowList covers the case the finding describes: a
// plugin allow-listed to one host must not be able to fetch from another (a
// cloud metadata endpoint, the daemon's own loopback API, ...).
func TestFetchRejectsHostOutsideAllowList(t *testing.T) {
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer allowed.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a host outside http_domains must never be contacted")
	}))
	defer other.Close()

	c := fetchCall(t, allowed.URL)

	// A host that is not on the list at all: refused before any dial, so the
	// cloud metadata endpoint and the daemon's own loopback API are both out.
	for _, url := range []string{
		"https://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		if _, err := c.fetch(url, nil); err == nil {
			t.Fatalf("fetch from %s should fail", url)
		} else if !strings.Contains(err.Error(), "http_domains") {
			t.Errorf("fetch %s: error = %v, want it to name the allow-list", url, err)
		}
	}

	// The same host on a different port is a different service.
	otherPort := strings.Replace(other.URL, "127.0.0.1:", "127.0.0.1:1", 1)
	if _, err := c.fetch(otherPort+"/base.txz", nil); err == nil {
		t.Fatal("fetch from an unlisted port should fail")
	}
	// And a second server on another port of the allow-listed host is still
	// outside the grant, because the port is part of it.
	if _, err := c.fetch(other.URL+"/base.txz", nil); err == nil {
		t.Fatal("fetch from another port on the same host should fail")
	}
}

func TestFetchAllowedHostDownloads(t *testing.T) {
	const body = "template archive bytes"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	c := fetchCall(t, ts.URL)
	path, err := c.fetch(ts.URL+"/base.txz", nil)
	if err != nil {
		t.Fatalf("fetch from an allow-listed host: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fetched file: %v", err)
	}
	if string(data) != body {
		t.Errorf("fetched %q, want %q", data, body)
	}
}

// TestFetchRejectsRedirectOffAllowList pins the redirect hop to the same gate:
// an allow-listed host that redirects elsewhere must not become an open door.
func TestFetchRejectsRedirectOffAllowList(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a redirect target outside http_domains must never be contacted")
	}))
	defer other.Close()

	var allowed *httptest.Server
	allowed = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/base.txz", http.StatusFound)
	}))
	defer allowed.Close()

	c := fetchCall(t, allowed.URL)
	if _, err := c.fetch(allowed.URL+"/base.txz", nil); err == nil {
		t.Fatal("fetch following a redirect off the allow-list should fail")
	}
}

// TestDownloadEnforcesSizeLimit covers the other half of M3: the artifact
// download used to pass limit 0, i.e. no limit at all.
func TestDownloadEnforcesSizeLimit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer ts.Close()

	c := fetchCall(t, ts.URL)
	dest := t.TempDir() + "/out"

	if err := download(context.Background(), ts.URL+"/big", dest, fetchOpts{}, 1024, c.http); err == nil {
		t.Fatal("download should refuse a body larger than its limit")
	}
	if err := download(context.Background(), ts.URL+"/ok", dest, fetchOpts{}, fetchMaxBytes, c.http); err != nil {
		t.Fatalf("download within the limit: %v", err)
	}
}

// TestDownloadRequiresAllowList keeps the fail-closed behaviour at the lowest
// level, so a future caller cannot skip the gate by calling download directly.
func TestDownloadRequiresAllowList(t *testing.T) {
	if err := download(context.Background(), "https://example.invalid/x", t.TempDir()+"/out", fetchOpts{}, 1024, nil); err == nil {
		t.Fatal("download without an allow-list should fail")
	}
}
