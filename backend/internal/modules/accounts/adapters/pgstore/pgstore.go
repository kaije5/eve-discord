// Package pgstore is the PostgreSQL adapter of the accounts store. It owns the accounts_* tables.
// Every write that touches several rows runs in one transaction under the lock order
// user, character, workspace row, so concurrent logins, sign-ins, logouts and erasures take
// turns instead of deadlocking, and a character is never in two workspaces.
package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockWorkspaceShared = pg.Static("accounts.workspaces.lock_shared",
		`SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)
	lockWorkspaceExclusive = pg.Static("accounts.workspaces.lock_exclusive",
		`SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR UPDATE`)
	insertWorkspace = pg.Static("accounts.workspaces.insert",
		`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', $2)`)
	deleteWorkspace = pg.Static("accounts.workspaces.delete", `DELETE FROM accounts_workspaces WHERE workspace_id = $1`)
	workspaceByID   = pg.Static("accounts.workspaces.get",
		`SELECT w.created_at, u.discord_user_id FROM accounts_workspaces w
LEFT JOIN accounts_users u USING (workspace_id) WHERE w.workspace_id = $1`)

	userWorkspace  = pg.Static("accounts.users.workspace_of", `SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1`)
	insertUser     = pg.Static("accounts.users.insert", `INSERT INTO accounts_users (discord_user_id, workspace_id, created_at) VALUES ($1, $2, $3)`)
	workspaceUser  = pg.Static("accounts.users.attached_to_workspace", `SELECT discord_user_id FROM accounts_users WHERE workspace_id = $1`)
	deleteUserRows = pg.Static("accounts.users.delete_for_workspace", `DELETE FROM accounts_users WHERE workspace_id = $1`)
	userRecord     = pg.Static("accounts.users.get",
		`SELECT created_at, consent_at, delivery_state, delivery_code, last_test_at FROM accounts_users WHERE discord_user_id = $1`)
	recordConsent = pg.Static("accounts.users.record_consent",
		`UPDATE accounts_users SET consent_at = COALESCE(consent_at, $1) WHERE discord_user_id = $2`)
	recordDelivery = pg.Static("accounts.users.record_delivery",
		`UPDATE accounts_users SET delivery_state = $1, delivery_code = $2, delivery_checked_at = $3
WHERE discord_user_id = $4 AND (delivery_checked_at IS NULL OR delivery_checked_at <= $5)`)
	lastTest  = pg.Static("accounts.users.last_test_for_update", `SELECT last_test_at FROM accounts_users WHERE discord_user_id = $1 FOR UPDATE`)
	stampTest = pg.Static("accounts.users.stamp_test", `UPDATE accounts_users SET last_test_at = $1 WHERE discord_user_id = $2`)

	characterHome   = pg.Static("accounts.characters.home", `SELECT workspace_id, owner_hash FROM accounts_characters WHERE character_id = $1`)
	characterCount  = pg.Static("accounts.characters.count_in_workspace", `SELECT COUNT(*) FROM accounts_characters WHERE workspace_id = $1`)
	insertCharacter = pg.Static("accounts.characters.insert",
		`INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash)
VALUES ($1, $2, $3, $4, $5, $6)`)
	deleteCharacter  = pg.Static("accounts.characters.delete", `DELETE FROM accounts_characters WHERE character_id = $1`)
	refreshCharacter = pg.Static("accounts.characters.refresh_identity",
		`UPDATE accounts_characters SET character_name = $1, owner_hash = COALESCE($2, owner_hash) WHERE character_id = $3`)
	renameCharacter = pg.Static("accounts.characters.rename", `UPDATE accounts_characters SET character_name = $1 WHERE character_id = $2`)
	promoteEarliest = pg.Static("accounts.characters.promote_earliest",
		`UPDATE accounts_characters SET is_primary = 1 WHERE character_id = (
SELECT character_id FROM accounts_characters WHERE workspace_id = $1 ORDER BY linked_at, character_id LIMIT 1)
AND NOT EXISTS (SELECT 1 FROM accounts_characters WHERE workspace_id = $1 AND is_primary = 1)`)
	deleteCharactersOfWorkspace = pg.Static("accounts.characters.delete_for_workspace", `DELETE FROM accounts_characters WHERE workspace_id = $1`)
	deleteCharactersOfUser      = pg.Static("accounts.characters.delete_for_user",
		`DELETE FROM accounts_characters WHERE workspace_id = (SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1)`)
	charactersOfUser = pg.Static("accounts.characters.of_user",
		`SELECT c.character_id, c.character_name, c.is_primary, c.linked_at FROM accounts_characters c
JOIN accounts_users u USING (workspace_id) WHERE u.discord_user_id = $1 ORDER BY c.linked_at, c.character_id`)
	charactersOfWorkspace = pg.Static("accounts.characters.of_workspace",
		`SELECT character_id, character_name, is_primary, linked_at FROM accounts_characters
WHERE workspace_id = $1 ORDER BY linked_at, character_id`)
	characterOwner = pg.Static("accounts.characters.owner",
		`SELECT owner_hash FROM accounts_characters WHERE workspace_id = $1 AND character_id = $2`)

	insertRemoval = pg.Static("accounts.removals.insert",
		`INSERT INTO accounts_pending_removals (workspace_id, character_id) VALUES ($1, $2)
ON CONFLICT (workspace_id, character_id) DO NOTHING`)
	insertRemovalsOfUser = pg.Static("accounts.removals.insert_for_user",
		`INSERT INTO accounts_pending_removals (workspace_id, character_id)
SELECT workspace_id, character_id FROM accounts_characters WHERE workspace_id =
(SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1)
ON CONFLICT (workspace_id, character_id) DO NOTHING`)
	listRemovals = pg.Static("accounts.removals.list",
		`SELECT workspace_id, character_id FROM accounts_pending_removals ORDER BY workspace_id COLLATE "C", character_id`)
	clearRemoval = pg.Static("accounts.removals.delete",
		`DELETE FROM accounts_pending_removals WHERE workspace_id = $1 AND character_id = $2`)
)

