package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testFile() []byte {
	data := make([]byte, minFileSize)
	rand.New(rand.NewSource(1)).Read(data)
	return data
}

// fakeBot serves data with a delay before every reply
func fakeBot(t *testing.T, name string, data []byte, delay time.Duration) target {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(server.Close)
	return target{name: name, start: func(context.Context, int) (string, func() logCounts, error) {
		return server.URL, func() logCounts { return logCounts{} }, nil
	}}
}

func TestFetchMeasuresKnownDelays(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-1999/5000")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		w.Write(make([]byte, 1000))
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		w.Write(make([]byte, 1000))
	}))
	defer server.Close()

	s := fetch(context.Background(), server.URL, 5000, request{start: 0, end: 1999, read: 2000}, 5*time.Second)
	if s.Err != "" {
		t.Fatal(s.Err)
	}
	// headers alone don't count as the first byte
	if s.FirstByte < 0.29 || s.FirstByte > 0.4 {
		t.Errorf("first byte after %.3fs, want about 0.3s", s.FirstByte)
	}
	if s.Total < 0.49 || s.Total > 0.65 {
		t.Errorf("total %.3fs, want about 0.5s", s.Total)
	}
}

func TestFetchReportsBadReplies(t *testing.T) {
	reply := func(status int, contentRange string, size int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", contentRange)
			w.WriteHeader(status)
			w.Write(make([]byte, size))
		}
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		ok      bool
	}{
		{"good", reply(206, "bytes 0-1999/5000", 2000), true},
		{"server error", reply(500, "bytes 0-1999/5000", 2000), false},
		{"range ignored", reply(200, "bytes 0-1999/5000", 2000), false},
		{"other range", reply(206, "bytes 1-2000/5000", 2000), false},
		{"other file size", reply(206, "bytes 0-1999/4000", 2000), false},
		{"cut off", reply(206, "bytes 0-1999/5000", 1999), false},
		{"hangs", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			s := fetch(context.Background(), server.URL, 5000, request{start: 0, end: 1999, read: 2000}, 500*time.Millisecond)
			if (s.Err == "") != tt.ok {
				t.Errorf("error = %q, want ok = %v", s.Err, tt.ok)
			}
		})
	}
}

func TestCompareMatchesHandCalculation(t *testing.T) {
	// log ratios 0.1, 0.2, 0.3, 0.4: mean 0.25, standard error 0.06455, t(3) = 5.841
	base := []float64{1, 1, 1, 1}
	other := []float64{math.Exp(0.1), math.Exp(0.2), math.Exp(0.3), math.Exp(0.4)}
	c := compare(base, other)
	for _, v := range []struct {
		name      string
		got, want float64
	}{
		{"ratio", c.ratio, math.Exp(0.25)},
		{"low", c.low, math.Exp(0.25 - 5.841*0.06455)},
		{"high", c.high, math.Exp(0.25 + 5.841*0.06455)},
	} {
		if math.Abs(v.got-v.want) > 0.001 {
			t.Errorf("%s = %.4f, want %.4f", v.name, v.got, v.want)
		}
	}
}

func TestVerdicts(t *testing.T) {
	base := []float64{1, 1.1, 0.9, 1, 1.05}
	scale := func(f float64) []float64 {
		out := slices.Clone(base)
		for i := range out {
			out[i] *= f * (1 + 0.01*float64(i%2))
		}
		return out
	}
	tests := []struct {
		name  string
		other []float64
		want  string
	}{
		{"half the time", scale(0.5), faster},
		{"twice the time", scale(2), slower},
		{"same", base, noDifference},
		{"tiny but steady", scale(1.02), noDifference},
		{"all over the place", []float64{0.5, 2, 0.6, 3, 0.4}, noDifference},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := compare(base, tt.other).verdict(); got != tt.want {
				t.Errorf("verdict = %q, want %q", got, tt.want)
			}
		})
	}
	if got := compare([]float64{1, 1}, []float64{2, 2}).verdict(); got != tooFewRounds {
		t.Errorf("verdict after two rounds = %q, want %q", got, tooFewRounds)
	}
}

