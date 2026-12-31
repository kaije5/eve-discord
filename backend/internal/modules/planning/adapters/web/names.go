package web

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// Names is the catalog the name routes read (ADR 0046, T9b).
type Names = application.Names

// NameHit is one catalog search result.
type NameHit = application.NameHit

// WithNames mounts the name routes too.
func (h *Handler) WithNames(n Names) *Handler { h.lookup = n; return h }

func (h *Handler) nameMounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/planning/names", Handler: http.HandlerFunc(h.names)},
		{Pattern: "GET /api/v1/planning/names/search", Handler: http.HandlerFunc(h.namesSearch)},
	}
}

// MaxNames is the most distinct ids one names request may carry, over the three kinds together.
// A search answers at most maxHits.
const (
	MaxNames   = 100
	maxHits    = 25
	defaultHit = 10
	maxQuery   = 64
)

// idList reads one query parameter as comma separated decimal ids. Absent is none; present but
// empty, repeated, or holding anything that is not a decimal id that fits max is refused.
func idList(r *http.Request, key string, max uint64) ([]uint64, bool) {
	vals, present := r.URL.Query()[key]
	if !present {
		return nil, true
	}
	if len(vals) != 1 || vals[0] == "" {
		return nil, false
	}
	seen := map[uint64]bool{}
	var out []uint64
	for _, part := range strings.Split(vals[0], ",") {
		n, ok := parseText(part)
		if !ok || n > max {
			return nil, false
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, true
}

// label is a name or null: an id the catalog does not hold is null, never an error.
func label(m map[string]*string, key uint64, name string, found bool) {
	if found {
		m[text(key)] = &name
		return
	}
	m[text(key)] = nil
}

// names answers the catalog name of each id. Nothing in the request or the answer belongs to a
// workspace; the session is required so the catalog is not open to the world.
func (h *Handler) names(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.auth.Read(w, r); !ok {
		return
	}
	types, ok1 := idList(r, "types", math.MaxUint32)
	stations, ok2 := idList(r, "stations", math.MaxUint64)
	regions, ok3 := idList(r, "regions", math.MaxUint32)
	if !ok1 || !ok2 || !ok3 || len(types)+len(stations)+len(regions) > MaxNames {
		badRequest(w)
		return
	}
	out := struct {
		Types    map[string]*string `json:"types"`
		Stations map[string]*string `json:"stations"`
		Regions  map[string]*string `json:"regions"`
	}{map[string]*string{}, map[string]*string{}, map[string]*string{}}
	ctx := r.Context()
	if len(types) > 0 {
		ids := make([]id.Type, len(types))
		for i, t := range types {
			ids[i] = id.Type(t)
		}
		got, err := h.lookup.TypeNames(ctx, ids)
		if err != nil {
			failure(w, err)
			return
		}
		for _, t := range types {
			n, found := got[id.Type(t)]
			label(out.Types, t, n, found)
		}
	}
	if len(stations) > 0 {
		got, err := h.lookup.StationNames(ctx, stations)
		if err != nil {
			failure(w, err)
			return
		}
		for _, s := range stations {
			n, found := got[s]
			label(out.Stations, s, n, found)
		}
	}
	if len(regions) > 0 {
		ids := make([]id.Region, len(regions))
		for i, g := range regions {
			ids[i] = id.Region(g)
		}
		got, err := h.lookup.RegionNames(ctx, ids)
		if err != nil {
			failure(w, err)
			return
		}
		for _, g := range regions {
			n, found := got[id.Region(g)]
			label(out.Regions, g, n, found)
		}
	}
	write(w, http.StatusOK, out)
}

type hitJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// namesSearch finds items (kind=type) or NPC stations (kind=station) by name, at most limit of them.
// Blank text finds nothing and asks nobody. Ids travel as text for both kinds.
func (h *Handler) namesSearch(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.auth.Read(w, r); !ok {
		return
	}
	q := r.URL.Query()
	kind, text1, limit := q["kind"], q["q"], defaultHit
	if len(kind) != 1 || len(text1) != 1 || (kind[0] != "type" && kind[0] != "station") || utf8.RuneCountInString(text1[0]) > maxQuery {
		badRequest(w)
		return
	}
	if l, present := q["limit"]; present {
		n, err := strconv.Atoi(strings.Join(l, ","))
		if len(l) != 1 || err != nil || n < 1 || n > maxHits {
			badRequest(w)
			return
		}
		limit = n
	}
	out := struct {
		Hits []hitJSON `json:"hits"`
	}{[]hitJSON{}}
	needle := strings.TrimSpace(text1[0])
	if needle != "" {
		var hits []NameHit
		var err error
		if kind[0] == "type" {
			hits, err = h.lookup.SearchItems(r.Context(), needle, limit)
		} else {
			hits, err = h.lookup.SearchStations(r.Context(), needle, limit)
		}
		if err != nil {
			failure(w, err)
			return
		}
		for _, x := range hits {
			if len(out.Hits) < limit {
				out.Hits = append(out.Hits, hitJSON{ID: text(x.ID), Name: x.Name})
			}
		}
	}
	write(w, http.StatusOK, out)
}
