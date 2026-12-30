// Package capacity holds the measuring helpers of the capacity and recovery harness (G06.4): a
// reader of the Prometheus text the service exposes, nearest-rank percentiles, process memory and
// CPU from /proc, a small running series, and a results report that refuses to carry an address.
// It is for tests only (internal/archcheck keeps production code from importing the testkit).
package capacity

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ParseMetrics reads Prometheus text exposition into series keyed by name plus labels exactly as
// written, for example `db_pool_connections{state="in_use"}`. Comment and malformed lines are
// skipped.
func ParseMetrics(text string) map[string]float64 {
	out := map[string]float64{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i <= 0 {
			continue
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			continue
		}
		out[strings.TrimSpace(line[:i])] = v
	}
	return out
}

// Percentile returns the nearest-rank percentile p (0 to 100] of d without reordering d; zero for
// no samples.
func Percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	rank := int(p/100*float64(len(s)) + 0.999999999)
	rank = max(1, min(rank, len(s)))
	return s[rank-1]
}

// Series keeps the count, sum and maximum of observed values.
type Series struct {
	n        int
	sum, max float64
}

// Add records one observation.
func (s *Series) Add(v float64) {
	s.n++
	s.sum += v
	if v > s.max {
		s.max = v
	}
}

// N is the number of observations.
func (s *Series) N() int { return s.n }

// Max is the largest observation, zero when empty.
func (s *Series) Max() float64 { return s.max }

// Mean is the average, zero when empty.
func (s *Series) Mean() float64 {
	if s.n == 0 {
		return 0
	}
	return s.sum / float64(s.n)
}

func parseStatus(text string) (rssKiB, hwmKiB uint64, err error) {
	for _, line := range strings.Split(text, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(val)
		if len(f) == 0 {
			continue
		}
		n, perr := strconv.ParseUint(f[0], 10, 64)
		if perr != nil {
			continue
		}
		switch key {
		case "VmRSS":
			rssKiB = n
		case "VmHWM":
			hwmKiB = n
		}
	}
	if rssKiB == 0 || hwmKiB == 0 {
		return 0, 0, fmt.Errorf("capacity: no VmRSS and VmHWM in the process status")
	}
	return rssKiB, hwmKiB, nil
}

// parseStat returns user plus system CPU time from the text of /proc/<pid>/stat.
func parseStat(text string, ticksPerSecond int) (time.Duration, error) {
	end := strings.LastIndexByte(text, ')') // the command name may hold spaces and parentheses
	if end < 0 {
		return 0, fmt.Errorf("capacity: malformed process stat")
	}
	f := strings.Fields(text[end+1:])
	// After the name, field 3 is f[0]; utime and stime are fields 14 and 15.
	if len(f) < 13 {
		return 0, fmt.Errorf("capacity: process stat too short")
	}
	ut, e1 := strconv.ParseUint(f[11], 10, 64)
	st, e2 := strconv.ParseUint(f[12], 10, 64)
	if e1 != nil || e2 != nil {
		return 0, fmt.Errorf("capacity: process stat has no CPU times")
	}
	return time.Duration(float64(ut+st) / float64(ticksPerSecond) * float64(time.Second)), nil
}

// Proc is one reading of this process: resident memory now, the peak so far and CPU time used.
type Proc struct {
	RSSKiB, PeakKiB uint64
	CPU             time.Duration
}

// ReadProc reads /proc/self. CPU ticks are 100 per second on Linux.
func ReadProc() (Proc, error) {
	st, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return Proc{}, err
	}
	rss, hwm, err := parseStatus(string(st))
	if err != nil {
		return Proc{}, err
	}
	raw, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return Proc{}, err
	}
	cpu, err := parseStat(string(raw), 100)
	if err != nil {
		return Proc{}, err
	}
	return Proc{RSSKiB: rss, PeakKiB: hwm, CPU: cpu}, nil
}

// Report is one titled table of results.
type Report struct {
	title string
	rows  [][2]string
}

// NewReport starts a table.
func NewReport(title string) *Report { return &Report{title: title} }

// Add appends one measure.
func (r *Report) Add(name, value string) { r.rows = append(r.rows, [2]string{name, value}) }

// Markdown renders the table.
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n| Measure | Value |\n|---|---|\n", r.title)
	for _, row := range r.rows {
		fmt.Fprintf(&b, "| %s | %s |\n", row[0], row[1])
	}
	return b.String()
}

var unsafeText = regexp.MustCompile(`(?i)https?://|\b\d{1,3}(\.\d{1,3}){3}\b|localhost|postgres://|redis://|@[a-z0-9.-]+\.[a-z]{2,}`)

// Check refuses a report that carries an address, a connection string or a host name, so a result
// can be published as it is written.
func (r *Report) Check() error {
	for _, row := range r.rows {
		for _, s := range row {
			if unsafeText.MatchString(s) {
				return fmt.Errorf("capacity: report %q row %q carries an address or host name", r.title, row[0])
			}
		}
	}
	return nil
}

// HistogramQuantile estimates quantile q (0 to 1) of the observations a histogram gained between
// two scrapes, as the upper bound of the bucket that holds it; +Inf when it lies above the last
// finite bucket, zero when nothing was observed. name is the series name without "_bucket".
func HistogramQuantile(before, after map[string]float64, name string, q float64) float64 {
	type bucket struct{ le, n float64 }
	var bs []bucket
	prefix := name + `_bucket{le="`
	for k, v := range after {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		raw := strings.TrimSuffix(rest, `"}`)
		le := math.Inf(1)
		if raw != "+Inf" {
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				continue
			}
			le = f
		}
		bs = append(bs, bucket{le, v - before[k]})
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].le < bs[j].le })
	if len(bs) == 0 || bs[len(bs)-1].n <= 0 {
		return 0
	}
	total := bs[len(bs)-1].n
	for _, b := range bs {
		if b.n >= q*total {
			return b.le
		}
	}
	return math.Inf(1)
}
