package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal"
)

// statusBackend is a minimal backend that answers only WorkspaceStatus, so the
// handler's classification logic can be exercised without a real runtime.
type statusBackend struct {
	internal.WorkspaceBackend
	status internal.WorkspaceStatus
}

func (b statusBackend) WorkspaceStatus(context.Context, string) internal.WorkspaceStatus {
	return b.status
}

func boolPtr(v bool) *bool { return &v }

func statusServer(b statusBackend) *http.ServeMux {
	mux := http.NewServeMux()
	s := &Server{backend: b, mux: mux}
	mux.HandleFunc("GET /workspaces/{id}/status", s.handleStatus)
	return mux
}

// A workspace whose runtime stopped outside the daemon must not be reported as
// "alive". This is the core of the finding: the old handler answered "alive"
// purely because the workspace was tracked somewhere.
func TestStatusReportsStoppedWhenRuntimeIsDown(t *testing.T) {
	mux := statusServer(statusBackend{status: internal.WorkspaceStatus{
		Known: true, Live: true, Running: boolPtr(false),
	}})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "stopped" {
		t.Fatalf("status = %v, want %q", body["status"], "stopped")
	}
}

func TestStatusReportsAliveWhenRuntimeRunning(t *testing.T) {
	mux := statusServer(statusBackend{status: internal.WorkspaceStatus{
		Known: true, Live: true, Running: boolPtr(true),
	}})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil))

	var body map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "alive" {
		t.Fatalf("status = %v, want %q", body["status"], "alive")
	}
}

// When the runtime cannot answer (no probe, or a transient probe failure),
// liveness is unknown; the workspace must still read as alive rather than be
// declared dead on no evidence.
func TestStatusReportsAliveWhenLivenessUnknown(t *testing.T) {
	mux := statusServer(statusBackend{status: internal.WorkspaceStatus{
		Known: true, Live: true, Running: nil,
	}})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil))

	var body map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "alive" {
		t.Fatalf("status = %v, want %q", body["status"], "alive")
	}
}

// A state-file-only record from a previous run is a leftover, not a live
// workspace, and must not be reported as alive.
func TestStatusReportsStoppedForStateFileOnlyWorkspace(t *testing.T) {
	mux := statusServer(statusBackend{status: internal.WorkspaceStatus{
		Known: true, Live: false,
	}})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspaces/ws-1/status", nil))

	var body map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "stopped" {
		t.Fatalf("status = %v, want %q", body["status"], "stopped")
	}
}

func TestStatusReportsNotFoundForUnknownWorkspace(t *testing.T) {
	mux := statusServer(statusBackend{status: internal.WorkspaceStatus{}})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspaces/nope/status", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404", rec.Code)
	}
}
