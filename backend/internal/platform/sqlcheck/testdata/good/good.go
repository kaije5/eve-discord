package good

import "github.com/kaije5/eve-discord/backend/internal/platform/pg"

var (
	one    = pg.Static("good.one", `SELECT 1`)
	family = pg.NewFamily("good.family",
		pg.Variant{Key: "a", SQL: `SELECT id FROM t ORDER BY id`},
		pg.Variant{Key: "b", SQL: "SELECT id FROM t ORDER BY id DESC"})
)

// Prose that merely starts like SQL is not a statement: "select the best option".
const help = "select the best option"
