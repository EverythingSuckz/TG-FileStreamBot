package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	mb          = 1 << 20
	minFileSize = 64 * mb

	// connects the bots, so it always runs and the other scenarios don't include that wait
	afterStart = "after start"
)

// target is a version that can be started and stopped
type target struct {
	name  string
	start func(ctx context.Context, round int) (url string, stop func() logCounts, err error)
}

// request asks for start-end and hangs up after reading read bytes
type request struct {
	start, end, read int64
}

type scenario struct {
	name     string
	parallel bool
	requests []request
}

type sample struct {
	Version   string
	Scenario  string
	Round     int
	Index     int
	Start     int64
	Bytes     int64
	FirstByte float64
	Total     float64
	Hash      string
	Err       string
}

type options struct {
	size    int64
	rounds  int
	seed    int64
	timeout time.Duration
	only    []string // scenarios to run, all when empty
	log     func(format string, args ...any)
}

// plan picks random positions, every version gets the same ones within a round
func plan(rng *rand.Rand, size int64) []scenario {
	exact := func(n int, length int64) (out []request) {
		for range n {
			start := rng.Int63n(size - length)
			out = append(out, request{start, start + length - 1, length})
		}
		return out
	}
	// players ask for everything up to the end and hang up when the viewer skips
	player := []request{{0, size - 1, 3 * mb}}
	for range 2 {
		player = append(player, request{rng.Int63n(size - 3*mb), size - 1, 3 * mb})
	}
	return []scenario{
		{name: afterStart, requests: exact(4, mb)},
		{name: "seek", requests: exact(8, mb)},
		{name: "player", requests: player},
		{name: "download", requests: exact(1, 10*mb)},
		{name: "parallel", parallel: true, requests: exact(4, 3*mb)},
	}
}

// order rotates the versions so each one runs in every position equally often
func order(round, versions int) []int {
	out := make([]int, versions)
	for i := range out {
		out[i] = (round + i) % versions
		if round/versions%2 == 1 {
			out[i] = (round + versions - i) % versions
		}
	}
	return out
}

func fetch(ctx context.Context, url string, size int64, r request, timeout time.Duration) (s sample) {
	s.Start, s.Bytes = r.start, r.read
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		s.Err = err.Error()
		return s
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.start, r.end))

	begin := time.Now()
	res, err := client.Do(req)
	if err != nil {
		s.Err = err.Error()
		return s
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent {
		s.Err = res.Status
		return s
	}
	want := fmt.Sprintf("bytes %d-%d/%d", r.start, r.end, size)
	if got := res.Header.Get("Content-Range"); got != want {
		s.Err = fmt.Sprintf("Content-Range is %q, want %q", got, want)
		return s
	}

	body := make([]byte, r.read)
	n := 0
	for n < len(body) {
		read, err := res.Body.Read(body[n:])
		if n == 0 && read > 0 {
			s.FirstByte = time.Since(begin).Seconds()
		}
		n += read
		if err != nil && n < len(body) {
			s.Err = fmt.Sprintf("stopped after %d of %d bytes: %v", n, len(body), err)
			return s
		}
	}
	s.Total = time.Since(begin).Seconds()
	sum := sha256.Sum256(body)
	s.Hash = hex.EncodeToString(sum[:])
	return s
}

// run measures every target in every round, never two at the same time
func run(ctx context.Context, targets []target, opt options) (*results, error) {
	if opt.log == nil {
		opt.log = func(string, ...any) {}
	}
	if opt.size < minFileSize {
		return nil, fmt.Errorf("the file has %d MB, use one with at least %d MB", opt.size/mb, minFileSize/mb)
	}
	res := &results{counts: map[string]logCounts{}}
	for _, t := range targets {
		res.versions = append(res.versions, t.name)
	}
	rng := rand.New(rand.NewSource(opt.seed))
	pick := func() []scenario {
		return slices.DeleteFunc(plan(rng, opt.size), func(s scenario) bool {
			return len(opt.only) > 0 && s.name != afterStart && !slices.Contains(opt.only, s.name)
		})
	}
	for _, name := range opt.only {
		if !slices.ContainsFunc(plan(rand.New(rand.NewSource(0)), opt.size), func(s scenario) bool { return s.name == name }) {
			return nil, fmt.Errorf("there is no scenario %q", name)
		}
	}
	// the first run is often much slower than the rest, don't count it
	opt.log("warm-up")
	if _, _, err := measure(ctx, targets[0], -1, pick(), opt); err != nil {
		return nil, fmt.Errorf("%s: %w", targets[0].name, err)
	}
	for round := range opt.rounds {
		scenarios := pick()
		for _, i := range order(round, len(targets)) {
			began := time.Now()
			samples, counts, err := measure(ctx, targets[i], round, scenarios, opt)
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if err != nil {
				return res, fmt.Errorf("%s: %w", targets[i].name, err)
			}
			res.samples = append(res.samples, samples...)
			total := res.counts[targets[i].name]
			total.floods += counts.floods
			total.errors += counts.errors
			res.counts[targets[i].name] = total
			opt.log("round %d/%d  %-16s %.0fs", round+1, opt.rounds, targets[i].name, time.Since(began).Seconds())
		}
	}
	return res, nil
}

func measure(ctx context.Context, t target, round int, scenarios []scenario, opt options) ([]sample, logCounts, error) {
	url, stop, err := t.start(ctx, round)
	if err != nil {
		return nil, logCounts{}, err
	}
	var samples []sample
	for _, sc := range scenarios {
		got := make([]sample, len(sc.requests))
		var wg sync.WaitGroup
		for i, r := range sc.requests {
			one := func() {
				got[i] = fetch(ctx, url, opt.size, r, opt.timeout)
				got[i].Version, got[i].Scenario, got[i].Round, got[i].Index = t.name, sc.name, round, i
			}
			if sc.parallel {
				wg.Go(one)
			} else {
				one()
			}
		}
		wg.Wait()
		samples = append(samples, got...)
	}
	return samples, stop(), nil
}

// mismatches lists replies whose data differs between versions, or from the original file if there is one
func (r *results) mismatches(original io.ReaderAt) (out []string) {
	type key struct {
		round, index int
		scenario     string
	}
	want := map[key]string{}
	for _, s := range r.samples {
		if s.Err != "" {
			continue
		}
		k := key{s.Round, s.Index, s.Scenario}
		if _, ok := want[k]; !ok {
			want[k] = s.Hash
			if original != nil {
				h := sha256.New()
				if n, err := io.Copy(h, io.NewSectionReader(original, s.Start, s.Bytes)); err != nil || n != s.Bytes {
					out = append(out, fmt.Sprint("can't read the original file: ", errors.Join(err, io.ErrUnexpectedEOF)))
					return out
				}
				want[k] = hex.EncodeToString(h.Sum(nil))
			}
		}
		if s.Hash != want[k] {
			out = append(out, fmt.Sprintf("%s, round %d, %s: %d bytes from %d differ", s.Version, s.Round+1, s.Scenario, s.Bytes, s.Start))
		}
	}
	return out
}
