// Package monitoring is the platform side of work verification (ADR 0026): the sampler job that
// reads every evidence provider at a shared cutoff, assesses it and stores the result, the
// 15-minute history and the incident transitions in one transaction; the store that holds them;
// and the platform evidence only the composition root can see.
//
// Stored data are aggregates only: statuses, fixed reason codes and counts. Nothing here refers
// to a user, workspace, character or alert, so account deletion has nothing to erase.
package monitoring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// History and retention constants, in milliseconds.
const (
	// BucketMs is the length of a history bucket.
	BucketMs = 900_000
	// RetentionMs is how long history and resolved incidents are kept.
	RetentionMs = 7 * 86_400_000
	// MaxGapMs is the longest time between samples that still counts as continuous coverage (two
	// and a half sampling intervals).
	MaxGapMs = 150_000
	// MaxRangeMs is the longest range a history read may ask for.
	MaxRangeMs = RetentionMs
)

const seriesOverall = "overall"

// DB is what the store needs; *pg.Pool satisfies it.
type DB interface {
	InTx(ctx context.Context, opts pg.TxOptions, fn func(ctx context.Context, tx *pg.Tx) error) error
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

// recordLock serializes Record. The singleton row may not exist yet, so there is nothing to lock
// with FOR UPDATE on the first sample; a transaction-level advisory lock covers both cases.
var recordLock = pg.KeyOf("monitoring", "record")

var (
	stateRead = pg.Static("monitoring.state.read", `SELECT last_slot, sampled_at FROM monitoring_state WHERE id = 1`)
	stateSave = pg.Static("monitoring.state.save",
		`INSERT INTO monitoring_state (id, last_slot, sampled_at, status, assessment) VALUES (1, $1, $2, $3, $4)
ON CONFLICT(id) DO UPDATE SET last_slot = $1, sampled_at = $2, status = $3, assessment = $4`)
	bucketSave = pg.Static("monitoring.bucket.save",
		`INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms)
VALUES ($1, 1, $2, $3, $3, $4) ON CONFLICT(bucket_start) DO UPDATE SET
samples = monitoring_buckets.samples + 1, unknown_samples = monitoring_buckets.unknown_samples + $2,
last_sampled_at = $3, max_gap_ms = GREATEST(monitoring_buckets.max_gap_ms, $4)`)
	seriesWorst = pg.Static("monitoring.series.worst",
		`SELECT worst_status FROM monitoring_bucket_series WHERE bucket_start = $1 AND series = $2`)
	seriesSave = pg.Static("monitoring.series.save",
		`INSERT INTO monitoring_bucket_series (bucket_start, series, last_status, worst_status, expected, current, outstanding, oldest_due_age_secs, outcomes)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT(bucket_start, series) DO UPDATE SET
last_status = $3, worst_status = $4, expected = $5, current = $6, outstanding = $7, oldest_due_age_secs = $8, outcomes = $9`)
	incidentsOpen = pg.Static("monitoring.incidents.open",
		`SELECT id, component, reason, severity, affected FROM monitoring_incidents WHERE resolved_at IS NULL ORDER BY id`)
	incidentInsert = pg.Static("monitoring.incidents.insert",
		`INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6)`)
	incidentChange = pg.Static("monitoring.incidents.change",
		`UPDATE monitoring_incidents SET severity = $1, affected = $2, updated_at = $3 WHERE id = $4`)
	incidentResolve = pg.Static("monitoring.incidents.resolve",
		`UPDATE monitoring_incidents SET resolved_at = $1, updated_at = $2 WHERE id = $3`)
	currentRead = pg.Static("monitoring.state.current", `SELECT sampled_at, assessment FROM monitoring_state WHERE id = 1`)
	bucketsRead = pg.Static("monitoring.history.buckets",
		`SELECT bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms
FROM monitoring_buckets WHERE bucket_start >= $1 AND bucket_start < $2 ORDER BY bucket_start`)
	seriesRead = pg.Static("monitoring.history.series",
		`SELECT bucket_start, series, last_status, worst_status, expected, current, outstanding, oldest_due_age_secs, outcomes
FROM monitoring_bucket_series WHERE bucket_start >= $1 AND bucket_start < $2 ORDER BY bucket_start, series COLLATE "C"`)
	incidentsRead = pg.Static("monitoring.incidents.page",
		`SELECT id, component, reason, severity, affected, opened_at, updated_at, resolved_at
FROM monitoring_incidents WHERE id < $1 ORDER BY id DESC LIMIT $2`)
	incidentCounts = pg.Static("monitoring.incidents.open_counts",
		`SELECT severity, count(*) FROM monitoring_incidents WHERE resolved_at IS NULL GROUP BY severity`)
	pruneBuckets = pg.Static("monitoring.prune.buckets",
		`DELETE FROM monitoring_buckets WHERE bucket_start IN
(SELECT bucket_start FROM monitoring_buckets WHERE bucket_start < $1 ORDER BY bucket_start LIMIT $2 FOR UPDATE SKIP LOCKED)`)
	pruneIncidents = pg.Static("monitoring.prune.incidents",
		`DELETE FROM monitoring_incidents WHERE id IN
(SELECT id FROM monitoring_incidents WHERE resolved_at IS NOT NULL AND resolved_at < $1 ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED)`)
)

// Store is the monitoring history in PostgreSQL.
type Store struct{ db DB }

// NewStore returns the store over db (a *pg.Pool).
func NewStore(db DB) *Store { return &Store{db: db} }

// TransitionKind is what happened to an incident.
type TransitionKind string

// The three incident transitions.
const (
	Opened TransitionKind = "opened"
	// Changed means the severity or the affected count changed while the incident stayed open.
	Changed  TransitionKind = "changed"
	Resolved TransitionKind = "resolved"
)

// Transition is an incident change made by one recorded sample; the caller logs it.
type Transition struct {
	Kind      TransitionKind
	Component string
	Reason    k.Reason
	Severity  k.Status
	Affected  uint64
}

// Recorded is the result of Record.
type Recorded struct {
	// Applied is false when the slot was already recorded or is older than the last one.
	Applied     bool
	Transitions []Transition
}

// Current is the newest recorded sample, with its original timestamps.
type Current struct {
	SampledAt  clock.Millis
	Assessment k.Assessment
}

// rank is the overall-status priority inside a bucket: failing, unknown, degraded, healthy, idle.
func rank(s k.Status) int {
	switch s {
	case k.Failing:
		return 4
	case k.Unknown:
		return 3
	case k.Degraded:
		return 2
	case k.Healthy:
		return 1
	}
	return 0
}

func bucketOf(at clock.Millis) int64 {
	n := int64(at)
	r := n % BucketMs
	if r < 0 {
		r += BucketMs
	}
	return n - r
}

func toInt64(n uint64) int64 {
	if n > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(n)
}

func toUint64(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

func optInt(n *uint64) *int64 {
	if n == nil {
		return nil
	}
	v := toInt64(*n)
	return &v
}

func optUint(n *int64) *uint64 {
	if n == nil || *n < 0 {
		return nil
	}
	v := uint64(*n)
	return &v
}

var errNoRow = errors.New("no row")

// scanOne scans the first row, mapping the driver's no-rows error to errNoRow.
func scanOne(r pg.Row, dest ...any) error {
	if err := r.Scan(dest...); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return errNoRow
		}
		return err
	}
	return nil
}

