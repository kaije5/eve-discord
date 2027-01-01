package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// handleSignals implements the shutdown contract of the Rust binary: the first signal cancels the
// context so the services drain, the second calls force (a drain that hangs must not trap the
// operator). A closed source ends the function and never forces.
func handleSignals(sigs <-chan os.Signal, cancel context.CancelFunc, force func()) {
	if _, ok := <-sigs; !ok {
		return
	}
	cancel()
	if _, ok := <-sigs; ok {
		force()
	}
}

// signalContext returns a context that a first SIGINT or SIGTERM cancels and a second one turns
// into an immediate exit with status 1.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go handleSignals(sigs, cancel, func() {
		os.Stderr.WriteString("second signal: forcing exit\n")
		os.Exit(1)
	})
	return ctx, func() { signal.Stop(sigs); cancel() }
}
