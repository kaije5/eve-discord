package application

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Deps are what the planning service needs. New refuses a missing one, so a half-wired module
// stops start-up instead of failing on first use.
type Deps struct {
	Store     Store
	Stock     Availability
	Forecasts Forecasts
	Pickups   Pickups
	Plans     Plans
	Trips     Trips
	Clock     clock.Clock
	IDs       id.Generator
	Settings  Settings
}

// Service is the one place that decides what a goal needs and what the planner may suggest. It
// reads other modules only through the consumer-defined ports, reserves nothing and buys nothing.
// Port data is gathered outside any transaction; the write that follows names the goal version it
// was computed from, so an edit made meanwhile makes the refresh a conflict, not a guess.
type Service struct{ d Deps }

// New builds the service.
func New(d Deps) (*Service, error) {
	switch {
	case d.Store == nil, d.Stock == nil, d.Forecasts == nil, d.Pickups == nil, d.Plans == nil, d.Trips == nil, d.Clock == nil, d.IDs == nil:
		return nil, errors.New("planning: a required dependency is missing")
	}
	return &Service{d: d}, nil
}

// SuggestionsEnabled is the switch of this deployment.
func (s *Service) SuggestionsEnabled() bool { return s.d.Settings.SuggestionsEnabled }

func workspaceOf(a actor.Actor) (id.Workspace, error) {
	if a.IsZero() {
		return id.Workspace{}, ErrNotFound
	}
	return a.Workspace(), nil
}

// neighbour turns a failure of another module into ErrUnavailable. A cancelled caller stays
// cancelled. An unreadable forecast is never treated as an empty one.
func neighbour(err error) error {
	if fault.IsCancellation(err) {
		return err
	}
	slog.Warn("planning could not read another module", "error", err)
	return Unavailable(err)
}

func clean(text string) (string, error) {
	t := strings.TrimSpace(text)
	if n := utf8.RuneCountInString(t); n < 1 || n > MaxText || strings.IndexFunc(t, unicode.IsControl) >= 0 {
		return "", Invalid("The name must be 1 to 80 characters.")
	}
	return t, nil
}

func checkLines(product id.Type, lines []LineSpec) error {
	if len(lines) == 0 || len(lines) > MaxLines {
		return Invalid("A goal needs 1 to 50 inputs.")
	}
	seen := map[id.Type]bool{}
	for _, l := range lines {
		if l.Quantity == 0 || l.Quantity > MaxQuantity {
			return Invalid("Every input needs a quantity from 1 to 2147483647.")
		}
		if _, ok := domain.ParsePolicy(string(l.Policy)); !ok {
			return Invalid("An input's policy must be wait, buy or build.")
		}
		// A build line is made by a goal of its own; no other line names one.
		if (l.Policy == domain.Build) != (l.BuildGoal != "") || (l.BuildGoal != "" && !isGoalID(l.BuildGoal)) {
			return Invalid("A part to build needs the goal that builds it, and no other input has one.")
		}
		if seen[l.TypeID] {
			return Invalid("An input is listed twice.")
		}
		seen[l.TypeID] = true
		if l.TypeID == product {
			return Invalid("A goal cannot need its own product.")
		}
	}
	return nil
}

// isGoalID is true for the 32 lower-case hex digits every goal id has.
func isGoalID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func checkUnits(units uint64) error {
	if units == 0 || units > MaxQuantity {
		return Invalid("Units must be from 1 to 2147483647.")
	}
	return nil
}

// RequirementRef is the reference of a line revision: planning:{goal}:{line}:{revision}.
func RequirementRef(goal string, line, revision uint32) string {
	return RefPrefix + goal + ":" + strconv.FormatUint(uint64(line), 10) + ":" + strconv.FormatUint(uint64(revision), 10)
}

// parseRef reads planning:{goal}:{line}:{revision} into the goal id and line number.
func parseRef(text string) (goal string, line uint32, ok bool) {
	rest, found := strings.CutPrefix(text, RefPrefix)
	if !found {
		return "", 0, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return "", 0, false
	}
	if _, err := strconv.ParseUint(parts[2], 10, 32); err != nil {
		return "", 0, false
	}
	return parts[0], uint32(n), true
}

func receiptKindOf(k SuggestionKind) ReceiptKind {
	if k == Pickup {
		return FromPickup
	}
	return FromTrip
}

type receiptKey struct {
	kind   ReceiptKind
	source string
}

type receiptVal struct {
	line uint32
	qty  uint64
}

