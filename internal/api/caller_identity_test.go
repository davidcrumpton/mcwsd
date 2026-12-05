package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestRequestCallerIgnoresHeadersFromUntrustedPeers is the L4 regression: the
// identity headers were recorded verbatim in every audit record, so any caller
// could attribute their requests to any user in audit.jsonl.
func TestRequestCallerIgnoresHeadersFromUntrustedPeers(t *testing.T) {
	server := NewServer(nil, "test-token", WorkspaceAuthScoped)

	request := httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil)
	request.RemoteAddr = "203.0.113.9:54321"
	request.Header.Set("X-Forwarded-User", "alice")
	request.Header.Set("X-Remote-User", "bob")
	request.Header.Set("X-Authenticated-User", "carol")

	if got := server.requestCaller(request); got != "anonymous" {
		t.Fatalf("requestCaller = %q, want anonymous: an unverified identity header must not be recorded", got)
	}

	// With a token and no trusted proxy the caller is still not the header.
	request.Header.Set("Authorization", "Bearer test-token")
	if got := server.requestCaller(request); got != "bearer_token" {
		t.Fatalf("requestCaller = %q, want bearer_token", got)
	}
}

func TestRequestCallerHonoursHeadersFromTrustedProxy(t *testing.T) {
	server := NewServer(nil, "test-token", WorkspaceAuthScoped)
	if _, err := server.WithTrustedProxies([]string{"10.0.0.0/8", "127.0.0.1", "::1"}); err != nil {
		t.Fatalf("WithTrustedProxies: %v", err)
	}

	trusted := httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil)
	trusted.RemoteAddr = "10.1.2.3:443"
	trusted.Header.Set("X-Forwarded-User", "alice")
	if got := server.requestCaller(trusted); got != "alice" {
		t.Fatalf("requestCaller from a trusted proxy = %q, want alice", got)
	}

	untrusted := httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil)
	untrusted.RemoteAddr = "198.51.100.7:443"
	untrusted.Header.Set("X-Forwarded-User", "alice")
	if got := server.requestCaller(untrusted); got != "anonymous" {
		t.Fatalf("requestCaller from an untrusted peer = %q, want anonymous", got)
	}

	// A proxy that connects over IPv6 loopback must match too.
	v6 := httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil)
	v6.RemoteAddr = "[::1]:443"
	v6.Header.Set("X-Forwarded-User", "alice")
	if got := server.requestCaller(v6); got != "alice" {
		t.Fatalf("requestCaller from IPv6 loopback = %q, want alice", got)
	}
}

// TestRequestCallerSanitisesHeaderValues keeps a trusted proxy from being a
// vector for audit-log injection: a header value is trimmed, stripped of
// control characters and length-capped.
func TestRequestCallerSanitisesHeaderValues(t *testing.T) {
	server := NewServer(nil, "test-token", WorkspaceAuthScoped)
	if _, err := server.WithTrustedProxies([]string{"127.0.0.1"}); err != nil {
		t.Fatalf("WithTrustedProxies: %v", err)
	}

	request := httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil)
	request.RemoteAddr = "127.0.0.1:443"
	request.Header.Set("X-Forwarded-User", "  ali\nce\r\t  ")
	if got := server.requestCaller(request); got != "alice" {
		t.Fatalf("requestCaller = %q, want alice", got)
	}

	request.Header.Set("X-Forwarded-User", strings.Repeat("z", 4096))
	if got := server.requestCaller(request); len(got) != maxCallerLen {
		t.Fatalf("requestCaller returned %d bytes, want it capped at %d", len(got), maxCallerLen)
	}
}

func TestWithTrustedProxiesRejectsMalformedSpecs(t *testing.T) {
	server := NewServer(nil, "test-token", WorkspaceAuthScoped)
	for _, spec := range []string{"not-an-ip", "10.0.0.0/99", "*", "10.0.0.0/8/8"} {
		if _, err := server.WithTrustedProxies([]string{spec}); err == nil {
			t.Fatalf("WithTrustedProxies accepted %q", spec)
		}
	}
	// A single address becomes a /32 host route.
	if _, err := server.WithTrustedProxies([]string{"192.0.2.10"}); err != nil {
		t.Fatalf("WithTrustedProxies(192.0.2.10): %v", err)
	}
	if len(server.trustedProxies) != 1 {
		t.Fatalf("trustedProxies = %d entries, want 1", len(server.trustedProxies))
	}
}

func TestWriteBackendErrorRedactsURLCredentials(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "https userinfo",
			err:  errors.New(`clone failed: https://user:ghp_secret@github.com/acme/repo.git: auth required`),
			want: `clone failed: https://[redacted]@github.com/acme/repo.git: auth required`,
		},
		{
			name: "ssh userinfo",
			err:  errors.New("fetch ssh://git@example.com/repo.git failed"),
			want: "fetch ssh://[redacted]@example.com/repo.git failed",
		},
		{
			name: "no url at all",
			err:  errors.New("SafeEdit: pattern not found in /srv/repo/main.go"),
			want: "SafeEdit: pattern not found in /srv/repo/main.go",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/workspaces/ws-1/commit-and-pr", nil)

			server := NewServer(nil, "test-token", WorkspaceAuthScoped)
			server.writeBackendError(recorder, request, tc.err)

			if recorder.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", recorder.Code)
			}
			body := strings.TrimSpace(recorder.Body.String())
			if body != tc.want {
				t.Fatalf("body = %q, want %q", body, tc.want)
			}
			if strings.Contains(body, "ghp_secret") {
				t.Fatal("the response echoed a credential")
			}
		})
	}
}

// TestWriteBackendErrorLogsFullDetail is the other half of the L14 decision:
// the caller gets a usable message, and the operator gets the whole error plus
// the correlation ID the response already carries.
func TestWriteBackendErrorLogsFullDetail(t *testing.T) {
	originalStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = writer
	defer func() { os.Stderr = originalStderr }()

	server := NewServer(nil, "test-token", WorkspaceAuthScoped)
	request := httptest.NewRequest(http.MethodGet, "/workspaces/ws-9/file?path=/etc/x", nil)
	recorder := httptest.NewRecorder()
	server.writeBackendError(recorder, request, errors.New("docker exec ws-9 failed: no such container"))

	os.Stderr = originalStderr
	if err := writer.Close(); err != nil {
		t.Fatalf("close log pipe: %v", err)
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read log pipe: %v", err)
	}
	text := string(out)
	if !strings.Contains(text, "api_backend_error") {
		t.Fatalf("the error was not logged: %q", text)
	}
	if !strings.Contains(text, "no such container") {
		t.Fatalf("the log omitted the backend detail: %q", text)
	}
	if !strings.Contains(text, "correlation_id") {
		t.Fatalf("the log entry has no correlation id: %q", text)
	}
}
