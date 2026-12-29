package domain_test

import (
	"errors"
	"math/big"
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kind "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type ruleCases struct {
	Capability   string `json:"capability"`
	Version      int    `json:"version"`
	Notes        string `json:"notes"`
	MaterialNeed []struct {
		Name       string   `json:"name"`
		Base       string   `json:"base"`
		Runs       string   `json:"runs"`
		MELevel    uint8    `json:"me_level"`
		ModifiersB []uint32 `json:"modifiers_bp"`
		Expected   *string  `json:"expected"`
		Error      string   `json:"error"`
	} `json:"material_need"`
	ValidateRuns []struct {
		Name          string  `json:"name"`
		Kind          string  `json:"kind"`
		RunsRemaining *string `json:"runs_remaining"`
		Committed     string  `json:"committed_runs"`
		Requested     string  `json:"requested"`
		Expected      struct {
			OK        bool    `json:"ok"`
			Error     string  `json:"error"`
			Available *string `json:"available"`
		} `json:"expected"`
	} `json:"validate_runs"`
	Preview []struct {
		Name     string      `json:"name"`
		Ours     [][2]string `json:"ours"`
		Preview  [][2]string `json:"preview"`
		Expected []struct {
			Kind     string  `json:"kind"`
			TypeID   uint32  `json:"type_id"`
			Quantity *string `json:"quantity"`
			Ours     *string `json:"ours"`
			InGame   *string `json:"in_game"`
		} `json:"expected"`
	} `json:"preview"`
	JobStatus []struct {
		Name     string  `json:"name"`
		Stored   string  `json:"stored"`
		EndsAt   *string `json:"ends_at"`
		Now      string  `json:"now"`
		Expected string  `json:"expected"`
	} `json:"job_status"`
	JobSeconds []struct {
		Name     string   `json:"name"`
		Base     string   `json:"base_seconds"`
		TE       uint8    `json:"te_level"`
		Facility []uint32 `json:"facility_bp"`
		Industry uint8    `json:"industry"`
		Advanced uint8    `json:"advanced_industry"`
		Expected *string  `json:"expected"`
		Error    string   `json:"error"`
	} `json:"job_seconds"`
	Slots []struct {
		Name     string `json:"name"`
		MP       uint8  `json:"mass_production"`
		AMP      uint8  `json:"advanced_mass_production"`
		Expected uint32 `json:"expected"`
	} `json:"slots"`
	EIV []struct {
		Name     string       `json:"name"`
		Lines    [][2]*string `json:"lines"`
		Runs     string       `json:"runs"`
		Expected struct {
			Hundredths *string `json:"hundredths"`
			Missing    []int   `json:"missing"`
		} `json:"expected"`
	} `json:"eiv"`
	InstallCost []struct {
		Name      string  `json:"name"`
		EIV       string  `json:"eiv_hundredths"`
		IndexPPB  uint64  `json:"cost_index_ppb"`
		Bonus     uint32  `json:"job_cost_bonus_bp"`
		Tax       uint32  `json:"facility_tax_bp"`
		Surcharge uint32  `json:"surcharge_bp"`
		Expected  *string `json:"expected_hundredths"`
		Error     string  `json:"error"`
	} `json:"install_cost"`
	Fees struct {
		SalesTax []struct {
			Name       string `json:"name"`
			Accounting uint8  `json:"accounting"`
			Expected   uint32 `json:"expected_bp"`
		} `json:"sales_tax"`
		BrokerFee []struct {
			Name      string `json:"name"`
			Relations uint8  `json:"broker_relations"`
			Faction   int32  `json:"faction_milli"`
			Corp      int32  `json:"corp_milli"`
			Expected  uint32 `json:"expected_bp"`
		} `json:"broker_fee"`
	} `json:"fees"`
}

func load(t *testing.T) *ruleCases {
	t.Helper()
	var c ruleCases
	cases.Load(t, "cases/industry-rules/rules.json", &c)
	if c.Capability != "industry.rules" || c.Version != 1 {
		t.Fatalf("unexpected case file %q v%d", c.Capability, c.Version)
	}
	return &c
}

func u(t *testing.T, s string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatalf("number %q: %v", s, err)
	}
	return v
}

