package pg

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Statements declared in a _test.go file are test-only: they are not part of the production
// inventory and the committed manifest ignores them.
var (
	tCreate = Static("test.bind.create", `CREATE TABLE IF NOT EXISTS bind_check (
		id bigint PRIMARY KEY, label text, flag boolean, at timestamptz, blob bytea, amount numeric(20,2), doc jsonb, ids bigint[], names text[])`)
	tInsert = Static("test.bind.insert", `INSERT INTO bind_check (id, label, flag, at, blob, amount, doc, ids, names)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9)`)
	tSelect = Static("test.bind.select", `SELECT id, label, flag, at, blob, amount::text, doc::text, ids, names FROM bind_check WHERE id = $1`)
	tCount  = Static("test.bind.count", `SELECT count(*) FROM bind_check`)
	tBad    = Static("test.describe.bad", `SELECT nope FROM nowhere`)
	tFamily = NewFamily("test.family.order",
		Variant{Key: "id", SQL: `SELECT id FROM bind_check ORDER BY id`},
		Variant{Key: "id_desc", SQL: `SELECT id FROM bind_check ORDER BY id DESC`})
)

func TestStaticRejectsBrokenDeclarations(t *testing.T) {
	cases := map[string]func(){
		"empty name":     func() { Static("", "SELECT 1") },
		"spaces in name": func() { Static("a b", "SELECT 1") },
		"empty sql":      func() { Static("test.empty.sql", "  ") },
		"duplicate":      func() { Static("test.bind.count", "SELECT 2") },
		"empty family":   func() { NewFamily("test.family.none") },
		"duplicate key": func() {
			NewFamily("test.family.dup", Variant{Key: "a", SQL: "SELECT 1"}, Variant{Key: "a", SQL: "SELECT 2"})
		},
	}
	for name, f := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: accepted", name)
				}
			}()
			f()
		}()
	}
}

func TestTheRegistryHoldsEveryDeclaredStatementAndVariantByName(t *testing.T) {
	names := map[string]bool{}
	for _, s := range Registered() {
		names[s.Name] = true
		if s.TestOnly != strings.HasPrefix(s.Name, "test.") {
			t.Errorf("%s: TestOnly = %v", s.Name, s.TestOnly)
		}
	}
	for _, want := range []string{"test.bind.insert", "test.family.order/id", "test.family.order/id_desc"} {
		if !names[want] {
			t.Errorf("missing %s in the registry", want)
		}
	}
}

func TestBindingAndDecodingRoundTripEveryWireType(t *testing.T) {
	p := open(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, tCreate); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 28, 9, 30, 15, 123456000, time.UTC)
	n, err := p.Exec(ctx, tInsert, int64(42), "naïve ✓", true, at, []byte{0, 1, 0xff}, "1234567.89", `{"a":[1,2]}`, []int64{3, 1, 2}, []string{"x", "y z"})
	if err != nil || n != 1 {
		t.Fatalf("insert: %d %v", n, err)
	}
	var (
		id    int64
		label string
		flag  bool
		got   time.Time
		blob  []byte
		amt   string
		doc   string
		ids   []int64
		names []string
	)
	if err := p.QueryRow(ctx, tSelect, int64(42)).Scan(&id, &label, &flag, &got, &blob, &amt, &doc, &ids, &names); err != nil {
		t.Fatal(err)
	}
	if id != 42 || label != "naïve ✓" || !flag || !got.Equal(at) ||
		string(blob) != "\x00\x01\xff" || amt != "1234567.89" || doc != `{"a": [1, 2]}` ||
		len(ids) != 3 || ids[0] != 3 || len(names) != 2 || names[1] != "y z" {
		t.Fatalf("round trip lost data: %v %q %v %v %x %s %s %v %v", id, label, flag, got, blob, amt, doc, ids, names)
	}
	// NULLs decode into pointers; they never silently become zero values.
	if _, err := p.Exec(ctx, tInsert, int64(43), nil, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var l *string
	var f *bool
	var tm *time.Time
	if err := p.QueryRow(ctx, tSelect, int64(43)).Scan(&id, &l, &f, &tm, &blob, new(*string), new(*string), &ids, &names); err != nil {
		t.Fatal(err)
	}
	if l != nil || f != nil || tm != nil || blob != nil || ids != nil || names != nil {
		t.Fatalf("NULLs were not preserved: %v %v %v %v %v %v", l, f, tm, blob, ids, names)
	}
}

