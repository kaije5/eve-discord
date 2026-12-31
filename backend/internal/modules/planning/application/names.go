package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// NameHit is one catalog search result.
type NameHit struct {
	ID   uint64
	Name string
}

// Names is what the build planner page needs from the static data catalog: the names of ids and two
// bounded searches. An id the catalog does not hold is left out of the answer. `internal/app`
// adapts market data's store to it, so planning never imports market data.
type Names interface {
	TypeNames(ctx context.Context, types []id.Type) (map[id.Type]string, error)
	StationNames(ctx context.Context, stations []uint64) (map[uint64]string, error)
	RegionNames(ctx context.Context, regions []id.Region) (map[id.Region]string, error)
	SearchItems(ctx context.Context, text string, limit int) ([]NameHit, error)
	SearchStations(ctx context.Context, text string, limit int) ([]NameHit, error)
}