// Store is the PostgreSQL accounts store.
type Store struct {
	db  *pg.Pool
	ids id.Generator
}

// New returns a store. ids names new workspaces: id.Random in production.
func New(db *pg.Pool, ids id.Generator) *Store { return &Store{db: db, ids: ids} }

func userKey(u int64) int64      { return pg.KeyOf("accounts", "user", fmt.Sprint(u)) }
func characterKey(c int64) int64 { return pg.KeyOf("accounts", "character", fmt.Sprint(c)) }

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("accounts store: %s: %w", op, err)
}

// mapErr keeps the domain's refusals as they are and wraps everything else as a storage failure.
func mapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var de *domain.Error
	if errors.As(err, &de) {
		return err
	}
	return wrap(op, err)
}

// lockWorkspace takes the workspace row so changes to its characters take turns and an erased
// workspace reads as gone (false).
func lockWorkspace(ctx context.Context, tx *pg.Tx, ws string) (bool, error) {
	var one int64
	if err := tx.QueryRow(ctx, lockWorkspaceShared, ws).Scan(&one); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func workspaceOf(ctx context.Context, tx *pg.Tx, user int64) (string, bool, error) {
	var ws string
	if err := tx.QueryRow(ctx, userWorkspace, user).Scan(&ws); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return ws, true, nil
}

func (s *Store) createWorkspace(ctx context.Context, tx *pg.Tx, now clock.Millis) (string, error) {
	ws := s.ids.Hex()
	if _, err := tx.Exec(ctx, insertWorkspace, ws, int64(now)); err != nil {
		return "", err
	}
	return ws, nil
}

// insertChar adds a character to a workspace; the first one is primary. The workspace row is
// locked first, so two first links cannot both see an empty workspace.
func insertChar(ctx context.Context, tx *pg.Tx, ws string, character int64, claim domain.IdentityClaim, now clock.Millis) error {
	ok, err := lockWorkspace(ctx, tx, ws)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("workspace no longer exists")
	}
	var existing int64
	if err := tx.QueryRow(ctx, characterCount, ws).Scan(&existing); err != nil {
		return err
	}
	primary := int64(0)
	if existing == 0 {
		primary = 1
	}
	_, err = tx.Exec(ctx, insertCharacter, character, ws, claim.Name, primary, int64(now), ownerPtr(claim.OwnerHash))
	return err
}

