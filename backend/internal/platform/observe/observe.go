// Package observe holds the telemetry mechanics every service shares: Prometheus text
// exposition, duration histograms and structured logging. Metric names carry no per-user labels
// and nothing here knows a feature.
package observe

import (
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Label is one name/value pair of a series.
type Label struct{ Name, Value string }

// Series is one labelled sample.
type Series struct {
	Labels []Label
	Value  uint64
}

// Prom writes the Prometheus text format 0.0.4: counters, gauges and histograms.
type Prom struct{ b strings.Builder }

func (p *Prom) String() string { return p.b.String() }

func (p *Prom) header(name, help, kind string) {
	fmt.Fprintf(&p.b, "# HELP %s %s\n# TYPE %s %s\n", name, strings.ReplaceAll(help, "\n", " "), name, kind)
}

func (p *Prom) sample(name string, labels []Label, value uint64) {
	p.b.WriteString(name)
	if len(labels) > 0 {
		p.b.WriteByte('{')
		for i, l := range labels {
			if i > 0 {
				p.b.WriteByte(',')
			}
			fmt.Fprintf(&p.b, `%s="%s"`, l.Name, escape(l.Value))
		}
		p.b.WriteByte('}')
	}
	fmt.Fprintf(&p.b, " %d\n", value)
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func (p *Prom) Counter(name, help string, v uint64) {
	p.header(name, help, "counter")
	p.sample(name, nil, v)
}
func (p *Prom) Gauge(name, help string, v uint64) {
	p.header(name, help, "gauge")
	p.sample(name, nil, v)
}

func (p *Prom) CounterLabelled(name, help string, series []Series) {
	p.header(name, help, "counter")
	for _, s := range series {
		p.sample(name, s.Labels, s.Value)
	}
}

func (p *Prom) GaugeLabelled(name, help string, series []Series) {
	p.header(name, help, "gauge")
	for _, s := range series {
		p.sample(name, s.Labels, s.Value)
	}
}

// Histogram writes cumulative buckets, the +Inf bucket, the sum in seconds and the count.
func (p *Prom) Histogram(name, help string, h *Histogram) {
	p.header(name, help, "histogram")
	counts, sum := h.cumulative()
	for i, c := range counts {
		le := "+Inf"
		if i < len(h.bounds) {
			le = strconv.FormatFloat(h.bounds[i], 'g', -1, 64)
		}
		fmt.Fprintf(&p.b, "%s_bucket{le=\"%s\"} %d\n", name, le, c)
	}
	fmt.Fprintf(&p.b, "%s_sum %s\n%s_count %d\n", name, strconv.FormatFloat(sum, 'g', -1, 64), name, counts[len(counts)-1])
}

// Histogram is a fixed-bucket duration histogram built from atomics.
type Histogram struct {
	bounds    []float64
	counts    []atomic.Uint64
	sumMicros atomic.Uint64
}

// NewHistogram takes ascending upper bounds in seconds.
func NewHistogram(bounds ...float64) *Histogram {
	return &Histogram{bounds: bounds, counts: make([]atomic.Uint64, len(bounds)+1)}
}

// StandardHistogram is the shared bucket set for job and request durations.
func StandardHistogram() *Histogram {
	return NewHistogram(0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300)
}

// Observe records one duration. A value on a bound counts inside that bound.
func (h *Histogram) Observe(d time.Duration) {
	secs := d.Seconds()
	slot := len(h.bounds)
	for i, b := range h.bounds {
		if secs <= b {
			slot = i
			break
		}
	}
	h.counts[slot].Add(1)
	if d > 0 {
		h.sumMicros.Add(uint64(d / time.Microsecond))
	}
}

func (h *Histogram) Count() uint64 {
	var n uint64
	for i := range h.counts {
		n += h.counts[i].Load()
	}
	return n
}

func (h *Histogram) cumulative() ([]uint64, float64) {
	out := make([]uint64, len(h.counts))
	var run uint64
	for i := range h.counts {
		run += h.counts[i].Load()
		out[i] = run
	}
	return out, math.Round(float64(h.sumMicros.Load())) / 1e6
}

// LevelTrace is below slog's debug level.
const LevelTrace = slog.Level(-8)

// NewLogger writes structured records to w. level is trace, debug, info, warn or error; format
// is json or pretty (text). Values implementing slog.LogValuer, such as secret.Secret, are
// resolved by slog, so a secret prints as its placeholder.
func NewLogger(w io.Writer, level, format string) (*slog.Logger, error) {
	var lv slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "trace":
		lv = LevelTrace
	case "debug":
		lv = slog.LevelDebug
	case "info":
		lv = slog.LevelInfo
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		return nil, fmt.Errorf("invalid log level: expected one of trace, debug, info, warn, error")
	}
	opts := &slog.HandlerOptions{Level: lv}
	switch format {
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	case "pretty":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("invalid log format: expected json or pretty")
}
