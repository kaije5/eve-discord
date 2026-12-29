package application

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

const (
	maxMaterials = 50
	// pendingStale: a pending plan older than this is an abandoned creation, cancelled by Recover.
	pendingStale = 10 * time.Minute
	// recoverBatch is how many plans Recover reads per round trip; it keeps reading until none
	// are left.
	recoverBatch = 100
)

// Service is the one place that decides what a plan may do. Stock is reached only through
// Reservations. The database state is the decision; the inventory calls that follow (consume on
// install, release on cancel) are idempotent and are repeated by Recover until inventory has been
// told.
type Service struct {
	store    Store
	stock    Reservations
	clock    clock.Clock
	ids      IDs
	settings Settings
	log      *slog.Logger
}

// New returns the service. A nil logger discards.
func New(store Store, stock Reservations, clk clock.Clock, ids IDs, settings Settings, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{store: store, stock: stock, clock: clk, ids: ids, settings: settings, log: log}
}

func stored(p Phase) domain.Stored {
	switch p {
	case Installed:
		return domain.StoredInstalled
	case Delivered:
		return domain.StoredDelivered
	case Cancelled:
		return domain.StoredCancelled
	}
	return domain.StoredReserved
}

func expectedOutput(runs, perRun uint64) uint64 {
	if perRun != 0 && runs > ^uint64(0)/perRun {
		return ^uint64(0)
	}
	return runs * perRun
}

func (s *Service) view(row PlanRow) industry.PlanView {
	inputs := make([]industry.PlanInputView, 0, len(row.Inputs))
	for _, i := range row.Inputs {
		inputs = append(inputs, industry.PlanInputView{
			Type: i.Type, Quantity: i.Quantity, ReservationHeld: i.Reservation != "" && !i.Settled,
		})
	}
	return industry.PlanView{
		ID: row.ID, Name: row.Name, BlueprintID: row.BlueprintID, ProductType: row.ProductType,
		Runs: row.Runs, FacilityModifiersBP: row.ModifiersBP, Inputs: inputs,
		Status: domain.JobStatus(stored(row.Phase), row.EndsAt, s.clock.Now()),
		EndsAt: row.EndsAt, InstallFee: row.InstallFee,
		ExpectedOutput: expectedOutput(row.Runs, row.ProductPerRun), DeliveredOutput: row.Delivered,
		Version: row.Version,
	}
}

// load returns a non-pending plan of the workspace.
func (s *Service) load(ctx context.Context, ws id.Workspace, planID string) (PlanRow, error) {
	row, ok, err := s.store.Plan(ctx, ws, planID)
	if err != nil {
		return PlanRow{}, err
	}
	if !ok || row.Phase == Pending {
		return PlanRow{}, industry.ErrNotFound
	}
	return row, nil
}

func ruleError(err error) error {
	switch {
	case errors.Is(err, domain.ErrZeroRuns):
		return industry.Invalid("Runs must be at least 1.")
	case errors.Is(err, domain.ErrTooManyRuns):
		return industry.Invalid("That is more runs than one job can take.")
	case errors.Is(err, domain.ErrRunsExceeded):
		return industry.Invalid("This copy does not have that many runs left.")
	case errors.Is(err, domain.ErrBadMaterialEfficiency):
		return industry.Invalid("Material efficiency is 0 to 10.")
	case errors.Is(err, domain.ErrBadModifier):
		return industry.Invalid("A facility reduction is 0 to 100 percent.")
	case errors.Is(err, domain.ErrTooManyModifiers):
		return industry.Invalid("Use at most 4 facility reductions.")
	case errors.Is(err, domain.ErrOutOfRange):
		return industry.Invalid("A quantity is out of range.")
	}
	return err
}

// RuleError maps a rule error to the message shown to the pilot.
func RuleError(err error) error { return ruleError(err) }

func validateBlueprint(b industry.NewBlueprint) error {
	if _, err := clean(b.RecipeVersion, "Name the recipe version in 1 to 80 characters."); err != nil {
		return err
	}
	if b.ProductPerRun == 0 || b.ProductPerRun > domain.MaxBaseQuantity {
		return industry.Invalid("Products per run is out of range.")
	}
	if b.ME > 10 || b.TE > 20 {
		return industry.Invalid("ME is 0 to 10 and TE is 0 to 20.")
	}
	switch {
	case b.Kind == industry.Original && b.RunsRemaining == nil:
	case b.Kind == industry.Copy && b.RunsRemaining != nil && *b.RunsRemaining >= 1 && *b.RunsRemaining <= domain.MaxJobRuns*100:
	case b.Kind == industry.Original:
		return industry.Invalid("An original has no run count.")
	default:
		return industry.Invalid("A copy needs its runs left.")
	}
	if len(b.Materials) == 0 || len(b.Materials) > maxMaterials {
		return industry.Invalid("List 1 to 50 materials.")
	}
	seen := make(map[id.Type]bool, len(b.Materials))
	for _, m := range b.Materials {
		if m.Base == 0 || m.Base > domain.MaxBaseQuantity || seen[m.Type] {
			return industry.Invalid("Each material needs a distinct type and a quantity above zero.")
		}
		seen[m.Type] = true
	}
	return nil
}

