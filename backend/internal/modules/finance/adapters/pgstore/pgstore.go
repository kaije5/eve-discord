// Package pgstore is the PostgreSQL adapter of finance. It owns the finance_* tables of
// migration 0020, which the Rust backend uses unchanged. Every statement filters on the workspace,
// so another workspace's id answers "not found". Wallet rows are deduplicated by (workspace,
// character, source record). No transaction spans a network call, and nothing here logs wallet data.
package pgstore

import (
	"context"
	"errors"
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const (
	// MaxRecords is the most records of one kind a workspace may hold. It bounds what one account
	// can store.
	MaxRecords = 5_000
	// adoptWindowMs: a manual record and a wallet row are the same event when they are at most a
	// day apart.
	adoptWindowMs = 86_400_000

	importLimit = "the wallet import would pass the record limit; nothing was imported"
	imported    = "imported records cannot be deleted; disconnect the wallet instead"
)

// Store implements application.Store over PostgreSQL.
type Store struct {
	db  *pg.Pool
	ids id.Generator
}

// New returns a store. ids makes the 128-bit record ids.
func New(db *pg.Pool, ids id.Generator) *Store { return &Store{db: db, ids: ids} }

var _ application.Store = (*Store)(nil)

// infra classifies a database failure: nothing about it says retrying is pointless, so it is
// transient. An outcome the callers tell apart, a classified fault and a cancelled context stay
// what they are.
func infra(op string, err error) error {
	if err == nil {
		return nil
	}
	var invalid *application.InvalidError
	var f *fault.Error
	if errors.Is(err, application.ErrNotFound) || errors.Is(err, application.ErrConflict) ||
		errors.As(err, &invalid) || errors.As(err, &f) || fault.IsCancellation(err) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "finance store: "+op+" failed", err)
}

func corrupt(what string) error {
	return fault.New(fault.PermanentInfra, "finance store: a stored record has an invalid "+what)
}

func rangeError(what string) error {
	return fault.New(fault.PermanentInfra, "finance store: "+what+" is out of range")
}

func toInt(v uint64, what string) (int64, error) {
	if v > math.MaxInt64 {
		return 0, rangeError(what)
	}
	return int64(v), nil
}

