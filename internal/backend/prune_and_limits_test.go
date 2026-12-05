package backend

import (
	"context"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/davidcrumpton/mcwsd/internal/state"
)

// TestProvisionLogIsBoundedAndCheap is the L6 regression. appendLogLocked used
// `j.log += …`, which re-copied the whole retained window on every progress
// line: O(n^2) in the number of lines. The fix appends into a byte slice and
// compacts it periodically, so the buffer stays within a fixed multiple of the
// cap and the total copying is linear.
func TestProvisionLogIsBoundedAndCheap(t *testing.T) {
	const maxLogBytes = 64 << 10
	job := &provisionJob{maxLogBytes: maxLogBytes}

	const lines = 5000
	line := strings.Repeat("x", 100)

	// String concatenation re-copies the whole retained window per line, so
	// the old implementation allocated hundreds of megabytes here. Appending
	// into a byte slice allocates a couple of megabytes at most, so the two
	// are two orders of magnitude apart and the threshold is unambiguous.
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)

	job.mu.Lock()
	for i := 0; i < lines; i++ {
		job.appendLogLocked(line)
	}
	size := len(job.log)
	job.mu.Unlock()

	goruntime.ReadMemStats(&after)

	if int64(size) > logCompactSlack*maxLogBytes {
		t.Fatalf("log grew to %d bytes with a %d-byte cap; the retained window is not bounded", size, maxLogBytes)
	}
	if size == 0 {
		t.Fatal("log is empty; nothing was appended")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 20<<20 {
		t.Fatalf("appending %d lines allocated %d bytes with a %d-byte cap; the log is being re-copied per line",
			lines, allocated, maxLogBytes)
	}
}

// TestProvisionLogKeepsTheTail pins that trimming keeps whole JSON records:
// the client parses the tail as newline-delimited JSON, so a compaction that
// cut mid-record would corrupt the first line it returns.
func TestProvisionLogKeepsTheTail(t *testing.T) {
	const maxLogBytes = 512
	job := &provisionJob{maxLogBytes: maxLogBytes}

	job.mu.Lock()
	for i := 0; i < 200; i++ {
		job.appendLogLocked(strings.Repeat("y", 40))
	}
	log := string(job.log)
	job.mu.Unlock()

	if !strings.HasPrefix(log, "{") {
		head := log
		if len(head) > 60 {
			head = head[:60]
		}
		t.Fatalf("retained window starts mid-record: %q", head)
	}
	if !strings.HasSuffix(log, "\n") {
		t.Fatal("retained window does not end on a record boundary")
	}
}