// Overview is everything the console shows.
func (s *Service) Overview(ctx context.Context, ws id.Workspace) (industry.Overview, error) {
	blueprints, err := s.store.Blueprints(ctx, ws)
	if err != nil {
		return industry.Overview{}, err
	}
	rows, err := s.store.Plans(ctx, ws)
	if err != nil {
		return industry.Overview{}, err
	}
	plans := make([]industry.PlanView, 0, len(rows))
	for _, r := range rows {
		plans = append(plans, s.view(r))
	}
	return industry.Overview{Blueprints: blueprints, Plans: plans, PlansEnabled: s.settings.PlansEnabled}, nil
}

// AddBlueprint stores a blueprint with its recipe.
func (s *Service) AddBlueprint(ctx context.Context, ws id.Workspace, b industry.NewBlueprint) (industry.BlueprintView, error) {
	if err := validateBlueprint(b); err != nil {
		return industry.BlueprintView{}, err
	}
	bid := s.ids.Hex()
	if err := s.store.InsertBlueprint(ctx, ws, bid, b, s.clock.Now()); err != nil {
		return industry.BlueprintView{}, err
	}
	row, ok, err := s.store.Blueprint(ctx, ws, bid)
	if err != nil {
		return industry.BlueprintView{}, err
	}
	if !ok {
		return industry.BlueprintView{}, industry.ErrNotFound
	}
	return row, nil
}

