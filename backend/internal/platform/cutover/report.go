package cutover

import (
	"fmt"
	"strings"
)

// Text renders the report for an operator's terminal. It holds counts and classes only.
func (r *Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "cutover %s on database %q: state %s\n", r.Mode, r.Database, r.State)
	if len(r.Phases) > 0 {
		fmt.Fprintf(&b, "phases done: %s\n", strings.Join(r.Phases, ", "))
	}
	if len(r.Counts) > 0 {
		b.WriteString("\nrows by data class\n")
		for _, c := range r.Counts {
			fmt.Fprintf(&b, "  %-12s %d\n", c.Class, c.Rows)
		}
	}
	if len(r.Effects) > 0 {
		b.WriteString("\npending effects (kind, class, what the cutover does, count)\n")
		for _, e := range r.Effects {
			fmt.Fprintf(&b, "  %-12s %-24s %-11s %d\n", e.Kind, e.Class, e.Disposition, e.Count)
		}
	}
	fmt.Fprintf(&b, "\nwriters seen: %d other session(s), %d active legacy consumer(s), %d running attempt(s)\n",
		r.Writers.Sessions, r.Writers.ActiveConsumers, r.Writers.RunningAttempts)
	if len(r.Blockers) == 0 {
		switch r.Mode {
		case "dry-run":
			b.WriteString("\nnothing blocks an apply with these options. Nothing was changed.\n")
		case "already-complete":
			b.WriteString("\nthe cutover is complete; nothing was changed.\n")
		}
		return b.String()
	}
	b.WriteString("\nBLOCKED\n")
	for _, x := range r.Blockers {
		fmt.Fprintf(&b, "  - %s\n", x)
	}
	return b.String()
}
