//go:build !unix

package script

import "os/exec"

// configureProcessGroup is a no-op where POSIX process groups do not exist.
// Cancellation still kills the direct child, and cmd.WaitDelay closes the
// output pipes after a short grace period instead of blocking on a grandchild
// that inherited them.
func configureProcessGroup(cmd *exec.Cmd) {}
