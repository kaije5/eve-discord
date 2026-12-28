package jobs

import (
	"errors"
	"strings"
)

// Keys builds the namespaced Redis key names, so environments sharing a server never collide.
// The layout is the Rust one (crates/platform-jobs/src/keys.rs).
type Keys struct{ ns string }

// NewKeys rejects an empty namespace: keys without one would collide.
func NewKeys(namespace string) (Keys, error) {
	if strings.TrimSpace(namespace) == "" {
		return Keys{}, errors.New("jobs: the key namespace must not be empty")
	}
	return Keys{ns: namespace}, nil
}

func (k Keys) key(name string) string { return k.ns + ":" + name }

// StreamPrefix is shared by every stream name: "{namespace}:".
func (k Keys) StreamPrefix() string { return k.ns + ":" }

// Stream is the stream of a queue.
func (k Keys) Stream(q Queue) string { return k.key(q.Suffix()) }

// DeadLetter is the stream of messages that will not be retried.
func (k Keys) DeadLetter() string { return k.key("jobs:dead-letter") }

// Delayed is the sorted set of retries waiting for their due time.
func (k Keys) Delayed() string { return k.key("jobs:delayed") }

// Lease is the key of a named lease.
func (k Keys) Lease(name string) string { return k.key("lock:" + name) }

// Epoch is set once Redis is in use; its absence at start means Redis lost its data.
func (k Keys) Epoch() string { return k.key("epoch") }
