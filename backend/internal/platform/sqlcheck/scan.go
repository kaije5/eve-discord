// Package sqlcheck is the Go replacement for the Rust checked-SQL tests. It does not run in
// production. It holds the checks that keep the database layer honest:
//
//   - Scan reads the source and fails on SQL that is not declared through pg.Static or
//     pg.NewFamily with literal text, on database driver imports outside the packages that
//     implement the database layer, and on test helpers in production code;
//   - Build and Compare prepare every declared statement on a freshly migrated database and
//     compare parameter and result types with the committed manifest;
//   - Missing and Main prove that every declared statement, and every variant of a family, ran
//     during the tests of the package that declares it;
//   - CheckRustMap makes every statement of the Rust reference map to a Go statement, an
//     unported module or a documented retirement.
package sqlcheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Finding is one violation, located by file (relative to the scanned root) and line.
type Finding struct {
	File   string
	Line   int
	Rule   string
	Detail string
}

// Policy names the directories (relative to the scanned root, slash separated; "." means all)
// that may do what the rules otherwise forbid.
type Policy struct {
	DriverDirs     []string // may import pgx and database/sql
	RawSQLDirs     []string // may hold SQL text outside a declaration
	TestHelperDirs []string // production code allowed to import pgtest or redistest
}

// DefaultPolicy is the repository's policy. The migration runner talks SQLx's own protocol and
// owns its few statements, the cutover tool owns the SQL of its own ledger schema (it runs once, offline, against a restored copy), pgtest creates and drops databases, and pg wraps the driver.
func DefaultPolicy() Policy {
	return Policy{
		DriverDirs: []string{"internal/platform/pg", "internal/platform/pgerr", "internal/platform/migrate", "internal/platform/pgtest", "internal/platform/cutover"},
		RawSQLDirs: []string{"internal/platform/migrate", "internal/platform/pgtest", "internal/platform/cutover"},
	}
}

// Rule names reported in Finding.Rule.
const (
	RuleNonLiteral = "non-literal-sql"
	RuleDriver     = "forbidden-import"
	RuleRawSQL     = "sql-outside-declaration"
	RuleTestHelper = "test-helper-in-production"

	pgPackageSuffix = "/internal/platform/pg"
)

// sqlText recognizes text that is a statement rather than prose that starts with the same word.
var sqlText = regexp.MustCompile(`(?is)^\s*(` +
	`select\s+(.+\s+from\s+\w|[\d$(*]|\w+\()|` +
	`insert\s+into\s+\w|update\s+\w+\s+set\s|delete\s+from\s+\w|` +
	`with\s+\w+(\s*\([^)]*\))?\s+as\s*\(|` +
	`create\s+(unique\s+)?(table|index|extension|database|trigger|function)\b|alter\s+(table|database)\b|` +
	`drop\s+(table|database|index)\b|truncate\s+\w|set\s+transaction\b|lock\s+table\b)`)

// Scan reads every non-test Go file under root and reports violations of the rules.
func Scan(root string, pol Policy) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && (d.Name() == "testdata" || d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		found, err := scanFile(p, filepath.ToSlash(rel), pol)
		if err != nil {
			return err
		}
		out = append(out, found...)
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, err
}

func inDirs(dir string, allowed []string) bool {
	for _, a := range allowed {
		if a == "." || dir == a || strings.HasPrefix(dir, a+"/") {
			return true
		}
	}
	return false
}

func scanFile(abs, rel string, pol Policy) ([]Finding, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, abs, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("sqlcheck: %s: %w", rel, err)
	}
	dir := path.Dir(rel)
	var out []Finding
	add := func(pos token.Pos, rule, format string, a ...any) {
		out = append(out, Finding{File: rel, Line: fset.Position(pos).Line, Rule: rule, Detail: fmt.Sprintf(format, a...)})
	}

	pgName := ""
	for _, imp := range f.Imports {
		ip, _ := strconv.Unquote(imp.Path.Value)
		switch {
		case ip == "database/sql" || strings.HasPrefix(ip, "database/sql/") || strings.HasPrefix(ip, "github.com/jackc/pgx"):
			if !inDirs(dir, pol.DriverDirs) {
				add(imp.Pos(), RuleDriver, "import %q is allowed only in the database layer packages", ip)
			}
		case strings.HasSuffix(ip, "/internal/platform/pgtest") || strings.HasSuffix(ip, "/internal/platform/redistest"):
			if !inDirs(dir, pol.TestHelperDirs) {
				add(imp.Pos(), RuleTestHelper, "production code imports the test helper %q", ip)
			}
		case strings.HasSuffix(ip, pgPackageSuffix):
			pgName = "pg"
			if imp.Name != nil {
				pgName = imp.Name.Name
			}
		}
	}
	insidePG := f.Name.Name == "pg" && strings.HasSuffix(dir, "internal/platform/pg")

	// A reference to pg.<name> (or <name> inside the pg package itself).
	isPG := func(e ast.Expr, name string) bool {
		switch x := e.(type) {
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			return ok && pgName != "" && id.Name == pgName && x.Sel.Name == name
		case *ast.Ident:
			return insidePG && x.Name == name
		}
		return false
	}
	declared := map[*ast.BasicLit]bool{}
	literal := func(e ast.Expr, what string) {
		if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			declared[lit] = true
			return
		}
		add(e.Pos(), RuleNonLiteral, "%s is not a string literal", what)
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			switch {
			case isPG(x.Fun, "Static"):
				if len(x.Args) != 2 {
					add(x.Pos(), RuleNonLiteral, "pg.Static takes a literal name and literal SQL")
					break
				}
				literal(x.Args[0], "the name of pg.Static")
				literal(x.Args[1], "the SQL of pg.Static")
			case isPG(x.Fun, "NewFamily"):
				if len(x.Args) == 0 {
					break
				}
				literal(x.Args[0], "the name of pg.NewFamily")
				for _, a := range x.Args[1:] {
					if cl, ok := a.(*ast.CompositeLit); ok && cl.Type != nil && isPG(cl.Type, "Variant") {
						continue // its fields are checked as a composite literal below
					}
					add(a.Pos(), RuleNonLiteral, "pg.NewFamily variants must be written as pg.Variant{...} literals")
				}
			}
		case *ast.CompositeLit:
			if x.Type == nil || !isPG(x.Type, "Variant") {
				break
			}
			for _, el := range x.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					add(el.Pos(), RuleNonLiteral, "pg.Variant fields must be named")
					continue
				}
				if k, ok := kv.Key.(*ast.Ident); ok && (k.Name == "Key" || k.Name == "SQL") {
					literal(kv.Value, "pg.Variant."+k.Name)
				}
			}
		}
		return true
	})

	if !inDirs(dir, pol.RawSQLDirs) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || declared[lit] {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && sqlText.MatchString(s) {
				add(lit.Pos(), RuleRawSQL, "SQL text outside pg.Static, pg.NewFamily or pg.Variant")
			}
			return true
		})
	}
	return out, nil
}
