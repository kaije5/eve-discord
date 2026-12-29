package domain_test

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- shared cases (contracts/cases/colonies-*) -------------------------------------------

type wireStack struct {
	Type   id.Type `json:"type_id"`
	Amount string  `json:"amount"`
}

type wirePin struct {
	PinID     string `json:"pin_id"`
	Type      uint32 `json:"type_id"`
	Role      string `json:"role"`
	Extractor *struct {
		Product     *uint32       `json:"product_type_id"`
		CycleSecs   uint64        `json:"cycle_secs"`
		QtyPerCycle string        `json:"qty_per_cycle"`
		Heads       uint32        `json:"heads"`
		Install     *clock.Millis `json:"install_unix_ms"`
		Expiry      *clock.Millis `json:"expiry_unix_ms"`
	} `json:"extractor"`
	Schematic *uint32      `json:"schematic_id"`
	Contents  *[]wireStack `json:"contents"`
}

type wireRoute struct {
	RouteID     string  `json:"route_id"`
	Source      string  `json:"source"`
	Destination string  `json:"destination"`
	ContentType id.Type `json:"content_type_id"`
	Quantity    string  `json:"quantity"`
}

type wireLayout struct {
	LastUpdate clock.Millis `json:"last_update_unix_ms"`
	Pins       []wirePin    `json:"pins"`
	Routes     []wireRoute  `json:"routes"`
}

type wireBook struct {
	Version    string `json:"version"`
	Schematics []struct {
		ID        uint32 `json:"schematic_id"`
		CycleSecs uint64 `json:"cycle_secs"`
		Inputs    []struct {
			Type     id.Type `json:"type_id"`
			Quantity string  `json:"quantity"`
		} `json:"inputs"`
		Output struct {
			Type     id.Type `json:"type_id"`
			Quantity string  `json:"quantity"`
		} `json:"output"`
	} `json:"schematics"`
}

func u(t *testing.T, s string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return n
}

func (w wireLayout) layout(t *testing.T) domain.Layout {
	l := domain.Layout{Character: id.NewCharacter(2112625428), PlanetID: 40000001, PlanetType: "barren", LastUpdate: w.LastUpdate}
	for _, p := range w.Pins {
		pin := domain.Pin{PinID: u(t, p.PinID), Type: id.Type(p.Type)}
		switch p.Role {
		case "extractor":
			e := p.Extractor
			pin.Role = domain.RoleExtractor
			pin.Extractor = domain.Extractor{CycleSecs: e.CycleSecs, QtyPerCycle: u(t, e.QtyPerCycle), Heads: e.Heads, Install: e.Install, Expiry: e.Expiry}
			if e.Product != nil {
				ty := id.Type(*e.Product)
				pin.Extractor.Product = &ty
			}
		case "factory":
			pin.Role = domain.RoleFactory
			pin.Schematic = p.Schematic
		default:
			pin.Role = domain.RoleOther
		}
		if p.Contents != nil {
			pin.Contents.Observed = true
			for _, s := range *p.Contents {
				pin.Contents.Stacks = append(pin.Contents.Stacks, domain.Stack{Type: s.Type, Amount: u(t, s.Amount)})
			}
		}
		l.Pins = append(l.Pins, pin)
	}
	for _, r := range w.Routes {
		l.Routes = append(l.Routes, domain.Route{RouteID: u(t, r.RouteID), Source: u(t, r.Source), Destination: u(t, r.Destination), ContentType: r.ContentType, Quantity: u(t, r.Quantity)})
	}
	return l
}

func (b *wireBook) book(t *testing.T) *domain.Book {
	if b == nil {
		return nil
	}
	var recipes []domain.NewRecipe
	for _, s := range b.Schematics {
		r := domain.NewRecipe{ID: s.ID, Recipe: domain.Recipe{CycleSecs: s.CycleSecs, Output: domain.Stack{Type: s.Output.Type, Amount: u(t, s.Output.Quantity)}}}
		for _, in := range s.Inputs {
			r.Inputs = append(r.Inputs, domain.Stack{Type: in.Type, Amount: u(t, in.Quantity)})
		}
		recipes = append(recipes, r)
	}
	book, err := domain.NewBook(b.Version, recipes)
	if err != nil {
		t.Fatal(err)
	}
	return book
}

