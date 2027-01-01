package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// MaxRealizedTypes bounds one Realized read: the profit finder shows at most this many rows.
const MaxRealizedTypes = 150

// RealizedSale is the latest sale of an item whose result finance knows (L04 design section 4.8).
// Gross and Profit are exact ISK; Profit is negative for a loss and 0 for a confirmed break-even.
type RealizedSale struct {
	Type   id.Type
	Units  uint64
	Gross  money.Price
	Profit money.Amount
	SoldAt clock.Millis
}

// Realized is the finance read behind "last realized sale of this item, any origin". Only sales
// with a known profit are returned: a sale with an unknown cost basis or unconfirmed fees is not
// given as zero, and an item with none is absent from the answer. A read that fails is an error,
// never an empty answer. At most MaxRealizedTypes types per call; the workspace is the caller's.
type Realized interface {
	LastResolved(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type]RealizedSale, error)
}