// mergedReceipts are the receipts of one goal merged with what this refresh adds. A record's
// total is only ever raised.
func mergedReceipts(existing []ReceiptRow, added []ReceiptWrite) map[receiptKey]receiptVal {
	m := make(map[receiptKey]receiptVal, len(existing)+len(added))
	for _, r := range existing {
		m[receiptKey{r.Kind, r.SourceID}] = receiptVal{r.LineNo, r.Quantity}
	}
	for _, w := range added {
		k := receiptKey{w.Kind, w.SourceID}
		v, ok := m[k]
		if !ok {
			v.line = w.LineNo
		}
		if w.Quantity > v.qty {
			v.qty = w.Quantity
		}
		m[k] = v
	}
	return m
}

func receivedOn(m map[receiptKey]receiptVal, line uint32, kind ReceiptKind) uint64 {
	var n uint64
	for k, v := range m {
		if k.kind == kind && v.line == line {
			n += v.qty
		}
	}
	return n
}

func sat(a, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return ^uint64(0)
}

func sub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// computed is what a refresh worked out for one active goal.
type computed struct{ positions map[uint32]domain.Position }

func (s *Service) viewFromRow(row GoalRow, receipts []ReceiptRow, c *computed) GoalView {
	var mine []ReceiptRow
	for _, r := range receipts {
		if r.GoalID == row.ID {
			mine = append(mine, r)
		}
	}
	merged := mergedReceipts(mine, nil)
	consumed := row.ConsumedAt != nil
	blocked := func(line uint32) bool {
		for _, sg := range row.Suggestions {
			if sg.LineNo == line && sg.Status == Missed {
				return true
			}
		}
		return false
	}
	v := GoalView{ID: row.ID, Name: row.Name, ProductTypeID: row.Product, Units: row.Units, Source: row.Source,
		LocationID: row.LocationID, State: row.State, Version: row.Version, PlanID: row.PlanID, InputsConsumed: consumed,
		DeliveredOutput: row.DeliveredOutput, SurplusExportable: domain.ExportLimit(row.DeliveredOutput, row.Units, row.Exported),
		Exported: row.Exported, Lines: []LinePosition{}, Suggestions: []SuggestionView{}, Exceptions: []ExceptionView{}}
	for _, l := range row.Lines {
		if !l.Active {
			continue
		}
		lp := LinePosition{LineNo: l.LineNo, Revision: l.Revision, TypeID: l.TypeID, Quantity: l.Quantity, Policy: l.Policy, BuildGoal: l.BuildGoal,
			Received: receivedOn(merged, l.LineNo, FromPickup) + receivedOn(merged, l.LineNo, FromTrip), Blocked: blocked(l.LineNo)}
		if c != nil {
			if p, ok := c.positions[l.LineNo]; ok {
				lp.NeededNow, lp.ExpectedLocally, lp.StillToBuy, lp.ToBuild = p.NeededNow, p.ExpectedLocally, p.StillToBuy, p.ToBuild
			}
		}
		v.Lines = append(v.Lines, lp)
	}
	for _, sg := range row.Suggestions {
		v.Suggestions = append(v.Suggestions, SuggestionView{ID: sg.ID, LineNo: sg.LineNo, LineRevision: sg.LineRevision, TypeID: sg.TypeID,
			Kind: sg.Kind, Quantity: sg.Quantity, Status: sg.Status, RequirementRef: RequirementRef(row.ID, sg.LineNo, sg.LineRevision),
			DueAt: sg.DueAt, Received: receivedOn(merged, sg.LineNo, receiptKindOf(sg.Kind))})
	}
	for _, sg := range row.Suggestions {
		switch sg.Status {
		case Missed:
			v.Exceptions = append(v.Exceptions, ExceptionView{GoalID: row.ID, LineNo: sg.LineNo, Kind: MissedPickup})
		case Committed:
			if s.outdated(row, sg, merged, c, consumed) {
				v.Exceptions = append(v.Exceptions, ExceptionView{GoalID: row.ID, LineNo: sg.LineNo, Kind: CommittedOutdated})
			}
		}
	}
	return v
}