// detach removes a character from its workspace and records the removal so the listeners hear
// about it even if the process stops first. The earliest remaining character becomes primary
// when the primary left.
func detach(ctx context.Context, tx *pg.Tx, ws string, character int64) error {
	// A workspace that is gone is fine: its erasure took the characters with it.
	if _, err := lockWorkspace(ctx, tx, ws); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, deleteCharacter, character); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, insertRemoval, ws, character); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, promoteEarliest, ws)
	return err
}

type home struct {
	workspace string
	owner     *string
}

func characterHomeOf(ctx context.Context, tx *pg.Tx, character int64) (*home, error) {
	var h home
	if err := tx.QueryRow(ctx, characterHome, character).Scan(&h.workspace, &h.owner); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &h, nil
}

// ensureUser returns the Discord user's workspace, creating a personal workspace and the user
// row on first use. The user lock makes two first uses take turns: the second finds the rows the
// first created.
func (s *Store) ensureUser(ctx context.Context, tx *pg.Tx, user int64, now clock.Millis) (string, error) {
	if err := tx.LockAll(ctx, userKey(user)); err != nil {
		return "", err
	}
	if ws, ok, err := workspaceOf(ctx, tx, user); err != nil || ok {
		return ws, err
	}
	ws, err := s.createWorkspace(ctx, tx, now)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, insertUser, user, ws, int64(now)); err != nil {
		return "", err
	}
	return ws, nil
}

func sameOwner(stored *string, claim string) bool {
	return stored != nil && claim != "" && *stored == claim
}

func ownerPtr(h string) *string {
	if h == "" {
		return nil
	}
	return &h
}

// LinkCharacter implements application.Store.
func (s *Store) LinkCharacter(ctx context.Context, user id.DiscordUser, claim domain.IdentityClaim, now clock.Millis) (domain.LinkResult, error) {
	u, err := user.ToDB()
	if err != nil {
		return 0, err
	}
	c, err := claim.Character.ToDB()
	if err != nil {
		return 0, err
	}
	var result domain.LinkResult
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.LockAll(ctx, userKey(u), characterKey(c)); err != nil {
			return err
		}
		h, err := characterHomeOf(ctx, tx, c)
		if err != nil {
			return err
		}
		mine, hasMine, err := workspaceOf(ctx, tx, u)
		if err != nil {
			return err
		}
		switch {
		case h == nil:
			ws, err := s.ensureUser(ctx, tx, u, now)
			if err != nil {
				return err
			}
			if err := insertChar(ctx, tx, ws, c, claim, now); err != nil {
				return err
			}
			result = domain.Linked
		case hasMine && h.workspace == mine:
			// The user just proved control, so the owner is refreshed; a token without one never erases it.
			if _, err := tx.Exec(ctx, refreshCharacter, claim.Name, ownerPtr(claim.OwnerHash), c); err != nil {
				return err
			}
			result = domain.AlreadyLinked
		default:
			sold := h.owner != nil && claim.OwnerHash != "" && *h.owner != claim.OwnerHash
			if sold {
				if err := detach(ctx, tx, h.workspace, c); err != nil {
					return err
				}
				ws, err := s.ensureUser(ctx, tx, u, now)
				if err != nil {
					return err
				}
				if err := insertChar(ctx, tx, ws, c, claim, now); err != nil {
					return err
				}
			} else {
				// Two users claiming one web workspace take turns here.
				if _, err := lockWorkspace(ctx, tx, h.workspace); err != nil {
					return err
				}
				var attached int64
				switch err := tx.QueryRow(ctx, workspaceUser, h.workspace).Scan(&attached); {
				case err == nil:
					return domain.ErrCharacterOwnedByAnotherUser
				case !errors.Is(err, pg.ErrNoRows):
					return err
				}
				if hasMine {
					return domain.ErrWorkspaceMergeRefused
				}
				if _, err := tx.Exec(ctx, insertUser, u, h.workspace, int64(now)); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, refreshCharacter, claim.Name, ownerPtr(claim.OwnerHash), c); err != nil {
					return err
				}
			}
			result = domain.Linked
		}
		return nil
	})
	return result, mapErr("link character", err)
}

