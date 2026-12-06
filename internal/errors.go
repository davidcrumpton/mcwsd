package internal

import (
	"fmt"
	"time"
)

// ProvisionStopTimeoutError reports that a destroy could not stop the
// workspace's in-flight provisioning pipeline within the grace period, so the
// runtime that pipeline created is not yet known to be gone.
//
// It is a distinct type rather than a plain error so the API can answer 409
// Conflict and name the job to poll. Nothing has gone wrong: the daemon simply
// cannot yet claim the destroy succeeded, and saying so is the whole point —
// a 204 over a VM that is still booting is what this type exists to prevent.
type ProvisionStopTimeoutError struct {
	WorkspaceID string
	// JobID is the background provision job to poll. It is empty when the
	// pipeline belongs to a blocking Provision call, which has no job record:
	// the caller can only retry the destroy.
	JobID string
	Grace time.Duration
}

func (e *ProvisionStopTimeoutError) Error() string {
	if e.JobID == "" {
		return fmt.Sprintf(
			"workspace %s is still being provisioned by a blocking request, which did not stop within %s; "+
				"the destroy did not happen — retry it",
			e.WorkspaceID, e.Grace)
	}
	return fmt.Sprintf(
		"workspace %s is still being provisioned: provision job %s did not stop within %s; "+
			"poll GET /workspaces/%s/jobs/%s and retry the destroy",
		e.WorkspaceID, e.JobID, e.Grace, e.WorkspaceID, e.JobID)
}
