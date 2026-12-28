package domain

import (
	"strconv"
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// ValidRequest checks a reservation request before any stock is read: a positive quantity within
// range and printable, bounded key and owner text.
func ValidRequest(r inventory.ReserveRequest) bool {
	return r.Quantity >= 1 && r.Quantity <= inventory.MaxQuantity && validText(r.IdempotencyKey) && validText(r.OwnerRef)
}

func validText(s string) bool {
	n := utf8.RuneCountInString(s)
	if n < 1 || n > inventory.MaxTextLen || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func u(v uint64) string { return strconv.FormatUint(v, 10) }

// Digest is the identity of a request body: replaying a key is safe only with the same digest.
func Digest(r inventory.ReserveRequest) string {
	return r.OwnerRef + "|" + r.Group.Source.String() + "|" + u(r.Group.LocationID) + "|" + u(uint64(r.Group.TypeID)) + "|" + u(r.Quantity)
}

// Finish moves a reservation to target (Released or Consumed). A reservation already in target
// is a no-op success; one in the other final state is ErrWrongState.
func Finish(current, target inventory.State) (changed bool, err error) {
	switch {
	case current == target:
		return false, nil
	case current == inventory.Active:
		return true, nil
	}
	return false, inventory.ErrWrongState
}
