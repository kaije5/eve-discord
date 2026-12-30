package application

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

const (
	// Feature is the grant feature this module reads.
	Feature = "contracts"
	// Scope is the one ESI scope it needs.
	Scope = "esi-contracts.read_character_contracts.v1"
	// SyncInterval is how often a character's contracts are read: ESI caches the list for five
	// minutes and a quarter of an hour is plenty for deadlines.
	SyncInterval = 15 * time.Minute
	// MaxItemFetches is how many item lists are read per run. Contracts beyond it stay pending
	// and are read by the next runs, so one big backlog cannot exhaust the shared ESI budget.
	MaxItemFetches = 25
	maxTitleChars  = 80
)

// Source is contracts' sync source for the grants module: it reads one character's contract list
// through the grant's access token, keeps only what concerns the character, reads the items of
// open item exchanges once, and publishes the result as one commit. GET only.
type Source struct {
	api       API
	store     Store
	guard     Guard
	clk       clock.Clock
	publisher *DemandPublisher
	log       *slog.Logger
}

// NewSource returns the source. publisher may be nil: then no market demand is published.
func NewSource(api API, store Store, guard Guard, clk clock.Clock, publisher *DemandPublisher) *Source {
	return &Source{api: api, store: store, guard: guard, clk: clk, publisher: publisher, log: slog.Default()}
}

func (*Source) Name() string    { return "contracts" }
func (*Source) Feature() string { return Feature }

// Interval is how often the grants scheduler runs this source for a connected character.
func (*Source) Interval() time.Duration { return SyncInterval }

type skip uint8

const (
	skipNone skip = iota
	// skipInvalid: ESI sent something this module cannot read.
	skipInvalid
	// skipOther: a corporation, unrelated or unsupported contract.
	skipOther
)

// convert turns one ESI contract into the character's point of view. Ownership is never inferred
// from visibility: only issuer, acceptor and assignee relations count.
func convert(c RawContract, ch id.Character) (Imported, skip) {
	if c.ForCorporation {
		return Imported{}, skipOther
	}
	kind, ok := domain.ParseKind(c.Kind)
	if !ok {
		return Imported{}, skipOther
	}
	me := ch.Get()
	var role domain.Role
	switch me {
	case c.IssuerID:
		role = domain.Issuer
	case c.AcceptorID:
		role = domain.Acceptor
	case c.AssigneeID:
		role = domain.Assignee
	default:
		return Imported{}, skipOther
	}
	status, ok := domain.NormalizeStatus(c.Status)
	if !ok {
		return Imported{}, skipInvalid
	}
	terms := domain.PerspectiveOf(role, c.Price, c.Reward)
	imp := Imported{ContractID: c.ContractID, Kind: kind, Role: role, Status: status, Title: truncate(c.Title, maxTitleChars),
		StartLocationID: positive(c.StartLocationID), EndLocationID: positive(c.EndLocationID),
		IskIn: terms.IskIn, IskOut: terms.IskOut, Collateral: c.Collateral, VolumeMicroM3: c.VolumeMicroM3,
		IssuedAt: c.IssuedAt, ExpiresAt: c.ExpiresAt, AcceptedAt: c.AcceptedAt, CompletedAt: c.CompletedAt,
		DaysToComplete: c.DaysToComplete, AcceptorID: c.AcceptorID, ItemsState: domain.ItemsSealed}
	if kind == domain.ItemExchange {
		// A courier's contents are never read; an exchange is read later.
		imp.ItemsState = domain.ItemsPending
	}
	return imp, skipNone
}

func positive(v *uint64) *uint64 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func convertItem(it RawItem, role domain.Role) (NewItem, bool) {
	if it.Quantity == 0 {
		return NewItem{}, false
	}
	kind := domain.Stack
	switch {
	case it.RawQuantity != nil && *it.RawQuantity == -2:
		kind = domain.BlueprintCopy
	case it.Singleton:
		kind = domain.Singleton
	}
	return NewItem{Type: it.Type, Quantity: it.Quantity, Side: domain.SideOf(role, it.Included), Kind: kind}, true
}

// readItems reads the items of the exchanges whose items are not known yet, open ones first, at
// most MaxItemFetches per run. A failed read fails the run: nothing is committed.
func (s *Source) readItems(ctx context.Context, ws id.Workspace, ch id.Character, token secret.Secret, contracts []Imported) error {
	known, err := s.store.ItemStates(ctx, ws, ch)
	if err != nil {
		return fault.Wrap(fault.TransientInfra, "the stored contracts could not be read", err)
	}
	var wanted []int
	for i, c := range contracts {
		state, stored := known[c.ContractID]
		if c.Kind == domain.ItemExchange && (!stored || state == domain.ItemsPending) {
			wanted = append(wanted, i)
		}
	}
	// Open contracts first: they are the ones that can still be acted on.
	sort.SliceStable(wanted, func(a, b int) bool {
		return contracts[wanted[a]].Status.Open() && !contracts[wanted[b]].Status.Open()
	})
	if len(wanted) > MaxItemFetches {
		wanted = wanted[:MaxItemFetches]
	}
	for _, i := range wanted {
		items, found, err := s.api.Items(ctx, ch, contracts[i].ContractID, token)
		if err != nil {
			return err
		}
		if !found || len(items) == 0 {
			// ESI would not say, or said nothing: unknown stays unknown.
			contracts[i].ItemsState = domain.ItemsHidden
			continue
		}
		var converted []NewItem
		for _, raw := range items {
			if it, ok := convertItem(raw, contracts[i].Role); ok {
				converted = append(converted, it)
			}
		}
		contracts[i].Items = converted
		contracts[i].ItemsState = domain.ItemsKnown
		if len(converted) == 0 {
			contracts[i].ItemsState = domain.ItemsHidden
		}
	}
	return nil
}

// Sync reads, checks that the grant is still connected and commits. A failed or partial read
// commits nothing: the old rows stay. After a commit the markets of the open exchanges are
// published; that is derived data and a failure only logs.
func (s *Source) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	fetched, err := s.api.Contracts(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	invalid, other := fetched.SkippedInvalid, uint32(0)
	contracts := make([]Imported, 0, len(fetched.Contracts))
	for _, raw := range fetched.Contracts {
		imp, why := convert(raw, ch)
		switch why {
		case skipInvalid:
			invalid++
		case skipOther:
			other++
		default:
			contracts = append(contracts, imp)
		}
	}
	if err := s.readItems(ctx, a.Workspace(), ch, token, contracts); err != nil {
		return grantsync.Report{}, err
	}
	ok, err := s.guard.Connected(ctx, a.Workspace(), ch)
	if err != nil {
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "the grant could not be checked", err)
	}
	if !ok {
		return grantsync.Report{}, fault.New(fault.Authorization, "the character is no longer connected")
	}
	now := s.clk.Now()
	_, err = s.store.CommitSync(ctx, SyncCommit{Workspace: a.Workspace(), Character: ch, Now: now, ObservedAt: fetched.ObservedAt,
		SkippedInvalid: invalid, SkippedOther: other, Contracts: contracts})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return grantsync.Report{}, fault.New(fault.MissingData, "the workspace no longer exists")
		}
		if fault.IsCancellation(err) {
			return grantsync.Report{}, err
		}
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "the contracts could not be saved", err)
	}
	if s.publisher != nil {
		if err := s.publisher.Refresh(ctx, a.Workspace()); err != nil {
			s.log.Warn("contracts market demand refresh failed")
		}
	}
	return grantsync.Report{NextEligibleIn: grantsync.Until(fetched.Expires, now)}, nil
}
