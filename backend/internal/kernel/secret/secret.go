// Package secret holds values that must never reach a log line, an error, a JSON document or a
// debug print: tokens, keys and URLs with passwords. Every formatting path prints a fixed
// placeholder; only Reveal returns the value, and only the code that uses it should call that.
package secret

import (
	"fmt"
	"log/slog"
)

const placeholder = "[redacted]"

// Secret is a redacted string.
type Secret struct{ v string }

// New wraps a value.
func New(v string) Secret { return Secret{v} }

// Reveal returns the value. Call it only where the value is used.
func (s Secret) Reveal() string { return s.v }

// IsEmpty reports whether no value is set.
func (s Secret) IsEmpty() bool { return s.v == "" }

func (Secret) String() string               { return placeholder }
func (Secret) GoString() string             { return placeholder }
func (Secret) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(placeholder)) }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + placeholder + `"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte(placeholder), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue(placeholder) }

// Bytes is a redacted byte string, such as an encryption key.
type Bytes struct{ v []byte }

// NewBytes copies b, so later changes to the argument do not reach the stored value.
func NewBytes(b []byte) Bytes { return Bytes{append([]byte(nil), b...)} }

// Reveal returns a copy of the value.
func (b Bytes) Reveal() []byte { return append([]byte(nil), b.v...) }

func (Bytes) String() string               { return placeholder }
func (Bytes) GoString() string             { return placeholder }
func (Bytes) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(placeholder)) }
func (Bytes) MarshalJSON() ([]byte, error) { return []byte(`"` + placeholder + `"`), nil }
func (Bytes) MarshalText() ([]byte, error) { return []byte(placeholder), nil }
func (Bytes) LogValue() slog.Value         { return slog.StringValue(placeholder) }
