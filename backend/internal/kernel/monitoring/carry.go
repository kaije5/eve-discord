package monitoring

import "github.com/kaije5/eve-discord/backend/internal/kernel/clock"

// ContinuityLimit is how far apart two samples may be and still count as one continuous
// observation: beyond it the work may have cleared and returned, and the earlier age cannot be
// vouched for.
const ContinuityLimit int64 = 150_000

// CarryDueSince keeps a backlog's age monotonic across samples. A provider sees only the newest
// input: when a fresh snapshot arrives while alerts are still unevaluated it reports the new,
// younger due time for the same unfinished work. For every unit that was due in previous and is
// still due now, the earlier due time is kept and the stage's oldest due time is refreshed from
// its units. Units that cleared, are new, or belong to a stage that was unknown or names no units
// are left alone.
func CarryDueSince(ev *Evidence, previous Assessment, now clock.Millis) {
	gap := int64(now) - int64(previous.CheckedAt)
	if gap < 0 || gap > ContinuityLimit {
		return
	}
	slots := []struct {
		stage Stage
		e     *StageEvidence
	}{{Collection, ev.Collection}, {Evaluation, ev.Evaluation}, {Delivery, ev.Delivery}}
	for _, s := range slots {
		if s.e == nil || len(s.e.DueUnits) == 0 {
			continue
		}
		var before *StageAssessment
		for i := range previous.Stages {
			if previous.Stages[i].Stage == s.stage {
				before = &previous.Stages[i]
			}
		}
		if before == nil {
			continue
		}
		var oldest *clock.Millis
		for unit, since := range s.e.DueUnits {
			if earlier, ok := before.DueUnits[unit]; ok && earlier < since {
				since = earlier
				s.e.DueUnits[unit] = since
			}
			if oldest == nil || since < *oldest {
				v := since
				oldest = &v
			}
		}
		s.e.OldestDueSince = oldest
	}
}
