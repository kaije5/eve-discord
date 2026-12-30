package monitoring

import (
	"math/bits"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Assess assesses one sample. Pure: now is the injected clock reading shared by every stage.
func Assess(now clock.Millis, ev Evidence, limits Thresholds) Assessment {
	stages := []StageAssessment{
		assessStage(Collection, ev.Collection, now, limits.Collection),
		assessStage(Evaluation, ev.Evaluation, now, limits.Evaluation),
		assessStage(Delivery, ev.Delivery, now, limits.Delivery),
	}
	platform := assessPlatform(ev.Platform, now, limits.Platform)

	all := []Status{platform.Status}
	activeHealthy := false
	for _, s := range stages {
		all = append(all, s.Status)
		if s.Status == Healthy {
			activeHealthy = true
		}
	}
	var reasons []Reason
	for _, s := range stages {
		if isUnhealthy(s.Status) {
			reasons = append(reasons, s.Reasons...)
		}
	}
	if isUnhealthy(platform.Status) {
		reasons = append(reasons, platform.Reasons...)
	}
	return Assessment{CheckedAt: now, Status: overall(all, activeHealthy), Reasons: sortedUnique(reasons), Stages: stages, Platform: platform}
}

func sortedUnique(rs []Reason) []Reason {
	out := []Reason{}
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].rank() < rs[j].rank() })
	for i, r := range rs {
		if i == 0 || r != rs[i-1] {
			out = append(out, r)
		}
	}
	return out
}

func isUnhealthy(s Status) bool { return s == Degraded || s == Failing || s == Unknown }

// overall is the priority failing, unknown, degraded, healthy for active work, then idle.
func overall(statuses []Status, activeWorkHealthy bool) Status {
	var failing, unknown, degraded bool
	for _, s := range statuses {
		switch s {
		case Failing:
			failing = true
		case Unknown:
			unknown = true
		case Degraded:
			degraded = true
		}
	}
	switch {
	case failing:
		return Failing
	case unknown:
		return Unknown
	case degraded:
		return Degraded
	case activeWorkHealthy:
		return Healthy
	}
	return Idle
}

func ageMs(now, since clock.Millis) uint64 {
	if now <= since {
		return 0
	}
	// Saturating: a distance beyond int64 is as old as anything can be.
	d := int64(now) - int64(since)
	if d < 0 {
		return 1<<63 - 1
	}
	return uint64(d)
}

func exceeds(age uint64, limit *time.Duration) bool {
	return limit != nil && age > uint64(limit.Milliseconds())
}

func isStale(now, observed clock.Millis) bool {
	l := MaxSampleAge
	return exceeds(ageMs(now, observed), &l)
}

func ageStatus(age uint64, l Limits) Status {
	switch {
	case exceeds(age, l.Fail):
		return Failing
	case exceeds(age, l.Warn):
		return Degraded
	}
	return Healthy
}

func (e *StageEvidence) outstandingTotal() (uint64, bool) {
	var sum uint64
	for _, n := range e.Outstanding {
		var carry uint64
		sum, carry = bits.Add64(sum, n, 0)
		if carry != 0 {
			return 0, false
		}
	}
	return sum, true
}

func (e *StageEvidence) hasDueWork() bool {
	for r, n := range e.Outstanding {
		if n > 0 && !r.IsWaiting() {
			return true
		}
	}
	return false
}

func (e *StageEvidence) consistent() bool {
	out, ok := e.outstandingTotal()
	if !ok {
		return false
	}
	sum, carry := bits.Add64(e.Current, out, 0)
	if carry != 0 || sum != e.Expected {
		return false
	}
	if e.hasDueWork() != (e.OldestDueSince != nil) {
		return false
	}
	if len(e.DueUnits) == 0 {
		return true
	}
	var min *clock.Millis
	for _, since := range e.DueUnits {
		if min == nil || since < *min {
			s := since
			min = &s
		}
	}
	return e.OldestDueSince != nil && *min == *e.OldestDueSince
}

