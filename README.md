# wayback-robots

Extract paths from **historical `robots.txt` snapshots** on the [Wayback Machine](https://web.archive.org). Old `robots.txt` files frequently list admin panels, staging paths, and endpoints that have long since been removed from the live site but still exist — classic recon fuel.

## How it works

1. Query the Wayback CDX API for every `200` snapshot of `<target>/robots.txt` (the target is reduced to its origin, so `https://example.com/blog?x=1` works too; `www.`, `http` and `https` captures are included) and keep one capture per distinct content digest. CDX's own `collapse=digest` only merges *adjacent* identical captures: for github.com it returns ~14,000 rows for 125 distinct versions, so the deduplication is done client-side. The listing is paged (5,000 rows per request), so big sites work: google.com has 107,048 captures and 2,050 distinct versions.
2. Fetch each unique snapshot's original bytes (`id_`), skipping captures that are really HTML pages. `-limit N` fetches only N versions spread evenly from the oldest to the newest; `-from`/`-to` restrict the time range.
3. Parse `Disallow`, `Allow`, `Noindex`, `Sitemap` and `Clean-param` rules (and, with `-comments`, commented-out ones), deduplicate, and print the paths, full URLs or parameter names.

## Install

```bash
go install github.com/admiralhr99/wayback-robots/cmd/wayback-robots@latest
```

Requires Go 1.27.5+ (fetched automatically with the default `GOTOOLCHAIN=auto`).

## Usage

```
wayback-robots -d example.com              # paths from all historical robots.txt
wayback-robots -d example.com -u           # full resolved URLs
wayback-robots -d example.com -json        # JSON lines (path, directive, params, timestamp, snapshot)
wayback-robots -d example.com -params      # parameter names from the rules (/*?sessionid= -> sessionid)
wayback-robots -d google.com -limit 40     # big site: 40 versions spread over its history
wayback-robots -d example.com -from 2010 -to 2015 -comments
cat domains.txt | wayback-robots -u | httpx -mc 200   # which old paths still resolve

  -d string         Target domain (otherwise domains are read from stdin)
  -u                Print full resolved URLs instead of raw robots paths
  -json             JSON lines output
  -params           Print the query parameter names found in the rules instead of paths
  -comments         Also report commented-out rules (# Disallow: /old-admin/)
  -limit int        Fetch at most N versions, spread evenly from oldest to newest (default 0 = all)
  -from string      Only snapshots from this time on (2015, 201503, 20150301...)
  -to string        Only snapshots up to this time
  -c int            Concurrent snapshot fetches (default 10)
  -timeout duration HTTP timeout per request (default 20s)
  -silent           Only print results, no logs
  -version          Print version and exit
```

## Notes

- Sitemaps are often absolute URLs; they're reported as-is.
- Each path is printed once, even if it was both disallowed and allowed. `-json` keeps one line per rule, with `commented: true` for commented-out ones and the rule's `params`.
- `-params` reads names from the query part of rules (`/*?sessionid=`, `/*&sort=*`, `/*?replytocom`, `/search?q=*&page=`) and from Yandex `Clean-param` lines.
- Big sites have thousands of versions (google.com 2,050, drupal.org 1,258), many of them small edits such as `Crawl-delay`. Fetching them all takes a long time and is heavy on Wayback; use `-limit`. If a later page of the listing fails, the versions listed so far are still fetched (with a warning).
- Raw output keeps rules exactly as written (`/*?sessionid=`, `/admin/*/edit`). With `-u`, rules become requestable URLs: cut at the first `*`, a trailing `$` dropped, wildcard-only rules skipped and duplicates printed once (`/admin/` and `/admin/*` give one URL). JSON output has both `path` and `url`.
- The Wayback Machine rate-limits heavy use; 5xx/429 responses are retried with exponential backoff (1s, 2s, 4s), honouring `Retry-After` up to 30s.
- Exit status is 1 when no target could be listed at all (network down, CDX unreachable), 130 on Ctrl+C.
