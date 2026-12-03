# plexbench

Developer tooling: simulates concurrent Plex clients (Direct Play range reads
or HLS) against a running Ether server and reports decision latency, TTFB,
seek latency, throughput, stalls and HTTP errors, with optional SLO checks and
baseline diffing.

```sh
go run ./tools/plexbench \
  -url https://ether.example.net \
  -token-file /path/to/plex.token \
  -section Movies \
  -concurrency 3 -duration 15s \
  -output plexbench-report.json
```

## Use a dedicated test account

plexbench sends `/:/timeline` updates (playing/stopped) for every simulated
stream, which **updates playback state** (resume position, watched status,
on-deck) for the account whose token you supply. Use a dedicated test account
and token, never a real user's.

## Safety and behaviour notes

- **Token scope.** The `X-Plex-Token` header is only sent to the configured
  `-url` origin. On a redirect to a different scheme, host or port the header
  (and any `X-Plex-Token`/`token` query parameter) is removed.
- **Range verification.** A range read or seek only counts as successful when
  the server answers `206 Partial Content` with a valid `Content-Range`
  that starts at the requested offset, and the body length matches it. A
  server that ignores `Range` and returns `200` with the whole body fails.
- **Seek percentiles.** Summary seek p50/p95 are computed over every
  individual seek across all streams (`seekLatenciesMs` per stream in the
  JSON report), not over per-stream medians.
- **Bounded discovery.** Without `-rating-keys`, discovery samples at most
  `-discover-limit` titles (default 20) using paged requests
  (`X-Plex-Container-Start`/`-Size`, 50 per page at most), so large libraries
  are not enumerated. TV sections page episodes at the section level
  (`type=4`) rather than loading each show's episode list.
