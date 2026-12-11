// Package archive fetches historical robots.txt snapshots from the Wayback
// Machine and extracts the paths they reference.
package archive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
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
	Digest    string `json:"digest,omitempty"`
}

// Entry is a rule found in an archived robots.txt.
type Entry struct {
	Path      string   `json:"path,omitempty"`      // empty for a Clean-param rule without a path
	Directive string   `json:"directive"`           // disallow, allow, noindex, sitemap, clean-param
	Commented bool     `json:"commented,omitempty"` // the rule was commented out ("# Disallow: /old/")
	Params    []string `json:"params,omitempty"`    // query parameter names the rule mentions
	Timestamp string   `json:"timestamp"`           // first snapshot it appeared in
	URL       string   `json:"url,omitempty"`       // path resolved against the target
	Snapshot  string   `json:"snapshot,omitempty"`  // Wayback URL of that snapshot
}

// Client queries the Wayback Machine.
type Client struct {
	HTTP    *http.Client
	Retries int
	// BaseDelay is the wait before the first retry; it doubles each time.
	BaseDelay time.Duration
	// MaxRetryWait caps both the backoff and a server's Retry-After.
	MaxRetryWait time.Duration
	// MaxBody is the largest response read; bigger ones are an error.
	MaxBody int64
	// PageSize is the number of CDX rows requested per page. Big sites have
	// 100,000+ captures of robots.txt (google.com: 107,048 rows, 9.7 MB,
	// ~50 s in one response), so the listing is paged with resume keys.
	PageSize int
	// From and To limit the captures listed, as Wayback timestamps (a
	// prefix such as "2015" or "201503" is enough). Empty means no bound.
	From, To string
}

// New returns a Client with sane defaults.
func New(timeout time.Duration) *Client {
	return &Client{
		HTTP:         &http.Client{Timeout: timeout},
		Retries:      3,
		BaseDelay:    time.Second,
		MaxRetryWait: 30 * time.Second,
		MaxBody:      10 << 20,
		PageSize:     5000,
	}
}

// ListSnapshots returns the 200-status robots.txt snapshots for target, one
// per distinct content (the earliest capture of each). CDX's collapse=digest
// only merges adjacent identical captures, so a robots.txt that alternates
// between versions still yields thousands of rows (github.com: ~14,000 rows,
// 125 distinct versions); the rest are dropped here by digest.
//
// The listing is fetched in pages of PageSize rows. If a later page fails,
// the snapshots listed so far are returned together with the error.
func (c *Client) ListSnapshots(ctx context.Context, target string) ([]Snapshot, error) {
	host := normalizeTarget(target)
	pageSize := c.PageSize
	if pageSize <= 0 {
		pageSize = 5000
	}
	q := url.Values{
		"url":           {host + "/robots.txt"},
		"output":        {"json"},
		"filter":        {"statuscode:200"},
		"fl":            {"timestamp,original,digest"},
		"collapse":      {"digest"},
		"limit":         {strconv.Itoa(pageSize)},
		"showResumeKey": {"true"},
	}
	if c.From != "" {
		q.Set("from", c.From)
	}
	if c.To != "" {
		q.Set("to", c.To)
	}
	var out []Snapshot
	seen := make(map[string]bool)
	for page := 1; ; page++ {
		body, err := c.get(ctx, cdxEndpoint+"?"+q.Encode())
		if err != nil {
			if page > 1 {
				return out, fmt.Errorf("listing page %d: %w", page, err)
			}
			return nil, err
		}
		rows, resume, err := parseCDXPage(body)
		if err != nil {
			if page > 1 {
				return out, fmt.Errorf("listing page %d: %w", page, err)
			}
			return nil, err
		}
		for _, row := range rows {
			s := Snapshot{Timestamp: row[0], Original: row[1]}
			if len(row) > 2 && row[2] != "" {
				if seen[row[2]] {
					continue // same content as an earlier capture
				}
				seen[row[2]] = true
				s.Digest = row[2]
			}
			out = append(out, s)
		}
		if resume == "" || resume == q.Get("resumeKey") {
			return out, nil
		}
		q.Set("resumeKey", resume)
	}
}

