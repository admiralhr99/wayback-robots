// Package archive fetches historical robots.txt snapshots from the Wayback
// Machine and extracts the paths they reference.
package archive

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	cdxEndpoint = "https://web.archive.org/cdx/search/cdx"
	webEndpoint = "https://web.archive.org/web"
	userAgent   = "wayback-robots"
)

// Snapshot is one archived copy of a robots.txt.
type Snapshot struct {
	Timestamp string `json:"timestamp"`
	Original  string `json:"original"`
}

// Entry is a path found in an archived robots.txt.
type Entry struct {
	Path      string `json:"path"`
	Directive string `json:"directive"`          // disallow, allow, sitemap
	Timestamp string `json:"timestamp"`          // first snapshot it appeared in
	URL       string `json:"url,omitempty"`      // path resolved against the target
	Snapshot  string `json:"snapshot,omitempty"` // Wayback URL of that snapshot
}

// Client queries the Wayback Machine.
type Client struct {
	HTTP    *http.Client
	Retries int
	// now is injected in tests.
	now func() time.Time
}

// New returns a Client with sane defaults.
func New(timeout time.Duration) *Client {
	return &Client{
		HTTP:    &http.Client{Timeout: timeout},
		Retries: 3,
		now:     time.Now,
	}
}

// ListSnapshots returns every 200-status robots.txt snapshot for target,
// one per unique content digest.
func (c *Client) ListSnapshots(ctx context.Context, target string) ([]Snapshot, error) {
	host := normalizeTarget(target)
	q := url.Values{
		"url":      {host + "/robots.txt"},
		"output":   {"json"},
		"filter":   {"statuscode:200"},
		"fl":       {"timestamp,original"},
		"collapse": {"digest"},
	}
	body, err := c.get(ctx, cdxEndpoint+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// CDX JSON is an array of arrays; the first row is the header.
	var rows [][]string
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parsing CDX response: %w", err)
	}
	var out []Snapshot
	for i, row := range rows {
		if i == 0 || len(row) < 2 {
			continue
		}
		out = append(out, Snapshot{Timestamp: row[0], Original: row[1]})
	}
	return out, nil
}

// FetchPaths downloads one snapshot and extracts its robots.txt paths. The
// "if_" modifier asks Wayback for the raw capture without its toolbar.
func (c *Client) FetchPaths(ctx context.Context, target string, snap Snapshot) ([]Entry, error) {
	raw := fmt.Sprintf("%s/%sif_/%s", webEndpoint, snap.Timestamp, snap.Original)
	body, err := c.get(ctx, raw)
	if err != nil {
		return nil, err
	}
	return parseRobots(string(body), normalizeTarget(target), snap.Timestamp, raw), nil
}

func (c *Client) get(ctx context.Context, u string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= c.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && readErr == nil {
			return data, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %s", resp.Status)
			continue
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	return nil, lastErr
}

// parseRobots extracts Disallow, Allow and Sitemap targets.
func parseRobots(body, target, ts, snapshotURL string) []Entry {
	var out []Entry
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if i := strings.Index(val, "#"); i >= 0 { // strip trailing comment
			val = strings.TrimSpace(val[:i])
		}
		if val == "" {
			continue
		}
		var directive string
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "disallow":
			directive = "disallow"
		case "allow":
			directive = "allow"
		case "sitemap":
			directive = "sitemap"
		default:
			continue
		}
		out = append(out, Entry{
			Path:      val,
			Directive: directive,
			Timestamp: ts,
			URL:       resolve(target, val),
			Snapshot:  snapshotURL,
		})
	}
	return out
}

// resolve turns a robots path into an absolute URL against target. A value
// that is already absolute (sitemaps often are) is returned unchanged.
func resolve(target, path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	base, err := url.Parse(target)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(path)
	if err != nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

// normalizeTarget ensures target has a scheme and no trailing slash.
func normalizeTarget(target string) string {
	target = strings.TrimSpace(target)
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "https://" + target
	}
	return strings.TrimRight(target, "/")
}

// Dedupe collapses entries to one per (directive, path), keeping the earliest
// timestamp, and sorts them by path.
func Dedupe(entries []Entry) []Entry {
	seen := make(map[string]Entry)
	for _, e := range entries {
		key := e.Directive + " " + e.Path
		if prev, ok := seen[key]; !ok || e.Timestamp < prev.Timestamp {
			seen[key] = e
		}
	}
	out := make([]Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Directive < out[j].Directive
	})
	return out
}
