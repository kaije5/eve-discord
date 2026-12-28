package pg_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

// The package declares a production statement (the advisory lock). After the tests pass, the run
// fails when a statement it declares never ran. It lives in the external test package because
// sqlcheck imports pg.
func TestMain(m *testing.M) { sqlcheck.Main(m) }