// WebSignIn implements application.Store.
func (s *Store) WebSignIn(ctx context.Context, claim domain.IdentityClaim, now clock.Millis) (domain.WebSignIn, error) {
	if claim.OwnerHash == "" {
		return domain.WebSignIn{}, domain.ErrOwnerMissing
	}
	c, err := claim.Character.ToDB()
	if err != nil {
		return domain.WebSignIn{}, err
	}
	var out domain.WebSignIn
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		out = domain.WebSignIn{}
		// Two first sign-ins of one character take turns here, so only one creates.
		if err := tx.LockAll(ctx, characterKey(c)); err != nil {
			return err
		}
		h, err := characterHomeOf(ctx, tx, c)
		if err != nil {
			return err
		}
		if h != nil {
			// Waits for a change of that workspace in progress: an erasure, or an unlink that
			// deleted this character. What was read before the wait may be stale whether or not
			// the workspace survived, so read the character again.
			if _, err := lockWorkspace(ctx, tx, h.workspace); err != nil {
				return err
			}
			if h, err = characterHomeOf(ctx, tx, c); err != nil {
				return err
			}
		}
		switch {
		case h != nil && sameOwner(h.owner, claim.OwnerHash):
			if _, err := tx.Exec(ctx, renameCharacter, claim.Name, c); err != nil {
				return err
			}
			ws, err := id.ParseWorkspace(h.workspace)
			if err != nil {
				return err
			}
			out = domain.WebSignIn{Workspace: ws, Outcome: domain.Existing}
		case h != nil && h.owner == nil:
			return domain.ErrNeedsDiscordConfirmation
		case h != nil:
			if err := detach(ctx, tx, h.workspace, c); err != nil {
				return err
			}
			ws, err := s.createWorkspace(ctx, tx, now)
			if err != nil {
				return err
			}
			if err := insertChar(ctx, tx, ws, c, claim, now); err != nil {
				return err
			}
			prev, err := id.ParseWorkspace(h.workspace)
			if err != nil {
				return err
			}
			cur, err := id.ParseWorkspace(ws)
			if err != nil {
				return err
			}
			out = domain.WebSignIn{Workspace: cur, Outcome: domain.Transferred, Previous: &prev}
		default:
			ws, err := s.createWorkspace(ctx, tx, now)
			if err != nil {
				return err
			}
			if err := insertChar(ctx, tx, ws, c, claim, now); err != nil {
				return err
			}
			cur, err := id.ParseWorkspace(ws)
			if err != nil {
				return err
			}
			out = domain.WebSignIn{Workspace: cur, Outcome: domain.NewWorkspace}
		}
		return nil
	})
	return out, mapErr("web sign-in", err)
}

// UnlinkAll implements application.Store.
func (s *Store) UnlinkAll(ctx context.Context, user id.DiscordUser) (uint32, error) {
	u, err := user.ToDB()
	if err != nil {
		return 0, err
	}
	var n int64
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.LockAll(ctx, userKey(u)); err != nil {
			return err
		}
		if ws, ok, err := workspaceOf(ctx, tx, u); err != nil {
			return err
		} else if ok {
			if _, err := lockWorkspace(ctx, tx, ws); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, insertRemovalsOfUser, u); err != nil {
			return err
		}
		n, err = tx.Exec(ctx, deleteCharactersOfUser, u)
		return err
	})
	if err != nil {
		return 0, mapErr("unlink", err)
	}
	if n > int64(^uint32(0)) {
		n = int64(^uint32(0))
	}
	return uint32(n), nil
}