// Record stores one sample, safe to call again for the same slot: last_slot rejects a replay or
// an older slot, so a duplicate job or a restart cannot count a sample twice. One transaction
// writes the current assessment, the 15-minute bucket and the incident transitions; no network
// call is made inside it.
func (s *Store) Record(ctx context.Context, slot clock.Millis, a k.Assessment) (Recorded, error) {
	var out Recorded
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		out = Recorded{}
		if err := tx.LockAll(ctx, recordLock); err != nil {
			return err
		}
		var lastSlot, prevSampled int64
		have := true
		if err := scanOne(tx.QueryRow(ctx, stateRead), &lastSlot, &prevSampled); err != nil {
			if !errors.Is(err, errNoRow) {
				return err
			}
			have = false
		}
		if have && lastSlot >= int64(slot) {
			return nil
		}
		body, err := json.Marshal(a)
		if err != nil {
			return fmt.Errorf("monitoring: assessment: %w", err)
		}
		if _, err := tx.Exec(ctx, stateSave, int64(slot), int64(a.CheckedAt), string(a.Status), string(body)); err != nil {
			return err
		}
		var gap int64
		if have {
			gap = max(int64(a.CheckedAt)-prevSampled, 0)
		}
		if err := recordBucket(ctx, tx, a, gap); err != nil {
			return err
		}
		transitions, err := applyIncidents(ctx, tx, a)
		if err != nil {
			return err
		}
		out = Recorded{Applied: true, Transitions: transitions}
		return nil
	})
	if err != nil {
		return Recorded{}, err
	}
	return out, nil
}