func optInt(v *uint64, what string) (*int64, error) {
	if v == nil {
		return nil, nil
	}
	n, err := toInt(*v, what)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func characterDB(c id.Character) (int64, error) {
	n, err := c.ToDB()
	if err != nil {
		return 0, rangeError("character id")
	}
	return n, nil
}

func optCharacterDB(c *id.Character) (*int64, error) {
	if c == nil {
		return nil, nil
	}
	n, err := characterDB(*c)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func uintOf(v int64, what string) (uint64, error) {
	if v < 0 {
		return 0, corrupt(what)
	}
	return uint64(v), nil
}

func optUint(v *int64, what string) (*uint64, error) {
	if v == nil {
		return nil, nil
	}
	n, err := uintOf(*v, what)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func optCharacter(v *int64) (*id.Character, error) {
	if v == nil {
		return nil, nil
	}
	c, err := id.CharacterFromDB(*v)
	if err != nil {
		return nil, corrupt("character id")
	}
	return &c, nil
}

func typeOf(v int64) (uint32, error) {
	if v < 0 || v > math.MaxUint32 {
		return 0, corrupt("type id")
	}
	return uint32(v), nil
}

// lock takes the workspace row. A workspace that no longer exists is ErrNotFound, so a sync that
// finishes after the account was deleted finds nothing to write into.
func lock(ctx context.Context, tx *pg.Tx, ws id.Workspace) (bool, error) {
	var one int64
	switch err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one); {
	case errors.Is(err, pg.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

func count(ctx context.Context, tx *pg.Tx, st pg.Stmt, ws id.Workspace) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, st, ws.String()).Scan(&n)
	return n, err
}

// AddLot implements application.Store.
func (s *Store) AddLot(ctx context.Context, l application.NewLot) (string, error) {
	recordID := s.ids.Hex()
	character, err := optCharacterDB(l.Character)
	if err != nil {
		return "", err
	}
	qty, err := toInt(l.Quantity, "quantity")
	if err != nil {
		return "", err
	}
	loc, err := optInt(l.LocationID, "location id")
	if err != nil {
		return "", err
	}
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if ok, err := lock(ctx, tx, l.Workspace); err != nil {
			return err
		} else if !ok {
			return application.ErrNotFound
		}
		held, err := count(ctx, tx, countLots, l.Workspace)
		if err != nil {
			return err
		}
		if held >= MaxRecords {
			return application.Invalid("too many purchases are recorded")
		}
		_, err = tx.Exec(ctx, insertManualLot, recordID, l.Workspace.String(), character, int64(l.TypeID), qty,
			l.UnitCost, l.Fees, loc, int64(l.AcquiredAt), string(l.Category), l.Note, l.Author, int64(l.Now))
		return err
	})
	if err != nil {
		return "", infra("add lot", err)
	}
	return recordID, nil
}

// AddSale implements application.Store.
func (s *Store) AddSale(ctx context.Context, sale application.NewSale) (string, error) {
	recordID := s.ids.Hex()
	character, err := optCharacterDB(sale.Character)
	if err != nil {
		return "", err
	}
	qty, err := toInt(sale.Quantity, "quantity")
	if err != nil {
		return "", err
	}
	loc, err := optInt(sale.LocationID, "location id")
	if err != nil {
		return "", err
	}
	var feesAuthor *string
	var feesAt *int64
	if sale.Fees != nil {
		feesAuthor = &sale.Author
		at := int64(sale.Now)
		feesAt = &at
	}
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if ok, err := lock(ctx, tx, sale.Workspace); err != nil {
			return err
		} else if !ok {
			return application.ErrNotFound
		}
		held, err := count(ctx, tx, countSales, sale.Workspace)
		if err != nil {
			return err
		}
		if held >= MaxRecords {
			return application.Invalid("too many sales are recorded")
		}
		_, err = tx.Exec(ctx, insertManualSale, recordID, sale.Workspace.String(), character, int64(sale.TypeID), qty,
			sale.UnitPrice, sale.Fees, feesAuthor, feesAt, loc, int64(sale.SoldAt), string(sale.Category), sale.Note,
			sale.Author, int64(sale.Now))
		return err
	})
	if err != nil {
		return "", infra("add sale", err)
	}
	return recordID, nil
}

// AddTransfer implements application.Store.
func (s *Store) AddTransfer(ctx context.Context, t application.NewTransfer) (string, error) {
	recordID := s.ids.Hex()
	from, err := characterDB(t.FromCharacter)
	if err != nil {
		return "", err
	}
	to, err := characterDB(t.ToCharacter)
	if err != nil {
		return "", err
	}
	var typeID *int64
	if t.TypeID != nil {
		v := int64(*t.TypeID)
		typeID = &v
	}
	qty, err := optInt(t.Quantity, "quantity")
	if err != nil {
		return "", err
	}
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if ok, err := lock(ctx, tx, t.Workspace); err != nil {
			return err
		} else if !ok {
			return application.ErrNotFound
		}
		held, err := count(ctx, tx, countTransfers, t.Workspace)
		if err != nil {
			return err
		}
		if held >= MaxRecords {
			return application.Invalid("too many transfers are recorded")
		}
		_, err = tx.Exec(ctx, insertTransfer, recordID, t.Workspace.String(), string(t.Kind), from, to, typeID, qty,
			t.Amount, int64(t.MovedAt), t.Note, t.Author, int64(t.Now))
		return err
	})
	if err != nil {
		return "", infra("add transfer", err)
	}
	return recordID, nil
}

// side is which table a wallet transaction goes to.
type side uint8

const (
	purchase side = iota
	sale
)

type candidate struct {
	id    string
	owner *int64
	at    int64
}

