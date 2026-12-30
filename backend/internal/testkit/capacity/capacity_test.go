package capacity

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseMetricsReadsPlainAndLabelledSeries(t *testing.T) {
	text := "# HELP x help\n# TYPE x counter\n" +
		"jobs_completed_total 12\n" +
		"db_pool_connections{state=\"in_use\"} 7\n" +
		"db_pool_connections{state=\"idle\"} 3\n" +
		"db_acquire_duration_seconds_sum 1.5\n" +
		"db_acquire_duration_seconds_count 30\n" +
		"garbage line without value\n"
	m := ParseMetrics(text)
	for key, want := range map[string]float64{
		"jobs_completed_total":                12,
		`db_pool_connections{state="in_use"}`: 7,
		`db_pool_connections{state="idle"}`:   3,
		"db_acquire_duration_seconds_sum":     1.5,
		"db_acquire_duration_seconds_count":   30,
	} {
		if got, ok := m[key]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", key, got, ok, want)
		}
	}
	if _, ok := m["garbage"]; ok {
		t.Error("a line without a value was parsed")
	}
}

func TestPercentileUsesTheNearestRankAndHandlesEmptyInput(t *testing.T) {
	var d []time.Duration
	for i := 1; i <= 100; i++ {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	if got := Percentile(d, 50); got != 50*time.Millisecond {
		t.Errorf("p50 = %v", got)
	}
	if got := Percentile(d, 95); got != 95*time.Millisecond {
		t.Errorf("p95 = %v", got)
	}
	if got := Percentile(d, 100); got != 100*time.Millisecond {
		t.Errorf("p100 = %v", got)
	}
	if got := Percentile(nil, 50); got != 0 {
		t.Errorf("empty = %v", got)
	}
	// The input must stay as the caller gave it.
	shuffled := []time.Duration{3, 1, 2}
	_ = Percentile(shuffled, 50)
	if shuffled[0] != 3 {
		t.Error("Percentile sorted the caller's slice")
	}
}

func TestProcStatusAndStatParseResidentMemoryAndCPU(t *testing.T) {
	status := "Name:\tx\nVmHWM:\t  123456 kB\nVmRSS:\t   99000 kB\nThreads:\t9\n"
	rss, hwm, err := parseStatus(status)
	if err != nil || rss != 99000 || hwm != 123456 {
		t.Fatalf("status: rss=%d hwm=%d err=%v", rss, hwm, err)
	}
	// comm may contain spaces and parentheses; fields 14 and 15 are utime and stime in ticks.
	stat := "42 (my (odd) name) S 1 2 3 4 5 6 7 8 9 10 250 150 0 0 20 0 9 0"
	cpu, err := parseStat(stat, 100)
	if err != nil || math.Abs(cpu.Seconds()-4.0) > 1e-9 {
		t.Fatalf("stat: cpu=%v err=%v", cpu, err)
	}
	if _, _, err := parseStatus("nothing useful"); err == nil {
		t.Error("a status without memory lines was accepted")
	}
}

func TestSeriesTracksMaximumAndMean(t *testing.T) {
	var s Series
	for _, v := range []float64{2, 8, 5} {
		s.Add(v)
	}
	if s.Max() != 8 || s.Mean() != 5 || s.N() != 3 {
		t.Fatalf("max=%v mean=%v n=%d", s.Max(), s.Mean(), s.N())
	}
	var empty Series
	if empty.Max() != 0 || empty.Mean() != 0 {
		t.Error("an empty series must report zero")
	}
}

func TestReportRendersAMarkdownTableWithoutAddresses(t *testing.T) {
	r := NewReport("Burst")
	r.Add("Notifications delivered", "10000")
	r.Add("Throughput", "21.4 per second")
	md := r.Markdown()
	for _, want := range []string{"### Burst", "| Notifications delivered | 10000 |", "| Throughput | 21.4 per second |"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if err := r.Check(); err != nil {
		t.Fatalf("clean report refused: %v", err)
	}
	r.Add("Where", "http://127.0.0.1:5432/db")
	if err := r.Check(); err == nil {
		t.Fatal("a report holding an address must be refused before it is written")
	}
}

func TestHistogramQuantileUsesTheDeltaBetweenTwoScrapes(t *testing.T) {
	before := ParseMetrics("h_bucket{le=\"0.1\"} 10\nh_bucket{le=\"1\"} 10\nh_bucket{le=\"+Inf\"} 10\nh_count 10\n")
	after := ParseMetrics("h_bucket{le=\"0.1\"} 60\nh_bucket{le=\"1\"} 100\nh_bucket{le=\"+Inf\"} 110\nh_count 110\n")
	// Delta: 50 in <=0.1, 40 in (0.1,1], 10 above 1; 100 observations.
	if got := HistogramQuantile(before, after, "h", 0.5); got != 0.1 {
		t.Errorf("p50 = %v, want 0.1", got)
	}
	if got := HistogramQuantile(before, after, "h", 0.9); got != 1 {
		t.Errorf("p90 = %v, want 1", got)
	}
	if got := HistogramQuantile(before, after, "h", 0.99); !math.IsInf(got, 1) {
		t.Errorf("p99 = %v, want +Inf (above the last finite bucket)", got)
	}
	if got := HistogramQuantile(after, after, "h", 0.5); got != 0 {
		t.Errorf("no observations between the scrapes = %v, want 0", got)
	}
}