// outdated is true when a committed suggestion no longer matches the goal: its line was retired,
// its revision was raised, or the target quantity changed.
func (s *Service) outdated(row GoalRow, sg SuggestionRow, merged map[receiptKey]receiptVal, c *computed, consumed bool) bool {
	var line *LineRow
	for i := range row.Lines {
		if row.Lines[i].LineNo == sg.LineNo {
			line = &row.Lines[i]
		}
	}
	if line == nil || !line.Active || line.Revision != sg.LineRevision {
		return true
	}
	if c == nil || consumed {
		return false
	}
	p, ok := c.positions[line.LineNo]
	if !ok {
		return false
	}
	target := p.StillToBuy
	if sg.Kind == Pickup {
		target = p.ExpectedLocally
	}
	return sat(target, receivedOn(merged, line.LineNo, receiptKindOf(sg.Kind))) != sg.Quantity
}

func (s *Service) plainViews(snap Snapshot) []GoalView {
	out := make([]GoalView, 0, len(snap.Goals))
	for _, g := range snap.Goals {
		out = append(out, s.viewFromRow(g, snap.Receipts, nil))
	}
	return out
}

// sync reconciles every active goal of the workspace in creation order, writes what changed and
// returns all goals. Goals compete for one stock and forecast pool, oldest first.
func (s *Service) sync(ctx context.Context, a actor.Actor) ([]GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return nil, err
	}
	snap, err := s.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return nil, err
	}
	var active []GoalRow
	for _, g := range snap.Goals {
		if g.State == GoalActive {
			active = append(active, g)
		}
	}
	if len(active) == 0 {
		return s.plainViews(snap), nil
	}
	now := s.d.Clock.Now()

	forecastLines, err := s.d.Forecasts.Expected(ctx, ws)
	if err != nil {
		return nil, neighbour(err)
	}
	pickups, err := s.d.Pickups.Collected(ctx, ws)
	if err != nil {
		return nil, neighbour(err)
	}
	movements := toCollected(pickups)
	deliveries, err := s.d.Trips.Delivered(ctx, a, RefPrefix)
	if err != nil {
		return nil, neighbour(err)
	}
	var plans []industry.PlanView
	for _, g := range active {
		if g.PlanID != nil {
			ov, err := s.d.Plans.Overview(ctx, ws)
			if err != nil {
				return nil, neighbour(err)
			}
			plans = ov.Plans
			break
		}
	}

	pools := domain.NewPools()
	for _, f := range forecastLines {
		if f.Quantity.Amount == nil || *f.Quantity.Amount == 0 || (f.Until != nil && *f.Until <= now) {
			continue
		}
		e := pools.Forecast[f.Type]
		if e == nil {
			e = &domain.Forecast{}
			pools.Forecast[f.Type] = e
		}
		e.Amount = sat(e.Amount, *f.Quantity.Amount)
		switch {
		case e.Until != nil && f.Until != nil:
			if *f.Until < *e.Until {
				u := *f.Until
				e.Until = &u
			}
		case e.Until == nil && f.Until != nil:
			u := *f.Until
			e.Until = &u
		}
	}
	for _, g := range active {
		if g.ConsumedAt != nil {
			continue
		}
		for _, l := range g.Lines {
			if !l.Active {
				continue
			}
			key := inventory.GroupKey{Source: g.Source, LocationID: g.LocationID, TypeID: l.TypeID}
			if _, ok := pools.Stock[key]; ok {
				continue
			}
			av, err := s.d.Stock.Available(ctx, a, key)
			if err != nil {
				return nil, neighbour(err)
			}
			pools.Stock[key] = av.Available
		}
	}

	claimed := map[receiptKey]bool{}
	for _, r := range snap.Receipts {
		claimed[receiptKey{r.Kind, r.SourceID}] = true
	}
	done := map[string]*computed{}
	for _, g := range active {
		write, c := s.planGoal(g, snap, deliveries, movements, plans, pools, claimed, now)
		err := s.d.Store.ApplyRefresh(ctx, ws, g.ID, g.Version, write, now)
		switch {
		case err == nil:
			done[g.ID] = c
		case errors.Is(err, ErrConflict):
			// Another refresh or an edit got there first; its state is what the view shows.
		default:
			return nil, err
		}
	}

	fresh, err := s.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return nil, err
	}
	out := make([]GoalView, 0, len(fresh.Goals))
	for _, g := range fresh.Goals {
		out = append(out, s.viewFromRow(g, fresh.Receipts, done[g.ID]))
	}
	return out, nil
}