// candidates are the manual records the transaction could be, locked for the adoption.
func candidates(ctx context.Context, tx *pg.Tx, sd side, ws id.Workspace, t application.WalletTransaction, quantity, character int64) ([]candidate, error) {
	st := lotCandidates
	if sd == sale {
		st = saleCandidates
	}
	rows, err := tx.Query(ctx, st, ws.String(), int64(t.TypeID), quantity, t.UnitPrice, character, int64(t.Date), int64(adoptWindowMs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.owner, &c.at); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type twinKey struct{ character, ref int64 }

// twins counts the wallet trades that could be the manual record owner/at describes: the ones in
// this read plus the ones already stored (adopted or not). An adoption needs exactly one, which
// is the transaction being committed; two identical trades never pick a winner.
func twins(ctx context.Context, tx *pg.Tx, sd side, ws id.Workspace, c application.WalletCommit, character int64,
	t application.WalletTransaction, owner *int64, at int64) (int, error) {
	st := lotTwins
	if sd == sale {
		st = saleTwins
	}
	quantity, err := toInt(t.Quantity, "quantity")
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, st, ws.String(), int64(t.TypeID), quantity, t.UnitPrice, owner, at, int64(adoptWindowMs))
	if err != nil {
		return 0, err
	}
	seen := map[twinKey]struct{}{}
	for rows.Next() {
		var k twinKey
		if err := rows.Scan(&k.character, &k.ref); err != nil {
			rows.Close()
			return 0, err
		}
		seen[k] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, other := range c.Transactions {
		d := int64(other.Date) - at
		if d < 0 {
			d = -d
		}
		if other.IsBuy == t.IsBuy && other.TypeID == t.TypeID && other.Quantity == t.Quantity &&
			other.UnitPrice == t.UnitPrice && d <= adoptWindowMs && (owner == nil || *owner == character) {
			ref, err := toInt(other.TransactionID, "transaction id")
			if err != nil {
				return 0, err
			}
			seen[twinKey{character, ref}] = struct{}{}
		}
	}
	return len(seen), nil
}

// CommitWallet implements application.Store. It publishes one complete wallet read. Idempotent: a
// row already stored is counted as a duplicate and never stored again. A manual record that
// exactly one wallet row matches is adopted instead of doubled.
func (s *Store) CommitWallet(ctx context.Context, c application.WalletCommit) (application.CommitReport, error) {
	character, err := characterDB(c.Character)
	if err != nil {
		return application.CommitReport{}, err
	}
	var report application.CommitReport
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		report = application.CommitReport{} // the body may run again after a server abort
		ws := c.Workspace
		if ok, err := lock(ctx, tx, ws); err != nil {
			return err
		} else if !ok {
			return application.ErrNotFound
		}
		lotsHeld, err := count(ctx, tx, countLots, ws)
		if err != nil {
			return err
		}
		salesHeld, err := count(ctx, tx, countSales, ws)
		if err != nil {
			return err
		}
		for _, row := range c.Journal {
			journalID, err := toInt(row.JournalID, "journal id")
			if err != nil {
				return err
			}
			ctxID, err := optInt(row.ContextID, "context id")
			if err != nil {
				return err
			}
			n, err := tx.Exec(ctx, insertJournal, ws.String(), character, journalID, string(row.Kind), row.Amount,
				ctxID, row.ContextIDType, int64(row.Date), int64(c.Now))
			if err != nil {
				return err
			}
			if n == 1 {
				report.JournalNew++
			} else {
				report.Duplicates++
			}
		}
		for _, t := range c.Transactions {
			sourceRef, err := toInt(t.TransactionID, "transaction id")
			if err != nil {
				return err
			}
			journalRef, err := toInt(t.JournalRefID, "journal ref")
			if err != nil {
				return err
			}
			quantity, err := toInt(t.Quantity, "quantity")
			if err != nil {
				return err
			}
			location, err := toInt(t.LocationID, "location id")
			if err != nil {
				return err
			}
			sd, known, adopt, insert, held := purchase, knownWalletLot, adoptLot, insertWalletLot, &lotsHeld
			if !t.IsBuy {
				sd, known, adopt, insert, held = sale, knownWalletSale, adoptSale, insertWalletSale, &salesHeld
			}
			var one int64
			switch err := tx.QueryRow(ctx, known, ws.String(), character, sourceRef).Scan(&one); {
			case err == nil:
				report.Duplicates++
				continue
			case !errors.Is(err, pg.ErrNoRows):
				return err
			}
			cands, err := candidates(ctx, tx, sd, ws, t, quantity, character)
			if err != nil {
				return err
			}
			only := ""
			if len(cands) == 1 {
				n, err := twins(ctx, tx, sd, ws, c, character, t, cands[0].owner, cands[0].at)
				if err != nil {
					return err
				}
				if n == 1 {
					only = cands[0].id
				}
			}
			if only != "" {
				if _, err := tx.Exec(ctx, adopt, character, sourceRef, journalRef, location, int64(t.Date),
					int64(c.Now), ws.String(), only); err != nil {
					return err
				}
				report.Adopted++
				continue
			}
			if *held >= MaxRecords {
				return application.Invalid(importLimit)
			}
			*held++
			if _, err := tx.Exec(ctx, insert, s.ids.Hex(), ws.String(), character, sourceRef, journalRef,
				int64(t.TypeID), quantity, t.UnitPrice, location, int64(t.Date), int64(c.Now)); err != nil {
				return err
			}
			if t.IsBuy {
				report.LotsNew++
			} else {
				report.SalesNew++
			}
		}
		var observed *int64
		if c.ObservedAt != nil {
			v := int64(*c.ObservedAt)
			observed = &v
		}
		_, err = tx.Exec(ctx, upsertSource, ws.String(), character, int64(c.Now), observed,
			int64(c.SkippedInvalid), int64(c.SkippedOther))
		return err
	})
	if err != nil {
		return application.CommitReport{}, infra("commit wallet", err)
	}
	return report, nil
}

