package good

import "github.com/jackc/pgx/v5"

// Tests may talk to the database directly and hold SQL text.
var _ = pgx.ErrNoRows

const setup = "CREATE TABLE t (id int)"
