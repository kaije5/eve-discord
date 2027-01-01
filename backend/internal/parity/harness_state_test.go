package parity

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var hexID = regexp.MustCompile(`\b(?:[0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)

// DumpState reads every table of the public schema into rows of strings, numbers and nulls.
// Tables and columns the rules declare incidental are left out. Rows are put in an order that does
// not depend on generated identifiers: by their text with every 32-hex identifier masked.
func DumpState(ctx context.Context, conn *pgx.Conn, rules *Rules, start, now int64) (map[string]any, error) {
	rows, err := conn.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, tbl := range tables {
		if rules.dropsTable(tbl) {
			continue
		}
		data, err := dumpTable(ctx, conn, tbl, rules, start, now)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tbl, err)
		}
		if len(data) > 0 {
			out[tbl] = data
		}
	}
	return out, nil
}

func dumpTable(ctx context.Context, conn *pgx.Conn, table string, rules *Rules, start, now int64) ([]any, error) {
	rows, err := conn.Query(ctx, "SELECT * FROM "+pgx.Identifier{table}.Sanitize())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := rows.FieldDescriptions()
	type entry struct {
		key string
		row map[string]any
	}
	var entries []entry
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, f := range fields {
			if rules.dropsColumn(table, f.Name) || rules.dropsAddedColumn(table, f.Name, vals[i]) {
				continue
			}
			row[f.Name] = plain(vals[i])
		}
		rules.openSealed(table, row)
		if rules.filtered(table, row, start) {
			continue
		}
		rules.applyJitter(table, row, start, now)
		rules.applyRetryJitter(table, row)
		rules.canonical(table, row)
		rules.maskTicks(table, row, start, now)
		b, _ := json.Marshal(row)
		entries = append(entries, entry{key: hexID.ReplaceAllString(string(b), "<id>"), row: row})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	out := make([]any, len(entries))
	for i, e := range entries {
		out[i] = e.row
	}
	return out, nil
}

// plain turns a driver value into one JSON can carry without losing exactness.
func plain(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64, string, bool, float64:
		return x
	case float32:
		return float64(x)
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case pgtype.Numeric:
		b, _ := x.MarshalJSON()
		return string(b)
	case [16]byte:
		return hex.EncodeToString(x[:])
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	var back any
	if json.Unmarshal(b, &back) == nil {
		return back
	}
	return string(b)
}
