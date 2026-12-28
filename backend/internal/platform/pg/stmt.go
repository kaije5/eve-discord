package pg

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/pgerr"
)

// Every SQL statement the application runs is declared once, with literal text, through Static or
// NewFamily, and executed through a Pool or Tx by its Stmt. There is no entry point that takes SQL
// text at run time: a statement built from user input cannot be written by accident, and the
// whole inventory can be listed, prepared against a freshly migrated database, compared with the
// committed manifest and proven to have run (see internal/platform/sqlcheck).

// Stmt is a declared statement. The zero value is invalid.
type Stmt struct{ d *decl }

type decl struct {
	name     string
	sql      string
	pkg      string
	family   string
	testOnly bool
	runs     atomic.Uint64
}

// Name is the declared name; a family variant is "family/key".
func (s Stmt) Name() string { return s.d.name }

// Variant is one fixed form of a statement whose shape varies (an ORDER BY, an optional filter).
type Variant struct {
	Key string
	SQL string
}

// Family is a set of declared variants of one statement, chosen by key at run time.
type Family struct {
	name     string
	variants map[string]Stmt
}

// Variant returns the declared form for key. An undeclared key is a programming error.
func (f Family) Variant(key string) Stmt {
	s, ok := f.variants[key]
	if !ok {
		panic(fmt.Sprintf("pg: statement family %q has no variant %q", f.name, key)) // a code defect, never user input
	}
	return s
}

// Info describes one declared statement for tooling.
type Info struct {
	Name     string
	SQL      string
	Package  string // import path of the declaring package
	Family   string // non-empty for a family variant
	TestOnly bool   // declared in a _test.go file
}

