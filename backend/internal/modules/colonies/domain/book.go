package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Recipe is what a factory consumes and makes in one cycle.
type Recipe struct {
	CycleSecs uint64
	Inputs    []Stack
	Output    Stack
}

// NewRecipe is a recipe with the schematic id it is stored under.
type NewRecipe struct {
	ID uint32
	Recipe
}

// Book is versioned recipe data derived from the SDE. A nil or empty book is a state ("unknown
// recipe"), never invented data: the repository holds no verified copy of the recipes.
type Book struct {
	version string
	recipes map[uint32]Recipe
}

// ErrBook means the schematics file is not valid. Nothing is guessed from a bad file: a wrong row
// would forecast wrong numbers without a sign.
var ErrBook = errors.New("the schematics file is not valid")

// NewBook validates recipes: a blank version, a duplicate id, a zero cycle, no inputs or a zero
// quantity is refused.
func NewBook(version string, recipes []NewRecipe) (*Book, error) {
	if strings.TrimSpace(version) == "" {
		return nil, ErrBook
	}
	b := &Book{version: version, recipes: make(map[uint32]Recipe, len(recipes))}
	for _, r := range recipes {
		valid := r.CycleSecs > 0 && r.Output.Amount > 0 && len(r.Inputs) > 0
		for _, in := range r.Inputs {
			valid = valid && in.Amount > 0
		}
		if !valid {
			return nil, ErrBook
		}
		if _, dup := b.recipes[r.ID]; dup {
			return nil, ErrBook
		}
		b.recipes[r.ID] = Recipe{CycleSecs: r.CycleSecs, Inputs: append([]Stack(nil), r.Inputs...), Output: r.Output}
	}
	return b, nil
}

type rawStack struct {
	Type     *uint32 `json:"type_id"`
	Quantity *uint64 `json:"quantity"`
}

type rawBook struct {
	Version    *string `json:"version"`
	Schematics *[]struct {
		ID        *uint32     `json:"schematic_id"`
		CycleSecs *uint64     `json:"cycle_secs"`
		Inputs    *[]rawStack `json:"inputs"`
		Output    *rawStack   `json:"output"`
	} `json:"schematics"`
}

// ParseBook reads the operator's JSON file:
//
//	{"version": "...", "schematics": [{"schematic_id": 1, "cycle_secs": 1800,
//	  "inputs": [{"type_id": 100, "quantity": 3000}], "output": {"type_id": 200, "quantity": 20}}]}
//
// Every field is required. Unknown fields are ignored, as in the Rust reference.
func ParseBook(text []byte) (*Book, error) {
	dec := json.NewDecoder(bytes.NewReader(text))
	var raw rawBook
	if err := dec.Decode(&raw); err != nil {
		return nil, ErrBook
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrBook
	}
	if raw.Version == nil || raw.Schematics == nil {
		return nil, ErrBook
	}
	var recipes []NewRecipe
	for _, s := range *raw.Schematics {
		if s.ID == nil || s.CycleSecs == nil || s.Inputs == nil || s.Output == nil || s.Output.Type == nil || s.Output.Quantity == nil {
			return nil, ErrBook
		}
		r := NewRecipe{ID: *s.ID, Recipe: Recipe{CycleSecs: *s.CycleSecs, Output: Stack{Type: idType(*s.Output.Type), Amount: *s.Output.Quantity}}}
		for _, in := range *s.Inputs {
			if in.Type == nil || in.Quantity == nil {
				return nil, ErrBook
			}
			r.Inputs = append(r.Inputs, Stack{Type: idType(*in.Type), Amount: *in.Quantity})
		}
		recipes = append(recipes, r)
	}
	return NewBook(*raw.Version, recipes)
}

// Version names the data the recipes came from.
func (b *Book) Version() string {
	if b == nil {
		return ""
	}
	return b.version
}

// Recipe finds a schematic. A nil book has none.
func (b *Book) Recipe(schematic uint32) (Recipe, bool) {
	if b == nil {
		return Recipe{}, false
	}
	r, ok := b.recipes[schematic]
	return r, ok
}

// Len is the number of recipes.
func (b *Book) Len() int {
	if b == nil {
		return 0
	}
	return len(b.recipes)
}

func (b *Book) String() string {
	return fmt.Sprintf("schematics %q (%d recipes)", b.Version(), b.Len())
}
