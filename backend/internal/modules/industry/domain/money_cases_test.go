package domain_test

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// The money cases pin the install-cost rounding for every backend; industry owns the formula.
func TestInstallCostMatchesTheSharedMoneyCases(t *testing.T) {
	var file map[string]json.RawMessage
	cases.Load(t, "cases/money/isk.json", &file)
	var install []struct {
		Name      string `json:"name"`
		EIV       string `json:"eiv_hundredths"`
		IndexPPB  uint64 `json:"cost_index_ppb"`
		Bonus     uint32 `json:"job_cost_bonus_bp"`
		Tax       uint32 `json:"facility_tax_bp"`
		Surcharge uint32 `json:"surcharge_bp"`
		Expected  string `json:"expected_hundredths"`
	}
	cases.Decode(t, file["install_cost"], &install)
	if len(install) == 0 {
		t.Fatal("no install_cost cases")
	}
	for _, c := range install {
		eiv, _ := new(big.Int).SetString(c.EIV, 10)
		got, err := domain.InstallCost(eiv, domain.CostInputs{CostIndexPPB: c.IndexPPB, JobCostBonusBP: c.Bonus, FacilityTaxBP: c.Tax, SurchargeBP: c.Surcharge})
		if err != nil || big.NewInt(0).SetUint64(got).String() != c.Expected {
			t.Fatalf("%s: got %d, %v; want %s", c.Name, got, err, c.Expected)
		}
	}
}
