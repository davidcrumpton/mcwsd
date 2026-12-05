package script

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// hostResult is the normalized output of running a host command.
type hostResult struct {
	Stdout   string
	Stderr   string
	ExitCode int

	// Truncated reports that stdout or stderr hit hostMaxOutputBytes and the
	// rest was dropped. It is surfaced so a plugin can tell a complete result
	// from a partial one instead of silently parsing half an output.
	Truncated bool
}

const (
	// hostMaxOutputBytes caps each of stdout and stderr for one host.run. The
	// output is handed to plugin JS as a string, so an uncapped Builder lets a
	// chatty or looping command grow the daemon heap without limit.
	hostMaxOutputBytes = 8 << 20

	// hostWaitDelay bounds how long Wait blocks after the command has been
	// killed, waiting for its stdout/stderr pipes to close. A grandchild that
	// inherited them cannot hold the call open past this.
	hostWaitDelay = 2 * time.Second
)

// runHostCommand executes argv on the host with optional stdin, enforcing the
// allowed-binary gate when binaries is non-empty. A non-zero exit is returned
// in the result (exitCode), not as an error; only a local failure (disallowed
// or missing binary, context cancellation) is an error.
//
// Cancellation terminates the whole process group (see configureProcessGroup),
// and both output streams are capped, so a plugin command cannot outlive its
// call or exhaust the daemon heap.
func runHostCommand(ctx context.Context, argv []string, stdin io.Reader, binaries map[string]bool) (hostResult, error) {
	if len(argv) == 0 {
		return hostResult{}, fmt.Errorf("command argv must not be empty")
	}
	if len(binaries) > 0 && !binaries[argv[0]] {
		return hostResult{}, fmt.Errorf("binary %q is not in the plugin's allowed list", argv[0])
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = stdin
	configureProcessGroup(cmd)
	cmd.WaitDelay = hostWaitDelay

	stdout := &cappedBuffer{limit: hostMaxOutputBytes}
	stderr := &cappedBuffer{limit: hostMaxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	err := cmd.Run()
	durationMs := time.Since(start).Milliseconds()

	result := hostResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Truncated: stdout.truncated || stderr.truncated,
	}

	if err != nil {
		// Cancellation is checked first: a killed process reports an
		// ExitError with exit code -1, and a plugin that saw that as "the
		// command ran and failed" would keep going inside a call that has
		// already been torn down.
		if ctx.Err() != nil {
			return hostResult{}, ctx.Err()
		}
		// errors.As rather than a type assertion: with WaitDelay set, Wait can
		// return the ExitError joined with exec.ErrWaitDelay.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
			return result, nil
		}
		return hostResult{}, fmt.Errorf("run %s: %w", redactCommand(argv), err)
	}

	_ = durationMs
	return result, nil
}

// cappedBuffer collects at most limit bytes and records whether it dropped any.
type cappedBuffer struct {
	buf       strings.Builder
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if remaining := c.limit - c.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			c.buf.Write(p[:remaining])
			c.truncated = true
		} else {
			c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	// Always report the full length: a short write would make the child's
	// writes fail (or spin) for a reason that has nothing to do with it.
	return len(p), nil
}

// String returns the captured output, with a marker when it was truncated so
// the reader cannot mistake a partial stream for the whole one.
func (c *cappedBuffer) String() string {
	if !c.truncated {
		return c.buf.String()
	}
	return c.buf.String() + "\n[mcwsd: output truncated at " + strconv.Itoa(c.limit) + " bytes]\n"
}
