// Package parity is the G06 comparison harness. Until G08 it ran the pinned Rust reference (L02,
// tag v0.1.0-rc.6, with a clock seam) beside the Go candidate against separate disposable
// databases seeded from one synthetic snapshot and compared them after every step. That
// comparison is recorded: contracts/parity/golden holds the normalised result of the Rust run for
// each scenario in contracts/parity/scenarios, and this package replays every scenario on Go and
// compares with it. The comparison engine itself is internal/compare; this package supplies the
// real Go target, the state dump and the rules of what may differ.
//
// The code lives in test files: nothing here is part of the product. See
// docs/development/testing.md (parity harness) for how to run it.
package parity