type wireFlag struct {
	Kind string  `json:"kind"`
	Type *uint32 `json:"type_id,omitempty"`
}

type wireForecast struct {
	PinID string        `json:"pin_id"`
	Type  uint32        `json:"type_id"`
	Kind  string        `json:"kind"`
	Amt   string        `json:"amount"`
	Until *clock.Millis `json:"until_unix_ms"`
}

func TestSharedForecastCases(t *testing.T) {
	var f struct {
		Capability string `json:"capability"`
		Version    int    `json:"version"`
		Notes      string `json:"notes"`
		Cases      []struct {
			Name       string       `json:"name"`
			Note       string       `json:"note"`
			Now        clock.Millis `json:"now_unix_ms"`
			StaleAfter int64        `json:"stale_after_ms"`
			Book       *wireBook    `json:"book"`
			Layout     wireLayout   `json:"layout"`
			Expected   struct {
				Flags     []wireFlag     `json:"flags"`
				Forecasts []wireForecast `json:"forecasts"`
			} `json:"expected"`
		} `json:"cases"`
	}
	cases.Load(t, "cases/colonies-forecast/forecasts.json", &f)
	if len(f.Cases) < 15 {
		t.Fatalf("only %d cases", len(f.Cases))
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			got := domain.Analyze(c.Layout.layout(t), c.Book.book(t), c.Now, time.Duration(c.StaleAfter)*time.Millisecond)
			flags := []wireFlag{}
			for _, fl := range got.Flags {
				w := wireFlag{Kind: fl.Kind.String()}
				if fl.Kind == colonies.MissingInputKind {
					ty := uint32(fl.Type)
					w.Type = &ty
				}
				flags = append(flags, w)
			}
			forecasts := []wireForecast{}
			for _, fc := range got.Forecasts {
				forecasts = append(forecasts, wireForecast{PinID: strconv.FormatUint(fc.PinID, 10), Type: uint32(fc.Type), Kind: fc.Kind.String(),
					Amt: strconv.FormatUint(fc.Amount, 10), Until: fc.Until})
			}
			want := c.Expected
			if want.Flags == nil {
				want.Flags = []wireFlag{}
			}
			if want.Forecasts == nil {
				want.Forecasts = []wireForecast{}
			}
			if a, b := jsonOf(t, flags), jsonOf(t, want.Flags); a != b {
				t.Fatalf("flags\n got  %s\n want %s", a, b)
			}
			if a, b := jsonOf(t, forecasts), jsonOf(t, want.Forecasts); a != b {
				t.Fatalf("forecasts\n got  %s\n want %s", a, b)
			}
		})
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSharedReminderCases(t *testing.T) {
	var f struct {
		Leads []uint64 `json:"leads_secs"`
		Cases []struct {
			Name     string `json:"name"`
			Lead     uint64 `json:"lead_secs"`
			ExpiryIn int64  `json:"expiry_in_ms"`
			Expected string `json:"expected"`
		} `json:"cases"`
		Capability string `json:"capability"`
		Version    int    `json:"version"`
		Notes      string `json:"notes"`
	}
	cases.Load(t, "cases/colonies-reminders/states.json", &f)
	if len(f.Leads) != len(domain.ReminderLeads) {
		t.Fatalf("leads: %v", f.Leads)
	}
	for i, l := range f.Leads {
		if domain.ReminderLeads[i] != time.Duration(l)*time.Second {
			t.Fatalf("lead %d: %v", i, domain.ReminderLeads[i])
		}
	}
	const now = clock.Millis(1_800_000_000_000)
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			got := domain.ReminderStateOf(time.Duration(c.Lead)*time.Second, now.Plus(time.Duration(c.ExpiryIn)*time.Millisecond), now)
			if got.String() != c.Expected {
				t.Fatalf("got %s, want %s", got, c.Expected)
			}
		})
	}
}

