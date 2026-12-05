package internal

import "fmt"

// readCapBlockSize is the block size used by CapReadCommand. 64 KiB is small
// enough to stay well inside every userland's default buffer limits and large
// enough that a 64 MiB read is a thousand blocks, not sixty-five million.
const readCapBlockSize = 64 * 1024

// CapReadCommand returns a dd(1) invocation that copies at most limit bytes
// from its standard input to its standard output.
//
// dd rather than `head -c` because bs/count are POSIX and the same construct
// therefore works on coreutils, BusyBox, the BSDs and illumos without assuming
// a particular head(1) extension. There is exactly one of these helpers so the
// two call sites that cap a read — the transport's whole-file read and the job
// stream tail — cannot drift apart and start contradicting each other again.
//
// On a pipe dd can return a short block (the pipe buffer, typically 64 KiB).
// That is a property of pipes, not of the cap: a caller that reads a live
// stream must consume whatever arrives and read again from its cursor.
func CapReadCommand(limit int64) string {
	if limit <= 0 {
		return fmt.Sprintf("dd bs=%d 2>/dev/null", readCapBlockSize)
	}
	blocks := (limit + readCapBlockSize - 1) / readCapBlockSize
	return fmt.Sprintf("dd bs=%d count=%d 2>/dev/null", readCapBlockSize, blocks)
}
