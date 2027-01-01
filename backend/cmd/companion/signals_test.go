package main

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestFirstSignalDrainsAndSecondForcesExit(t *testing.T) {
	sigs := make(chan os.Signal, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	forced := make(chan struct{})
	done := make(chan struct{})
	go func() { handleSignals(sigs, cancel, func() { close(forced) }); close(done) }()

	sigs <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the first signal did not cancel the context")
	}
	select {
	case <-forced:
		t.Fatal("one signal only drains; it must not force the exit")
	default:
	}
	sigs <- syscall.SIGINT
	select {
	case <-forced:
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal did not force the exit")
	}
	<-done
}

func TestAClosedSignalSourceNeverForcesExit(t *testing.T) {
	sigs := make(chan os.Signal, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	forced := false
	sigs <- syscall.SIGTERM
	close(sigs)
	handleSignals(sigs, cancel, func() { forced = true })
	if ctx.Err() == nil {
		t.Fatal("the signal did not cancel the context")
	}
	if forced {
		t.Fatal("a closed signal source must not force the exit")
	}
}
