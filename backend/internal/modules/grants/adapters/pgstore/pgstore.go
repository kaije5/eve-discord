// Package pgstore is the PostgreSQL adapter of the grants store. It owns the grants_* tables. The one
// read of another module's table is the character-membership check in Connect: it must hold the
// accounts row while the grant is written, so a logout that deletes the character either finishes
// first (the consent is refused) or runs after (its removal hook deletes the grant).
package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	characterLinked = pg.Static("grants.accounts.character_linked",
		`SELECT 1::BIGINT FROM accounts_characters WHERE workspace_id = $1 AND character_id = $2 AND owner_hash = $3 FOR KEY SHARE`)
	characterOwner = pg.Static("grants.accounts.character_owner",
		`SELECT COALESCE(owner_hash, '') FROM accounts_characters WHERE workspace_id = $1 AND character_id = $2`)
	grantForUpdate = pg.Static("grants.grants.for_update_by_character",
		`SELECT grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at FROM grants_grants WHERE workspace_id = $1 AND character_id = $2 FOR UPDATE`)
	grantsForUpdateOfWorkspace = pg.Static("grants.grants.for_update_of_workspace",
		`SELECT grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at FROM grants_grants WHERE workspace_id = $1 ORDER BY character_id FOR UPDATE`)
	deleteGrant = pg.Static("grants.grants.delete", `DELETE FROM grants_grants WHERE grant_id = $1`)
	insertGrant = pg.Static("grants.grants.insert",
		`INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $9)`)
	insertFeature = pg.Static("grants.features.insert", `INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ($1, $2, $3)`)
	grantsOf      = pg.Static("grants.grants.of_workspace",
		`SELECT grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at FROM grants_grants WHERE workspace_id = $1 ORDER BY created_at, grant_id COLLATE "C"`)
	grantByID           = pg.Static("grants.grants.by_id", `SELECT grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at FROM grants_grants WHERE grant_id = $1`)
	featuresOfWorkspace = pg.Static("grants.features.of_workspace",
		`SELECT f.grant_id, f.feature FROM grants_features f JOIN grants_grants g USING (grant_id) WHERE g.workspace_id = $1 ORDER BY f.feature`)
	syncRowsOf = pg.Static("grants.sync_state.of_workspace",
		`SELECT s.grant_id, s.source, s.last_complete_at, s.next_eligible_at, s.error_state
FROM grants_sync_state s JOIN grants_grants g ON g.grant_id = s.grant_id
WHERE g.workspace_id = $1 ORDER BY s.grant_id, s.source COLLATE "C"`)
	syncRowOf = pg.Static("grants.sync_state.of_grant_source",
		`SELECT last_complete_at, next_eligible_at, error_state FROM grants_sync_state WHERE grant_id = $1 AND source = $2`)
	// FOR SHARE: a disconnect or reconnect of the grant waits for the write, and a write that comes
	// after it finds the grant gone or in a newer generation instead of failing on the foreign key.
	grantAtGeneration = pg.Static("grants.grants.share_at_generation",
		`SELECT 1::BIGINT FROM grants_grants WHERE grant_id = $1 AND generation = $2 FOR SHARE`)
	recordSync = pg.Static("grants.sync_state.record",
		`INSERT INTO grants_sync_state (grant_id, source, last_complete_at, last_attempt_at, next_eligible_at, error_state, failures)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (grant_id, source) DO UPDATE SET
 last_complete_at = COALESCE(excluded.last_complete_at, grants_sync_state.last_complete_at),
 last_attempt_at = excluded.last_attempt_at,
 next_eligible_at = excluded.next_eligible_at,
 error_state = excluded.error_state,
 failures = CASE WHEN excluded.error_state = 'ok' THEN 0 ELSE grants_sync_state.failures + 1 END`)
	featuresOfGrant = pg.Static("grants.features.of_grant", `SELECT feature FROM grants_features WHERE grant_id = $1 ORDER BY feature`)
	saveRefresh     = pg.Static("grants.grants.save_refresh",
		`UPDATE grants_grants SET refresh_ciphertext = $1, key_id = $2, updated_at = $3 WHERE grant_id = $4 AND generation = $5 AND status = 'active'`)
	markReauth = pg.Static("grants.grants.mark_needs_reauth",
		`UPDATE grants_grants SET status = 'needs_reauth', updated_at = $1 WHERE grant_id = $2 AND generation = $3 AND status = 'active'`)
	nextPurgeSeq = pg.Static("grants.purges.next_seq", `UPDATE grants_purge_seq SET next = next + 1 WHERE id = 1 RETURNING next`)
	purgeOwed    = pg.Static("grants.purges.for_update", `SELECT features FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2 FOR UPDATE`)
	upsertPurge  = pg.Static("grants.purges.upsert",
		`INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) VALUES ($1, $2, $3, $4)
ON CONFLICT (workspace_id, character_id) DO UPDATE SET features = excluded.features, seq = excluded.seq`)
	listPurges  = pg.Static("grants.purges.list", `SELECT workspace_id, character_id, features, seq FROM grants_pending_purges ORDER BY seq`)
	settlePurge = pg.Static("grants.purges.settle", `DELETE FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2 AND seq = $3`)
	// owedRow is the purge a character owes, with its number; the lock keeps a second sweep and a
	// consent from changing it while this one decides.
	owedRow       = pg.Static("grants.purges.owed_row", `SELECT features, seq FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2 FOR UPDATE`)
	clearPurgeRow = pg.Static("grants.purges.clear_row", `DELETE FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2`)
	liveFeatures  = pg.Static("grants.features.live_of_character",
		`SELECT f.feature FROM grants_features f JOIN grants_grants g USING (grant_id) WHERE g.workspace_id = $1 AND g.character_id = $2`)
	// The rows of other keys in the order of the grants list, after a cursor, so a row that cannot be
	// re-sealed does not stand in front of the others.
	otherKeyRows = pg.Static("grants.grants.with_other_key",
		`SELECT grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at FROM grants_grants
WHERE key_id <> $1 AND (created_at > $2 OR (created_at = $2 AND grant_id COLLATE "C" > $3 COLLATE "C"))
ORDER BY created_at, grant_id COLLATE "C" LIMIT $4`)
	// Compared with the ciphertext the row was read with: a refresh stores a new token without
	// changing the generation, and the older one must never replace it.
	replaceCiphertext = pg.Static("grants.grants.replace_ciphertext",
		`UPDATE grants_grants SET refresh_ciphertext = $1, key_id = $2, updated_at = $3
WHERE grant_id = $4 AND generation = $5 AND refresh_ciphertext = $6 AND key_id = $7`)
	hasOwedPurges = pg.Static("grants.purges.any_owed", `SELECT EXISTS (SELECT 1 FROM grants_pending_purges)`)
)

