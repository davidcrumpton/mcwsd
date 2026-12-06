package wsdclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A DELETE that the daemon rejects must surface as an error. Before the fix,
// Destroy and CancelJob closed the body and returned nil, so a 401/404/500
// looked like a successful teardown.
func TestDestroyReturnsErrorOnNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "workspace not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin")
	err := c.Destroy(context.Background(), "ws-a")
	if err == nil {
		t.Fatal("Destroy returned nil for a 404 response")
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "workspace not found") {
		t.Fatalf("Destroy error = %q, want status and server message", err)
	}
}

func TestCancelJobReturnsErrorOnNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "job not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin")
	err := c.CancelJob(context.Background(), "ws-a", "job-1")
	if err == nil {
		t.Fatal("CancelJob returned nil for a 404 response")
	}
	if !strings.Contains(err.Error(), "job not found") {
		t.Fatalf("CancelJob error = %q, want server message", err)
	}
}

func TestDestroyAndCancelJobSucceedOn204(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin")
	if err := c.Destroy(context.Background(), "ws-a"); err != nil {
		t.Fatalf("Destroy on 204: %v", err)
	}
	if err := c.CancelJob(context.Background(), "ws-a", "job-1"); err != nil {
		t.Fatalf("CancelJob on 204: %v", err)
	}
}