func cloneOutstanding(m map[Reason]uint64) map[Reason]uint64 {
	out := make(map[Reason]uint64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneOutcomes(m map[Outcome]uint64) map[Outcome]uint64 {
	out := make(map[Outcome]uint64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneUnits(m map[uint64]clock.Millis) map[uint64]clock.Millis {
	out := make(map[uint64]clock.Millis, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func u64(v uint64) *uint64 { return &v }

func millis(v clock.Millis) *clock.Millis { return &v }

func assessStage(stage Stage, e *StageEvidence, now clock.Millis, limits Limits) StageAssessment {
	unknown := func(reason Reason, e *StageEvidence) StageAssessment {
		a := StageAssessment{Stage: stage, Status: Unknown, Reasons: []Reason{reason}, Outstanding: map[Reason]uint64{}, Outcomes: map[Outcome]uint64{}}
		if e != nil {
			a.Expected, a.Current = u64(e.Expected), u64(e.Current)
			a.Outstanding = cloneOutstanding(e.Outstanding)
			a.LastSuccess = e.LastSuccess
			a.Outcomes = cloneOutcomes(e.Outcomes)
			a.ObservedAt = millis(e.ObservedAt)
			a.Crossings = e.Crossings
		}
		return a
	}
	if e == nil {
		return unknown(EvidenceMissing, nil)
	}
	if isStale(now, e.ObservedAt) {
		return unknown(EvidenceStale, e)
	}
	if !e.consistent() {
		return unknown(EvidenceInconsistent, e)
	}
	var age *uint64
	if e.OldestDueSince != nil {
		age = u64(ageMs(now, *e.OldestDueSince))
	}
	var status Status
	switch {
	case e.Expected == 0:
		status = Idle
	case age != nil:
		status = ageStatus(*age, limits)
	default:
		status = Healthy
	}
	// Terminal failures in the window are warnings; they never mask a worse status.
	failed := e.Outcomes[Failed] > 0
	unconfirmed := e.Outcomes[Unconfirmed] > 0
	reasons := []Reason{}
	for _, r := range reasonOrder {
		if e.Outstanding[r] > 0 {
			reasons = append(reasons, r)
		}
	}
	if failed {
		reasons = append(reasons, DeliveryFailed)
	}
	if unconfirmed {
		reasons = append(reasons, DeliveryUnconfirmed)
	}
	if (failed || unconfirmed) && (status == Idle || status == Healthy) {
		status = Degraded
	}
	a := StageAssessment{Stage: stage, Status: status, Reasons: reasons, Expected: u64(e.Expected), Current: u64(e.Current),
		Outstanding: cloneOutstanding(e.Outstanding), LastSuccess: e.LastSuccess, Outcomes: cloneOutcomes(e.Outcomes),
		ObservedAt: millis(e.ObservedAt), DueUnits: cloneUnits(e.DueUnits), Crossings: e.Crossings}
	if age != nil {
		a.OldestDueAgeSecs = u64(*age / 1000)
	}
	return a
}

// DueUnitID is a stable identity for one unit of due work, from the parts that make it the same
// work on the next sample: FNV-1a over the little-endian bytes of each part, so it does not
// change between runs, platforms or releases.
func DueUnitID(parts ...int64) uint64 {
	hash := uint64(0xcbf29ce484222325)
	for _, p := range parts {
		for i := 0; i < 8; i++ {
			hash ^= uint64(byte(uint64(p) >> (8 * i)))
			hash *= 0x100000001b3
		}
	}
	return hash
}

func assessPlatform(e *PlatformEvidence, now clock.Millis, limits Limits) PlatformAssessment {
	unknown := func(reason Reason, e *PlatformEvidence) PlatformAssessment {
		a := PlatformAssessment{Status: Unknown, Reasons: []Reason{reason}, Dependencies: []DependencyCheck{}}
		if e != nil {
			a.Dependencies = append([]DependencyCheck{}, e.Dependencies...)
			a.LastESISuccess = e.LastESISuccess
			a.ObservedAt = millis(e.ObservedAt)
		}
		return a
	}
	if e == nil {
		return unknown(EvidenceMissing, nil)
	}
	if isStale(now, e.ObservedAt) {
		return unknown(EvidenceStale, e)
	}
	var age *uint64
	if e.OldestDueSince != nil {
		age = u64(ageMs(now, *e.OldestDueSince))
	}
	var requiredDown, optionalDown, unreadable bool
	for _, d := range e.Dependencies {
		switch {
		case d.Available == nil:
			unreadable = true
		case !*d.Available && d.Required:
			requiredDown = true
		case !*d.Available:
			optionalDown = true
		}
	}
	overdue := age != nil && exceeds(*age, limits.Warn)
	var status Status
	switch {
	case requiredDown || (age != nil && exceeds(*age, limits.Fail)):
		status = Failing
	case unreadable:
		status = Unknown
	case optionalDown || overdue:
		status = Degraded
	default:
		status = Healthy
	}
	reasons := []Reason{}
	if requiredDown || optionalDown {
		reasons = append(reasons, DependencyUnavailable)
	}
	if unreadable {
		reasons = append(reasons, EvidenceMissing)
	}
	if overdue {
		reasons = append(reasons, PlatformWorkOverdue)
	}
	a := PlatformAssessment{Status: status, Reasons: reasons, Dependencies: append([]DependencyCheck{}, e.Dependencies...),
		LastESISuccess: e.LastESISuccess, ObservedAt: millis(e.ObservedAt)}
	if age != nil {
		a.OldestDueAgeSecs = u64(*age / 1000)
	}
	return a
}