// workspaceKey serialises everything that adds or removes grants of one workspace: a row that does
// not exist yet cannot be locked with FOR UPDATE, and an erase must not miss a consent that is being
// written at the same moment.
func workspaceKey(ws id.Workspace) int64 { return pg.KeyOf("grants", "workspace", ws.String()) }

// Store implements application.Store.
type Store struct {
	db   *pg.Pool
	plan SyncPlan
}

// Sync is one source a feature runs: the periodic grants.sync job of one grant and source.
type Sync struct {
	Source   string
	Interval time.Duration
}

// SyncPlan maps a feature to the sources that sync it. The composition root fills it from the
// sources it registers; a feature without an entry has nothing to run.
type SyncPlan map[string][]Sync

// WithSyncPlan sets the schedules a consent writes with its grant and returns the store.
func (s *Store) WithSyncPlan(p SyncPlan) *Store {
	s.plan = p
	return s
}

const (
	syncJobType   = "grants.sync"
	syncKeyPrefix = "grants-sync:"
)

func syncKeyPrefixOf(g id.Grant) string { return syncKeyPrefix + g.String() + ":" }

// syncPayload is the payload of grants.sync (contracts/messages/grants.sync).
type syncPayload struct {
	GrantID    string `json:"grant_id"`
	Source     string `json:"source"`
	Generation int64  `json:"expected_generation"`
}