func (s *Service) request(row PlanRow, t id.Type, quantity uint64) inventory.ReserveRequest {
	return inventory.ReserveRequest{
		IdempotencyKey: "industry:" + row.ID + ":" + itoa(uint64(t)),
		OwnerRef:       "industry:" + row.ID,
		Group:          inventory.GroupKey{Source: row.Source, LocationID: row.LocationID, TypeID: t},
		Quantity:       quantity,
	}
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func unavailable() error { return industry.ErrUnavailable }

// CreatePlan plans one job: it reads every shortfall first, stores a pending plan, reserves each
// input under a deterministic key and marks the plan reserved. A failure releases what was made
// and discards the plan, unless a reserve may have committed unseen, in which case the plan stays
// pending for Recover.
func (s *Service) CreatePlan(ctx context.Context, ws id.Workspace, p industry.NewPlan) (industry.PlanView, error) {
	if !s.settings.PlansEnabled {
		return industry.PlanView{}, industry.ErrFrozen
	}
	name, err := clean(p.Name, "Use 1 to 80 characters without line breaks.")
	if err != nil {
		return industry.PlanView{}, err
	}
	bp, ok, err := s.store.Blueprint(ctx, ws, p.BlueprintID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if !ok {
		return industry.PlanView{}, industry.ErrNotFound
	}
	if bp.CommittedRuns > 0 {
		return industry.PlanView{}, industry.ErrConflict
	}
	if err := domain.ValidateRuns(bp.Kind, bp.RunsRemaining, bp.CommittedRuns, p.Runs); err != nil {
		return industry.PlanView{}, ruleError(err)
	}
	inputs := make([]domain.Need, 0, len(bp.Materials))
	for _, m := range bp.Materials {
		need, err := domain.MaterialNeed(m.Base, p.Runs, bp.ME, p.FacilityModifiersBP)
		if err != nil {
			return industry.PlanView{}, ruleError(err)
		}
		if need > domain.MaxInputQuantity {
			return industry.PlanView{}, industry.Invalid("A material quantity is more than stock can hold. Use fewer runs.")
		}
		inputs = append(inputs, domain.Need{Type: m.Type, Quantity: need})
	}
	// Read every shortfall first, so the pilot sees the whole list at once and nothing is
	// reserved for a plan that cannot be completed.
	var short []industry.ShortfallLine
	for _, in := range inputs {
		free, err := s.stock.Available(ctx, ws, inventory.GroupKey{Source: p.Source, LocationID: p.LocationID, TypeID: in.Type})
		if err != nil {
			if fault.IsCancellation(err) {
				return industry.PlanView{}, err
			}
			return industry.PlanView{}, unavailable()
		}
		if free < in.Quantity {
			short = append(short, industry.ShortfallLine{Type: in.Type, Needed: in.Quantity, Available: free})
		}
	}
	if len(short) > 0 {
		return industry.PlanView{}, &industry.ShortfallError{Lines: short}
	}
	planID := s.ids.Hex()
	p.Name = name
	if err := s.store.InsertPending(ctx, ws, planID, p, inputs, s.clock.Now()); err != nil {
		return industry.PlanView{}, err
	}
	pending, ok, err := s.store.Plan(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if !ok {
		return industry.PlanView{}, industry.ErrNotFound
	}
	var made []Held
	var failure error
	var failedAt domain.Need
	mayHaveCommitted := false
	for _, in := range inputs {
		r, err := s.stock.Reserve(ctx, ws, s.request(pending, in.Type, in.Quantity))
		if err != nil {
			var insufficient *inventory.InsufficientError
			mayHaveCommitted = !(errors.As(err, &insufficient) || errors.Is(err, inventory.ErrDisabled) ||
				errors.Is(err, inventory.ErrInvalid) || errors.Is(err, inventory.ErrConflict))
			failure, failedAt = err, in
			break
		}
		made = append(made, Held{Type: in.Type, Reservation: r})
	}
	if failure != nil {
		// A cancelled caller must still clean up: the release runs on a context that outlives it.
		cleanup := context.WithoutCancel(ctx)
		released := true
		for _, h := range made {
			if err := s.stock.Release(cleanup, ws, h.Reservation); err != nil {
				released = false
			}
		}
		// The plan row holds the only copy of the keys. A failed release, or a request whose
		// reply was lost, leaves it pending: Recover asks for each key again and releases what
		// comes back.
		if released && !mayHaveCommitted {
			if err := s.store.DiscardPending(cleanup, ws, planID); err != nil {
				return industry.PlanView{}, err
			}
		}
		var insufficient *inventory.InsufficientError
		if errors.As(failure, &insufficient) {
			return industry.PlanView{}, &industry.ShortfallError{Lines: []industry.ShortfallLine{
				{Type: failedAt.Type, Needed: failedAt.Quantity, Available: insufficient.Available},
			}}
		}
		return industry.PlanView{}, unavailable()
	}
	if err := s.store.MarkReserved(ctx, ws, planID, made, s.clock.Now()); err != nil {
		return industry.PlanView{}, err
	}
	row, err := s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	return s.view(row), nil
}

// settle tells inventory what the stored state decided: consume after install, release after
// cancel. Safe to repeat. An input whose reservation inventory no longer knows is settled.
func (s *Service) settle(ctx context.Context, row PlanRow) error {
	failed := false
	for _, in := range row.Inputs {
		if in.Reservation == "" || in.Settled {
			continue
		}
		rid, err := id.ParseReservation(in.Reservation)
		if err != nil {
			// Not an id inventory could know: nothing to tell it, so do not retry forever.
			if err := s.store.SettleInput(ctx, row.Workspace, row.ID, in.Type); err != nil {
				return err
			}
			continue
		}
		var res error
		switch row.Phase {
		case Installed, Delivered:
			res = s.stock.Consume(ctx, row.Workspace, rid)
		case Cancelled:
			res = s.stock.Release(ctx, row.Workspace, rid)
		default:
			continue
		}
		switch {
		case res == nil || errors.Is(res, inventory.ErrNotFound) || errors.Is(res, inventory.ErrWrongState):
			if err := s.store.SettleInput(ctx, row.Workspace, row.ID, in.Type); err != nil {
				return err
			}
		default:
			if fault.IsCancellation(res) {
				return res
			}
			s.log.Warn("industry could not settle a reservation yet")
			failed = true
		}
	}
	if failed {
		return unavailable()
	}
	return nil
}

// Install records that the pilot started the job in game and consumes the reservations.
func (s *Service) Install(ctx context.Context, ws id.Workspace, planID string, expectedVersion uint64, endsAt clock.Millis) (industry.PlanView, error) {
	row, err := s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if row.Phase != Reserved || row.Version != expectedVersion {
		return industry.PlanView{}, industry.ErrConflict
	}
	if endsAt <= 0 {
		return industry.PlanView{}, industry.Invalid("Enter the job's end time.")
	}
	if err := s.store.Install(ctx, ws, planID, expectedVersion, endsAt, s.clock.Now()); err != nil {
		return industry.PlanView{}, err
	}
	row, err = s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if err := s.settle(context.WithoutCancel(ctx), row); err != nil {
		// The plan is installed; Recover consumes the reservations later.
		s.log.Warn("industry install recorded, inventory not yet told")
	}
	row, err = s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	return s.view(row), nil
}

// Deliver records the output the pilot collected. Output counts as stock only here, never before.
func (s *Service) Deliver(ctx context.Context, ws id.Workspace, planID string, quantity uint64) (industry.PlanView, error) {
	row, err := s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if row.Phase != Installed {
		return industry.PlanView{}, industry.ErrConflict
	}
	now := s.clock.Now()
	if row.EndsAt == nil || *row.EndsAt > now {
		return industry.PlanView{}, industry.Invalid("The job has not finished yet.")
	}
	if quantity == 0 || quantity > expectedOutput(row.Runs, row.ProductPerRun) {
		return industry.PlanView{}, industry.Invalid("Deliver between 1 and the planned output.")
	}
	if err := s.store.Deliver(ctx, ws, planID, quantity, now); err != nil {
		return industry.PlanView{}, err
	}
	row, err = s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	return s.view(row), nil
}

// Cancel releases a reserved plan. Repeating a cancel finishes telling inventory if it is pending.
func (s *Service) Cancel(ctx context.Context, ws id.Workspace, planID string) (industry.PlanView, error) {
	row, err := s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	switch row.Phase {
	case Cancelled:
		_ = s.settle(context.WithoutCancel(ctx), row)
	case Reserved:
		if err := s.store.Cancel(ctx, ws, planID, []Phase{Reserved}, s.clock.Now()); err != nil {
			return industry.PlanView{}, err
		}
		row, err = s.load(ctx, ws, planID)
		if err != nil {
			return industry.PlanView{}, err
		}
		if err := s.settle(context.WithoutCancel(ctx), row); err != nil {
			s.log.Warn("industry cancel recorded, inventory not yet told")
		}
	default:
		return industry.PlanView{}, industry.ErrConflict
	}
	row, err = s.load(ctx, ws, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	return s.view(row), nil
}

// CheckPreview compares the plan with what the pilot read from the in-game install dialog.
func (s *Service) CheckPreview(ctx context.Context, ws id.Workspace, planID string, lines []industry.PreviewLine) ([]industry.PreviewDiff, error) {
	row, err := s.load(ctx, ws, planID)
	if err != nil {
		return nil, err
	}
	ours := make([]domain.Need, 0, len(row.Inputs))
	for _, i := range row.Inputs {
		ours = append(ours, domain.Need{Type: i.Type, Quantity: i.Quantity})
	}
	return domain.ComparePreview(ours, lines), nil
}

// Recover finishes interrupted work: it tells inventory about installed and cancelled plans and
// cancels creations abandoned half way. It returns how many plans it handled; industry.ErrUnavailable
// when some plan could not be finished now (the others were).
func (s *Service) Recover(ctx context.Context) (int, error) {
	stale := s.clock.Now().Plus(-pendingStale)
	handled, failed := 0, false
	after := ""
	for {
		batch, err := s.store.Unsettled(ctx, stale, after, recoverBatch)
		if err != nil {
			return handled, err
		}
		if len(batch) == 0 {
			break
		}
		after = batch[len(batch)-1].PlanID
		for _, ref := range batch {
			row, ok, err := s.store.Plan(ctx, ref.Workspace, ref.PlanID)
			if err != nil {
				return handled, err
			}
			if !ok {
				continue
			}
			if row.Phase == Pending {
				err = s.abandonPending(ctx, row)
			} else {
				err = s.settle(ctx, row)
			}
			// One plan that cannot be finished now must not hold back the others.
			switch {
			case err == nil:
				handled++
			case errors.Is(err, industry.ErrUnavailable):
				failed = true
			default:
				return handled, err
			}
		}
		if len(batch) < recoverBatch {
			break
		}
	}
	if failed {
		return handled, industry.ErrUnavailable
	}
	return handled, nil
}

// abandonPending handles a creation that stopped before MarkReserved: the reservations it may
// hold are only known by their deterministic keys, so ask for each key again (the same request
// returns the same reservation) and release what comes back.
func (s *Service) abandonPending(ctx context.Context, row PlanRow) error {
	for _, in := range row.Inputs {
		r, err := s.stock.Reserve(ctx, row.Workspace, s.request(row, in.Type, in.Quantity))
		var insufficient *inventory.InsufficientError
		switch {
		case err == nil:
			if err := s.stock.Release(ctx, row.Workspace, r); err != nil {
				return unavailable()
			}
		// These mean the request never made a reservation, so there is nothing to release.
		case errors.As(err, &insufficient), errors.Is(err, inventory.ErrDisabled), errors.Is(err, inventory.ErrInvalid):
		default:
			if fault.IsCancellation(err) {
				return err
			}
			return unavailable()
		}
	}
	return s.store.DiscardPending(ctx, row.Workspace, row.ID)
}
