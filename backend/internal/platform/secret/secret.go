// Package secret re-exports the redacted value types of internal/kernel/secret for platform code
// and configuration. They live in the kernel so application packages, which may not import the
// platform, can hold a token or a verifier without being able to print it.
package secret

import ksecret "github.com/kaije5/eve-discord/backend/internal/kernel/secret"

// Secret is a redacted string.
type Secret = ksecret.Secret

// Bytes is a redacted byte string.
type Bytes = ksecret.Bytes

// New wraps a value.
func New(v string) Secret { return ksecret.New(v) }

// NewBytes copies b into a redacted value.
func NewBytes(b []byte) Bytes { return ksecret.NewBytes(b) }