func sentinel(t *testing.T, token string) error {
	t.Helper()
	switch token {
	case "zero_runs":
		return domain.ErrZeroRuns
	case "too_many_runs":
		return domain.ErrTooManyRuns
	case "bad_material_efficiency":
		return domain.ErrBadMaterialEfficiency
	case "bad_modifier":
		return domain.ErrBadModifier
	case "too_many_modifiers":
		return domain.ErrTooManyModifiers
	case "out_of_range":
		return domain.ErrOutOfRange
	case "runs_exceeded":
		return domain.ErrRunsExceeded
	case "bad_input":
		return domain.ErrBadInput
	case "too_large":
		return domain.ErrTooLarge
	}
	t.Fatalf("unknown error token %q", token)
	return nil
}

func TestMaterialNeedCases(t *testing.T) {
	for _, c := range load(t).MaterialNeed {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.MaterialNeed(u(t, c.Base), u(t, c.Runs), c.MELevel, c.ModifiersB)
			if c.Error != "" {
				if !errors.Is(err, sentinel(t, c.Error)) {
					t.Fatalf("err = %v, want %s", err, c.Error)
				}
				return
			}
			if err != nil || got != u(t, *c.Expected) {
				t.Fatalf("got %d, %v; want %s", got, err, *c.Expected)
			}
		})
	}
}

func parseKind(t *testing.T, s string) kind.BlueprintKind {
	t.Helper()
	switch s {
	case "original":
		return kind.Original
	case "copy":
		return kind.Copy
	}
	t.Fatalf("kind %q", s)
	return 0
}

func TestValidateRunsCases(t *testing.T) {
	for _, c := range load(t).ValidateRuns {
		t.Run(c.Name, func(t *testing.T) {
			var remaining *uint64
			if c.RunsRemaining != nil {
				v := u(t, *c.RunsRemaining)
				remaining = &v
			}
			err := domain.ValidateRuns(parseKind(t, c.Kind), remaining, u(t, c.Committed), u(t, c.Requested))
			if c.Expected.OK {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if !errors.Is(err, sentinel(t, c.Expected.Error)) {
				t.Fatalf("err = %v, want %s", err, c.Expected.Error)
			}
			if c.Expected.Available != nil {
				var re *domain.RunsExceededError
				if !errors.As(err, &re) || re.Available != u(t, *c.Expected.Available) {
					t.Fatalf("err = %v, want %s runs available", err, *c.Expected.Available)
				}
			}
		})
	}
}

func TestPreviewCases(t *testing.T) {
	for _, c := range load(t).Preview {
		t.Run(c.Name, func(t *testing.T) {
			var ours []domain.Need
			for _, l := range c.Ours {
				ours = append(ours, domain.Need{Type: id.Type(u(t, l[0])), Quantity: u(t, l[1])})
			}
			var preview []kind.PreviewLine
			for _, l := range c.Preview {
				preview = append(preview, kind.PreviewLine{Type: id.Type(u(t, l[0])), InGame: u(t, l[1])})
			}
			got := domain.ComparePreview(ours, preview)
			if len(got) != len(c.Expected) {
				t.Fatalf("got %d diffs %+v, want %d", len(got), got, len(c.Expected))
			}
			for i, w := range c.Expected {
				g := got[i]
				if g.Kind.String() != w.Kind || uint32(g.Type) != w.TypeID {
					t.Fatalf("diff %d = %+v, want %+v", i, g, w)
				}
				switch g.Kind {
				case kind.DiffMatch:
					if g.Ours != u(t, *w.Quantity) {
						t.Fatalf("diff %d = %+v", i, g)
					}
				case kind.DiffDiffers:
					if g.Ours != u(t, *w.Ours) || g.InGame != u(t, *w.InGame) {
						t.Fatalf("diff %d = %+v", i, g)
					}
				case kind.DiffNotInPreview:
					if g.Ours != u(t, *w.Ours) {
						t.Fatalf("diff %d = %+v", i, g)
					}
				case kind.DiffNotInPlan:
					if g.InGame != u(t, *w.InGame) {
						t.Fatalf("diff %d = %+v", i, g)
					}
				}
			}
		})
	}
}

func TestJobStatusCases(t *testing.T) {
	stored := map[string]domain.Stored{
		"reserved": domain.StoredReserved, "installed": domain.StoredInstalled,
		"delivered": domain.StoredDelivered, "cancelled": domain.StoredCancelled,
	}
	for _, c := range load(t).JobStatus {
		t.Run(c.Name, func(t *testing.T) {
			var ends *clock.Millis
			if c.EndsAt != nil {
				v := clock.Millis(u(t, *c.EndsAt))
				ends = &v
			}
			got := domain.JobStatus(stored[c.Stored], ends, clock.Millis(u(t, c.Now)))
			if got.String() != c.Expected {
				t.Fatalf("got %s, want %s", got, c.Expected)
			}
		})
	}
}

func TestJobSecondsCases(t *testing.T) {
	for _, c := range load(t).JobSeconds {
		t.Run(c.Name, func(t *testing.T) {
			got, err := domain.JobSeconds(u(t, c.Base), c.TE, c.Facility, c.Industry, c.Advanced)
			if c.Error != "" {
				if !errors.Is(err, sentinel(t, c.Error)) {
					t.Fatalf("err = %v, want %s", err, c.Error)
				}
				return
			}
			if err != nil || got != u(t, *c.Expected) {
				t.Fatalf("got %d, %v; want %s", got, err, *c.Expected)
			}
		})
	}
}

func TestSlotCases(t *testing.T) {
	for _, c := range load(t).Slots {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.Slots(c.MP, c.AMP); got != c.Expected {
				t.Fatalf("got %d, want %d", got, c.Expected)
			}
		})
	}
}