// TestSyncProvisionCountsAgainstJobLimit is the L7 regression. The blocking
// path called runProvision directly, bypassing the --max-jobs-total check that
// only startProvisionJob performed, so N concurrent blocking provisions spawned
// N runtimes whatever the limit said.
func TestSyncProvisionCountsAgainstJobLimit(t *testing.T) {
	b := newProvisionTestBackend(t)
	b.jobLimits.MaxTotal = 1

	// Occupy the only slot the way a concurrent blocking provision would.
	b.provMu.Lock()
	b.inflightSync = 1
	b.provMu.Unlock()

	_, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err == nil {
		t.Fatal("a blocking provision was admitted while the only job slot was taken")
	}
	if !strings.Contains(err.Error(), "active job") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestSyncProvisionCountsAgainstMaxWorkspaces covers the other half of L7: the
// --capacity-max-workspaces gate sampled len(workspaces) only, so a burst of
// concurrent requests all saw the same pre-burst count.
func TestSyncProvisionCountsAgainstMaxWorkspaces(t *testing.T) {
	b := newProvisionTestBackend(t)
	b.maxWorkspaces = 1

	b.provMu.Lock()
	b.inflightSync = 1
	b.provMu.Unlock()

	_, err := b.Provision(context.Background(), internal.ProvisionRequest{})
	if err == nil {
		t.Fatal("a provision was admitted past the workspace ceiling because in-flight work was not counted")
	}
	if !strings.Contains(err.Error(), "in-flight") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestSyncProvisionReleasesItsSlot checks the reservation is not leaked: after
// a successful blocking provision the daemon is back to zero in-flight work, so
// the next request is admitted.
func TestSyncProvisionReleasesItsSlot(t *testing.T) {
	b := newProvisionTestBackend(t)
	b.jobLimits.MaxTotal = 1

	if _, err := b.Provision(context.Background(), internal.ProvisionRequest{}); err != nil {
		t.Fatalf("first provision: %v", err)
	}
	b.provMu.Lock()
	inflight := b.inflightSync
	b.provMu.Unlock()
	if inflight != 0 {
		t.Fatalf("in-flight provisions = %d after the call returned, want 0", inflight)
	}

	if _, err := b.Provision(context.Background(), internal.ProvisionRequest{}); err != nil {
		t.Fatalf("second provision should be admitted: %v", err)
	}
}

// cancelOnDestroyProvisioner cancels the prune's context from inside the
// destroy, which is what a shutdown signal arriving mid-prune looks like.
type cancelOnDestroyProvisioner struct {
	provisionStub
	cancel context.CancelFunc
}

func (p *cancelOnDestroyProvisioner) DestroyByID(ctx context.Context, _ string) error {
	if p.cancel != nil {
		p.cancel()
	}
	// A real removal issues several transport calls, each of which fails once
	// its context is done.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Millisecond):
		return nil
	}
}

// TestPruneDestroySurvivesShutdownCancellation is the L9 regression: the prune
// loop's context is cancelled at shutdown, and a destroy that inherited it
// aborted mid-removal, leaving a live runtime whose state entry was already
// gone — exactly the leftover the prune exists to prevent.
func TestPruneDestroySurvivesShutdownCancellation(t *testing.T) {
	b := newProvisionTestBackend(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.provisioner = &cancelOnDestroyProvisioner{
		provisionStub: provisionStub{root: t.TempDir()},
		cancel:        cancel,
	}

	if err := b.stateStore.Add(state.Entry{
		WorkspaceID:   "ws-stale",
		ContainerID:   "cid-stale",
		ContainerName: "ws-stale",
		CreatedAt:     time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("state add: %v", err)
	}

	removed, failed := b.Prune(ctx, time.Minute)
	if removed != 1 || failed != 0 {
		t.Fatalf("Prune removed=%d failed=%d, want 1/0 — the destroy was aborted by the cancelled context", removed, failed)
	}
	if _, ok := b.stateStore.Get("ws-stale"); ok {
		t.Fatal("state entry survived a successful prune")
	}
}

// TestPruneStopsStartingNewDestroysAfterCancellation keeps the other half of
// the fix honest: detaching the destroy must not mean the prune keeps reaping
// workspaces after the daemon is shutting down.
func TestPruneStopsStartingNewDestroysAfterCancellation(t *testing.T) {
	b := newProvisionTestBackend(t)
	destroyed := 0
	b.provisioner = &countingDestroyProvisioner{provisionStub: provisionStub{root: t.TempDir()}, count: &destroyed}

	for _, id := range []string{"ws-a", "ws-b"} {
		if err := b.stateStore.Add(state.Entry{
			WorkspaceID:   id,
			ContainerID:   "cid-" + id,
			ContainerName: id,
			CreatedAt:     time.Now().Add(-2 * time.Hour),
		}); err != nil {
			t.Fatalf("state add: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	removed, _ := b.Prune(ctx, time.Minute)
	if removed != 0 || destroyed != 0 {
		t.Fatalf("Prune removed=%d destroys=%d after cancellation, want 0/0", removed, destroyed)
	}
}

type countingDestroyProvisioner struct {
	provisionStub
	count *int
}

func (p *countingDestroyProvisioner) DestroyByID(context.Context, string) error {
	*p.count++
	return nil
}

var _ runtime.Provisioner = (*cancelOnDestroyProvisioner)(nil)

// TestProvisionJobStatusDoesNotRaceLogCompaction pins that the status reader
// copies the log while holding the job lock. The log is now compacted in place,
// so handing the byte slice to a reader and converting it afterwards would read
// bytes another goroutine is moving. Run with -race.
func TestProvisionJobStatusDoesNotRaceLogCompaction(t *testing.T) {
	job := &provisionJob{id: "prov-race", maxLogBytes: 1024, status: internal.ProcessRunning}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 0; i < 2000; i++ {
			job.appendLog(strings.Repeat("z", 50))
		}
	}()

	b := &Backend{}
	for i := 0; i < 500; i++ {
		result := b.provisionJobStatus(job, "")
		if result == nil {
			t.Fatal("provisionJobStatus returned nil")
		}
	}
	<-writerDone
}
