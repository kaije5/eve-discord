package domain

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// Limits of manual stock, floors and names (ADR 0030).
const (
	// MaxQuantity is the most units one entry, floor or reservation may hold: ESI's 32-bit limit.
	MaxQuantity = inventory.MaxQuantity
	maxAlias    = 80
	maxAuthor   = 32
	// FirstStructureID is where structure ids start; a lower id is an NPC station the SDE can name.
	FirstStructureID = 1_000_000_000_000
)

// InvalidError is a request the caller can fix. Message is a fixed, user-safe sentence.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(msg string) error { return &InvalidError{msg} }

// CheckQuantity accepts 1 to MaxQuantity.
func CheckQuantity(q uint64) error {
	if q < 1 || q > MaxQuantity {
		return invalid("quantity must be between 1 and 2147483647")
	}
	return nil
}

// CheckFloor accepts 0 (clear the floor) to MaxQuantity.
func CheckFloor(q uint64) error {
	if q > MaxQuantity {
		return invalid("quantity must be between 0 and 2147483647")
	}
	return nil
}

// CheckLocation refuses the empty place.
func CheckLocation(loc uint64) error {
	if loc == 0 {
		return invalid("choose a location")
	}
	return nil
}

func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// CleanAlias trims a private place name and checks it: 1 to 80 characters, no control characters.
func CleanAlias(s string) (string, error) {
	s = strings.TrimSpace(s)
	if n := utf8.RuneCountInString(s); n < 1 || n > maxAlias || !printable(s) {
		return "", invalid("a name has 1 to 80 characters and no line breaks or tabs")
	}
	return s, nil
}

// CheckAuthor accepts who made a change: 1 to 32 printable characters.
func CheckAuthor(s string) error {
	if n := utf8.RuneCountInString(s); n < 1 || n > maxAuthor || !printable(s) {
		return invalid("author is not valid")
	}
	return nil
}

// WellFormedStockID reports whether s can be a manual stock id: 32 lowercase hexadecimal
// characters. Anything else cannot exist, so it is not found.
func WellFormedStockID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
