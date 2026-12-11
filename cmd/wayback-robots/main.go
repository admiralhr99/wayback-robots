// Command wayback-robots extracts paths from historical robots.txt snapshots
// on the Wayback Machine. Old robots.txt files often reveal endpoints that are
// no longer linked anywhere else.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/admiralhr99/wayback-robots/internal/archive"
)

const version = "0.3.0"

type options struct {
	domain      string
	concurrency int
	timeout     time.Duration
	urls        bool
	jsonOut     bool
	params      bool
	comments    bool
	limit       int
	from, to    string
	silent      bool
	showVersion bool
}

func main() {
	os.Exit(run())
}

func run() int {
	var o options
	flag.StringVar(&o.domain, "d", "", "Target domain (otherwise domains are read from stdin, one per line)")
	flag.IntVar(&o.concurrency, "c", 10, "Number of concurrent snapshot fetches")
	flag.DurationVar(&o.timeout, "timeout", 20*time.Second, "HTTP timeout per request")
	flag.BoolVar(&o.urls, "u", false, "Print full resolved URLs instead of raw robots paths")
	flag.BoolVar(&o.jsonOut, "json", false, "Print results as JSON lines")
	flag.BoolVar(&o.params, "params", false, "Print the query parameter names found in the rules instead of paths")
	flag.BoolVar(&o.comments, "comments", false, "Also report commented-out rules (# Disallow: /old/)")
	flag.IntVar(&o.limit, "limit", 0, "Fetch at most N robots.txt versions, spread evenly from oldest to newest (0 = all)")
	flag.StringVar(&o.from, "from", "", "Only snapshots from this time on (Wayback timestamp prefix: 2015, 201503, 20150301)")
	flag.StringVar(&o.to, "to", "", "Only snapshots up to this time (same format as -from)")
	flag.BoolVar(&o.silent, "silent", false, "Only print results, no logs")
	flag.BoolVar(&o.showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if o.showVersion {
		fmt.Println("wayback-robots", version)
		return 0
	}
	if o.concurrency < 1 {
		fmt.Fprintln(os.Stderr, "error: -c must be at least 1")
		return 2
	}
	if o.limit < 0 {
		fmt.Fprintln(os.Stderr, "error: -limit must be 0 or more")
		return 2
	}
	if o.params && (o.urls || o.jsonOut) {
		fmt.Fprintln(os.Stderr, "error: -params can't be combined with -u or -json (JSON lines already carry params)")
		return 2
	}
	for _, f := range []struct{ name, v string }{{"-from", o.from}, {"-to", o.to}} {
		if !validTimestamp(f.v) {
			fmt.Fprintf(os.Stderr, "error: %s must be a Wayback timestamp prefix (digits, 4 to 14 of them: 2015, 20150301)\n", f.name)
			return 2
		}
	}
	if k := min(len(o.from), len(o.to)); k > 0 && o.from[:k] > o.to[:k] {
		fmt.Fprintln(os.Stderr, "error: -from is after -to")
		return 2
	}

	targets, err := readTargets(o.domain)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if len(targets) == 0 {
		fmt.Fprintln(os.Stderr, "error: no target domain given (use -d or pipe domains on stdin)")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := archive.New(o.timeout)
	client.From, client.To = o.from, o.to
	out := bufio.NewWriter(os.Stdout)
	var printed, failed int
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		entries, err := collect(ctx, client, target, o)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			failed++
			logf(o, "[%s] %v", target, err)
			continue
		}
		n, werr := emit(out, entries, o)
		printed += n
		if werr == nil {
			werr = out.Flush()
		}
		if werr != nil {
			if errors.Is(werr, syscall.EPIPE) {
				return 0 // reader went away (| head): not an error
			}
			fmt.Fprintf(os.Stderr, "error: writing output: %v\n", werr)
			return 1
		}
	}
	what := "paths"
	if o.params {
		what = "parameters"
	}
	logf(o, "done: %d unique %s", printed, what)
	if ctx.Err() != nil {
		return 130
	}
	if failed > 0 && failed == len(targets) {
		return 1 // nothing could be listed at all
	}
	return 0
}

func collect(ctx context.Context, client *archive.Client, target string, o options) ([]archive.Entry, error) {
	snaps, err := client.ListSnapshots(ctx, target)
	if err != nil {
		if len(snaps) == 0 || ctx.Err() != nil {
			return nil, fmt.Errorf("listing snapshots: %w", err)
		}
		logf(o, "[%s] listing incomplete, continuing with %d versions: %v", target, len(snaps), err)
	}
	total := len(snaps)
	snaps = archive.Sample(snaps, o.limit)
	if len(snaps) < total {
		logf(o, "[%s] %d robots.txt versions, fetching %d (-limit)", target, total, len(snaps))
	} else {
		logf(o, "[%s] %d robots.txt versions", target, total)
	}
	if len(snaps) == 0 {
		return nil, nil
	}

	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		all []archive.Entry
		sem = make(chan struct{}, o.concurrency)
	)
loop:
	for _, s := range snaps {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		wg.Add(1)
		go func(s archive.Snapshot) {
			defer wg.Done()
			defer func() { <-sem }()
			entries, err := client.FetchPaths(ctx, target, s)
			if err != nil {
				if ctx.Err() == nil {
					logf(o, "[%s] snapshot %s: %v", target, s.Timestamp, err)
				}
				return
			}
			mu.Lock()
			for _, e := range entries {
				if e.Commented && !o.comments {
					continue
				}
				all = append(all, e)
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return archive.Dedupe(all), nil
}

// emit writes the entries and returns how many lines it printed. Paths and
// URLs are printed once each (a path can be both disallowed and allowed, or
// /admin/ and /admin/* reduce to one URL); wildcard-only rules have no URL
// and are skipped with -u. With -params, the parameter names are printed.
func emit(out *bufio.Writer, entries []archive.Entry, o options) (int, error) {
	enc := json.NewEncoder(out)
	seen := make(map[string]bool)
	n := 0
	print := func(s string) error {
		if s == "" || seen[s] {
			return nil
		}
		seen[s] = true
		n++
		_, err := fmt.Fprintln(out, s)
		return err
	}
	if o.params {
		var names []string
		for _, e := range entries {
			names = append(names, e.Params...)
		}
		sort.Strings(names)
		for _, p := range names {
			if err := print(p); err != nil {
				return n, err
			}
		}
		return n, nil
	}
	for _, e := range entries {
		var err error
		switch {
		case o.jsonOut:
			err = enc.Encode(e)
			n++
		case o.urls:
			err = print(e.URL)
		default:
			err = print(e.Path)
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// validTimestamp accepts "" or a Wayback timestamp prefix: 4 to 14 digits.
func validTimestamp(s string) bool {
	if s == "" {
		return true
	}
	if len(s) < 4 || len(s) > 14 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func readTargets(domain string) ([]string, error) {
	if domain != "" {
		if d := strings.TrimSpace(domain); d != "" {
			return []string{d}, nil
		}
		return nil, nil // -d " ": no target, rather than reading stdin
	}
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice != 0 {
		return nil, nil // nothing piped
	}
	var targets []string
	seen := make(map[string]bool)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t != "" && !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	sort.Strings(targets)
	return targets, sc.Err()
}

func logf(o options, format string, args ...any) {
	if !o.silent {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}