// Snapshot implements application.Store. The reads share one snapshot of the database, so a
// concurrent commit is either all in or all out.
func (s *Store) Snapshot(ctx context.Context, ws id.Workspace) (domain.Snapshot, error) {
	var snap domain.Snapshot
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, func(ctx context.Context, tx *pg.Tx) error {
		snap = domain.Snapshot{}
		var err error
		if snap.Lots, err = readLots(ctx, tx, ws); err != nil {
			return err
		}
		if snap.Sales, err = readSales(ctx, tx, ws); err != nil {
			return err
		}
		if snap.Journal, err = readJournal(ctx, tx, ws); err != nil {
			return err
		}
		if snap.Transfers, err = readTransfers(ctx, tx, ws); err != nil {
			return err
		}
		snap.Sources, err = readSources(ctx, tx, ws)
		return err
	})
	if err != nil {
		return domain.Snapshot{}, infra("snapshot", err)
	}
	return snap, nil
}

func readLots(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]domain.Lot, error) {
	rows, err := tx.Query(ctx, allLots, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Lot
	for rows.Next() {
		var (
			l                                  domain.Lot
			origin, category                   string
			adopted, typeID, quantity, version int64
			character, sourceRef, location     *int64
			at                                 int64
		)
		if err := rows.Scan(&l.ID, &origin, &adopted, &character, &sourceRef, &typeID, &quantity, &l.UnitCost,
			&l.Fees, &location, &at, &category, &l.Note, &version, &l.Author); err != nil {
			return nil, err
		}
		o, ok := domain.ParseOrigin(origin)
		if !ok {
			return nil, corrupt("origin")
		}
		cat, ok := domain.ParseCategory(category)
		if !ok {
			return nil, corrupt("category")
		}
		l.Origin, l.Category, l.Adopted, l.AcquiredAt = o, cat, adopted == 1, clock.Millis(at)
		if l.Character, err = optCharacter(character); err != nil {
			return nil, err
		}
		if l.SourceRef, err = optUint(sourceRef, "source ref"); err != nil {
			return nil, err
		}
		if l.LocationID, err = optUint(location, "location id"); err != nil {
			return nil, err
		}
		if l.TypeID, err = typeOf(typeID); err != nil {
			return nil, err
		}
		if l.Quantity, err = uintOf(quantity, "quantity"); err != nil {
			return nil, err
		}
		if l.Version, err = uintOf(version, "version"); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func readSales(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]domain.Sale, error) {
	rows, err := tx.Query(ctx, allSales, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Sale
	for rows.Next() {
		var (
			s                                          domain.Sale
			origin, category                           string
			adopted, typeID, quantity, version, soldAt int64
			character, sourceRef, journalRef           *int64
			location, feesAt                           *int64
		)
		if err := rows.Scan(&s.ID, &origin, &adopted, &character, &sourceRef, &journalRef, &typeID, &quantity,
			&s.UnitPrice, &s.FeesManual, &s.FeesAuthor, &feesAt, &location, &soldAt, &category, &s.Note,
			&version, &s.Author); err != nil {
			return nil, err
		}
		o, ok := domain.ParseOrigin(origin)
		if !ok {
			return nil, corrupt("origin")
		}
		cat, ok := domain.ParseCategory(category)
		if !ok {
			return nil, corrupt("category")
		}
		s.Origin, s.Category, s.Adopted, s.SoldAt = o, cat, adopted == 1, clock.Millis(soldAt)
		if feesAt != nil {
			v := clock.Millis(*feesAt)
			s.FeesAt = &v
		}
		if s.Character, err = optCharacter(character); err != nil {
			return nil, err
		}
		if s.SourceRef, err = optUint(sourceRef, "source ref"); err != nil {
			return nil, err
		}
		if s.JournalRef, err = optUint(journalRef, "journal ref"); err != nil {
			return nil, err
		}
		if s.LocationID, err = optUint(location, "location id"); err != nil {
			return nil, err
		}
		if s.TypeID, err = typeOf(typeID); err != nil {
			return nil, err
		}
		if s.Quantity, err = uintOf(quantity, "quantity"); err != nil {
			return nil, err
		}
		if s.Version, err = uintOf(version, "version"); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func readJournal(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]domain.JournalRow, error) {
	rows, err := tx.Query(ctx, allJournal, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.JournalRow
	for rows.Next() {
		var (
			j                    domain.JournalRow
			character, journalID int64
			kind                 string
			contextID            *int64
			entryAt              int64
		)
		if err := rows.Scan(&character, &journalID, &kind, &j.Amount, &contextID, &j.ContextIDType, &entryAt); err != nil {
			return nil, err
		}
		c, err := id.CharacterFromDB(character)
		if err != nil {
			return nil, corrupt("character id")
		}
		k, ok := domain.ParseJournalKind(kind)
		if !ok {
			return nil, corrupt("journal kind")
		}
		j.Character, j.Kind, j.EntryAt = c, k, clock.Millis(entryAt)
		if j.JournalID, err = uintOf(journalID, "journal id"); err != nil {
			return nil, err
		}
		if j.ContextID, err = optUint(contextID, "context id"); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func readTransfers(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]domain.Transfer, error) {
	rows, err := tx.Query(ctx, allTransfers, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Transfer
	for rows.Next() {
		var (
			t            domain.Transfer
			kind         string
			from, to, at int64
			typeID, qty  *int64
		)
		if err := rows.Scan(&t.ID, &kind, &from, &to, &typeID, &qty, &t.Amount, &at, &t.Note, &t.Author); err != nil {
			return nil, err
		}
		k, ok := domain.ParseTransferKind(kind)
		if !ok {
			return nil, corrupt("transfer kind")
		}
		t.Kind, t.MovedAt = k, clock.Millis(at)
		if t.FromCharacter, err = id.CharacterFromDB(from); err != nil {
			return nil, corrupt("character id")
		}
		if t.ToCharacter, err = id.CharacterFromDB(to); err != nil {
			return nil, corrupt("character id")
		}
		if typeID != nil {
			v, err := typeOf(*typeID)
			if err != nil {
				return nil, err
			}
			t.TypeID = &v
		}
		if t.Quantity, err = optUint(qty, "quantity"); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func readSources(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]domain.SourceInfo, error) {
	rows, err := tx.Query(ctx, allSources, ws.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SourceInfo
	for rows.Next() {
		var (
			character, committed, invalid, other int64
			observed                             *int64
		)
		if err := rows.Scan(&character, &committed, &observed, &invalid, &other); err != nil {
			return nil, err
		}
		c, err := id.CharacterFromDB(character)
		if err != nil {
			return nil, corrupt("character id")
		}
		info := domain.SourceInfo{Character: c, CommittedAt: clock.Millis(committed),
			SkippedInvalid: clamp32(invalid), SkippedOther: clamp32(other)}
		if observed != nil {
			v := clock.Millis(*observed)
			info.ObservedAt = &v
		}
		out = append(out, info)
	}
	return out, rows.Err()
}

func clamp32(v int64) uint32 {
	switch {
	case v < 0:
		return 0
	case v > math.MaxUint32:
		return math.MaxUint32
	}
	return uint32(v)
}

// missingOrChanged tells a record that is gone from one that changed since the caller read it.
func (s *Store) missingOrChanged(ctx context.Context, exists pg.Stmt, ws id.Workspace, recordID string) error {
	var one int64
	switch err := s.db.QueryRow(ctx, exists, ws.String(), recordID).Scan(&one); {
	case errors.Is(err, pg.ErrNoRows):
		return application.ErrNotFound
	case err != nil:
		return err
	}
	return application.ErrConflict
}

// ClassifyLot implements application.Store.
func (s *Store) ClassifyLot(ctx context.Context, ws id.Workspace, recordID string, c domain.Category, expectedVersion uint64, now clock.Millis) error {
	version, err := toInt(expectedVersion, "version")
	if err != nil {
		return err
	}
	n, err := s.db.Exec(ctx, classifyLot, string(c), int64(now), ws.String(), recordID, version)
	if err == nil && n != 1 {
		err = s.missingOrChanged(ctx, lotExists, ws, recordID)
	}
	return infra("classify lot", err)
}

// ClassifySale implements application.Store.
func (s *Store) ClassifySale(ctx context.Context, ws id.Workspace, recordID string, c domain.Category, expectedVersion uint64, now clock.Millis) error {
	version, err := toInt(expectedVersion, "version")
	if err != nil {
		return err
	}
	n, err := s.db.Exec(ctx, classifySale, string(c), int64(now), ws.String(), recordID, version)
	if err == nil && n != 1 {
		err = s.missingOrChanged(ctx, saleExists, ws, recordID)
	}
	return infra("classify sale", err)
}

// SetSaleFees implements application.Store. The figure is kept beside, never over, journal fees.
func (s *Store) SetSaleFees(ctx context.Context, ws id.Workspace, recordID string, fees int64, expectedVersion uint64, author string, now clock.Millis) error {
	version, err := toInt(expectedVersion, "version")
	if err != nil {
		return err
	}
	n, err := s.db.Exec(ctx, setSaleFees, fees, author, int64(now), ws.String(), recordID, version)
	if err == nil && n != 1 {
		err = s.missingOrChanged(ctx, saleExists, ws, recordID)
	}
	return infra("set sale fees", err)
}

// remove deletes a manual record; an imported one that exists is refused.
func (s *Store) remove(ctx context.Context, del, exists pg.Stmt, ws id.Workspace, recordID string) error {
	n, err := s.db.Exec(ctx, del, ws.String(), recordID)
	if err != nil || n == 1 {
		return err
	}
	switch err := s.missingOrChanged(ctx, exists, ws, recordID); {
	case errors.Is(err, application.ErrConflict):
		return application.Invalid(imported)
	default:
		return err
	}
}

// DeleteLot implements application.Store.
func (s *Store) DeleteLot(ctx context.Context, ws id.Workspace, recordID string) error {
	return infra("delete lot", s.remove(ctx, deleteManualLot, lotExists, ws, recordID))
}

// DeleteSale implements application.Store.
func (s *Store) DeleteSale(ctx context.Context, ws id.Workspace, recordID string) error {
	return infra("delete sale", s.remove(ctx, deleteManualSale, saleExists, ws, recordID))
}

// DeleteTransfer implements application.Store.
func (s *Store) DeleteTransfer(ctx context.Context, ws id.Workspace, recordID string) error {
	n, err := s.db.Exec(ctx, deleteTransfer, ws.String(), recordID)
	if err == nil && n != 1 {
		err = application.ErrNotFound
	}
	return infra("delete transfer", err)
}

// PurgeCharacter implements application.Store. Revoked consent or a removed character: imported
// rows go. A manual record the wallet had adopted becomes manual again with its classification, so
// the pilot's work is not lost.
func (s *Store) PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) (uint64, error) {
	character, err := characterDB(ch)
	if err != nil {
		return 0, err
	}
	var removed uint64
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{purgeWalletLots, purgeWalletSales} {
			n, err := tx.Exec(ctx, st, ws.String(), character)
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		for _, st := range []pg.Stmt{revertAdoptedLots, revertAdoptedSales} {
			if _, err := tx.Exec(ctx, st, ws.String(), character); err != nil {
				return err
			}
		}
		for _, st := range []pg.Stmt{purgeJournal, purgeSource} {
			n, err := tx.Exec(ctx, st, ws.String(), character)
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	if err != nil {
		return 0, infra("purge character", err)
	}
	return removed, nil
}

// EraseWorkspace implements application.Store: account deletion removes everything the workspace
// owns.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		if _, err := lock(ctx, tx, ws); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{eraseLots, eraseSales, eraseJournal, eraseTransfers, eraseSources} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	if err != nil {
		return 0, infra("erase workspace", err)
	}
	return removed, nil
}
