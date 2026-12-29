package pgstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	wsA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	trit  = 34
	jita  = 60_003_760
	day   = 86_400_000
	pilot = "pilot"
)

type rig struct {
	t     *testing.T
	store *pgstore.Store
	conn  *pgx.Conn
}

func workspace(t testing.TB, raw string) id.Workspace {
	t.Helper()
	w, err := id.ParseWorkspace(raw)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// setup opens a migrated throwaway database with the two workspaces a and b.
func setup(t *testing.T) rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := rig{t: t, store: pgstore.New(pool, id.NewSequence("finance-test")), conn: pgtest.Connect(t, db)}
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	return r
}

func (r rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.conn.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

// ---- the shared wallet scenarios -------------------------------------------------------------

type scenarioFile struct {
	Capability string     `json:"capability"`
	Version    int        `json:"version"`
	Notes      string     `json:"notes"`
	Scenarios  []scenario `json:"scenarios"`
}

type scenario struct {
	Name  string                     `json:"name"`
	Steps []step                     `json:"steps"`
	Final map[string]json.RawMessage `json:"final"`
}

type step struct {
	Op           string      `json:"op"`
	Workspace    string      `json:"workspace"`
	Character    string      `json:"character"`
	Now          string      `json:"now"`
	At           string      `json:"at"`
	Quantity     uint64      `json:"quantity"`
	UnitCost     *string     `json:"unit_cost"`
	UnitPrice    string      `json:"unit_price"`
	Fees         *string     `json:"fees"`
	Category     string      `json:"category"`
	Count        int         `json:"count"`
	Error        string      `json:"error"`
	Expect       *expect     `json:"expect"`
	Transactions []txIn      `json:"transactions"`
	Journal      []journalIn `json:"journal"`
}

type expect struct {
	LotsNew    uint32 `json:"lots_new"`
	SalesNew   uint32 `json:"sales_new"`
	JournalNew uint32 `json:"journal_new"`
	Duplicates uint32 `json:"duplicates"`
	Adopted    uint32 `json:"adopted"`
}

type txIn struct {
	ID         uint64  `json:"id"`
	JournalRef uint64  `json:"journal_ref"`
	IsBuy      bool    `json:"is_buy"`
	At         string  `json:"at"`
	TypeID     *uint32 `json:"type_id"`
	Quantity   *uint64 `json:"quantity"`
	UnitPrice  *string `json:"unit_price"`
}

type journalIn struct {
	ID      uint64  `json:"id"`
	Kind    string  `json:"kind"`
	Amount  string  `json:"amount"`
	Context *uint64 `json:"context"`
}

type finalState struct {
	Lots    []json.RawMessage `json:"lots"`
	Sales   json.RawMessage   `json:"sales"`
	Journal int               `json:"journal"`
	Sources int               `json:"sources"`
}

func i64(t testing.TB, s string) int64 {
	t.Helper()
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("number %q: %v", s, err)
	}
	return v
}

func ms(t testing.TB, s string) clock.Millis { return clock.Millis(i64(t, s)) }

func character(t testing.TB, s string) id.Character {
	t.Helper()
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id.NewCharacter(v)
}

func commitOf(t testing.TB, st step) application.WalletCommit {
	t.Helper()
	now := ms(t, st.Now)
	observed := now - 5_000
	c := application.WalletCommit{
		Workspace:  workspace(t, map[string]string{"a": wsA, "b": wsB}[st.Workspace]),
		Character:  character(t, st.Character),
		Now:        now,
		ObservedAt: &observed,
	}
	for _, x := range st.Transactions {
		tx := application.WalletTransaction{
			TransactionID: x.ID, JournalRefID: x.JournalRef, IsBuy: x.IsBuy, LocationID: jita,
			TypeID: trit, Quantity: 40, UnitPrice: 800, Date: ms(t, x.At),
		}
		if x.TypeID != nil {
			tx.TypeID = *x.TypeID
		}
		if x.Quantity != nil {
			tx.Quantity = *x.Quantity
		}
		if x.UnitPrice != nil {
			tx.UnitPrice = i64(t, *x.UnitPrice)
		}
		c.Transactions = append(c.Transactions, tx)
	}
	for _, j := range st.Journal {
		kind, ok := domain.ParseJournalKind(j.Kind)
		if !ok {
			t.Fatalf("journal kind %q", j.Kind)
		}
		row := application.WalletJournal{JournalID: j.ID, Kind: kind, Amount: i64(t, j.Amount), Date: now - day}
		if j.Context != nil {
			ctx := *j.Context
			typ := "market_transaction_id"
			row.ContextID, row.ContextIDType = &ctx, &typ
		}
		c.Journal = append(c.Journal, row)
	}
	return c
}

