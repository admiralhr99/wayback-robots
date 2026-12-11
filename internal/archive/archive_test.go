package archive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseRobots(t *testing.T) {
	body := `# comment
User-agent: *
Disallow: /admin/
Disallow: /secret?token=1   # trailing comment
Allow: /public
Sitemap: https://ex.com/sitemap.xml
Junk line
Disallow:
Crawl-delay: 5`
	got := parseRobots(body, "https://ex.com", "20200101", "snap")
	want := map[string]string{"/admin/": "disallow", "/secret?token=1": "disallow", "/public": "allow", "https://ex.com/sitemap.xml": "sitemap"}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(got), len(want), got)
	}
	for _, e := range got {
		if want[e.Path] != e.Directive {
			t.Errorf("%q => %q, want %q", e.Path, e.Directive, want[e.Path])
		}
	}
}

func TestResolve(t *testing.T) {
	cases := map[string]string{
		"/admin/":                  "https://ex.com/admin/",
		"https://cdn.ex.com/s.xml": "https://cdn.ex.com/s.xml",
		"relative/path":            "https://ex.com/relative/path",
	}
	for in, want := range cases {
		if got := resolve("https://ex.com", in); got != want {
			t.Errorf("resolve(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDedupe(t *testing.T) {
	in := []Entry{
		{Path: "/b", Directive: "disallow", Timestamp: "20220101"},
		{Path: "/a", Directive: "disallow", Timestamp: "20210101"},
		{Path: "/a", Directive: "disallow", Timestamp: "20200101"}, // earlier dup
		{Path: "/a", Directive: "allow", Timestamp: "20230101"},    // different directive
	}
	got := Dedupe(in)
	if len(got) != 3 {
		t.Fatalf("got %d, want 3: %+v", len(got), got)
	}
	if got[0].Path != "/a" || got[0].Directive != "allow" || got[1].Directive != "disallow" {
		t.Fatalf("sort wrong: %+v", got)
	}
	if got[1].Timestamp != "20200101" {
		t.Errorf("kept timestamp %q, want earliest 20200101", got[1].Timestamp)
	}
}

func TestClientEndToEnd(t *testing.T) {
	var cdxHits, snapHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/cdx/"):
			cdxHits++
			json.NewEncoder(w).Encode([][]string{
				{"timestamp", "original"},
				{"20200101000000", "https://t.com/robots.txt"},
				{"20210101000000", "https://t.com/robots.txt"},
			})
		default: // snapshot fetch
			snapHits++
			w.Write([]byte("User-agent: *\nDisallow: /panel/\n"))
		}
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	// Point CDX and web endpoints at the test server by overriding the HTTP
	// transport to rewrite the host.
	c.HTTP.Transport = rewriteHost(srv.URL)

	snaps, err := c.ListSnapshots(context.Background(), "t.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("got %d snapshots, want 2", len(snaps))
	}
	var all []Entry
	for _, s := range snaps {
		e, err := c.FetchPaths(context.Background(), "t.com", s)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, e...)
	}
	all = Dedupe(all)
	if len(all) != 1 || all[0].Path != "/panel/" || all[0].URL != "https://t.com/panel/" {
		t.Fatalf("entries = %+v", all)
	}
	if cdxHits != 1 || snapHits != 2 {
		t.Fatalf("hits cdx=%d snap=%d", cdxHits, snapHits)
	}
}

// rewriteHost sends every request to base instead of web.archive.org.
type hostRewriter struct {
	base string
	rt   http.RoundTripper
}

func rewriteHost(base string) http.RoundTripper {
	return &hostRewriter{base: base, rt: http.DefaultTransport}
}

func (h *hostRewriter) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := req.URL.Parse(h.base)
	req.URL.Scheme, req.URL.Host = b.Scheme, b.Host
	return h.rt.RoundTrip(req)
}

func TestRetryOn500(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode([][]string{{"timestamp", "original"}})
	}))
	defer srv.Close()
	c := New(5 * time.Second)
	c.BaseDelay = 5 * time.Millisecond
	c.HTTP.Transport = rewriteHost(srv.URL)
	if _, err := c.ListSnapshots(context.Background(), "t.com"); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("made %d attempts, want 3", n)
	}
}

func TestListSnapshotsDedupesByDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fl") != "timestamp,original,digest" {
			t.Errorf("fl = %q", r.URL.Query().Get("fl"))
		}
		// collapse=digest only merges adjacent rows: A B A C A is what CDX
		// returns for a robots.txt that flips between versions.
		json.NewEncoder(w).Encode([][]string{
			{"timestamp", "original", "digest"},
			{"20200101000000", "https://t.com/robots.txt", "AAA"},
			{"20200201000000", "https://t.com/robots.txt", "BBB"},
			{"20200301000000", "https://t.com/robots.txt", "AAA"},
			{"20200401000000", "https://t.com/robots.txt", "CCC"},
			{"20200501000000", "https://t.com/robots.txt", "AAA"},
		})
	}))
	defer srv.Close()
	c := New(5 * time.Second)
	c.HTTP.Transport = rewriteHost(srv.URL)
	snaps, err := c.ListSnapshots(context.Background(), "t.com")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range snaps {
		got = append(got, s.Timestamp+":"+s.Digest)
	}
	if strings.Join(got, ",") != "20200101000000:AAA,20200201000000:BBB,20200401000000:CCC" {
		t.Fatalf("snapshots = %v", got)
	}
}

func TestFetchPathsRawAndHTML(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.Contains(r.URL.Path, "/2021") {
			w.Write([]byte("<!DOCTYPE html><html><body>Disallow: /not-a-rule</body></html>"))
			return
		}
		w.Write([]byte("\uFEFFDisallow: /first-line\nDisallow: /x\n"))
	}))
	defer srv.Close()
	c := New(5 * time.Second)
	c.HTTP.Transport = rewriteHost(srv.URL)
	e, err := c.FetchPaths(context.Background(), "t.com", Snapshot{Timestamp: "20200101000000", Original: "https://t.com/robots.txt"})
	if err != nil || len(e) != 2 || e[0].Path != "/first-line" {
		t.Fatalf("BOM capture: err=%v entries=%+v", err, e)
	}
	if !strings.Contains(paths[0], "/web/20200101000000id_/") {
		t.Errorf("snapshot fetched as %q, want the id_ (raw) modifier", paths[0])
	}
	e, err = c.FetchPaths(context.Background(), "t.com", Snapshot{Timestamp: "20210101000000", Original: "https://t.com/robots.txt"})
	if err != nil || len(e) != 0 {
		t.Fatalf("HTML capture: err=%v entries=%+v", err, e)
	}
}

func TestRetryAfterAndBodyCap(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(strings.Repeat("x", 2048)))
	}))
	defer srv.Close()
	c := New(5 * time.Second)
	c.HTTP.Transport = rewriteHost(srv.URL)
	c.MaxRetryWait = 30 * time.Millisecond // Retry-After: 1 is capped
	c.MaxBody = 1024
	start := time.Now()
	_, err := c.get(context.Background(), "https://web.archive.org/x")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want size cap error", err)
	}
	if n != 2 {
		t.Fatalf("attempts = %d, want 2 (429 retried)", n)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("waited %s, Retry-After should be capped at MaxRetryWait", d)
	}
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{"": 0, "7": 7 * time.Second, "0": 0, "x": 0,
		ref.Add(5 * time.Second).Format(http.TimeFormat): 5 * time.Second} {
		if got := retryAfter(in, ref); got != want {
			t.Errorf("retryAfter(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestNormalizeTarget(t *testing.T) {
	for in, want := range map[string]string{
		"example.com":                  "https://example.com",
		"https://example.com/":         "https://example.com",
		"https://example.com/blog?x=1": "https://example.com",
		"http://example.com:8080/a#b":  "http://example.com:8080",
		" sub.example.com/path/to/x ":  "https://sub.example.com",
		"//example.com":                "https://example.com",
		"//Example.COM/a":              "https://example.com",
		"HTTPS://EXAMPLE.com:8443/":    "https://example.com:8443",
	} {
		if got := normalizeTarget(in); got != want {
			t.Errorf("normalizeTarget(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRequestableURL(t *testing.T) {
	for in, want := range map[string]string{
		"/admin/":                    "https://ex.com/admin/",
		"/admin/*":                   "https://ex.com/admin/",
		"/admin/*/edit":              "https://ex.com/admin/",
		"/search$":                   "https://ex.com/search",
		"/*.php$":                    "",
		"/*?sessionid=":              "",
		"*":                          "",
		"https://ex.com/sitemap.xml": "https://ex.com/sitemap.xml",
		"/private?id=1":              "https://ex.com/private?id=1",
		"//wp-admin":                 "https://ex.com/wp-admin",
		"///x//y":                    "https://ex.com/x//y",
		"//*.php":                    "",
	} {
		if got := requestableURL("https://ex.com", in); got != want {
			t.Errorf("requestableURL(%q) = %q, want %q", in, got, want)
		}
	}
}
