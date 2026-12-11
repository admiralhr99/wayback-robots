# wayback-robots

Extract paths from **historical `robots.txt` snapshots** on the [Wayback Machine](https://web.archive.org). Old `robots.txt` files frequently list admin panels, staging paths, and endpoints that have long since been removed from the live site but still exist — classic recon fuel.

## How it works

1. Query the Wayback CDX API for every `200` snapshot of `<target>/robots.txt`, collapsed by content digest (one per unique version).
2. Fetch each unique snapshot's raw content.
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
- The Wayback Machine rate-limits heavy use; 5xx/429 responses are retried with backoff.
