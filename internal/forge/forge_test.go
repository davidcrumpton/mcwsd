package forge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCheckAccessMapsStatuses pins the one distinction the callers rely on: a
// rejected credential is permanent (gitpush refuses to push a branch it cannot
// turn into a merge request), while everything else may be transient (the push
// goes ahead and only the merge request fails).
func TestCheckAccessMapsStatuses(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		token    string
		wantErr  bool
		wantKind bool // ErrCredentialRejected
		wantText string
	}{
		{name: "ok", status: http.StatusOK, body: `{"login":"wsd"}`, token: "good"},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`, token: "bad",
			wantErr: true, wantKind: true, wantText: "Bad credentials"},
		{name: "forbidden", status: http.StatusForbidden, body: `{"message":"insufficient scope"}`, token: "bad",
			wantErr: true, wantKind: true, wantText: "insufficient scope"},
		// /user exists on every supported forge, so a 404 is a wrong API base,
		// not a bad token — and must not be reported as one.
		{name: "not found", status: http.StatusNotFound, body: "404 page not found", token: "good",
			wantErr: true, wantText: "check the forge API base URL"},
		{name: "server error", status: http.StatusBadGateway, body: "upstream down", token: "good",
			wantErr: true, wantText: "upstream down"},
		{name: "no token", status: http.StatusOK, body: `{}`, token: "",
			wantErr: true, wantKind: true, wantText: "no API token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				if r.URL.Path != "/user" {
					t.Errorf("path = %q, want /user", r.URL.Path)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			err := CheckAccess(t.Context(), srv.URL, tt.token, "Authorization", "Bearer ")
			if tt.wantErr != (err != nil) {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if err == nil {
				if gotAuth != "Bearer "+tt.token {
					t.Fatalf("auth header = %q", gotAuth)
				}
				return
			}
			if got := errors.Is(err, ErrCredentialRejected); got != tt.wantKind {
				t.Fatalf("errors.Is(ErrCredentialRejected) = %v, want %v (%v)", got, tt.wantKind, err)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error %q does not mention %q", err, tt.wantText)
			}
		})
	}
}

// TestCheckAccessSendsTheProviderHeader keeps the provider-specific scheme in
// one place per forge: GitLab reads PRIVATE-TOKEN, the others Authorization.
func TestCheckAccessSendsTheProviderHeader(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("PRIVATE-TOKEN")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := CheckAccess(t.Context(), srv.URL, "glpat-123", "PRIVATE-TOKEN", ""); err != nil {
		t.Fatalf("CheckAccess: %v", err)
	}
	if got != "glpat-123" {
		t.Fatalf("PRIVATE-TOKEN = %q", got)
	}
}
