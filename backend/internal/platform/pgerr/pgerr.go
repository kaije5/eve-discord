// Package pgerr turns PostgreSQL driver errors into messages and codes that are safe to show: the
// cause is named, the connection URL, the server's text and any data never are. It sits below pg
// and migrate so both can use it without importing each other.
package pgerr

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// Connect describes a connection failure by its cause.
func Connect(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "28P01", "28000":
			return errors.New("database authentication failed")
		case "3D000":
			return errors.New("database not found")
		case "53300":
			return errors.New("database has too many connections")
		case "57P03":
			return errors.New("database is unavailable (starting up)")
		}
		return errors.New("database refused the connection")
	}
	return errors.New("database connection failed or timed out")
}

// Code returns the SQLSTATE of a server error, or "" when err is not one.
func Code(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}
