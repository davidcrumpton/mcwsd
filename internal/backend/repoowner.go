package backend

import (
	"context"
	"fmt"
	"strings"

	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// ensureRepoUsable makes sure git can operate on the cloned working copy before
// the workspace is reported as ready.
//
// The copy into the runtime arrives with whatever ownership the copy mechanism
// left behind: a streamed tar archive used to reproduce the daemon's host uid,
// a container copy keeps the source's. git refuses to touch a repository owned
// by another user ("detected dubious ownership in repository at ..."), and the
// failure is invisible at provisioning time — the clone is complete, the files
// are all there, and only the agent's first `git status` fails, with an
// instruction to run `git config --global --add safe.directory` by hand.
//
// So: ask git whether it accepts the repository, and if the answer is the
// ownership complaint, hand the tree to the user that runs commands here and ask
// again. Anything else — git is not installed yet, the directory is not a
// repository — is not an ownership problem and is left alone.
func ensureRepoUsable(ctx context.Context, handle *runtime.RuntimeHandle, wsID string) error {
	if handle == nil || handle.Transport == nil || handle.WorkDir == "" {
		return nil
	}
	out, err := gitAcceptsRepo(ctx, handle)
	if err == nil {
		return nil
	}
	if !isDubiousOwnership(out) {
		// Not our failure to explain: a runtime without git, or a working copy
		// that is not a repository, is reported by whatever needs it later.
		logger.Info("repo_ownership_check_skipped", "workspace_id", wsID, "detail", strings.TrimSpace(out))
		return nil
	}

	owner := strings.TrimSpace(handle.Username)
	if owner == "" {
		owner = "root"
	}
	logger.Warn("repo_ownership_mismatch", "workspace_id", wsID, "owner", owner, "detail", strings.TrimSpace(out))
	if chownErr := chownTree(ctx, handle, owner, handle.WorkDir); chownErr != nil {
		return fmt.Errorf("working copy is owned by another user and could not be handed to %s: %w (git said: %s)",
			owner, chownErr, strings.TrimSpace(out))
	}
	out, err = gitAcceptsRepo(ctx, handle)
	if err != nil {
		return fmt.Errorf("git still refuses the working copy after chown to %s: %w (git said: %s)",
			owner, err, strings.TrimSpace(out))
	}
	logger.Info("repo_ownership_repaired", "workspace_id", wsID, "owner", owner)
	return nil
}

// gitAcceptsRepo runs a read-only git command that fails on an ownership
// mismatch. It returns the combined output either way, because the caller needs
// git's own words to tell "wrong owner" from "no git here".
func gitAcceptsRepo(ctx context.Context, handle *runtime.RuntimeHandle) (string, error) {
	res, err := handle.Transport.Exec(ctx, []string{"git", "-C", handle.WorkDir, "rev-parse", "--is-inside-work-tree"}, "", nil)
	if err != nil {
		return "", err
	}
	out := res.Stdout + res.Stderr
	if res.ExitCode != 0 {
		return out, fmt.Errorf("git rev-parse exited %d", res.ExitCode)
	}
	return out, nil
}

// isDubiousOwnership reports whether git refused because of the repository's
// owner. The message is git's own and has been stable since 2.35.5:
// "fatal: detected dubious ownership in repository at '/workspace/repo'".
func isDubiousOwnership(out string) bool {
	return strings.Contains(strings.ToLower(out), "dubious ownership")
}