var (
	nameRE = regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_]+)*$`)
	keyRE  = regexp.MustCompile(`^[a-z0-9_]+$`)

	regMu    sync.Mutex
	registry = map[string]*decl{}
)

// Static declares a statement with literal SQL. It panics on a broken declaration (empty text,
// bad or duplicate name): these are defects found by the first test run, never run-time input.
func Static(name, sql string) Stmt {
	pkg, test := caller()
	return register(name, sql, "", pkg, test)
}

// NewFamily declares the variants of one statement.
func NewFamily(name string, variants ...Variant) Family {
	pkg, test := caller()
	if len(variants) == 0 {
		panic(fmt.Sprintf("pg: statement family %q has no variants", name))
	}
	f := Family{name: name, variants: map[string]Stmt{}}
	for _, v := range variants {
		if !keyRE.MatchString(v.Key) {
			panic(fmt.Sprintf("pg: statement family %q: variant key %q is invalid", name, v.Key))
		}
		if _, dup := f.variants[v.Key]; dup {
			panic(fmt.Sprintf("pg: statement family %q declares variant %q twice", name, v.Key))
		}
		f.variants[v.Key] = register(name+"/"+v.Key, v.SQL, name, pkg, test)
	}
	return f
}

// caller returns the import path and test-ness of the code that called Static or NewFamily.
func caller() (pkg string, test bool) {
	pc, file, _, ok := runtime.Caller(2)
	if !ok {
		return "unknown", false
	}
	fn := runtime.FuncForPC(pc).Name()
	slash := strings.LastIndex(fn, "/")
	dot := strings.Index(fn[slash+1:], ".")
	if dot < 0 {
		return fn, strings.HasSuffix(file, "_test.go")
	}
	pkg = fn[:slash+1+dot]
	return strings.TrimSuffix(pkg, "_test"), strings.HasSuffix(file, "_test.go")
}

func register(name, sql, family, pkg string, test bool) Stmt {
	base := name
	if family != "" {
		base = family
	}
	if !nameRE.MatchString(base) {
		panic(fmt.Sprintf("pg: statement name %q is invalid (lowercase words separated by dots)", name))
	}
	if strings.TrimSpace(sql) == "" {
		panic(fmt.Sprintf("pg: statement %q has no SQL", name))
	}
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[name]; dup {
		panic(fmt.Sprintf("pg: statement %q is declared twice", name))
	}
	d := &decl{name: name, sql: sql, pkg: pkg, family: family, testOnly: test}
	registry[name] = d
	return Stmt{d: d}
}

// Lookup finds a declared statement or family variant by name.
func Lookup(name string) (Stmt, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	d, ok := registry[name]
	return Stmt{d: d}, ok
}

// Registered lists every declared statement and family variant, sorted by name.
func Registered() []Info {
	regMu.Lock()
	defer regMu.Unlock()
	out := make([]Info, 0, len(registry))
	for _, d := range registry {
		out = append(out, Info{Name: d.name, SQL: d.sql, Package: d.pkg, Family: d.family, TestOnly: d.testOnly})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ExecutionCounts is a snapshot of how often each declared statement ran successfully in this
// process. It is the evidence that a statement was exercised by a test.
func ExecutionCounts() map[string]uint64 {
	regMu.Lock()
	defer regMu.Unlock()
	out := make(map[string]uint64, len(registry))
	for n, d := range registry {
		out[n] = d.runs.Load()
	}
	return out
}

// ErrNoRows is returned by Row.Scan when the statement returned no row.
var ErrNoRows = errors.New("no rows")

// Rows iterates the result of a query. Close it, also after an error.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

// Row is the single-row form of a query.
type Row interface{ Scan(dest ...any) error }

// Code returns the SQLSTATE of a server error, or "" when err is not one.
func Code(err error) string { return pgerr.Code(err) }

// Exec runs a statement and returns the number of rows it affected.
func (p *Pool) Exec(ctx context.Context, st Stmt, args ...any) (int64, error) {
	conn, err := p.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	tag, err := conn.Exec(ctx, st.d.sql, args...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", st.d.name, err)
	}
	st.d.runs.Add(1)
	return tag.RowsAffected(), nil
}

// Query runs a statement that returns rows. The connection stays borrowed until Close.
func (p *Pool) Query(ctx context.Context, st Stmt, args ...any) (Rows, error) {
	conn, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, st.d.sql, args...)
	if err != nil {
		conn.Release()
		return nil, fmt.Errorf("%s: %w", st.d.name, err)
	}
	return &poolRows{Rows: rows, release: conn.Release, name: st.d.name, ev: evidence{runs: &st.d.runs}}, nil
}

// evidence counts a statement that returns rows as run once its result was read: a row decoded, or
// an empty result read to the end. A result nobody read, or one that failed to decode, proves
// nothing about the statement's result shape.
type evidence struct {
	runs *atomic.Uint64
	done bool
}

func (e *evidence) record() {
	if !e.done {
		e.done = true
		e.runs.Add(1)
	}
}

type poolRows struct {
	pgx.Rows
	release func()
	name    string
	once    sync.Once
	ev      evidence
}

func (r *poolRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	if r.Rows.Err() == nil {
		r.ev.record() // read to the end: an empty result is a result
	}
	return false
}

func (r *poolRows) Scan(dest ...any) error {
	err := r.Rows.Scan(dest...)
	if err == nil {
		r.ev.record()
	}
	return err
}

func (r *poolRows) Close() {
	r.Rows.Close()
	r.once.Do(r.release)
}

func (r *poolRows) Err() error {
	if err := r.Rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", r.name, err)
	}
	return nil
}

// QueryRow runs a statement and returns its first row; Scan reports ErrNoRows when there is none.
func (p *Pool) QueryRow(ctx context.Context, st Stmt, args ...any) Row {
	rows, err := p.Query(ctx, st, args...)
	if err != nil {
		return errRow{err}
	}
	return &oneRow{rows: rows}
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

type oneRow struct{ rows Rows }

func (r *oneRow) Scan(dest ...any) error {
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	return r.rows.Err()
}

// Column is one result column as the server describes it.
type Column struct{ Name, Type string }

// Shape is what the server reports for a prepared statement: parameter and result types.
type Shape struct {
	Params  []string
	Columns []Column
}

// Describe prepares the statement on the server without running it. It fails when the server
// cannot plan the statement, for example because a table or column does not exist.
func (p *Pool) Describe(ctx context.Context, st Stmt) (Shape, error) {
	conn, err := p.acquire(ctx)
	if err != nil {
		return Shape{}, err
	}
	defer conn.Release()
	desc, err := conn.Conn().PgConn().Prepare(ctx, "", st.d.sql, nil)
	if err != nil {
		return Shape{}, fmt.Errorf("%s: %w", st.d.name, err)
	}
	tm := conn.Conn().TypeMap()
	typeName := func(oid uint32) string {
		if t, ok := tm.TypeForOID(oid); ok {
			return t.Name
		}
		return fmt.Sprintf("oid:%d", oid)
	}
	var s Shape
	for _, oid := range desc.ParamOIDs {
		s.Params = append(s.Params, typeName(oid))
	}
	for _, f := range desc.Fields {
		s.Columns = append(s.Columns, Column{Name: f.Name, Type: typeName(f.DataTypeOID)})
	}
	return s, nil
}