func TestEstimatedItemValueCases(t *testing.T) {
	for _, c := range load(t).EIV {
		t.Run(c.Name, func(t *testing.T) {
			var lines []domain.PricedLine
			for _, l := range c.Lines {
				pl := domain.PricedLine{Base: u(t, *l[0])}
				if l[1] != nil {
					p := u(t, *l[1])
					pl.Price = &p
				}
				lines = append(lines, pl)
			}
			got, missing := domain.EIV(lines, u(t, c.Runs))
			if c.Expected.Hundredths == nil {
				if got != nil || len(missing) != len(c.Expected.Missing) {
					t.Fatalf("got %v missing %v, want missing %v", got, missing, c.Expected.Missing)
				}
				for i, m := range c.Expected.Missing {
					if missing[i] != m {
						t.Fatalf("missing %v, want %v", missing, c.Expected.Missing)
					}
				}
				return
			}
			if missing != nil || got == nil || got.String() != *c.Expected.Hundredths {
				t.Fatalf("got %v missing %v, want %s", got, missing, *c.Expected.Hundredths)
			}
		})
	}
}

func TestInstallCostCases(t *testing.T) {
	for _, c := range load(t).InstallCost {
		t.Run(c.Name, func(t *testing.T) {
			eiv, ok := new(big.Int).SetString(c.EIV, 10)
			if !ok {
				t.Fatalf("eiv %q", c.EIV)
			}
			got, err := domain.InstallCost(eiv, domain.CostInputs{
				CostIndexPPB: c.IndexPPB, JobCostBonusBP: c.Bonus, FacilityTaxBP: c.Tax, SurchargeBP: c.Surcharge,
			})
			if c.Error != "" {
				if !errors.Is(err, sentinel(t, c.Error)) {
					t.Fatalf("err = %v, want %s", err, c.Error)
				}
				return
			}
			if err != nil || got != u(t, *c.Expected) {
				t.Fatalf("got %d, %v; want %s", got, err, *c.Expected)
			}
		})
	}
}

func TestFeeCases(t *testing.T) {
	f := load(t).Fees
	for _, c := range f.SalesTax {
		t.Run("sales_tax/"+c.Name, func(t *testing.T) {
			if got := domain.SalesTaxBP(c.Accounting); got != c.Expected {
				t.Fatalf("got %d, want %d", got, c.Expected)
			}
		})
	}
	for _, c := range f.BrokerFee {
		t.Run("broker_fee/"+c.Name, func(t *testing.T) {
			if got := domain.BrokerFeeBP(c.Relations, c.Faction, c.Corp); got != c.Expected {
				t.Fatalf("got %d, want %d", got, c.Expected)
			}
		})
	}
}

// The case files assume these caps; a change of a cap has to change the files.
func TestCapsTheCasesAssume(t *testing.T) {
	if domain.MaxJobRuns != 1_000_000 || domain.MaxModifiers != 4 || domain.MaxBaseQuantity != 1_000_000_000 ||
		domain.MaxInputQuantity != 2_147_483_647 {
		t.Fatal("rule caps changed")
	}
}