type point struct {
	series            string
	status            k.Status
	expected, current *uint64
	outstanding       *uint64
	oldestDueAgeSecs  *uint64
	outcomes          map[k.Outcome]uint64
}

func stagePoint(st k.StageAssessment) point {
	p := point{series: string(st.Stage), status: st.Status, expected: st.Expected, current: st.Current, oldestDueAgeSecs: st.OldestDueAgeSecs, outcomes: st.Outcomes}
	if st.Expected != nil {
		var sum uint64
		for _, n := range st.Outstanding {
			sum += n
		}
		p.outstanding = &sum
	}
	return p
}

// outcomesText writes the outcomes of a series as the assessment does (members in declaration
// order), so the stored text equals what the reference writes.
func outcomesText(o map[k.Outcome]uint64) (string, error) {
	if o == nil {
		// A series without outcomes stores an empty object, never JSON null (the reference's form).
		o = map[k.Outcome]uint64{}
	}
	b, err := json.Marshal(k.StageAssessment{Outcomes: o})
	if err != nil {
		return "", err
	}
	var w struct {
		Outcomes json.RawMessage `json:"outcomes"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return "", err
	}
	return string(w.Outcomes), nil
}

func recordBucket(ctx context.Context, tx *pg.Tx, a k.Assessment, gapMs int64) error {
	start := bucketOf(a.CheckedAt)
	unknown := int64(0)
	if a.Status == k.Unknown {
		unknown = 1
	}
	if _, err := tx.Exec(ctx, bucketSave, start, unknown, int64(a.CheckedAt), gapMs); err != nil {
		return err
	}
	points := []point{{series: seriesOverall, status: a.Status}}
	for _, st := range a.Stages {
		points = append(points, stagePoint(st))
	}
	points = append(points, point{series: k.PlatformComponent, status: a.Platform.Status, oldestDueAgeSecs: a.Platform.OldestDueAgeSecs})
	for _, p := range points {
		var old string
		worst := p.status
		switch err := scanOne(tx.QueryRow(ctx, seriesWorst, start, p.series), &old); {
		case err == nil:
			if rank(k.Status(old)) >= rank(p.status) {
				worst = k.Status(old)
			}
		case !errors.Is(err, errNoRow):
			return err
		}
		outcomes, err := outcomesText(p.outcomes)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, seriesSave, start, p.series, string(p.status), string(worst), optInt(p.expected), optInt(p.current),
			optInt(p.outstanding), optInt(p.oldestDueAgeSecs), outcomes); err != nil {
			return err
		}
	}
	return nil
}

type openIncident struct {
	id                          int64
	component, reason, severity string
	affected                    int64
}

func applyIncidents(ctx context.Context, tx *pg.Tx, a k.Assessment) ([]Transition, error) {
	report := k.IncidentReport(a)
	now := int64(a.CheckedAt)
	rows, err := tx.Query(ctx, incidentsOpen)
	if err != nil {
		return nil, err
	}
	var open []openIncident
	for rows.Next() {
		var o openIncident
		if err := rows.Scan(&o.id, &o.component, &o.reason, &o.severity, &o.affected); err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	transitions := []Transition{}
	type key struct{ component, reason string }
	seen := map[key]bool{}
	for _, sig := range report.Signals {
		seen[key{sig.Component, string(sig.Reason)}] = true
		var existing *openIncident
		for i := range open {
			if open[i].component == sig.Component && open[i].reason == string(sig.Reason) {
				existing = &open[i]
			}
		}
		affected := toInt64(sig.Affected)
		var kind TransitionKind
		switch {
		case existing == nil:
			if _, err := tx.Exec(ctx, incidentInsert, sig.Component, string(sig.Reason), string(sig.Severity), affected, now, now); err != nil {
				return nil, err
			}
			kind = Opened
		case existing.severity != string(sig.Severity) || existing.affected != affected:
			if _, err := tx.Exec(ctx, incidentChange, string(sig.Severity), affected, now, existing.id); err != nil {
				return nil, err
			}
			kind = Changed
		default:
			continue
		}
		transitions = append(transitions, Transition{Kind: kind, Component: sig.Component, Reason: sig.Reason, Severity: sig.Severity, Affected: sig.Affected})
	}
	for _, o := range open {
		readable := false
		for _, c := range report.Readable {
			if c == o.component {
				readable = true
			}
		}
		// A component whose evidence could not be read keeps its incident: absence of evidence
		// is not recovery.
		if !readable || seen[key{o.component, o.reason}] {
			continue
		}
		if _, err := tx.Exec(ctx, incidentResolve, now, now, o.id); err != nil {
			return nil, err
		}
		transitions = append(transitions, Transition{Kind: Resolved, Component: o.component, Reason: k.Reason(o.reason), Severity: k.Status(o.severity), Affected: toUint64(o.affected)})
	}
	return transitions, nil
}

// Current returns the newest sample, or nil before the first one.
func (s *Store) Current(ctx context.Context) (*Current, error) {
	var sampled int64
	var body string
	if err := scanOne(s.db.QueryRow(ctx, currentRead), &sampled, &body); err != nil {
		if errors.Is(err, errNoRow) {
			return nil, nil
		}
		return nil, err
	}
	var a k.Assessment
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		return nil, fmt.Errorf("monitoring: stored assessment: %w", err)
	}
	return &Current{SampledAt: clock.Millis(sampled), Assessment: a}, nil
}

// Coverage describes the samples that landed in one bucket.
type Coverage struct {
	Samples        uint64
	UnknownSamples uint64
	FirstSampledAt clock.Millis
	LastSampledAt  clock.Millis
	// MaxGapMs is the longest time between consecutive samples ending in this bucket.
	MaxGapMs int64
}

// SeriesPoint is one component's reading in a bucket.
type SeriesPoint struct {
	Series           string
	LastStatus       k.Status
	WorstStatus      k.Status
	Expected         *uint64
	Current          *uint64
	Outstanding      *uint64
	OldestDueAgeSecs *uint64
	// Outcomes are the trailing-window outcomes as last observed: a gauge, never summed across
	// buckets.
	Outcomes map[k.Outcome]uint64
}

// Bucket is one 15-minute interval. No Coverage means no sample landed in it: an explicit gap.
type Bucket struct {
	BucketStart clock.Millis
	Coverage    *Coverage
	Series      []SeriesPoint
}

// Complete reports continuous coverage: samples exist, none is more than MaxGapMs after the
// previous one, and the first follows the bucket start closely. A gap is never healthy.
func (b Bucket) Complete() bool {
	c := b.Coverage
	return c != nil && c.MaxGapMs <= MaxGapMs && int64(c.FirstSampledAt)-int64(b.BucketStart) <= MaxGapMs
}

// History returns the buckets whose start lies in [from, to), ascending, missing ones included as
// gaps. The range is at most seven days.
func (s *Store) History(ctx context.Context, from, to clock.Millis) ([]Bucket, error) {
	if to <= from || int64(to)-int64(from) > MaxRangeMs {
		return nil, errors.New("monitoring: history range out of bounds")
	}
	first := bucketOf(from)
	rows, err := s.db.Query(ctx, bucketsRead, first, int64(to))
	if err != nil {
		return nil, err
	}
	stored := map[int64]*Bucket{}
	for rows.Next() {
		var start, samples, unknown, firstAt, lastAt, gap int64
		if err := rows.Scan(&start, &samples, &unknown, &firstAt, &lastAt, &gap); err != nil {
			rows.Close()
			return nil, err
		}
		stored[start] = &Bucket{BucketStart: clock.Millis(start), Coverage: &Coverage{Samples: toUint64(samples), UnknownSamples: toUint64(unknown),
			FirstSampledAt: clock.Millis(firstAt), LastSampledAt: clock.Millis(lastAt), MaxGapMs: gap}}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	srows, err := s.db.Query(ctx, seriesRead, first, int64(to))
	if err != nil {
		return nil, err
	}
	for srows.Next() {
		var start int64
		var sp SeriesPoint
		var last, worst, outcomes string
		var expected, current, outstanding, age *int64
		if err := srows.Scan(&start, &sp.Series, &last, &worst, &expected, &current, &outstanding, &age, &outcomes); err != nil {
			srows.Close()
			return nil, err
		}
		b := stored[start]
		if b == nil {
			continue
		}
		sp.LastStatus, sp.WorstStatus = k.Status(last), k.Status(worst)
		sp.Expected, sp.Current, sp.Outstanding, sp.OldestDueAgeSecs = optUint(expected), optUint(current), optUint(outstanding), optUint(age)
		if err := json.Unmarshal([]byte(outcomes), &sp.Outcomes); err != nil {
			srows.Close()
			return nil, fmt.Errorf("monitoring: stored outcomes: %w", err)
		}
		if sp.Outcomes == nil {
			sp.Outcomes = map[k.Outcome]uint64{}
		}
		b.Series = append(b.Series, sp)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, err
	}
	var out []Bucket
	for start := first; start < int64(to); start += BucketMs {
		if b := stored[start]; b != nil {
			out = append(out, *b)
		} else {
			out = append(out, Bucket{BucketStart: clock.Millis(start)})
		}
	}
	return out, nil
}

// Incident is one stored incident.
type Incident struct {
	ID         int64
	Component  string
	Reason     k.Reason
	Severity   k.Status
	Affected   uint64
	OpenedAt   clock.Millis
	UpdatedAt  clock.Millis
	ResolvedAt *clock.Millis
}

// MaxIncidentPage caps one page of incidents.
const MaxIncidentPage = 100

// Incidents returns open and recently resolved incidents, newest first. before is the id of the
// last row of the previous page; limit is capped at MaxIncidentPage.
func (s *Store) Incidents(ctx context.Context, before *int64, limit uint32) ([]Incident, error) {
	cursor := int64(1<<63 - 1)
	if before != nil {
		cursor = *before
	}
	rows, err := s.db.Query(ctx, incidentsRead, cursor, int64(min(limit, MaxIncidentPage)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Incident{}
	for rows.Next() {
		var in Incident
		var reason, severity string
		var affected, opened, updated int64
		var resolved *int64
		if err := rows.Scan(&in.ID, &in.Component, &reason, &severity, &affected, &opened, &updated, &resolved); err != nil {
			return nil, err
		}
		in.Reason, in.Severity, in.Affected = k.Reason(reason), k.Status(severity), toUint64(affected)
		in.OpenedAt, in.UpdatedAt = clock.Millis(opened), clock.Millis(updated)
		if resolved != nil {
			r := clock.Millis(*resolved)
			in.ResolvedAt = &r
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// OpenIncidentCounts counts open incidents by severity.
func (s *Store) OpenIncidentCounts(ctx context.Context) (map[k.Status]uint64, error) {
	rows, err := s.db.Query(ctx, incidentCounts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[k.Status]uint64{}
	for rows.Next() {
		var severity string
		var n int64
		if err := rows.Scan(&severity, &n); err != nil {
			return nil, err
		}
		out[k.Status(severity)] = toUint64(n)
	}
	return out, rows.Err()
}

// Pruned counts what one Prune removed.
type Pruned struct{ Buckets, Incidents uint64 }

// Prune removes buckets that start before now - 7 days and resolved incidents resolved before it,
// at most batch of each. Open incidents are never removed. A row exactly at the cutoff stays. The
// series of a removed bucket go with it (foreign key). The retention job owns when and how often
// this runs; this is only the monitoring tables' share of it.
func (s *Store) Prune(ctx context.Context, now clock.Millis, batch uint32) (Pruned, error) {
	cutoff := int64(now) - RetentionMs
	var out Pruned
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		b, err := tx.Exec(ctx, pruneBuckets, cutoff, int64(batch))
		if err != nil {
			return err
		}
		i, err := tx.Exec(ctx, pruneIncidents, cutoff, int64(batch))
		if err != nil {
			return err
		}
		out = Pruned{Buckets: toUint64(b), Incidents: toUint64(i)}
		return nil
	})
	return out, err
}
