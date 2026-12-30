package monitoring

// Signal is one condition the current sample asks to be open: one incident per component and
// reason.
type Signal struct {
	Component string
	Reason    Reason
	// Severity is Degraded or Failing.
	Severity Status
	// Affected counts the units behind the signal (alerts, markets, notifications,
	// dependencies); at least 1.
	Affected uint64
}

// Report is what a sample says about incidents.
type Report struct {
	Signals []Signal
	// Readable lists the components with readable evidence. An open incident of a component not
	// listed stays open; one of a listed component whose reason has no signal has recovered.
	Readable []string
}

func isEvidence(r Reason) bool {
	return r == EvidenceMissing || r == EvidenceStale || r == EvidenceInconsistent
}

func atLeastOne(n uint64) uint64 { return max(n, 1) }

// IncidentReport says which incidents an assessment asks for. Pure: the sampler stores them. A
// component whose evidence could not be read (unknown) is neither opened nor cleared: absence of
// evidence is not recovery.
func IncidentReport(a Assessment) Report {
	var rep Report
	for _, st := range a.Stages {
		if st.Status == Unknown {
			continue
		}
		component := string(st.Stage)
		rep.Readable = append(rep.Readable, component)
		if st.Status != Degraded && st.Status != Failing {
			continue
		}
		for _, r := range st.Reasons {
			if r.IsWaiting() || isEvidence(r) {
				continue
			}
			affected, severity := uint64(0), st.Status
			switch r {
			case DeliveryFailed:
				affected, severity = st.Outcomes[Failed], Degraded
			case DeliveryUnconfirmed:
				affected, severity = st.Outcomes[Unconfirmed], Degraded
			default:
				affected = st.Outstanding[r]
			}
			rep.Signals = append(rep.Signals, Signal{Component: component, Reason: r, Severity: severity, Affected: atLeastOne(affected)})
		}
	}
	p := a.Platform
	if p.Status != Unknown {
		rep.Readable = append(rep.Readable, PlatformComponent)
		if p.Status == Degraded || p.Status == Failing {
			for _, r := range p.Reasons {
				if isEvidence(r) {
					continue
				}
				affected := uint64(1)
				if r == DependencyUnavailable {
					affected = 0
					for _, d := range p.Dependencies {
						if d.Available != nil && !*d.Available {
							affected++
						}
					}
				}
				rep.Signals = append(rep.Signals, Signal{Component: PlatformComponent, Reason: r, Severity: p.Status, Affected: atLeastOne(affected)})
			}
		}
	}
	return rep
}