func TestQueryReturnsRowsInOrderAndNoRowsIsATypedError(t *testing.T) {
	p := open(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, tCreate); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{2, 1, 3} {
		if _, err := p.Exec(ctx, tInsert, id, "l", true, time.Unix(0, 0).UTC(), []byte{}, "0", `{}`, []int64{}, []string{}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := p.Query(ctx, tFamily.Variant("id_desc"))
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(got) != 3 || got[0] != 3 || got[2] != 1 {
		t.Fatalf("rows %v err %v", got, err)
	}
	var id int64
	if err := p.QueryRow(ctx, tSelect, int64(99)).Scan(&id, new(*string), new(*bool), new(*time.Time), new([]byte), new(*string), new(*string), new([]int64), new([]string)); !errors.Is(err, ErrNoRows) {
		t.Fatalf("err = %v, want ErrNoRows", err)
	}
}

func TestAFamilyAnswersOnlyForItsDeclaredVariants(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("an undeclared variant key was accepted")
		}
	}()
	tFamily.Variant("id; DROP TABLE bind_check")
}

func TestExecutionIsCountedPerStatementAndPerVariant(t *testing.T) {
	p := open(t, nil)
	ctx := context.Background()
	before := ExecutionCounts()
	if _, err := p.Exec(ctx, tCreate); err != nil {
		t.Fatal(err)
	}
	var n int64
	for i := 0; i < 2; i++ {
		if err := p.QueryRow(ctx, tCount).Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := p.Query(ctx, tFamily.Variant("id"))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() { // an empty table: the statement ran and its (empty) result was read
	}
	rows.Close()
	after := ExecutionCounts()
	for name, want := range map[string]uint64{"test.bind.create": 1, "test.bind.count": 2, "test.family.order/id": 1, "test.family.order/id_desc": 0} {
		if d := after[name] - before[name]; d != want {
			t.Errorf("%s ran %d times, want %d", name, d, want)
		}
	}
}

func TestDescribeReportsTheServersView(t *testing.T) {
	p := open(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, tCreate); err != nil {
		t.Fatal(err)
	}
	shape, err := p.Describe(ctx, tSelect)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(shape.Params, ",") != "int8" {
		t.Errorf("params %v", shape.Params)
	}
	want := "id:int8,label:text,flag:bool,at:timestamptz,blob:bytea,amount:text,doc:text,ids:_int8,names:_text"
	var cols []string
	for _, c := range shape.Columns {
		cols = append(cols, c.Name+":"+c.Type)
	}
	if strings.Join(cols, ",") != want {
		t.Errorf("columns %v", cols)
	}
	if _, err := p.Describe(ctx, tBad); err == nil {
		t.Error("a statement the server cannot prepare was described")
	}
}

// A statement that returns rows counts as run only when its result was read: a row decoded, or an
// empty result read to the end. A result nobody read, or one that failed to decode, is no evidence
// that the statement's result shape works.
func TestAQueryCountsAsRunOnlyOnceItsResultWasRead(t *testing.T) {
	p := open(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, tCreate); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, tInsert, int64(7), "l", true, time.Unix(0, 0).UTC(), []byte{}, "0", `{}`, []int64{}, []string{}); err != nil {
		t.Fatal(err)
	}
	ran := func(name string, f func()) uint64 {
		before := ExecutionCounts()[name]
		f()
		return ExecutionCounts()[name] - before
	}
	if n := ran("test.bind.count", func() {
		rows, err := p.Query(ctx, tCount)
		if err != nil {
			t.Fatal(err)
		}
		rows.Close() // never read
	}); n != 0 {
		t.Errorf("a result nobody read counted %d", n)
	}
	if n := ran("test.bind.count", func() {
		var wrong time.Time // count(*) is a bigint: decoding it into a time must fail
		if err := p.QueryRow(ctx, tCount).Scan(&wrong); err == nil {
			t.Fatal("a bigint decoded into a time")
		}
	}); n != 0 {
		t.Errorf("a result that failed to decode counted %d", n)
	}
	if n := ran("test.bind.count", func() {
		var c int64
		if err := p.QueryRow(ctx, tCount).Scan(&c); err != nil {
			t.Fatal(err)
		}
	}); n != 1 {
		t.Errorf("a decoded result counted %d, want 1", n)
	}
	if n := ran("test.bind.select", func() {
		var id int64
		if err := p.QueryRow(ctx, tSelect, int64(99)).Scan(&id); !errors.Is(err, ErrNoRows) {
			t.Fatalf("%v", err)
		}
	}); n != 1 {
		t.Errorf("an empty result read to the end counted %d, want 1", n)
	}
}
