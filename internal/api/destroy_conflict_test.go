package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
)

// TestWriteBackendErrorReportsDestroyConflict covers the status a client sees
// when a destroy cannot stop an in-flight provision: 409 with the job to poll,
// not a 500 that reads like a daemon bug.
func TestWriteBackendErrorReportsDestroyConflict(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodDelete, "/workspaces/ws-abc", nil)

	s.writeBackendError(recorder, request, &internal.ProvisionStopTimeoutError{
		WorkspaceID: "ws-abc",
		JobID:       "prov-123",
		Grace:       30 * time.Second,
	})

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusConflict)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}

	var body struct {
		Error       string `json:"error"`
		WorkspaceID string `json:"workspace_id"`
		JobID       string `json:"job_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if body.WorkspaceID != "ws-abc" || body.JobID != "prov-123" {
		t.Fatalf("body = %+v, want workspace ws-abc and job prov-123", body)
	}
	// The body has to say what to do next, or a client can only retry blindly.
	if want := "GET /workspaces/ws-abc/jobs/prov-123"; !strings.Contains(body.Error, want) {
		t.Fatalf("error %q does not mention %q", body.Error, want)
	}
}

// TestWriteBackendErrorStillReportsFailure keeps the conflict case from
// swallowing the ordinary one: anything else is still a 500 carrying the error
// text.
func TestWriteBackendErrorStillReportsFailure(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodDelete, "/workspaces/ws-abc", nil)

	wrapped := fmt.Errorf("container removal failed: %w", errors.New("plugin exploded"))
	s.writeBackendError(recorder, request, wrapped)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(recorder.Body.String(), "plugin exploded") {
		t.Fatalf("body %q does not carry the error text", recorder.Body.String())
	}
}
