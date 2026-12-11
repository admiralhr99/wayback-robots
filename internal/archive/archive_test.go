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
	c.HTTP.Transport = rewriteHost(srv.URL)
	if _, err := c.ListSnapshots(context.Background(), "t.com"); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("made %d attempts, want 3", n)
	}
}