// parseCDXPage splits one page of CDX JSON output (with showResumeKey) into
// its data rows and the resume key for the next page, if any. The page is a
// header row, the data rows, then, when more pages follow, an empty row and
// a one-element row holding the key. An empty result is "[]".
func parseCDXPage(body []byte) (rows [][]string, resume string, err error) {
	var all [][]string
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, "", fmt.Errorf("parsing CDX response: %w", err)
	}
	for i, row := range all {
		switch {
		case i == 0:
			// header
		case len(row) == 0:
			if i+1 < len(all) && len(all[i+1]) == 1 {
				resume = all[i+1][0]
			}
			return rows, resume, nil
		case len(row) >= 2:
			rows = append(rows, row)
		}
	}
	return rows, "", nil
}

// Sample keeps n snapshots spread evenly from the oldest to the newest (both
// ends included when n >= 2). n <= 0, or n >= len(snaps), keeps them all.
func Sample(snaps []Snapshot, n int) []Snapshot {
	if n <= 0 || n >= len(snaps) {
		return snaps
	}
	if n == 1 {
		return snaps[:1]
	}
	out := make([]Snapshot, 0, n)
	last := -1
	for i := 0; i < n; i++ {
		idx := i * (len(snaps) - 1) / (n - 1)
		if idx != last {
			out = append(out, snaps[idx])
			last = idx
		}
	}
	return out
}

// FetchPaths downloads one snapshot and extracts its robots.txt paths. The
// "id_" modifier asks Wayback for the original bytes, without its toolbar or
// any URL rewriting. A capture that is really an HTML page (a soft 404
// archived with status 200) yields no entries.
func (c *Client) FetchPaths(ctx context.Context, target string, snap Snapshot) ([]Entry, error) {
	raw := fmt.Sprintf("%s/%sid_/%s", webEndpoint, snap.Timestamp, snap.Original)
	body, err := c.get(ctx, raw)
	if err != nil {
		return nil, err
	}
	if looksLikeHTML(body) {
		return nil, nil
	}
	return parseRobots(string(body), normalizeTarget(target), snap.Timestamp, raw), nil
}

