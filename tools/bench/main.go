// bench compares released, committed or local versions of the bot on real Telegram.
//
//	go run ./tools/bench -file "<id>?hash=<hash>" v3.3.0 main .
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

func main() {
	if err := bench(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func bench() error {
	file := flag.String("file", "", "last part of a stream link, like 12?hash=abcdef, at least 64 MB")
	original := flag.String("original", "", "the same file on disk, to check the data against")
	envFile := flag.String("env", "fsb.env", "settings of the bot, the session files next to it are copied")
	rounds := flag.Int("rounds", 8, "how often to measure each version")
	seed := flag.Int64("seed", time.Now().Unix(), "picks the positions in the file, reuse it to repeat a run")
	timeout := flag.Duration("timeout", time.Minute, "longest wait for one request")
	only := flag.String("only", "", "scenarios to run, separated by commas: seek, player, download, parallel")
	noControl := flag.Bool("no-control", false, "don't measure the first version twice")
	outDir := flag.String("out", "bench-results", "folder for the results")
	flag.Usage = func() {
		fmt.Fprint(flag.CommandLine.Output(), "usage: bench [flags] version...\n\n"+
			"A version is a tag, branch or commit, . for the current code, or name=path for a binary.\n"+
			"Everything is compared with the first one.\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *file == "" || flag.NArg() == 0 {
		flag.Usage()
		return errors.New("-file and at least one version are needed")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := checkNotRunning(*envFile); err != nil {
		return err
	}
	dir, err := filepath.Abs(filepath.Join(*outDir, time.Now().Format("2006-01-02-150405")))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	builds, err := os.MkdirTemp("", "fsb-bench-build-")
	if err != nil {
		return err
	}
	defer removeDir(builds)

	var targets []target
	control := ""
	for i, version := range flag.Args() {
		fmt.Printf("building %s\n", version)
		name, binary, err := build(ctx, version, builds)
		if err != nil {
			return err
		}
		targets = append(targets, bot(name, binary, *envFile, *file, dir))
		if i == 0 && !*noControl {
			control = name + " again"
			targets = append(targets, bot(control, binary, *envFile, *file, dir))
		}
	}

	var scenarios []string
	if *only != "" {
		scenarios = strings.Split(*only, ",")
	}
	size, err := fileSize(ctx, targets[0])
	if err != nil {
		return err
	}
	header := fmt.Sprintf("%s, file of %d MB, %d rounds, seed %d\nTimes are averages. Ranges are 99%% confidence intervals, less time is better.\n\n",
		time.Now().Format("2006-01-02 15:04"), size/mb, *rounds, *seed)
	res, runErr := run(ctx, targets, options{size: size, rounds: *rounds, seed: *seed, timeout: *timeout, only: scenarios, log: func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}})
	if res == nil {
		return runErr
	}

	csvFile, err := os.Create(filepath.Join(dir, "samples.csv"))
	if err != nil {
		return err
	}
	defer csvFile.Close()
	if err := res.writeCSV(csvFile); err != nil {
		return err
	}
	if runErr != nil {
		return fmt.Errorf("stopped early, no report: %w", runErr)
	}

	var reference io.ReaderAt
	if *original != "" {
		f, err := os.Open(*original)
		if err != nil {
			return err
		}
		defer f.Close()
		reference = f
	}
	report := header + res.report(control)
	for _, v := range res.versions {
		c := res.counts[v]
		report += fmt.Sprintf("%-18s flood waits: %d, errors in the log: %d\n", v, c.floods, c.errors)
	}
	bad := res.mismatches(reference)
	if len(bad) == 0 {
		report += "\nEvery version sent the same data.\n"
	} else {
		report += "\nWRONG DATA:\n  " + strings.Join(bad, "\n  ") + "\n"
	}
	fmt.Printf("\n%s\nsaved in %s\n", report, dir)
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte(report), 0o600); err != nil {
		return err
	}
	if len(bad) > 0 {
		return errors.New("versions sent different data")
	}
	return nil
}

// checkNotRunning stops when the bot already runs here, both would use the same bot accounts
func checkNotRunning(envFile string) error {
	env, err := godotenv.Read(envFile)
	if err != nil {
		return err
	}
	port := env["PORT"]
	if port == "" {
		port = "8080"
	}
	if conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		conn.Close()
		return fmt.Errorf("something is running on port %s, stop your bot first", port)
	}
	return nil
}

// fileSize asks once before the measured rounds
func fileSize(ctx context.Context, t target) (int64, error) {
	url, stop, err := t.start(ctx, -1)
	if err != nil {
		return 0, err
	}
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-0")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	_, size, _ := strings.Cut(res.Header.Get("Content-Range"), "/")
	if res.StatusCode != http.StatusPartialContent || size == "" {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return 0, fmt.Errorf("can't open the file: %s %s", res.Status, body)
	}
	return strconv.ParseInt(size, 10, 64)
}
