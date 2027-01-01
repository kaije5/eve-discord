package app

import (
	"context"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	finapp "github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// Compile-time proof that finance's read fits the port planning declared for the profit finder.
var _ planapp.Realized = financeRealized{}

// financeRealized gives planning finance's last resolved sale per item in planning's own shape, so
// planning never imports finance. It maps plain values and holds no rule.
type financeRealized struct{ svc *finapp.Service }

func (f financeRealized) LastResolved(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type]planapp.RealizedSale, error) {
	ask := make([]uint32, len(types))
	for i, t := range types {
		ask[i] = uint32(t)
	}
	got, err := f.svc.LastResolved(ctx, ws, ask)
	if err != nil {
		return nil, err
	}
	out := make(map[id.Type]planapp.RealizedSale, len(got))
	for typ, s := range got {
		gross, err := money.NewPrice(s.Gross)
		if err != nil {
			return nil, fmt.Errorf("finance sale of type %d: %w", typ, err)
		}
		profit, err := money.NewAmount(s.Profit)
		if err != nil {
			return nil, fmt.Errorf("finance sale of type %d: %w", typ, err)
		}
		out[id.Type(typ)] = planapp.RealizedSale{Type: id.Type(s.TypeID), Units: s.Quantity, Gross: gross, Profit: profit, SoldAt: s.SoldAt}
	}
	return out, nil
}