func opt[T any](p *T, f func(T) any) any {
	if p == nil {
		return nil
	}
	return f(*p)
}

func uintText(v uint64) any { return strconv.FormatUint(v, 10) }
func intText(v int64) any   { return strconv.FormatInt(v, 10) }

func lotJSON(l domain.Lot) map[string]any {
	return map[string]any{
		"origin": string(l.Origin), "adopted": boolInt(l.Adopted),
		"character_id": opt(l.Character, func(c id.Character) any { return uintText(c.Get()) }),
		"source_ref":   opt(l.SourceRef, uintText),
		"category":     string(l.Category), "fees": strconv.FormatInt(l.Fees, 10),
		"unit_cost": opt(l.UnitCost, intText),
		"quantity":  l.Quantity, "at": strconv.FormatInt(int64(l.AcquiredAt), 10),
	}
}

func saleJSON(s domain.Sale) map[string]any {
	return map[string]any{
		"origin": string(s.Origin), "adopted": boolInt(s.Adopted),
		"character_id": opt(s.Character, func(c id.Character) any { return uintText(c.Get()) }),
		"source_ref":   opt(s.SourceRef, uintText),
		"journal_ref":  opt(s.JournalRef, uintText),
		"category":     string(s.Category),
		"fees_manual":  opt(s.FeesManual, intText),
		"unit_price":   strconv.FormatInt(s.UnitPrice, 10), "quantity": s.Quantity,
		"at": strconv.FormatInt(int64(s.SoldAt), 10),
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// canon renders records as sorted JSON text, so a list compares as a multiset. Object keys come
// out sorted and numbers keep their text.
func canon(t testing.TB, list []any) []string {
	t.Helper()
	out := make([]string, 0, len(list))
	for _, item := range list {
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		again, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(again))
	}
	sort.Strings(out)
	return out
}

func rawList(t testing.TB, raws []json.RawMessage) []any {
	t.Helper()
	out := make([]any, 0, len(raws))
	for _, r := range raws {
		var v any
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func equalLists(t testing.TB, label string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got  %s\n want %s", label, strings.Join(got, "\n      "), strings.Join(want, "\n      "))
	}
}

func TestWalletScenariosMatchTheSharedCases(t *testing.T) {
	var file scenarioFile
	cases.Load(t, "cases/finance-wallet/scenarios.json", &file)
	if len(file.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	ctx := context.Background()
	for _, sc := range file.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			r := setup(t)
			now := clock.Millis(1_000 * day)
			byName := map[string]string{"a": wsA, "b": wsB}
			for _, st := range sc.Steps {
				switch st.Op {
				case "add_lot":
					var cost *int64
					if st.UnitCost != nil {
						v := i64(t, *st.UnitCost)
						cost = &v
					}
					loc := uint64(jita)
					if _, err := r.store.AddLot(ctx, application.NewLot{
						Workspace: workspace(t, byName[st.Workspace]), TypeID: trit, Quantity: st.Quantity,
						UnitCost: cost, Fees: i64(t, *st.Fees), LocationID: &loc, AcquiredAt: ms(t, st.At),
						Category: domain.Unclassified, Author: pilot, Now: now,
					}); err != nil {
						t.Fatalf("add_lot: %v", err)
					}
				case "add_sale":
					var fees *int64
					if st.Fees != nil {
						v := i64(t, *st.Fees)
						fees = &v
					}
					category, ok := domain.ParseCategory(st.Category)
					if !ok {
						category = domain.Unclassified
					}
					loc := uint64(jita)
					if _, err := r.store.AddSale(ctx, application.NewSale{
						Workspace: workspace(t, byName[st.Workspace]), TypeID: trit, Quantity: st.Quantity,
						UnitPrice: i64(t, st.UnitPrice), Fees: fees, LocationID: &loc, SoldAt: ms(t, st.At),
						Category: category, Author: pilot, Now: now,
					}); err != nil {
						t.Fatalf("add_sale: %v", err)
					}
				case "commit":
					got, err := r.store.CommitWallet(ctx, commitOf(t, st))
					var invalid *application.InvalidError
					switch {
					case st.Error == "" && err == nil:
						want := application.CommitReport{LotsNew: st.Expect.LotsNew, SalesNew: st.Expect.SalesNew,
							JournalNew: st.Expect.JournalNew, Duplicates: st.Expect.Duplicates, Adopted: st.Expect.Adopted}
						if got != want {
							t.Errorf("commit report = %+v, want %+v", got, want)
						}
					case st.Error == "not_found" && errors.Is(err, application.ErrNotFound):
					case st.Error == "invalid" && errors.As(err, &invalid):
					default:
						t.Fatalf("commit: wanted error %q, got %v", st.Error, err)
					}
				case "purge":
					if _, err := r.store.PurgeCharacter(ctx, workspace(t, byName[st.Workspace]), character(t, st.Character)); err != nil {
						t.Fatalf("purge: %v", err)
					}
				case "erase":
					if _, err := r.store.EraseWorkspace(ctx, workspace(t, byName[st.Workspace])); err != nil {
						t.Fatalf("erase: %v", err)
					}
				case "delete_workspace":
					r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, byName[st.Workspace])
				case "fill_sales":
					r.exec(`INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price,
sold_at, version, author, created_at, updated_at)
SELECT lpad(to_hex(n), 32, '0'), $1, 'manual', 34, 1, 1, 0, 1, 'pilot', 0, 0
FROM generate_series(1, $2::int) AS n`, byName[st.Workspace], st.Count)
				default:
					t.Fatalf("unknown step %q", st.Op)
				}
			}
			for name, raw := range sc.Final {
				var want finalState
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&want); err != nil {
					t.Fatalf("final of %s: %v", name, err)
				}
				snap, err := r.store.Snapshot(ctx, workspace(t, byName[name]))
				if err != nil {
					t.Fatal(err)
				}
				lots := make([]any, 0, len(snap.Lots))
				for _, l := range snap.Lots {
					lots = append(lots, lotJSON(l))
				}
				equalLists(t, "lots of "+name, canon(t, lots), canon(t, rawList(t, want.Lots)))
				var count string
				if json.Unmarshal(want.Sales, &count) == nil {
					n, err := strconv.Atoi(strings.TrimPrefix(count, "count:"))
					if err != nil || len(snap.Sales) != n {
						t.Errorf("sales of %s: have %d, want %s", name, len(snap.Sales), count)
					}
				} else {
					var list []json.RawMessage
					if err := json.Unmarshal(want.Sales, &list); err != nil {
						t.Fatal(err)
					}
					sales := make([]any, 0, len(snap.Sales))
					for _, s := range snap.Sales {
						sales = append(sales, saleJSON(s))
					}
					equalLists(t, "sales of "+name, canon(t, sales), canon(t, rawList(t, list)))
				}
				if len(snap.Journal) != want.Journal {
					t.Errorf("journal of %s: have %d, want %d", name, len(snap.Journal), want.Journal)
				}
				if len(snap.Sources) != want.Sources {
					t.Errorf("sources of %s: have %d, want %d", name, len(snap.Sources), want.Sources)
				}
			}
		})
	}
}