// planGoal decides everything one active goal writes. It is pure over its inputs apart from the
// pools and the claimed set it updates.
func (s *Service) planGoal(g GoalRow, snap Snapshot, deliveries []DeliveredLine, movements []collected, plans []industry.PlanView,
	pools *domain.Pools, claimed map[receiptKey]bool, now clock.Millis) (RefreshWrite, *computed) {
	var write RefreshWrite
	var mine []ReceiptRow
	for _, r := range snap.Receipts {
		if r.GoalID == g.ID {
			mine = append(mine, r)
		}
	}
	typeOf := func(line uint32) (id.Type, bool) {
		for _, l := range g.Lines {
			if l.LineNo == line {
				return l.TypeID, true
			}
		}
		return 0, false
	}

	// Receipts from delivered trip lines: a line's cumulative total, raised and never lowered.
	for _, d := range deliveries {
		goalID, lineNo, ok := parseRef(d.RequirementRef)
		if !ok || goalID != g.ID || d.Delivered == 0 {
			continue
		}
		if t, ok := typeOf(lineNo); !ok || t != d.TypeID {
			continue
		}
		var stored *uint64
		for _, r := range mine {
			if r.Kind == FromTrip && r.SourceID == d.LineID {
				q := r.Quantity
				stored = &q
			}
		}
		if stored == nil || *stored < d.Delivered {
			write.Receipts = append(write.Receipts, ReceiptWrite{LineNo: lineNo, Kind: FromTrip, SourceID: d.LineID, Quantity: d.Delivered})
		}
	}
	// Receipts from confirmed pickups made after the pilot committed to waiting.
	for _, sg := range g.Suggestions {
		if sg.Kind != Pickup || (sg.Status != Committed && sg.Status != Missed) || sg.CommittedAt == nil {
			continue
		}
		since := *sg.CommittedAt
		merged := mergedReceipts(mine, write.Receipts)
		have := sub(receivedOn(merged, sg.LineNo, FromPickup), sg.ReceivedBaseline)
		var candidates []collected
		for _, m := range movements {
			if m.Type == sg.TypeID && m.ConfirmedAt >= since && m.Quantity > 0 {
				candidates = append(candidates, m)
			}
		}
		sortCollected(candidates)
		for _, m := range candidates {
			if have >= sg.Quantity {
				break
			}
			k := receiptKey{FromPickup, m.PickupID}
			if !claimed[k] {
				claimed[k] = true
				write.Receipts = append(write.Receipts, ReceiptWrite{LineNo: sg.LineNo, Kind: FromPickup, SourceID: m.PickupID, Quantity: m.Quantity})
				have = sat(have, m.Quantity)
			}
		}
	}
	merged := mergedReceipts(mine, write.Receipts)

	// The linked industry plan: reserved inputs are in hand, an installed job has consumed them
	// (once), a delivered one reports its output, a cancelled one is unlinked.
	var plan *industry.PlanView
	if g.PlanID != nil {
		for i := range plans {
			if plans[i].ID == *g.PlanID {
				plan = &plans[i]
			}
		}
	}
	reserved := map[id.Type]uint64{}
	if plan != nil {
		switch plan.Status {
		case industry.Reserved:
			for _, in := range plan.Inputs {
				if in.ReservationHeld {
					reserved[in.Type] = sat(reserved[in.Type], in.Quantity)
				}
			}
		case industry.Running, industry.Finished, industry.Delivered:
			write.Consumed = g.ConsumedAt == nil
		case industry.Cancelled:
			write.ClearPlan = true
		}
		if plan.Status == industry.Delivered && plan.DeliveredOutput != nil {
			out := *plan.DeliveredOutput
			if g.DeliveredOutput == nil || *g.DeliveredOutput != out {
				write.DeliveredOutput = &out
			}
			write.Completed = true
		}
	}
	consumed := g.ConsumedAt != nil || write.Consumed

	// Suggestion bookkeeping: fulfilled, missed.
	missedLines := map[uint32]bool{}
	for _, sg := range g.Suggestions {
		var to SuggestionStatus
		if sg.Status == Committed || sg.Status == Missed {
			got := sub(receivedOn(merged, sg.LineNo, receiptKindOf(sg.Kind)), sg.ReceivedBaseline)
			switch {
			case got >= sg.Quantity:
				to = Fulfilled
			case sg.Kind == Pickup && sg.Status == Committed && sg.DueAt != nil && now >= *sg.DueAt:
				to = Missed
			}
		}
		if to != "" {
			write.StatusChanges = append(write.StatusChanges, StatusChange{ID: sg.ID, From: sg.Status, To: to})
		}
		final := sg.Status
		if to != "" {
			final = to
		}
		if final == Missed {
			missedLines[sg.LineNo] = true
		}
	}

	in := domain.GoalInput{ID: g.ID, Source: g.Source, LocationID: g.LocationID, Consumed: consumed}
	for _, l := range g.Lines {
		if !l.Active {
			continue
		}
		in.Lines = append(in.Lines, domain.LineInput{LineNo: l.LineNo, TypeID: l.TypeID, Quantity: l.Quantity, Policy: l.Policy,
			Received:       receivedOn(merged, l.LineNo, FromPickup) + receivedOn(merged, l.LineNo, FromTrip),
			ReservedByPlan: reserved[l.TypeID], Blocked: missedLines[l.LineNo]})
	}
	positions := map[uint32]domain.Position{}
	for _, p := range domain.Partition(pools, in) {
		positions[p.LineNo] = p
	}

	if consumed || !s.d.Settings.SuggestionsEnabled {
		write.SupersedeOpen = true
		return write, &computed{positions}
	}
	for _, l := range g.Lines {
		if !l.Active || missedLines[l.LineNo] {
			continue
		}
		p, ok := positions[l.LineNo]
		if !ok {
			continue
		}
		for _, k := range []struct {
			kind SuggestionKind
			qty  uint64
		}{{Pickup, p.ExpectedLocally}, {Shopping, p.StillToBuy}} {
			var due *clock.Millis
			if k.kind == Pickup {
				due = p.DueAt
			}
			var existing *SuggestionRow
			for i := range g.Suggestions {
				x := &g.Suggestions[i]
				if x.LineNo == l.LineNo && x.LineRevision == l.Revision && x.Kind == k.kind {
					existing = x
				}
			}
			w := SuggestionWrite{LineNo: l.LineNo, Revision: l.Revision, Kind: k.kind, TypeID: l.TypeID, Quantity: k.qty, DueAt: due}
			switch {
			case existing == nil && k.qty > 0:
				w.ID = s.d.IDs.Hex()
				write.Suggestions = append(write.Suggestions, w)
			case existing != nil && existing.Status == Superseded && k.qty > 0:
				w.ID = existing.ID
				write.Suggestions = append(write.Suggestions, w)
			case existing != nil && existing.Status == Open:
				switch {
				case k.qty == 0:
					write.StatusChanges = append(write.StatusChanges, StatusChange{ID: existing.ID, From: Open, To: Superseded})
				case existing.Quantity != k.qty || !sameMillis(existing.DueAt, due):
					w.ID = existing.ID
					write.Suggestions = append(write.Suggestions, w)
				}
			}
		}
	}
	return write, &computed{positions}
}

