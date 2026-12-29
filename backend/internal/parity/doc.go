// Package parity is the G06 comparison harness: it runs the pinned Rust reference (L02, tag
// v0.1.0-rc.6, with the clock seam of contracts/parity/rust) and the Go candidate against separate
// disposable databases seeded from one synthetic snapshot, drives both with the same scenario over
// HTTP, and compares what they answered and what they left behind after every step and every
// replay. The comparison engine itself is internal/compare; this package supplies the two real
// targets, the state dump and the rules of what may differ.
//
// The code lives in test files: nothing here is part of the product. See
// docs/development/testing.md (parity harness) for how to run it.
package parity
