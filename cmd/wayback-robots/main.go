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

const version = "0.2.1"

type options struct {
	domain      string
	concurrency int
	timeout     time.Duration
	urls        bool
	jsonOut     bool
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
	logf(o, "done: %d unique paths", printed)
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
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}
	logf(o, "[%s] %d robots.txt snapshots", target, len(snaps))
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
			all = append(all, entries...)
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return archive.Dedupe(all), nil
}

// emit writes the entries and returns how many it printed. With -u, rules
// that reduce to the same URL (/admin/ and /admin/*) are printed once, and
// wildcard-only rules (no requestable URL) are skipped.
func emit(out *bufio.Writer, entries []archive.Entry, o options) (int, error) {
	enc := json.NewEncoder(out)
	seenURL := make(map[string]bool)
	n := 0
	for _, e := range entries {
		var err error
		switch {
		case o.jsonOut:
			err = enc.Encode(e)
		case o.urls:
			if e.URL == "" || seenURL[e.URL] {
				continue
			}
			seenURL[e.URL] = true
			_, err = fmt.Fprintln(out, e.URL)
		default:
			_, err = fmt.Fprintln(out, e.Path)
		}
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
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
