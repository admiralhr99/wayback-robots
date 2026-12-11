# wayback-robots

Extract paths from **historical `robots.txt` snapshots** on the [Wayback Machine](https://web.archive.org). Old `robots.txt` files frequently list admin panels, staging paths, and endpoints that have long since been removed from the live site but still exist — classic recon fuel.

## How it works

1. Query the Wayback CDX API for every `200` snapshot of `<target>/robots.txt` (the target is reduced to its origin, so `https://example.com/blog?x=1` works too) and keep one capture per distinct content digest. CDX's own `collapse=digest` only merges *adjacent* identical captures: for github.com it returns ~14,000 rows for 125 distinct versions, so the deduplication is done client-side.
2. Fetch each unique snapshot's original bytes (`id_`), skipping captures that are really HTML pages.
3. Parse `Disallow`, `Allow` and `Sitemap` directives, deduplicate, and print the paths (or full URLs).

## Install

```bash
go install github.com/admiralhr99/wayback-robots/cmd/wayback-robots@latest
```

Requires Go 1.27.5+ (fetched automatically with the default `GOTOOLCHAIN=auto`).

## Usage

```
wayback-robots -d example.com              # paths from all historical robots.txt
wayback-robots -d example.com -u           # full resolved URLs
wayback-robots -d example.com -json        # JSON lines (path, directive, timestamp, snapshot)
cat domains.txt | wayback-robots -u | httpx -mc 200   # which old paths still resolve

  -d string         Target domain (otherwise domains are read from stdin)
  -u                Print full resolved URLs instead of raw robots paths
  -json             JSON lines output
  -c int            Concurrent snapshot fetches (default 10)
  -timeout duration HTTP timeout per request (default 20s)
  -silent           Only print results, no logs
  -version          Print version and exit
```

## Notes

- Sitemaps are often absolute URLs; they're reported as-is.
- Raw output keeps rules exactly as written (`/*?sessionid=`, `/admin/*/edit`). With `-u`, rules become requestable URLs: cut at the first `*`, a trailing `$` dropped, wildcard-only rules skipped and duplicates printed once (`/admin/` and `/admin/*` give one URL). JSON output has both `path` and `url`.
- The Wayback Machine rate-limits heavy use; 5xx/429 responses are retried with exponential backoff (1s, 2s, 4s), honouring `Retry-After` up to 30s.
- Exit status is 1 when no target could be listed at all (network down, CDX unreachable), 130 on Ctrl+C.
