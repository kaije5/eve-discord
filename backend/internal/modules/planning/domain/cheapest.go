package domain

// Cheapest is the lowest complete figure; failing that the partial one with the fewest unpriced
// units; failing that an unknown figure carrying every reason. With no figure it is unknown
// (no_hub). A tie keeps the first figure, so the order of the hubs decides.
func Cheapest(figs []Figure) Figure {
	var best *Figure
	for i := range figs {
		f := &figs[i]
		if f.State() != Complete {
			continue
		}
		if best == nil || MustTotal(*f) < MustTotal(*best) {
			best = f
		}
	}
	if best != nil {
		return *best
	}
	for i := range figs {
		f := &figs[i]
		if f.State() == Partial && (best == nil || f.Unpriced() < best.Unpriced()) {
			best = f
		}
	}
	if best != nil {
		return *best
	}
	var rs []Reason
	for _, f := range figs {
		rs = append(rs, f.Reasons()...)
	}
	if len(figs) == 0 {
		rs = append(rs, ReasonNoHub)
	}
	return UnknownFigure(rs...)
}

// MustTotal is the total of a figure in hundredths of ISK, zero when it has none. Callers use it
// on a complete figure only.
func MustTotal(f Figure) int64 {
	t, _ := f.Total()
	return t.Hundredths()
}
