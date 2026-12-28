package bad

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

const prefix = "SELECT 1 "

var dynamicName = "x.y"

var (
	built  = pg.Static("bad.built", prefix+"FROM t")                             // not a literal
	named  = pg.Static(dynamicName, "SELECT 1")                                  // name not a literal
	family = pg.NewFamily("bad.family", pg.Variant{Key: "a", SQL: prefix + "x"}) // variant SQL not a literal
)