func (c *Client) get(ctx context.Context, u string) ([]byte, error) {
	var lastErr error
	var serverWait time.Duration // from the last Retry-After
	for attempt := 0; attempt <= c.Retries; attempt++ {
		if attempt > 0 {
			wait := c.BaseDelay << (attempt - 1)
			if serverWait > 0 {
				wait = serverWait
			}
			if c.MaxRetryWait > 0 && wait > c.MaxRetryWait {
				wait = c.MaxRetryWait
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		serverWait = 0
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		data, readErr := c.readBody(resp)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && readErr == nil {
			return data, nil
		}
		if errors.Is(readErr, errTooLarge) {
			return nil, readErr // retrying won't make it smaller
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %s", resp.Status)
			serverWait = retryAfter(resp.Header.Get("Retry-After"), time.Now())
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

var errTooLarge = errors.New("response too large")

func (c *Client) readBody(resp *http.Response) ([]byte, error) {
	if c.MaxBody <= 0 {
		return io.ReadAll(resp.Body)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.MaxBody+1))
	if err == nil && int64(len(data)) > c.MaxBody {
		return nil, fmt.Errorf("%w: larger than %d bytes", errTooLarge, c.MaxBody)
	}
	return data, err
}

// retryAfter parses a Retry-After value (seconds or an HTTP date).
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// looksLikeHTML reports whether a capture is an HTML page rather than a
// robots.txt file.
func looksLikeHTML(body []byte) bool {
	head := body
	if len(head) > 512 {
		head = head[:512]
	}
	h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(string(head), "\uFEFF")))
	return strings.HasPrefix(h, "<!doctype html") || strings.HasPrefix(h, "<html") || strings.HasPrefix(h, "<head")
}

// parseRobots extracts Disallow, Allow, Noindex, Sitemap and Clean-param
// rules. Commented-out rules ("# Disallow: /old-admin/") are returned too,
// marked Commented; the caller decides whether to keep them.
func parseRobots(body, target, ts, snapshotURL string) []Entry {
	var out []Entry
	body = strings.TrimPrefix(body, "\uFEFF") // a BOM would hide the first directive
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		commented := false
		if strings.HasPrefix(line, "#") {
			commented = true
			line = strings.TrimSpace(strings.TrimLeft(line, "#"))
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
		directive := strings.ToLower(strings.TrimSpace(key))
		switch directive {
		case "disallow", "allow", "noindex", "sitemap", "clean-param":
		default:
			continue
		}
		// In a comment, "Disallow: everything below" is prose, not a rule.
		if commented && !looksLikeRule(directive, val) {
			continue
		}
		e := Entry{Directive: directive, Commented: commented, Timestamp: ts, Snapshot: snapshotURL}
		if directive == "clean-param" {
			// Clean-param: p1&p2 [/path]
			names, p, _ := strings.Cut(val, " ")
			e.Params = paramNames(names, true)
			e.Path = strings.TrimSpace(p)
			if len(e.Params) == 0 && e.Path == "" {
				continue
			}
		} else {
			e.Path = val
			if directive != "sitemap" {
				e.Params = ruleParams(val)
			}
		}
		if e.Path != "" {
			e.URL = requestableURL(target, e.Path)
		}
		out = append(out, e)
	}
	return out
}

// looksLikeRule reports whether the value of a commented-out directive is a
// path or URL rather than words.
func looksLikeRule(directive, val string) bool {
	if directive == "clean-param" {
		return !strings.ContainsAny(val, "()")
	}
	return strings.HasPrefix(val, "/") || strings.HasPrefix(val, "*") ||
		strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://")
}

// ruleParams returns the query parameter names a rule mentions:
// "/*?sessionid=" -> sessionid, "/*&sort=*" -> sort, "/*?replytocom" ->
// replytocom, "/search?q=*&page=" -> q, page.
func ruleParams(rule string) []string {
	i := strings.IndexAny(rule, "?&")
	if i < 0 {
		return nil
	}
	return paramNames(rule[i+1:], false)
}

// paramNames splits "a=1&b&c=*" into valid parameter names. With
// cleanParam, the separator is only "&" (Yandex Clean-param syntax).
func paramNames(s string, cleanParam bool) []string {
	var out []string
	seen := map[string]bool{}
	split := func(r rune) bool { return r == '&' || (!cleanParam && r == '?') }
	for _, part := range strings.FieldsFunc(s, split) {
		name, _, _ := strings.Cut(part, "=")
		name = strings.Trim(name, "*$ ")
		if name == "" || !validParam(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func validParam(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '-', r == '.', r == '[', r == ']':
		default:
			return false
		}
	}
	return true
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

// requestableURL turns a robots rule into a URL worth requesting. Rules are
// patterns: "*" matches anything and a trailing "$" anchors the end, so the
// URL is cut at the first "*" ("/admin/*/edit" -> /admin/) and the "$"
// dropped. A rule that is only a wildcard ("/*.php$", "*") gives "".
func requestableURL(target, rule string) string {
	if strings.HasPrefix(rule, "http://") || strings.HasPrefix(rule, "https://") {
		return rule
	}
	p := strings.TrimSuffix(rule, "$")
	// "//wp-admin" is a path on this site, but as a URL reference it would
	// name the host wp-admin.
	if strings.HasPrefix(p, "//") {
		p = "/" + strings.TrimLeft(p, "/")
	}
	if i := strings.IndexByte(p, '*'); i >= 0 {
		p = p[:i]
		if p == "" || p == "/" {
			return ""
		}
	}
	if p == "" {
		return ""
	}
	return resolve(target, p)
}

// normalizeTarget reduces target to its origin (scheme://host[:port]), so
// "example.com", "https://example.com/" and "https://example.com/blog?x=1"
// all query https://example.com/robots.txt.
func normalizeTarget(target string) string {
	target = strings.TrimSpace(target)
	if !strings.Contains(target, "://") {
		target = "https://" + strings.TrimPrefix(target, "//") // also //example.com
	}
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	}
	return strings.TrimRight(target, "/")
}

// Dedupe collapses entries to one per rule (directive, path, parameters,
// commented or not), keeping the earliest timestamp, and sorts them by path.
func Dedupe(entries []Entry) []Entry {
	seen := make(map[string]Entry)
	for _, e := range entries {
		key := e.Directive + " " + e.Path + " " + strings.Join(e.Params, "&")
		if e.Commented {
			key = "#" + key
		}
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
		if out[i].Directive != out[j].Directive {
			return out[i].Directive < out[j].Directive
		}
		if out[i].Commented != out[j].Commented {
			return !out[i].Commented
		}
		return strings.Join(out[i].Params, "&") < strings.Join(out[j].Params, "&")
	})
	return out
}
