// Package sde reads the manufacturing recipes of CCP's static data export (L01, ADR 0038): the
// `blueprints` table of the current release, one JSON document per line. The index is one small
// request, so the caller compares the table version with what it stored before downloading the
// table. A table on another host than the configured one is refused, and a row that cannot be
// read stops the load and names its line: a half-read recipe table would invent recipes.
package sde

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/sdeexport"
)

const blueprints = "blueprints"

// Config is how to reach the export.
type Config = sdeexport.Config

// Client reads the blueprints table. It implements application.RecipeFeed. The transport (index,
// same-origin rule, size limit, failure categories) is the shared platform/sdeexport reader.
type Client struct{ x *sdeexport.Client }

var _ application.RecipeFeed = (*Client)(nil)

// New builds a client; the base URL must be an absolute http(s) URL.
func New(cfg Config) (*Client, error) {
	x, err := sdeexport.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{x: x}, nil
}

// table is the release id and the blueprints table; ok is false when the release has none, which
// is not an error.
func (c *Client) table(ctx context.Context) (release string, t sdeexport.Table, ok bool, err error) {
	idx, err := c.x.Index(ctx)
	if err != nil {
		return "", sdeexport.Table{}, false, err
	}
	t, ok, err = idx.Table(blueprints)
	return idx.Release, t, ok, err
}

// Version is the release id and the blueprints table version; ok is false when the release has no
// such table.
func (c *Client) Version(ctx context.Context) (release, table string, ok bool, err error) {
	release, t, ok, err := c.table(ctx)
	return release, t.Version, ok, err
}

type rawQuantity struct {
	Type     *uint32 `json:"typeID"`
	Quantity *uint64 `json:"quantity"`
}

type rawManufacturing struct {
	Time      uint64        `json:"time"`
	Materials []rawQuantity `json:"materials"`
	Products  []rawQuantity `json:"products"`
}

type rawBlueprint struct {
	BlueprintType *uint32 `json:"blueprintTypeID"`
	Activities    *struct {
		Manufacturing *rawManufacturing `json:"manufacturing"`
	} `json:"activities"`
}

// recipeOf keeps a manufacturing recipe with exactly one product and at least one material, all
// quantities at least one. Anything else is not guessed at. parseRow has checked that every
// quantity has its type and amount.
func recipeOf(bp uint32, m *rawManufacturing) (application.SDERecipe, bool) {
	if m == nil || len(m.Products) != 1 || len(m.Materials) == 0 {
		return application.SDERecipe{}, false
	}
	p := m.Products[0]
	if *p.Quantity == 0 {
		return application.SDERecipe{}, false
	}
	mats := make([]industry.Material, 0, len(m.Materials))
	for _, x := range m.Materials {
		if *x.Quantity == 0 {
			return application.SDERecipe{}, false
		}
		mats = append(mats, industry.Material{Type: id.Type(*x.Type), Base: *x.Quantity})
	}
	return application.SDERecipe{
		BlueprintType: id.Type(bp),
		ProductType:   id.Type(*p.Type),
		ProductPerRun: *p.Quantity,
		TimeSeconds:   m.Time,
		Materials:     mats,
	}, true
}

// parseRow decodes one line strictly: every id and quantity must be present and fit its type.
func parseRow(line []byte) (rawBlueprint, error) {
	var row rawBlueprint
	if err := json.Unmarshal(line, &row); err != nil {
		return row, err
	}
	if row.BlueprintType == nil || row.Activities == nil {
		return row, errors.New("row has no blueprint type or activities")
	}
	if m := row.Activities.Manufacturing; m != nil {
		for _, list := range [][]rawQuantity{m.Materials, m.Products} {
			for _, q := range list {
				if q.Type == nil || q.Quantity == nil {
					return row, errors.New("quantity without type or amount")
				}
			}
		}
	}
	return row, nil
}

// Fetch downloads the manufacturing recipes of the current release.
func (c *Client) Fetch(ctx context.Context) (application.SDEBlueprints, error) {
	release, t, ok, err := c.table(ctx)
	if err != nil {
		return application.SDEBlueprints{}, err
	}
	if !ok {
		return application.SDEBlueprints{}, sdeexport.Missing("table blueprints")
	}
	body, err := c.x.Download(ctx, t)
	if err != nil {
		return application.SDEBlueprints{}, err
	}
	out := application.SDEBlueprints{ReleaseID: release, TableVersion: t.Version}
	err = sdeexport.Lines(blueprints, body, func(line []byte) error {
		row, err := parseRow(line)
		if err != nil {
			return err
		}
		if r, keep := recipeOf(*row.BlueprintType, row.Activities.Manufacturing); keep {
			out.Recipes = append(out.Recipes, r)
		} else {
			out.Skipped++
		}
		return nil
	})
	if err != nil {
		return application.SDEBlueprints{}, err
	}
	return out, nil
}