// the same version compared with itself thousands of times must almost never look different
func TestFalseAlarmsAreRare(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	times := func(speed float64) []float64 {
		out := make([]float64, 6)
		for i := range out {
			out[i] = speed * math.Exp(0.2*rng.NormFloat64())
		}
		return out
	}
	const runs = 5000
	alarms, found := 0, 0
	for range runs {
		if compare(times(1), times(1)).verdict() != noDifference {
			alarms++
		}
		if compare(times(2), times(1)).verdict() == faster {
			found++
		}
	}
	if rate := float64(alarms) / runs; rate > 0.015 {
		t.Errorf("%.1f%% false alarms, want about 1%%", rate*100)
	}
	if rate := float64(found) / runs; rate < 0.8 {
		t.Errorf("a version twice as fast was found in only %.0f%% of the runs", rate*100)
	}
}

func TestEveryVersionRunsInEveryPosition(t *testing.T) {
	const versions = 4
	var seen [versions][versions]int
	for round := range versions * 2 {
		for position, version := range order(round, versions) {
			seen[version][position]++
		}
	}
	for version, positions := range seen {
		for position, n := range positions {
			if n != 2 {
				t.Errorf("version %d ran %d times in position %d, want 2", version, n, position)
			}
		}
	}
}

func TestRunFindsTheSlowerVersion(t *testing.T) {
	data := testFile()
	targets := []target{
		fakeBot(t, "old", data, 20*time.Millisecond),
		fakeBot(t, "old again", data, 20*time.Millisecond),
		fakeBot(t, "slow", data, 40*time.Millisecond),
	}
	res, err := run(context.Background(), targets, options{size: int64(len(data)), rounds: 6, seed: 1, timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.mismatches(nil)); n != 0 {
		t.Errorf("%d replies differ, want none", n)
	}
	seek := metric{"seek", firstByte}
	if got := compare(res.perRound("old", seek), res.perRound("slow", seek)).verdict(); got != slower {
		t.Errorf("slow version: %q, want %q", got, slower)
	}
	if got := compare(res.perRound("old", seek), res.perRound("old again", seek)).verdict(); got != noDifference {
		t.Errorf("same version: %q, want %q", got, noDifference)
	}
}

func TestFirstRunIsNotCounted(t *testing.T) {
	bot := fakeBot(t, "bot", testFile(), 0)
	starts := 0
	slowFirst := target{name: "bot", start: func(ctx context.Context, round int) (string, func() logCounts, error) {
		url, _, err := bot.start(ctx, round)
		starts++
		n := 0
		if starts == 1 {
			n = 5
		}
		return url, func() logCounts { return logCounts{floods: n} }, err
	}}
	res, err := run(context.Background(), []target{slowFirst}, options{size: minFileSize, rounds: 2, timeout: 5 * time.Second, only: []string{"seek"}})
	if err != nil {
		t.Fatal(err)
	}
	if starts != 3 {
		t.Errorf("started %d times, want a warm-up and 2 rounds", starts)
	}
	if len(res.samples) != 24 || res.counts["bot"].floods != 0 {
		t.Errorf("counted %d requests and %d flood waits, want 24 and none from the warm-up", len(res.samples), res.counts["bot"].floods)
	}
	for _, s := range res.samples {
		if s.Scenario != "seek" && s.Scenario != afterStart {
			t.Fatalf("measured %q, only seek was asked for", s.Scenario)
		}
	}
}

func TestRunRejectsUnknownScenario(t *testing.T) {
	_, err := run(context.Background(), []target{fakeBot(t, "bot", nil, 0)}, options{size: minFileSize, rounds: 1, only: []string{"sek"}})
	if err == nil {
		t.Error("no error for a scenario that doesn't exist")
	}
}

// bots far from the file are much slower, a median would jump between the two groups
func TestRoundsAreAveragedOverAllBots(t *testing.T) {
	res := &results{}
	for i, seconds := range []float64{1, 1, 4, 6} {
		res.samples = append(res.samples, sample{Version: "v", Scenario: "seek", Index: i, FirstByte: seconds})
	}
	if got := res.perRound("v", metric{"seek", firstByte}); len(got) != 1 || got[0] != 3 {
		t.Errorf("round = %v, want the average 3", got)
	}
}

func TestRunCatchesWrongData(t *testing.T) {
	data := testFile()
	broken := slices.Clone(data)
	for i := 0; i < len(broken); i += 100_000 {
		broken[i]++
	}
	opt := options{size: int64(len(data)), rounds: 1, seed: 1, timeout: 5 * time.Second}
	res, err := run(context.Background(), []target{fakeBot(t, "good", data, 0), fakeBot(t, "bad", broken, 0)}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.mismatches(nil)) == 0 {
		t.Error("versions sent different data and nothing was reported")
	}

	// both wrong in the same way, only the original file shows it
	res, err = run(context.Background(), []target{fakeBot(t, "bad", broken, 0), fakeBot(t, "bad too", broken, 0)}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.mismatches(nil)); n != 0 {
		t.Errorf("%d differences between identical replies", n)
	}
	if len(res.mismatches(bytes.NewReader(data))) == 0 {
		t.Error("data differs from the original file and nothing was reported")
	}
}

func TestReportDoesNotRankFailedOrNoisyResults(t *testing.T) {
	build := func(control, other float64, failed bool) string {
		res := &results{versions: []string{"old", "old again", "new"}}
		for round := range 6 {
			for version, seconds := range map[string]float64{"old": 1, "old again": control, "new": other} {
				s := sample{Version: version, Scenario: "seek", Round: round, FirstByte: seconds * (1 + 0.01*float64(round%3)), Total: seconds}
				if failed && version == "new" && round == 3 {
					s = sample{Version: version, Scenario: "seek", Round: round, Err: "timed out"}
				}
				res.samples = append(res.samples, s)
			}
		}
		return res.report("old again")
	}
	line := func(report string) string {
		for l := range strings.Lines(report) {
			if strings.Contains(l, "new") && strings.Contains(l, "%") || strings.Contains(l, "failed") {
				return l
			}
		}
		return report
	}
	if got := line(build(1, 0.5, false)); !strings.Contains(got, faster) {
		t.Errorf("clean result: %q, want %q", got, faster)
	}
	if got := line(build(1.5, 0.5, false)); !strings.Contains(got, notReliable) {
		t.Errorf("control differs from itself: %q, want %q", got, notReliable)
	}
	if got := build(1, 0.5, true); strings.Contains(got, faster) || !strings.Contains(got, "1 failed") {
		t.Errorf("a version with a failed request was still ranked:\n%s", got)
	}
}

func TestWorkspaceUsesCopiesAndItsOwnPort(t *testing.T) {
	source := t.TempDir()
	env := "API_ID=1\nPORT=8038\nHOST=https://example.com\nMULTI_TOKEN1=x"
	files := map[string]string{"fsb.env": env, "fsb.session": "main", "sessions/worker-1.session": "one"}
	for name, content := range files {
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir, vars, err := workspace(filepath.Join(source, "fsb.env"), 9999)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"fsb.session", "sessions/worker-1.session"} {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != files[name] {
			t.Errorf("%s wasn't copied", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "fsb.env")); err == nil {
		t.Error("fsb.env was copied, its port would win")
	}
	want := map[string]bool{"API_ID=1": true, "MULTI_TOKEN1=x": true, "PORT=9999": true, "PORT=8038": false, "HOST=https://example.com": false}
	for v, wanted := range want {
		if slices.Contains(vars, v) != wanted {
			t.Errorf("%s present = %v, want %v", v, !wanted, wanted)
		}
	}
}

func TestInstallReplacesTheLastVersion(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, "bin", "fsb.exe")
	for _, version := range []string{"the first version", "the second"} {
		binary := filepath.Join(dir, "build")
		if err := os.WriteFile(binary, []byte(version), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := install(binary, installed); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(installed); err != nil || string(got) != version {
			t.Errorf("installed %q, %v, want %q", got, err, version)
		}
	}
}

func TestPlanStaysInsideTheFile(t *testing.T) {
	for seed := range int64(200) {
		for _, sc := range plan(rand.New(rand.NewSource(seed)), minFileSize) {
			for _, r := range sc.requests {
				if r.start < 0 || r.end >= minFileSize || r.read < 1 || r.read > r.end-r.start+1 {
					t.Fatal(fmt.Sprintf("seed %d, %s: bad request %+v", seed, sc.name, r))
				}
			}
		}
	}
}
