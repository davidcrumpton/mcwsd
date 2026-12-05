package backend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// Every runtime plugin that honours ProvisionSpec.WorkspaceBasePath creates one
// host directory per workspace, named after the instance ID core generated, and
// mounts it into the runtime as the workspace's repo. Nothing used to remove
// them: destroy tore down the container/jail/zone and left the tenant's working
// copy (including untracked files the agent wrote) on the host forever. These
// helpers are core's half of the fix — core chose the path, so core removes it.

// instanceIDRE matches the identifiers generateID("ac") produces. It is the
// only shape core will remove under --workspace-base-path: the per-instance
// directory is named after it, so a name that does not match cannot be one of
// ours and is left alone.
var instanceIDRE = regexp.MustCompile(`^ac-[0-9a-f]{12}$`)

// workspaceHostDir returns the host directory a runtime plugin creates for
// instanceID under basePath, or "" when no base path is configured (the plugin
// then keeps the workspace entirely inside the runtime and there is nothing on
// the host to clean up). It returns an error rather than a path when the
// configured base path is unsafe to derive a removal target from.
func workspaceHostDir(basePath, instanceID string) (string, error) {
	if strings.TrimSpace(basePath) == "" {
		return "", nil
	}
	dir := filepath.Join(basePath, instanceID)
	if err := validWorkspaceHostDir(basePath, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// validWorkspaceHostDir gates every removal of a workspace host directory. The
// path is derived from a base path the operator set and an instance ID core
// generated, and it is deleted with os.RemoveAll — so it has to be impossible
// for a bad base path, a stale state entry or a corrupted instance ID to point
// the removal at anything but one direct child of the configured base.
func validWorkspaceHostDir(basePath, dir string) error {
	if strings.TrimSpace(basePath) == "" {
		return fmt.Errorf("no workspace base path is configured")
	}
	if !filepath.IsAbs(basePath) {
		return fmt.Errorf("workspace base path %q is not absolute", basePath)
	}
	base := filepath.Clean(basePath)
	if base == "/" {
		return fmt.Errorf("refusing to use %q as a workspace base path", basePath)
	}
	if dir == "" {
		return fmt.Errorf("workspace host directory is empty")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("workspace host directory %q is not absolute", dir)
	}
	clean := filepath.Clean(dir)
	if clean == base {
		return fmt.Errorf("workspace host directory %q is the base path itself", dir)
	}
	if filepath.Dir(clean) != base {
		return fmt.Errorf("workspace host directory %q is not a direct child of %q", dir, base)
	}
	if !instanceIDRE.MatchString(filepath.Base(clean)) {
		return fmt.Errorf("workspace host directory %q does not end in a workspace instance id", dir)
	}
	return nil
}

// hostDirFor resolves the host directory of a workspace, preferring the live
// handle and falling back to the state entry. The fallback matters for a
// workspace recovered after a daemon restart, whose handle was rebuilt from the
// state file and never passed through the provisioning pipeline.
func (b *Backend) hostDirFor(handle *runtime.RuntimeHandle, workspaceID string) string {
	if handle != nil && handle.WorkspaceHostDir != "" {
		return handle.WorkspaceHostDir
	}
	if b.stateStore != nil {
		if e, ok := b.stateStore.Get(workspaceID); ok {
			return e.WorkspaceHostDir
		}
	}
	return ""
}

// adoptTimeout bounds the chown that re-owns a workspace's host directory. It
// runs on a context detached from the caller's (which is usually a destroy
// request that may already be cancelled) so cleanup is not skipped.
const adoptTimeout = 2 * time.Minute

// adoptWorkspaceHostDir makes the daemon's own uid the owner of everything in
// the workspace's host directory, and returns the owner it found before doing
// so (empty when it could not read it).
//
// This is not cosmetic. The directory is a host-side mount into the runtime,
// and everything written through it — core's own repo copy, which runs as root
// inside the runtime, and every file the agent creates — belongs to the
// runtime's user on the host. The daemon runs unprivileged and cannot unlink
// another user's files, so a plain os.RemoveAll after destroy fails with EPERM
// and the directory leaks just as surely as if nothing had been removed. The
// runtime is still alive here, which is the only moment the tree can be
// re-owned.
//
// It is best-effort: if the runtime has no chown, or the exec fails, the
// removal below is attempted anyway and logs what it could not remove.
func (b *Backend) adoptWorkspaceHostDir(ctx context.Context, handle *runtime.RuntimeHandle, hostDir, workspaceID string) string {
	if hostDir == "" || handle == nil || handle.Transport == nil || handle.WorkDir == "" {
		return ""
	}
	// Only runtimes that honour the base path create the directory. Checking it
	// exists keeps the chown off runtimes that keep the workspace entirely
	// inside themselves (a VM disk, a process runtime), where WorkDir is not a
	// host mount and re-owning it would be pointless.
	if info, err := os.Lstat(hostDir); err != nil || !info.IsDir() {
		return ""
	}
	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 || gid < 0 {
		return ""
	}

	adoptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptTimeout)
	defer cancel()

	previous := fileOwner(adoptCtx, handle, handle.WorkDir)
	owner := fmt.Sprintf("%d:%d", uid, gid)
	if err := chownTree(adoptCtx, handle, owner, handle.WorkDir); err != nil {
		logger.Warn("workspace_host_dir_adopt_failed", "workspace_id", workspaceID, "dir", hostDir, "error", err)
		// Still report what the tree was owned by: the chown may have failed
		// partway, and a destroy that then fails should put back what it can.
		return previous
	}
	logger.Info("workspace_host_dir_adopted", "workspace_id", workspaceID, "dir", hostDir, "owner", owner)
	return previous
}

// restoreWorkspaceHostDirOwner hands the workspace's files back to the owner
// they had before adoptWorkspaceHostDir ran. It is only called when the destroy
// that adopt was preparing for failed: the workspace is still live and must be
// left exactly as it was, because re-owning a live workspace's repo breaks git
// inside it (git refuses to operate on a repository owned by another user).
func (b *Backend) restoreWorkspaceHostDirOwner(ctx context.Context, handle *runtime.RuntimeHandle, owner, workspaceID string) {
	if owner == "" || handle == nil || handle.Transport == nil || handle.WorkDir == "" {
		return
	}
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptTimeout)
	defer cancel()
	if err := chownTree(restoreCtx, handle, owner, handle.WorkDir); err != nil {
		logger.Warn("workspace_host_dir_restore_failed",
			"workspace_id", workspaceID, "owner", owner, "error", err)
	}
}

