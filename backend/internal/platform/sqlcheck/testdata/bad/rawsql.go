package bad

import "github.com/jackc/pgx/v5"

func run(c *pgx.Conn) string {
	return "DELETE FROM accounts_users WHERE id = 1"
}
