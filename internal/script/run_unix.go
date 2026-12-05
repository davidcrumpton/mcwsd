//go:build unix

package script

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureProcessGroup puts the child in its own process group and makes
// cancellation kill the whole group.
//
// exec.CommandContext's default cancel kills only the direct child. A plugin
// command is normally a wrapper (sh -c, su -c, zlogin, vmctl) whose grandchild
// inherits the stdout/stderr pipes, so killing just the child leaves Wait
// blocked in the pipe-copy goroutines until that grandchild closes them — which
// it may never do. A separate process group plus a group kill is what makes
// cancellation actually terminate the command tree.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// A negative pid addresses the group created by Setpgid. ESRCH means
		// the group is already gone, which is not a cancellation failure.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
}
