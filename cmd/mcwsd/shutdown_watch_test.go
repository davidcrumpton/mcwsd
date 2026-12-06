package main

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

// The first termination signal must cancel startup work immediately and close
// the channel the startup checks and the final wait observe. Before the fix,
// startup ran on context.Background() and a signal could not stop it.
func TestWatchShutdownCancelsStartup(t *testing.T) {
	signals := make(chan os.Signal, 2)
	done := make(chan struct{})
	defer close(done)

	startupCtx, startupCancel := context.WithCancel(context.Background())
	defer startupCancel()

	var firstSignal os.Signal
	seen := watchShutdown(signals, done,
		func(sig os.Signal) { firstSignal = sig; startupCancel() },
		func(os.Signal) { t.Error("onSecond called on the first signal") })

	signals <- syscall.SIGTERM

	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown channel was not closed after the first signal")
	}

	if firstSignal != syscall.SIGTERM {
		t.Fatalf("onSignal got %v, want SIGTERM", firstSignal)
	}
	if startupCtx.Err() == nil {
		t.Fatal("startup context was not cancelled by the signal")
	}
	if !receivedShutdown(seen) {
		t.Fatal("receivedShutdown reported false after the signal")
	}
}

// A second signal must reach the force-exit hook, which the old single-slot
// buffered channel silently dropped.
func TestWatchShutdownSecondSignalForcesExit(t *testing.T) {
	signals := make(chan os.Signal, 2)
	done := make(chan struct{})
	defer close(done)

	second := make(chan os.Signal, 1)
	seen := watchShutdown(signals, done,
		func(os.Signal) {},
		func(sig os.Signal) { second <- sig })

	signals <- syscall.SIGINT
	<-seen
	signals <- syscall.SIGTERM

	select {
	case sig := <-second:
		if sig != syscall.SIGTERM {
			t.Fatalf("onSecond got %v, want SIGTERM", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second signal did not reach the force-exit hook")
	}
}

// Closing done before any signal must release the watcher without calling
// either hook, so runDaemon returning early does not leak a goroutine.
func TestWatchShutdownReleasesOnDone(t *testing.T) {
	signals := make(chan os.Signal, 2)
	done := make(chan struct{})

	called := make(chan struct{}, 1)
	seen := watchShutdown(signals, done,
		func(os.Signal) { called <- struct{}{} },
		func(os.Signal) { called <- struct{}{} })

	close(done)
	select {
	case <-called:
		t.Fatal("a hook fired after done was closed")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-seen:
		t.Fatal("shutdown channel closed without a signal")
	default:
	}
}

func TestReceivedShutdownEmptyChannel(t *testing.T) {
	ch := make(chan struct{})
	if receivedShutdown(ch) {
		t.Fatal("receivedShutdown reported true on an empty channel")
	}
	close(ch)
	if !receivedShutdown(ch) {
		t.Fatal("receivedShutdown reported false on a closed channel")
	}
}