// removeSchedules drops every sync schedule of a grant, inside tx.
func removeSchedules(ctx context.Context, tx *pg.Tx, g id.Grant) error {
	keys, err := jobstore.ScheduleKeysWithPrefix(ctx, tx, syncKeyPrefixOf(g))
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := jobstore.RemoveSchedule(ctx, tx, k); err != nil {
			return err
		}
	}
	return nil
}

// disableSchedules switches off every sync schedule of a grant, inside tx.
func disableSchedules(ctx context.Context, tx *pg.Tx, g id.Grant) error {
	keys, err := jobstore.ScheduleKeysWithPrefix(ctx, tx, syncKeyPrefixOf(g))
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := jobstore.DisableSchedule(ctx, tx, k); err != nil {
			return err
		}
	}
	return nil
}

// addSchedules writes one schedule per planned source of the grant's features, due at once.
func (s *Store) addSchedules(ctx context.Context, tx *pg.Tx, g domain.Grant) error {
	for _, f := range g.Features {
		for _, sy := range s.plan[f] {
			payload, err := json.Marshal(syncPayload{GrantID: g.ID.String(), Source: sy.Source, Generation: g.Generation})
			if err != nil {
				return err
			}
			if _, err := jobstore.InsertScheduleIfAbsent(ctx, tx, jobstore.ScheduleSpec{
				Key: syncKeyPrefixOf(g.ID) + sy.Source, Queue: jobs.AuthRefresh, JobType: syncJobType, SchemaVersion: 1,
				Payload: payload, Interval: sy.Interval, FirstRunAt: g.CreatedAt,
			}, g.CreatedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

// New returns a store.
func New(db *pg.Pool) *Store { return &Store{db: db} }

var (
	_ application.Store      = (*Store)(nil)
	_ application.Characters = (*Store)(nil)
)

// Owner implements application.Characters. It reads the accounts table directly: the grants module
// owns no copy of who is linked, and a second copy could drift from the one that decides.
func (s *Store) Owner(ctx context.Context, ws id.Workspace, ch id.Character) (string, bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return "", false, err
	}
	var owner string
	if err := s.db.QueryRow(ctx, characterOwner, ws.String(), c).Scan(&owner); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", false, nil
		}
		return "", false, wrap("owner", err)
	}
	return owner, true, nil
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return fmt.Errorf("grants store: %s: %w", op, err)
}

type row struct {
	grant domain.Grant
	seal  application.Sealed
}

func scanRow(sc interface{ Scan(...any) error }) (row, error) {
	var r row
	var gid, ws, scopes, status string
	var ch, gen, created, updated int64
	if err := sc.Scan(&gid, &ws, &ch, &r.grant.OwnerHash, &scopes, &gen, &status, &r.seal.Bytes, &r.seal.KeyID, &created, &updated); err != nil {
		return row{}, err
	}
	var err error
	if r.grant.ID, err = id.ParseGrant(gid); err != nil {
		return row{}, err
	}
	if r.grant.Workspace, err = id.ParseWorkspace(ws); err != nil {
		return row{}, err
	}
	if r.grant.Character, err = id.CharacterFromDB(ch); err != nil {
		return row{}, err
	}
	switch domain.Status(status) {
	case domain.Active, domain.NeedsReauth:
		r.grant.Status = domain.Status(status)
	default:
		return row{}, errors.New("unknown grant status in the database")
	}
	r.grant.Scopes = strings.Fields(scopes)
	r.grant.Generation, r.grant.CreatedAt, r.grant.UpdatedAt = gen, clock.Millis(created), clock.Millis(updated)
	return r, nil
}

func readRows(rows pg.Rows) ([]row, error) {
	defer rows.Close()
	var out []row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Connect implements application.Store.
func (s *Store) Connect(ctx context.Context, g application.NewGrant) (domain.Grant, *application.Credential, error) {
	ch, err := g.Character.ToDB()
	if err != nil {
		return domain.Grant{}, nil, err
	}
	var granted domain.Grant
	var previous *application.Credential
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		granted, previous = domain.Grant{}, nil
		var dropped []string // the features of the grant this one replaces
		if err := tx.LockAll(ctx, workspaceKey(g.Workspace)); err != nil {
			return err
		}
		var one int64
		if err := tx.QueryRow(ctx, characterLinked, g.Workspace.String(), ch, g.OwnerHash).Scan(&one); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		gen := int64(1)
		old, err := scanRow(tx.QueryRow(ctx, grantForUpdate, g.Workspace.String(), ch))
		switch {
		case err == nil:
			gen = old.grant.Generation + 1
			previous = &application.Credential{Grant: old.grant, Sealed: old.seal}
			if dropped, err = featuresInTx(ctx, tx, old.grant.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, deleteGrant, old.grant.ID.String()); err != nil {
				return err
			}
			if err := removeSchedules(ctx, tx, old.grant.ID); err != nil {
				return err
			}
		case !errors.Is(err, pg.ErrNoRows):
			return err
		}
		if _, err := tx.Exec(ctx, insertGrant, g.ID.String(), g.Workspace.String(), ch, g.OwnerHash, strings.Join(g.Scopes, " "), gen,
			g.Sealed.Bytes, g.Sealed.KeyID, int64(g.Now)); err != nil {
			return err
		}
		features := append([]string(nil), g.Features...)
		sort.Strings(features)
		for _, f := range features {
			if _, err := tx.Exec(ctx, insertFeature, g.ID.String(), f, int64(g.Now)); err != nil {
				return err
			}
		}
		if err := reconcilePurge(ctx, tx, g.Workspace, ch, dropped, features); err != nil {
			return err
		}
		granted = domain.Grant{ID: g.ID, Workspace: g.Workspace, Character: g.Character, OwnerHash: g.OwnerHash,
			Scopes: append([]string(nil), g.Scopes...), Generation: gen, Status: domain.Active, Features: features, CreatedAt: g.Now, UpdatedAt: g.Now}
		return s.addSchedules(ctx, tx, granted)
	})
	if err != nil {
		return domain.Grant{}, nil, wrap("connect", err)
	}
	return granted, previous, nil
}

