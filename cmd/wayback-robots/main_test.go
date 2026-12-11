package main

import (
	"bufio"
	"bytes"
	"testing"

	"github.com/admiralhr99/wayback-robots/internal/archive"
)

func runEmit(t *testing.T, entries []archive.Entry, o options) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	n, err := emit(w, entries, o)
	if err != nil {
		t.Fatal(err)
	}
	w.Flush()
	return buf.String(), n
}

func TestEmitPrintsEachPathOnce(t *testing.T) {
	entries := []archive.Entry{
		{Path: "/a/", Directive: "allow", URL: "https://t.com/a/"},
		{Path: "/a/", Directive: "disallow", URL: "https://t.com/a/"},
		{Path: "/a/*", Directive: "disallow", URL: "https://t.com/a/"},
		{Directive: "clean-param", Params: []string{"sid"}}, // no path
	}
	if out, n := runEmit(t, entries, options{}); out != "/a/\n/a/*\n" || n != 2 {
		t.Fatalf("raw = %q (%d)", out, n)
	}
	if out, n := runEmit(t, entries, options{urls: true}); out != "https://t.com/a/\n" || n != 1 {
		t.Fatalf("-u = %q (%d)", out, n)
	}
}

func TestEmitParams(t *testing.T) {
	entries := []archive.Entry{
		{Path: "/*?sort=", Params: []string{"sort"}},
		{Path: "/s?q=&sort=", Params: []string{"q", "sort"}},
		{Directive: "clean-param", Params: []string{"ref"}},
	}
	if out, n := runEmit(t, entries, options{params: true}); out != "q\nref\nsort\n" || n != 3 {
		t.Fatalf("-params = %q (%d)", out, n)
	}
}

func TestValidTimestamp(t *testing.T) {
	for s, want := range map[string]bool{"": true, "2015": true, "20150301": true, "20150301123045": true,
		"15": false, "201503011230456": false, "2015-03": false} {
		if validTimestamp(s) != want {
			t.Errorf("validTimestamp(%q) = %v", s, !want)
		}
	}
}