func sameMillis(a, b *clock.Millis) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// viewFor is the goal after a change: refreshed when the other modules answer, as stored when they
// do not. The change itself already happened, so a failed read must not hide it.
func (s *Service) viewFor(ctx context.Context, a actor.Actor, goal string) (GoalView, error) {
	if views, err := s.sync(ctx, a); err == nil {
		for _, v := range views {
			if v.ID == goal {
				return v, nil
			}
		}
	} else if fault.IsCancellation(err) {
		return GoalView{}, err
	}
	snap, err := s.d.Store.Snapshot(ctx, a.Workspace())
	if err != nil {
		return GoalView{}, err
	}
	for _, v := range s.plainViews(snap) {
		if v.ID == goal {
			return v, nil
		}
	}
	return GoalView{}, ErrNotFound
}

// Overview refreshes every active goal (idempotent) and returns all goals.
func (s *Service) Overview(ctx context.Context, a actor.Actor) (Overview, error) {
	goals, err := s.sync(ctx, a)
	if err != nil {
		return Overview{}, err
	}
	return Overview{Goals: goals, SuggestionsEnabled: s.d.Settings.SuggestionsEnabled}, nil
}

// Refresh reconciles receipts, plan state and suggestions. Repeating it changes nothing.
func (s *Service) Refresh(ctx context.Context, a actor.Actor, goal string) (GoalView, error) {
	views, err := s.sync(ctx, a)
	if err != nil {
		return GoalView{}, err
	}
	for _, v := range views {
		if v.ID == goal {
			return v, nil
		}
	}
	return GoalView{}, ErrNotFound
}