// DeleteUser implements application.Store.
func (s *Store) DeleteUser(ctx context.Context, user id.DiscordUser) (uint64, error) {
	u, err := user.ToDB()
	if err != nil {
		return 0, err
	}
	var removed uint64
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		if err := tx.LockAll(ctx, userKey(u)); err != nil {
			return err
		}
		ws, ok, err := workspaceOf(ctx, tx, u)
		if err != nil || !ok {
			return err
		}
		// The strongest row lock: writers that lock the workspace, and inserts that only
		// reference it, wait until the erasure has committed and then find it gone.
		var one int64
		if err := tx.QueryRow(ctx, lockWorkspaceExclusive, ws).Scan(&one); err != nil && !errors.Is(err, pg.ErrNoRows) {
			return err
		}
		for _, st := range []pg.Stmt{deleteCharactersOfWorkspace, deleteUserRows} {
			n, err := tx.Exec(ctx, st, ws)
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		// The workspace row goes with its user row and is not counted separately.
		_, err = tx.Exec(ctx, deleteWorkspace, ws)
		return err
	})
	if err != nil {
		return 0, mapErr("delete user", err)
	}
	return removed, nil
}

func scanCharacters(rows pg.Rows) ([]domain.LinkedCharacter, error) {
	defer rows.Close()
	var out []domain.LinkedCharacter
	for rows.Next() {
		var cid, primary, linked int64
		var name string
		if err := rows.Scan(&cid, &name, &primary, &linked); err != nil {
			return nil, err
		}
		ch, err := id.CharacterFromDB(cid)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.LinkedCharacter{Character: ch, Name: name, Primary: primary == 1, LinkedAt: clock.Millis(linked)})
	}
	return out, rows.Err()
}

// Characters implements application.Store.
func (s *Store) Characters(ctx context.Context, user id.DiscordUser) ([]domain.LinkedCharacter, error) {
	u, err := user.ToDB()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, charactersOfUser, u)
	if err != nil {
		return nil, wrap("characters", err)
	}
	out, err := scanCharacters(rows)
	return out, wrap("characters", err)
}

// WorkspaceCharacters implements application.Store.
func (s *Store) WorkspaceCharacters(ctx context.Context, ws id.Workspace) ([]domain.LinkedCharacter, error) {
	rows, err := s.db.Query(ctx, charactersOfWorkspace, ws.String())
	if err != nil {
		return nil, wrap("workspace characters", err)
	}
	out, err := scanCharacters(rows)
	return out, wrap("workspace characters", err)
}

// User implements application.Store.
func (s *Store) User(ctx context.Context, user id.DiscordUser) (*domain.UserRecord, error) {
	u, err := user.ToDB()
	if err != nil {
		return nil, err
	}
	var created int64
	var consent, last *int64
	var state string
	var code *string
	if err := s.db.QueryRow(ctx, userRecord, u).Scan(&created, &consent, &state, &code, &last); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return nil, nil
		}
		return nil, wrap("user", err)
	}
	delivery, err := domain.DeliveryFromColumns(state, code)
	if err != nil {
		return nil, err
	}
	rec := &domain.UserRecord{User: user, CreatedAt: clock.Millis(created), Delivery: delivery}
	if consent != nil {
		m := clock.Millis(*consent)
		rec.ConsentAt = &m
	}
	if last != nil {
		m := clock.Millis(*last)
		rec.LastTest = &m
	}
	return rec, nil
}

// RecordConsent implements application.Store. The first consent time is kept.
func (s *Store) RecordConsent(ctx context.Context, user id.DiscordUser, now clock.Millis) error {
	u, err := user.ToDB()
	if err != nil {
		return err
	}
	return mapErr("record consent", s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := s.ensureUser(ctx, tx, u, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, recordConsent, int64(now), u)
		return err
	}))
}

// RecordDelivery implements application.Store: a check older than the stored one changes nothing.
func (s *Store) RecordDelivery(ctx context.Context, user id.DiscordUser, state domain.DeliveryState, at clock.Millis) error {
	u, err := user.ToDB()
	if err != nil {
		return err
	}
	st, code := state.Columns()
	return mapErr("record delivery", s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := s.ensureUser(ctx, tx, u, at); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, recordDelivery, st, code, int64(at), u, int64(at))
		return err
	}))
}

// DiscordWorkspace implements application.Store; it never creates a workspace.
func (s *Store) DiscordWorkspace(ctx context.Context, user id.DiscordUser) (id.Workspace, bool, error) {
	u, err := user.ToDB()
	if err != nil {
		return id.Workspace{}, false, err
	}
	var raw string
	if err := s.db.QueryRow(ctx, userWorkspace, u).Scan(&raw); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return id.Workspace{}, false, nil
		}
		return id.Workspace{}, false, wrap("discord workspace", err)
	}
	ws, err := id.ParseWorkspace(raw)
	return ws, err == nil, err
}