func TestSharedPickupBoundCases(t *testing.T) {
	var f struct {
		Capability string `json:"capability"`
		Version    int    `json:"version"`
		Notes      string `json:"notes"`
		Cases      []struct {
			Name       string       `json:"name"`
			Note       string       `json:"note"`
			Now        clock.Millis `json:"now_unix_ms"`
			StaleAfter int64        `json:"stale_after_ms"`
			Book       *wireBook    `json:"book"`
			Layout     wireLayout   `json:"layout"`
			Type       id.Type      `json:"type_id"`
			Quantity   string       `json:"quantity"`
			Expected   string       `json:"expected"`
		} `json:"cases"`
	}
	cases.Load(t, "cases/colonies-pickups/bounds.json", &f)
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			l := c.Layout.layout(t)
			a := domain.Analyze(l, c.Book.book(t), c.Now, time.Duration(c.StaleAfter)*time.Millisecond)
			basis, err := domain.BoundPickup(l, a, c.Type, u(t, c.Quantity))
			got := "invalid"
			if err == nil {
				got = basis.String()
			}
			if got != c.Expected {
				t.Fatalf("got %s (%v), want %s", got, err, c.Expected)
			}
		})
	}
}

// ---- saturation and properties --------------------------------------------------------------

// A yield larger than a 64-bit count saturates instead of wrapping into a small number.
func TestForecastSaturatesInsteadOfWrapping(t *testing.T) {
	now := clock.Millis(1_800_000_000_000)
	exp := now.Plus(10 * time.Hour)
	product := id.Type(2268)
	l := domain.Layout{LastUpdate: now, Pins: []domain.Pin{{PinID: 1, Role: domain.RoleExtractor,
		Extractor: domain.Extractor{Product: &product, CycleSecs: 1, QtyPerCycle: math.MaxUint64, Expiry: &exp}}},
		Routes: []domain.Route{{Source: 1, Destination: 2}}}
	got := domain.Analyze(l, nil, now, time.Hour)
	if len(got.Forecasts) != 1 || got.Forecasts[0].Amount != math.MaxUint64 {
		t.Fatalf("forecasts: %+v", got.Forecasts)
	}
}

// A cycle so long that its length in milliseconds does not fit forecasts nothing.
func TestAnAbsurdCycleForecastsNothing(t *testing.T) {
	now := clock.Millis(1_800_000_000_000)
	exp := now.Plus(10 * time.Hour)
	product := id.Type(1)
	l := domain.Layout{LastUpdate: now, Pins: []domain.Pin{{PinID: 1, Role: domain.RoleExtractor,
		Extractor: domain.Extractor{Product: &product, CycleSecs: math.MaxUint64, QtyPerCycle: 5, Expiry: &exp}}}}
	if got := domain.Analyze(l, nil, now, time.Hour); len(got.Forecasts) != 0 {
		t.Fatalf("forecasts: %+v", got.Forecasts)
	}
}