func (s *Store) featuresOf(ctx context.Context, g id.Grant) ([]string, error) {
	rows, err := s.db.Query(ctx, featuresOfGrant, g.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Grants implements application.Store.
func (s *Store) Grants(ctx context.Context, ws id.Workspace) ([]domain.Grant, error) {
	rows, err := s.db.Query(ctx, grantsOf, ws.String())
	if err != nil {
		return nil, wrap("grants", err)
	}
	rs, err := readRows(rows)
	if err != nil {
		return nil, wrap("grants", err)
	}
	frows, err := s.db.Query(ctx, featuresOfWorkspace, ws.String())
	if err != nil {
		return nil, wrap("grants", err)
	}
	defer frows.Close()
	feats := map[string][]string{}
	for frows.Next() {
		var g, f string
		if err := frows.Scan(&g, &f); err != nil {
			return nil, wrap("grants", err)
		}
		feats[g] = append(feats[g], f)
	}
	if err := frows.Err(); err != nil {
		return nil, wrap("grants", err)
	}
	out := make([]domain.Grant, 0, len(rs))
	for _, r := range rs {
		r.grant.Features = feats[r.grant.ID.String()]
		out = append(out, r.grant)
	}
	return out, nil
}

// Credential implements application.Store.
func (s *Store) Credential(ctx context.Context, g id.Grant) (*application.Credential, error) {
	r, err := scanRow(s.db.QueryRow(ctx, grantByID, g.String()))
	if err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return nil, nil
		}
		return nil, wrap("credential", err)
	}
	if r.grant.Features, err = s.featuresOf(ctx, g); err != nil {
		return nil, wrap("credential", err)
	}
	return &application.Credential{Grant: r.grant, Sealed: r.seal}, nil
}