// EnsureDiscordWorkspace implements application.Store. Two concurrent first uses resolve to the
// same workspace.
func (s *Store) EnsureDiscordWorkspace(ctx context.Context, user id.DiscordUser, now clock.Millis) (id.Workspace, error) {
	u, err := user.ToDB()
	if err != nil {
		return id.Workspace{}, err
	}
	var raw string
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		var err error
		raw, err = s.ensureUser(ctx, tx, u, now)
		return err
	})
	if err != nil {
		return id.Workspace{}, mapErr("ensure workspace", err)
	}
	return id.ParseWorkspace(raw)
}

// Workspace implements application.Store.
func (s *Store) Workspace(ctx context.Context, ws id.Workspace) (*domain.WorkspaceRecord, error) {
	var created int64
	var discord *int64
	if err := s.db.QueryRow(ctx, workspaceByID, ws.String()).Scan(&created, &discord); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return nil, nil
		}
		return nil, wrap("workspace", err)
	}
	rec := &domain.WorkspaceRecord{ID: ws, CreatedAt: clock.Millis(created)}
	if discord != nil {
		d, err := id.DiscordUserFromDB(*discord)
		if err != nil {
			return nil, err
		}
		rec.Discord = &d
	}
	return rec, nil
}

// PendingRemovals implements application.Store.
func (s *Store) PendingRemovals(ctx context.Context) ([]domain.Removal, error) {
	rows, err := s.db.Query(ctx, listRemovals)
	if err != nil {
		return nil, wrap("pending removals", err)
	}
	defer rows.Close()
	var out []domain.Removal
	for rows.Next() {
		var raw string
		var cid int64
		if err := rows.Scan(&raw, &cid); err != nil {
			return nil, wrap("pending removals", err)
		}
		ws, err := id.ParseWorkspace(raw)
		if err != nil {
			return nil, err
		}
		ch, err := id.CharacterFromDB(cid)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.Removal{Workspace: ws, Character: ch})
	}
	return out, wrap("pending removals", rows.Err())
}

// ClearRemoval implements application.Store.
func (s *Store) ClearRemoval(ctx context.Context, r domain.Removal) error {
	c, err := r.Character.ToDB()
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, clearRemoval, r.Workspace.String(), c)
	return wrap("clear removal", err)
}

// CharacterOwner implements application.Store.
func (s *Store) CharacterOwner(ctx context.Context, ws id.Workspace, ch id.Character) (string, bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return "", false, err
	}
	var owner *string
	if err := s.db.QueryRow(ctx, characterOwner, ws.String(), c).Scan(&owner); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", false, nil
		}
		return "", false, wrap("character owner", err)
	}
	if owner == nil {
		return "", true, nil
	}
	return *owner, true, nil
}

// ClaimTestSlot implements application.Store: the check and the stamp are one transaction, so two
// concurrent callers cannot both pass.
func (s *Store) ClaimTestSlot(ctx context.Context, user id.DiscordUser, now clock.Millis, cooldown time.Duration) (bool, time.Duration, error) {
	u, err := user.ToDB()
	if err != nil {
		return false, 0, err
	}
	cooldownMs := cooldown.Milliseconds()
	var claimed bool
	var retry time.Duration
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		claimed, retry = false, 0
		// ensureUser takes the user lock, so the read and the write below cannot interleave with
		// another claim of the same user.
		if _, err := s.ensureUser(ctx, tx, u, now); err != nil {
			return err
		}
		var last *int64
		if err := tx.QueryRow(ctx, lastTest, u).Scan(&last); err != nil {
			return err
		}
		if last != nil {
			elapsed := int64(now) - *last
			if elapsed < 0 {
				elapsed = 0
			}
			if elapsed < cooldownMs {
				retry = time.Duration(cooldownMs-elapsed) * time.Millisecond
				return nil
			}
		}
		if _, err := tx.Exec(ctx, stampTest, int64(now), u); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed, retry, mapErr("claim test slot", err)
}
