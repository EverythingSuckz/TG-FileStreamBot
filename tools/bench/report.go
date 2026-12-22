package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	faster       = "faster"
	slower       = "slower"
	noDifference = "no clear difference"
	tooFewRounds = "too few rounds"
	notReliable  = "not reliable, the control differs too"

	// smaller differences aren't worth reporting
	minDifference = 0.05
)

// 99% two-sided t values for 1 to 30 degrees of freedom
var tValues = []float64{
	63.657, 9.925, 5.841, 4.604, 4.032, 3.707, 3.499, 3.355, 3.250, 3.169,
	3.106, 3.055, 3.012, 2.977, 2.947, 2.921, 2.898, 2.878, 2.861, 2.845,
	2.831, 2.819, 2.807, 2.797, 2.787, 2.779, 2.771, 2.763, 2.756, 2.750,
}

type kind string

const (
	firstByte kind = "time to first byte"
	total     kind = "time to finish"
)

type metric struct {
	scenario string
	kind     kind
}

var metrics = []struct {
	metric
	title string
}{
	{metric{afterStart, firstByte}, "First requests after starting, time to first byte"},
	{metric{"seek", firstByte}, "Seeking, time to first byte"},
	{metric{"seek", total}, "Seeking, time to get 1 MB"},
	{metric{"player", total}, "Video player opening and skipping, time to buffer 3 MB"},
	{metric{"download", total}, "Single 10 MB download"},
	{metric{"parallel", firstByte}, "4 streams at once, time to first byte"},
	{metric{"parallel", total}, "4 streams at once, time to get 3 MB each"},
}

type logCounts struct {
	floods, errors int
}

type results struct {
	versions []string
	samples  []sample
	counts   map[string]logCounts
}

func average(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// geoMean fits the comparison, which works with ratios
func geoMean(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += math.Log(x)
	}
	return math.Exp(sum / float64(len(v)))
}

// perRound returns one average per round, requests within a round aren't independent
func (r *results) perRound(version string, m metric) []float64 {
	rounds := map[int][]float64{}
	last := -1
	for _, s := range r.samples {
		if s.Version != version || s.Scenario != m.scenario || s.Err != "" {
			continue
		}
		value := s.FirstByte
		if m.kind == total {
			value = s.Total
		}
		rounds[s.Round] = append(rounds[s.Round], value)
		last = max(last, s.Round)
	}
	var out []float64
	for round := range last + 1 {
		if v := rounds[round]; len(v) > 0 {
			out = append(out, average(v))
		}
	}
	return out
}

func (r *results) failed(version, scenario string) (n int) {
	for _, s := range r.samples {
		if s.Version == version && s.Scenario == scenario && s.Err != "" {
			n++
		}
	}
	return n
}

// comparison is how long a version takes relative to the first one, with a 99% confidence interval
type comparison struct {
	rounds           int
	ratio, low, high float64
}

func compare(base, other []float64) comparison {
	n := len(base)
	if n != len(other) || n < 2 {
		return comparison{}
	}
	logs := make([]float64, n)
	mean := 0.0
	for i := range logs {
		logs[i] = math.Log(other[i] / base[i])
		mean += logs[i] / float64(n)
	}
	variance := 0.0
	for _, l := range logs {
		variance += (l - mean) * (l - mean) / float64(n-1)
	}
	half := tValues[min(n-1, len(tValues))-1] * math.Sqrt(variance/float64(n))
	return comparison{n, math.Exp(mean), math.Exp(mean - half), math.Exp(mean + half)}
}

func (c comparison) verdict() string {
	switch {
	case c.rounds < 3:
		return tooFewRounds
	case c.high < 1 && c.ratio <= 1-minDifference:
		return faster
	case c.low > 1 && c.ratio >= 1+minDifference:
		return slower
	default:
		return noDifference
	}
}

func (c comparison) String() string {
	percent := func(r float64) float64 { return (r - 1) * 100 }
	return fmt.Sprintf("%+.0f%% time (%+.0f%% to %+.0f%%)", percent(c.ratio), percent(c.low), percent(c.high))
}

// report compares every version with the first, control is the first version measured a second time
func (r *results) report(control string) string {
	var b strings.Builder
	base := r.versions[0]
	for _, m := range metrics {
		baseTimes := r.perRound(base, m.metric)
		if len(baseTimes) == 0 && r.failed(base, m.scenario) == 0 {
			continue
		}
		reliable := true
		if control != "" {
			v := compare(baseTimes, r.perRound(control, m.metric)).verdict()
			reliable = v != faster && v != slower
		}
		fmt.Fprintf(&b, "%s\n", m.title)
		for _, version := range r.versions {
			times := r.perRound(version, m.metric)
			fmt.Fprintf(&b, "  %-18s %6.2f s", version, geoMean(times))
			failed := r.failed(version, m.scenario)
			switch c := compare(baseTimes, times); {
			case failed > 0:
				fmt.Fprintf(&b, "  %d failed, not compared", failed)
			case version == base:
			case r.failed(base, m.scenario) > 0:
				b.WriteString("  not compared, the first version failed")
			case c.rounds < 3:
				fmt.Fprintf(&b, "  %s", tooFewRounds)
			case version == control:
				fmt.Fprintf(&b, "  %s  control", c)
			case !reliable:
				fmt.Fprintf(&b, "  %s  %s", c, notReliable)
			default:
				fmt.Fprintf(&b, "  %s  %s", c, c.verdict())
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (r *results) writeCSV(w io.Writer) error {
	out := csv.NewWriter(w)
	out.Write([]string{"version", "round", "scenario", "index", "start", "bytes", "first_byte_s", "total_s", "sha256", "error"})
	for _, s := range r.samples {
		out.Write([]string{s.Version, fmt.Sprint(s.Round + 1), s.Scenario, fmt.Sprint(s.Index), fmt.Sprint(s.Start), fmt.Sprint(s.Bytes),
			fmt.Sprintf("%.4f", s.FirstByte), fmt.Sprintf("%.4f", s.Total), s.Hash, s.Err})
	}
	out.Flush()
	return out.Error()
}