// SaveRefresh implements application.Store.
func (s *Store) SaveRefresh(ctx context.Context, g id.Grant, expectedGen int64, sealed application.Sealed, now clock.Millis) (bool, error) {
	n, err := s.db.Exec(ctx, saveRefresh, sealed.Bytes, sealed.KeyID, int64(now), g.String(), expectedGen)
	return n == 1, wrap("save refresh", err)
}

// MarkNeedsReauth implements application.Store.
func (s *Store) MarkNeedsReauth(ctx context.Context, g id.Grant, expectedGen int64, now clock.Millis) (bool, error) {
	var marked bool
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		n, err := tx.Exec(ctx, markReauth, int64(now), g.String(), expectedGen)
		if err != nil {
			return err
		}
		marked = n == 1
		if !marked {
			return nil
		}
		// A grant that needs consent again cannot sync. Its schedules stay, switched off, as in the
		// reference; a new consent replaces the grant and with it every schedule.
		return disableSchedules(ctx, tx, g)
	})
	return marked, wrap("mark needs reauth", err)
}

// RemoveAt implements application.Store.
func (s *Store) RemoveAt(ctx context.Context, g domain.Grant) (*application.Credential, error) {
	var out *application.Credential
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		if err := tx.LockAll(ctx, workspaceKey(g.Workspace)); err != nil {
			return err
		}
		r, err := scanRow(tx.QueryRow(ctx, grantByID, g.ID.String()))
		if err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return nil
			}
			return err
		}
		if r.grant.Generation != g.Generation {
			return nil // a reconnect replaced the grant this finding was about
		}
		if err := removeRows(ctx, tx, []row{r}); err != nil {
			return err
		}
		out = &application.Credential{Grant: r.grant, Sealed: r.seal}
		return nil
	})
	return out, wrap("remove grant", err)
}

// removeRows deletes the rows and records the purge each owes, inside tx.
func removeRows(ctx context.Context, tx *pg.Tx, rs []row) error {
	for _, r := range rs {
		feats, err := tx.Query(ctx, featuresOfGrant, r.grant.ID.String())
		if err != nil {
			return err
		}
		var features []string
		for feats.Next() {
			var f string
			if err := feats.Scan(&f); err != nil {
				feats.Close()
				return err
			}
			features = append(features, f)
		}
		feats.Close()
		if err := feats.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, deleteGrant, r.grant.ID.String()); err != nil {
			return err
		}
		if err := removeSchedules(ctx, tx, r.grant.ID); err != nil {
			return err
		}
		if len(features) == 0 {
			continue
		}
		ch, err := r.grant.Character.ToDB()
		if err != nil {
			return err
		}
		// A purge already owed for this character keeps its features: they are still on disk.
		var owed string
		switch err := tx.QueryRow(ctx, purgeOwed, r.grant.Workspace.String(), ch).Scan(&owed); {
		case err == nil:
			features = union(strings.Split(owed, ","), features)
		case !errors.Is(err, pg.ErrNoRows):
			return err
		}
		var seq int64
		if err := tx.QueryRow(ctx, nextPurgeSeq).Scan(&seq); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, upsertPurge, r.grant.Workspace.String(), ch, strings.Join(features, ","), seq); err != nil {
			return err
		}
	}
	return nil
}

func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range append(append([]string(nil), a...), b...) {
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// Disconnect implements application.Store.
func (s *Store) Disconnect(ctx context.Context, ws id.Workspace, ch id.Character) (*application.Credential, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, err
	}
	var out *application.Credential
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		if err := tx.LockAll(ctx, workspaceKey(ws)); err != nil {
			return err
		}
		r, err := scanRow(tx.QueryRow(ctx, grantForUpdate, ws.String(), c))
		if err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := removeRows(ctx, tx, []row{r}); err != nil {
			return err
		}
		out = &application.Credential{Grant: r.grant, Sealed: r.seal}
		return nil
	})
	return out, wrap("disconnect", err)
}

