// Package forge defines the abstraction over git hosting providers
// (GitLab today; GitHub, Gitea, Forgejo in later phases). It covers only
// the hosting-provider-specific step of opening a merge/pull request — the
// generic git plumbing (clone, fetch, push) lives in internal/gitpush and
// is identical regardless of which forge is in play.
package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPClient is the shared client for forge REST calls. A bounded timeout
// keeps a hung forge from pinning a daemon goroutine (and the HTTP handler
// that triggered it) forever.
var HTTPClient = &http.Client{Timeout: 30 * time.Second}

// MaxResponseBytes caps how much of a forge API response is read into memory.
const MaxResponseBytes = 4 << 20

// ReadResponseBody reads at most MaxResponseBytes from r.
func ReadResponseBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, MaxResponseBytes))
}

// SleepContext waits for d or until ctx is cancelled, whichever comes first.
func SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// OpenMRRequest describes a merge/pull request to open after a branch has
// already been pushed to the remote.
type OpenMRRequest struct {
	// RepoURL is the repo's git remote URL, used as a fallback source for
	// deriving ProjectPath when it isn't set explicitly.
	RepoURL string

	// ProjectPath identifies the project/repo on the forge (e.g. GitLab's
	// URL-encoded "namespace/project" path). If empty, implementations may
	// fall back to a forge-level default or attempt to derive it from
	// RepoURL.
	ProjectPath string

	Branch      string
	BaseBranch  string
	Title       string
	Description string
}

// OpenMRResult is returned on success.
type OpenMRResult struct {
	URL string
}

// Forge opens merge/pull requests against a git hosting provider's API.
//
// Extension point: implement this interface for a new provider (GitHub,
// Gitea, Forgejo, ...) and it can be swapped in wherever a Forge is used.
type Forge interface {
	// Name identifies this forge, e.g. "gitlab".
	Name() string

	OpenMergeRequest(ctx context.Context, req OpenMRRequest) (*OpenMRResult, error)

	// CheckAccess asks the forge who the daemon's credential belongs to. It
	// answers "will opening a merge request work at all?" without touching a
	// repository, so a rejected token is discovered before a branch is pushed
	// rather than after (see gitpush.PushAndOpenMR).
	CheckAccess(ctx context.Context) error
}

// ErrCredentialRejected reports that the forge refused the daemon's credential
// (or that none is configured). It is deliberately distinct from a transport
// error: a rejected token is permanent until an operator fixes it, while an
// unreachable forge is usually transient, and only the former is a reason to
// refuse work the daemon would otherwise do.
var ErrCredentialRejected = errors.New("forge credential rejected")

// CheckAccess performs the identity request every supported forge exposes at
// <apiBase>/user, with the provider's own auth header (GitLab uses
// PRIVATE-TOKEN, GitHub and Gitea/Forgejo an Authorization scheme), and maps
// the answer onto ErrCredentialRejected.
func CheckAccess(ctx context.Context, apiBase, token, headerName, scheme string) error {
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("%w: no API token is configured for %s", ErrCredentialRejected, apiBase)
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/user"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build credential check for %s: %w", endpoint, err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set(headerName, scheme+token)
	resp, err := HTTPClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("check credentials at %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := ReadResponseBody(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s returned HTTP %d: %s", ErrCredentialRejected, endpoint, resp.StatusCode, responseSnippet(body))
	case http.StatusNotFound:
		// /user is on every supported forge, so a 404 is a wrong API base
		// rather than a bad token — a different operator mistake, and not one
		// that makes the credential itself unusable.
		return fmt.Errorf("%s returned HTTP 404: check the forge API base URL", endpoint)
	default:
		return fmt.Errorf("%s returned HTTP %d: %s", endpoint, resp.StatusCode, responseSnippet(body))
	}
}

// responseSnippet trims a forge error body to something a log line can carry.
func responseSnippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return "(empty response)"
	}
	const max = 300
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
