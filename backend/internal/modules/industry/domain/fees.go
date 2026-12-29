package domain

const (
	baseSalesTaxBP              = 800
	accountingPctPerLevel       = 11
	baseBrokerBP                = 300
	brokerBPPerLevel            = 30
	brokerFloorBP               = 100
	maxFeeSkillLevel            = 5
	maxStandingMilli      int32 = 10_000
)

// SalesTaxBP is the sales tax in basis points of one percent for an Accounting level (0 to 5).
func SalesTaxBP(accounting uint8) uint32 {
	level := uint32(min(accounting, maxFeeSkillLevel))
	return baseSalesTaxBP * (100 - accountingPctPerLevel*level) / 100
}

// BrokerFeeBP is the broker fee in basis points: 3.00 % less Broker Relations and the faction and
// corporation standings (in thousandths of a standing point), never below 1.00 %. A negative
// standing does not raise the fee.
func BrokerFeeBP(brokerRelations uint8, factionMilli, corpMilli int32) uint32 {
	skill := int32(brokerBPPerLevel) * int32(min(brokerRelations, maxFeeSkillLevel))
	standings := (3*clamp(factionMilli, 0, maxStandingMilli) + 2*clamp(corpMilli, 0, maxStandingMilli)) / 1000
	fee := max(baseBrokerBP-skill-standings, brokerFloorBP)
	return uint32(fee)
}

func clamp(v, lo, hi int32) int32 { return max(lo, min(v, hi)) }