// chownTree recursively re-owns path inside the runtime.
func chownTree(ctx context.Context, handle *runtime.RuntimeHandle, owner, path string) error {
	res, err := handle.Transport.Exec(ctx, []string{"chown", "-R", owner, path}, "", nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("chown -R %s %s exited %d: %s", owner, path, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// fileOwner reports the "uid:gid" that owns path inside the runtime, by parsing
// the numeric long listing. ls -lnd is understood by every runtime mcwsd
// supports (FreeBSD, illumos, Linux/busybox) and needs no GNU-specific flags.
// It returns "" when the listing cannot be read or parsed.
func fileOwner(ctx context.Context, handle *runtime.RuntimeHandle, path string) string {
	res, err := handle.Transport.Exec(ctx, []string{"ls", "-lnd", path}, "", nil)
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) < 4 {
		return ""
	}
	return fields[2] + ":" + fields[3]
}

// removeWorkspaceHostDir removes a workspace's host directory once the runtime
// that mounted it is confirmed gone. Callers must run it after a successful
// destroy and before dropping the state entry, so a crash in between leaves the
// entry behind for a later sweep to finish rather than orphaning the directory
// silently.
//
// A directory that cannot be removed is logged and left alone: the runtime it
// belonged to no longer exists, so keeping its state entry would only produce a
// leftover that can never be destroyed.
func (b *Backend) removeWorkspaceHostDir(hostDir, workspaceID string) {
	if hostDir == "" {
		return
	}
	if err := validWorkspaceHostDir(b.workspaceBasePath, hostDir); err != nil {
		logger.Warn("workspace_host_dir_refused", "workspace_id", workspaceID, "dir", hostDir, "error", err)
		return
	}
	// Lstat, not Stat: a symlink planted at the path must be removed as a link,
	// never followed to whatever it points at.
	info, err := os.Lstat(hostDir)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("workspace_host_dir_stat_failed", "workspace_id", workspaceID, "dir", hostDir, "error", err)
		}
		return
	}
	if !info.IsDir() {
		logger.Warn("workspace_host_dir_not_a_directory", "workspace_id", workspaceID, "dir", hostDir)
		return
	}
	if err := os.RemoveAll(hostDir); err != nil {
		logger.Warn("workspace_host_dir_remove_failed", "workspace_id", workspaceID, "dir", hostDir, "error", err)
		return
	}
	logger.Info("workspace_host_dir_removed", "workspace_id", workspaceID, "dir", hostDir)
}

// cleanupOrphanHostDirs removes per-instance host directories under
// --workspace-base-path that no tracked workspace owns. It covers the case the
// state file cannot: a directory whose state entry is already gone — from a
// daemon run that died before writing one, or from debris left by a daemon that
// did not clean up at all.
//
// The keep-set comes from the recorded host directories, not from container
// IDs, because the directory name is derived from the instance ID and the
// native resource ID does not always contain it. If any tracked entry predates
// the recording of that path, the sweep refuses to run rather than guess: a
// keep-set missing a live workspace's directory would delete a running
// tenant's working copy.
func (b *Backend) cleanupOrphanHostDirs() (int, error) {
	base := b.workspaceBasePath
	if strings.TrimSpace(base) == "" {
		return 0, nil
	}
	if !filepath.IsAbs(base) || filepath.Clean(base) == "/" {
		return 0, fmt.Errorf("refusing to sweep workspace base path %q", base)
	}
	base = filepath.Clean(base)

	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to list %s: %w", base, err)
	}

	keep := make(map[string]bool)
	for _, e := range b.stateStore.List() {
		if e.WorkspaceHostDir == "" {
			logger.Warn("workspace_host_dir_sweep_skipped",
				"workspace_id", e.WorkspaceID,
				"detail", "a tracked workspace has no recorded host directory (written by an older daemon version); refusing to sweep "+base+" until it is gone")
			return 0, nil
		}
		keep[filepath.Clean(e.WorkspaceHostDir)] = true
	}

	removed := 0
	for _, de := range entries {
		name := de.Name()
		// IsDir is false for a symlink, so a link planted in the base path is
		// skipped rather than removed or followed.
		if !de.IsDir() || !instanceIDRE.MatchString(name) {
			continue
		}
		dir := filepath.Join(base, name)
		if keep[dir] {
			continue
		}
		if err := validWorkspaceHostDir(base, dir); err != nil {
			logger.Warn("workspace_host_dir_refused", "dir", dir, "error", err)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			// Usually EPERM: a directory left by a daemon that never re-owned
			// it still holds root-owned files. Report it so the operator can
			// clear it once by hand instead of watching the filesystem fill.
			logger.Warn("workspace_host_dir_orphan_remove_failed", "dir", dir, "error", err)
			continue
		}
		logger.Info("workspace_host_dir_orphan_removed", "dir", dir)
		removed++
	}
	return removed, nil
}