func TestSummedContentsDoNotOverflow(t *testing.T) {
	b, err := domain.NewBook("t", []domain.NewRecipe{{ID: 1, Recipe: domain.Recipe{CycleSecs: 60,
		Inputs: []domain.Stack{{Type: 100, Amount: 1}}, Output: domain.Stack{Type: 200, Amount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	one := uint32(1)
	l := domain.Layout{Pins: []domain.Pin{{PinID: 3, Role: domain.RoleFactory, Schematic: &one,
		Contents: domain.Contents{Observed: true, Stacks: []domain.Stack{{Type: 100, Amount: math.MaxUint64}, {Type: 100, Amount: 10}}}}},
		Routes: []domain.Route{{Destination: 3, ContentType: 100}}}
	got := domain.Analyze(l, b, 1000, time.Hour)
	if len(got.Forecasts) != 1 || got.Forecasts[0].Amount != math.MaxUint64 {
		t.Fatalf("forecasts: %+v", got.Forecasts)
	}
}

// For any instant, at most one lead of one expiry is due: a restart or a late tick never sends two
// reminders together.
func TestAtMostOneReminderIsDueAtAnInstant(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		left := rapid.Int64Range(-5*3_600_000, 40*3_600_000).Draw(t, "left_ms")
		now := clock.Millis(1_800_000_000_000)
		expiry := now.Plus(time.Duration(left) * time.Millisecond)
		due := 0
		for _, lead := range domain.ReminderLeads {
			if domain.ReminderStateOf(lead, expiry, now) == domain.ReminderDue {
				due++
			}
		}
		if left <= 0 && due != 0 {
			t.Fatalf("something is due at or after the expiry (left %d)", left)
		}
		if due > 1 {
			t.Fatalf("%d reminders due together (left %d ms)", due, left)
		}
		if left > 0 && left <= int64(24*time.Hour/time.Millisecond) && due != 1 {
			t.Fatalf("inside the 24 h window exactly one reminder is due, got %d (left %d ms)", due, left)
		}
	})
}

// The forecast of an extractor never grows as time passes: fewer whole cycles remain.
func TestExtractorForecastNeverGrowsWithTime(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cycle := rapid.Uint64Range(1, 7200).Draw(t, "cycle_secs")
		qty := rapid.Uint64Range(0, 10_000).Draw(t, "qty")
		t1 := rapid.Int64Range(0, 100*3_600_000).Draw(t, "t1")
		dt := rapid.Int64Range(0, 100*3_600_000).Draw(t, "dt")
		base := clock.Millis(1_800_000_000_000)
		exp := base.Plus(100 * time.Hour)
		product := id.Type(1)
		l := domain.Layout{LastUpdate: base, Pins: []domain.Pin{{PinID: 1, Role: domain.RoleExtractor,
			Extractor: domain.Extractor{Product: &product, CycleSecs: cycle, QtyPerCycle: qty, Expiry: &exp}}}}
		amount := func(at clock.Millis) uint64 {
			f := domain.Analyze(l, nil, at, 1000*time.Hour).Forecasts
			if len(f) == 0 {
				return 0
			}
			return f[0].Amount
		}
		early, late := amount(base.Plus(time.Duration(t1)*time.Millisecond)), amount(base.Plus(time.Duration(t1+dt)*time.Millisecond))
		if late > early {
			t.Fatalf("forecast grew from %d to %d", early, late)
		}
	})
}

// ---- the schematics file --------------------------------------------------------------------

const goodBook = `{"version":"v1","schematics":[{"schematic_id":1,"cycle_secs":1800,
"inputs":[{"type_id":100,"quantity":3000}],"output":{"type_id":200,"quantity":20}}]}`

func TestBookReadsTheDocumentedFormat(t *testing.T) {
	b, err := domain.ParseBook([]byte(goodBook))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := b.Recipe(1)
	if b.Version() != "v1" || !ok || r.CycleSecs != 1800 || r.Output != (domain.Stack{Type: 200, Amount: 20}) || r.Inputs[0] != (domain.Stack{Type: 100, Amount: 3000}) {
		t.Fatalf("%s %+v", b.Version(), r)
	}
	if _, ok := b.Recipe(2); ok {
		t.Fatal("recipe 2 does not exist")
	}
	if b.Len() != 1 {
		t.Fatal(b.Len())
	}
}

func TestBookRejectsGuessableGarbage(t *testing.T) {
	replace := func(old, new string) string {
		out := ""
		for i := 0; i+len(old) <= len(goodBook); i++ {
			if goodBook[i:i+len(old)] == old {
				out = goodBook[:i] + new + goodBook[i+len(old):]
				break
			}
		}
		if out == "" {
			t.Fatalf("test input: %q not in the good book", old)
		}
		return out
	}
	for name, bad := range map[string]string{
		"not json":          "not json",
		"blank version":     `{"version":" ","schematics":[]}`,
		"missing version":   `{"schematics":[]}`,
		"missing list":      `{"version":"v"}`,
		"zero cycle":        replace("1800", "0"),
		"zero input":        replace("3000", "0"),
		"zero output":       replace(`"quantity":20`, `"quantity":0`),
		"no inputs":         replace(`[{"type_id":100,"quantity":3000}]`, `[]`),
		"missing cycle":     replace(`"cycle_secs":1800,`, ``),
		"negative quantity": replace("3000", "-1"),
		"fractional":        replace("3000", "1.5"),
		"trailing data":     goodBook + " {}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := domain.ParseBook([]byte(bad)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestBookRejectsADuplicateSchematic(t *testing.T) {
	one := `{"schematic_id":1,"cycle_secs":1800,"inputs":[{"type_id":100,"quantity":3000}],"output":{"type_id":200,"quantity":20}}`
	if _, err := domain.ParseBook([]byte(`{"version":"v1","schematics":[` + one + `,` + one + `]}`)); err == nil {
		t.Fatal("accepted a duplicate")
	}
}

func TestADefaultBookIsEmpty(t *testing.T) {
	var b *domain.Book
	if _, ok := b.Recipe(1); ok || b.Len() != 0 {
		t.Fatal("a nil book has no recipes")
	}
	e, err := domain.NewBook("none", nil)
	if err != nil || e.Len() != 0 {
		t.Fatal(err)
	}
}