// CreateGoal makes a goal. The cycle check runs in the store, under the workspace lock.
func (s *Service) CreateGoal(ctx context.Context, a actor.Actor, g NewGoal) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	name, err := clean(g.Name)
	if err != nil {
		return GoalView{}, err
	}
	if err := checkUnits(g.Units); err != nil {
		return GoalView{}, err
	}
	if err := checkLines(g.ProductTypeID, g.Lines); err != nil {
		return GoalView{}, err
	}
	goal := s.d.IDs.Hex()
	if err := s.d.Store.InsertGoal(ctx, ws, NewGoalRow{ID: goal, Name: name, Product: g.ProductTypeID, Units: g.Units,
		Source: g.Source, LocationID: g.LocationID, Lines: g.Lines}, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// EditGoal replaces the goal's name, units and inputs under the version guard.
func (s *Service) EditGoal(ctx context.Context, a actor.Actor, goal string, version uint64, e GoalEdit) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	name, err := clean(e.Name)
	if err != nil {
		return GoalView{}, err
	}
	if err := checkUnits(e.Units); err != nil {
		return GoalView{}, err
	}
	snap, err := s.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return GoalView{}, err
	}
	var row *GoalRow
	for i := range snap.Goals {
		if snap.Goals[i].ID == goal {
			row = &snap.Goals[i]
		}
	}
	if row == nil {
		return GoalView{}, ErrNotFound
	}
	if err := checkLines(row.Product, e.Lines); err != nil {
		return GoalView{}, err
	}
	if err := s.d.Store.EditGoal(ctx, ws, goal, version, name, e.Units, e.Lines, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// Commit is the pilot's act of accepting an open suggestion. Repeating it is safe.
func (s *Service) Commit(ctx context.Context, a actor.Actor, suggestion string) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	if !s.d.Settings.SuggestionsEnabled {
		return GoalView{}, ErrSuggestionsOff
	}
	goal, err := s.d.Store.CommitSuggestion(ctx, ws, suggestion, s.d.Clock.Now())
	if err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// Replan closes a missed pickup, raises the line's revision and sets its policy. There is no
// automatic replan.
func (s *Service) Replan(ctx context.Context, a actor.Actor, goal string, version uint64, line uint32, p domain.Policy) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	// A replan chooses between waiting and buying. A build line comes with its child goal (an edit
	// or a tree), never from a replan alone.
	if p != domain.Wait && p != domain.Buy {
		return GoalView{}, Invalid("The policy must be wait or buy.")
	}
	if err := s.d.Store.Replan(ctx, ws, goal, version, line, p, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// LinkPlan links an industry plan that makes the goal's product.
func (s *Service) LinkPlan(ctx context.Context, a actor.Actor, goal string, version uint64, plan string) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	snap, err := s.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return GoalView{}, err
	}
	var row *GoalRow
	for i := range snap.Goals {
		if snap.Goals[i].ID == goal {
			row = &snap.Goals[i]
		}
	}
	if row == nil {
		return GoalView{}, ErrNotFound
	}
	ov, err := s.d.Plans.Overview(ctx, ws)
	if err != nil {
		return GoalView{}, neighbour(err)
	}
	var found *industry.PlanView
	for i := range ov.Plans {
		if ov.Plans[i].ID == plan {
			found = &ov.Plans[i]
		}
	}
	if found == nil {
		return GoalView{}, ErrNotFound
	}
	if found.ProductType != row.Product || found.Status == industry.Cancelled {
		return GoalView{}, Invalid("That plan does not make this goal's product or was cancelled.")
	}
	if err := s.d.Store.SetPlan(ctx, ws, goal, version, plan, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// ExportSurplus records exporting quantity of delivered surplus. Planning moves no goods; the
// record is the pilot's statement. Repeating the same key is safe.
func (s *Service) ExportSurplus(ctx context.Context, a actor.Actor, goal string, quantity uint64, key string) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	if quantity == 0 || quantity > MaxQuantity {
		return GoalView{}, Invalid("Quantity must be from 1 to 2147483647.")
	}
	if n := len(key); n < 1 || n > 64 {
		return GoalView{}, Invalid("The key must be 1 to 64 characters.")
	}
	// Observe the plan first so the limit rests on what industry reports now.
	if _, err := s.Refresh(ctx, a, goal); err != nil {
		return GoalView{}, err
	}
	if err := s.d.Store.RecordExport(ctx, ws, goal, quantity, key, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}

// CancelGoal cancels the goal. Committed suggestions and trips are left as they are.
func (s *Service) CancelGoal(ctx context.Context, a actor.Actor, goal string, version uint64) (GoalView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return GoalView{}, err
	}
	if err := s.d.Store.Cancel(ctx, ws, goal, version, s.d.Clock.Now()); err != nil {
		return GoalView{}, err
	}
	return s.viewFor(ctx, a, goal)
}