// DisconnectWorkspace implements application.Store.
func (s *Store) DisconnectWorkspace(ctx context.Context, ws id.Workspace) ([]application.Credential, error) {
	var out []application.Credential
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		if err := tx.LockAll(ctx, workspaceKey(ws)); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, grantsForUpdateOfWorkspace, ws.String())
		if err != nil {
			return err
		}
		var rs []row
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			rs = append(rs, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := removeRows(ctx, tx, rs); err != nil {
			return err
		}
		for _, r := range rs {
			out = append(out, application.Credential{Grant: r.grant, Sealed: r.seal})
		}
		return nil
	})
	return out, wrap("disconnect workspace", err)
}

// PendingPurges implements application.Store.
func (s *Store) PendingPurges(ctx context.Context) ([]application.Purge, error) {
	rows, err := s.db.Query(ctx, listPurges)
	if err != nil {
		return nil, wrap("pending purges", err)
	}
	defer rows.Close()
	var out []application.Purge
	for rows.Next() {
		var ws, features string
		var ch, seq int64
		if err := rows.Scan(&ws, &ch, &features, &seq); err != nil {
			return nil, wrap("pending purges", err)
		}
		w, err := id.ParseWorkspace(ws)
		if err != nil {
			return nil, err
		}
		c, err := id.CharacterFromDB(ch)
		if err != nil {
			return nil, err
		}
		out = append(out, application.Purge{Workspace: w, Character: c, Features: union(strings.Split(features, ","), nil), Seq: seq})
	}
	return out, wrap("pending purges", rows.Err())
}

// SettlePurge implements application.Store: a purge recorded again since it was read stays.
func (s *Store) SettlePurge(ctx context.Context, p application.Purge) error {
	c, err := p.Character.ToDB()
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, settlePurge, p.Workspace.String(), c, p.Seq)
	return wrap("settle purge", err)
}

// SyncRows implements application.Store: the sync state of every grant of the workspace, by grant.
func (s *Store) SyncRows(ctx context.Context, ws id.Workspace) (map[string][]application.SyncRow, error) {
	rows, err := s.db.Query(ctx, syncRowsOf, ws.String())
	if err != nil {
		return nil, wrap("sync rows", err)
	}
	defer rows.Close()
	out := map[string][]application.SyncRow{}
	for rows.Next() {
		var gid string
		var r application.SyncRow
		var last, next *int64
		if err := rows.Scan(&gid, &r.Source, &last, &next, &r.State); err != nil {
			return nil, wrap("sync rows", err)
		}
		r.LastCompleteAt, r.NextEligibleAt = millisPtr(last), millisPtr(next)
		out[gid] = append(out[gid], r)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("sync rows", err)
	}
	return out, nil
}

func millisPtr(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

// SyncRow implements application.Store.
func (s *Store) SyncRow(ctx context.Context, g id.Grant, source string) (*application.SyncRow, error) {
	r := application.SyncRow{Source: source}
	var last, next *int64
	err := s.db.QueryRow(ctx, syncRowOf, g.String(), source).Scan(&last, &next, &r.State)
	if errors.Is(err, pg.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrap("sync row", err)
	}
	r.LastCompleteAt, r.NextEligibleAt = millisPtr(last), millisPtr(next)
	return &r, nil
}

// RecordSync implements application.Store.
func (s *Store) RecordSync(ctx context.Context, g id.Grant, expectedGen int64, source string, o application.SyncOutcome) (bool, error) {
	var written bool
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		switch err := tx.QueryRow(ctx, grantAtGeneration, g.String(), expectedGen).Scan(&one); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var complete, next *int64
		if o.Complete {
			v := int64(o.Now)
			complete = &v
		}
		if o.NextEligibleAt != nil {
			v := int64(*o.NextEligibleAt)
			next = &v
		}
		failures := int64(1)
		if o.State == domain.SyncOK {
			failures = 0
		}
		if _, err := tx.Exec(ctx, recordSync, g.String(), source, complete, int64(o.Now), next, o.State, failures); err != nil {
			return err
		}
		written = true
		return nil
	})
	return written, wrap("record sync", err)
}

// DeferSync implements application.Store.
func (s *Store) DeferSync(ctx context.Context, g id.Grant, source string, next clock.Millis) error {
	return wrap("defer sync", jobstore.AdvanceSchedule(ctx, s.db, syncKeyPrefixOf(g)+source, next))
}
