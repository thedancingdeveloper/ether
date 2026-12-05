# Feed Library Sync

Keeps Ether libraries filled from list feeds. It runs inside Ether's hosted
plugin runtime, talks only to MDBList, Trakt and TMDB, and never touches Sonarr
or Radarr. It is additive: it creates libraries and monitors and attaches
titles, and never deletes a monitor or removes a library member.

## Package and install

From the repository root:

```sh
CGO_ENABLED=0 go build -o ./ether ./cmd/ether
./ether plugin check sdk/examples/feed-library-sync
./ether plugin pack -o feed-library-sync.etherpkg sdk/examples/feed-library-sync
```

Install `feed-library-sync.etherpkg` from Plugins, Add. The install sheet asks
for "Creates libraries and manages AIO Library monitors" (`permissions.aiolib:
"write"`) and network access to `mdblist.com`, `api.mdblist.com`,
`api.trakt.tv` and `api.themoviedb.org`.

## Settings

| Setting | Meaning |
| --- | --- |
| Configure Feeds (`feeds`) | One feed per line, each a JSON object (below). |
| `sync_interval_hours` | Scheduled sync interval, default 12. The job wakes hourly and runs when due. |
| `tmdb_api_key` | TMDB v3 key or v4 read token. Needed for `tmdb_discover` feeds. |
| `trakt_client_id` | Needed for `trakt` feeds. |
| `mdblist_api_key` | Optional. Private lists and `api.mdblist.com` URLs. |

The command "Sync feeds now" runs every enabled feed immediately and ignores the interval.

## Feed object

```json
{"name":"US hits","source":"mdblist","url":"https://mdblist.com/lists/acme/us-hits","media_type":"movie","target_library":"New US-UK-AU Movies","quality_profile":"hd","monitor_mode":"all","tags":["hits"]}
{"name":"UK picks","source":"trakt","url":"https://trakt.tv/users/bob/lists/uk-picks","media_type":"movie","target_library":"New US-UK-AU Movies"}
{"name":"Discover","source":"tmdb_discover","media_type":"movie","target_library":"New US-UK-AU Movies","origin_countries":"US,GB,AU","language":"en","min_rating":6.5,"min_votes":500,"released_within_days":90,"exclude_genres":"16,27","max_items":50}
```

- `source`: `mdblist`, `trakt` or `tmdb_discover`. `url` is required for the first two
  (Trakt also takes `user/list`, or `trending` / `popular`).
- `media_type`: `movie` or `show`. `enabled` defaults to true.
- `target_library`: a library name, created if missing and reused if it exists.
  Several feeds may share one library. `target_library_id` selects by id instead.
- `quality_profile` and `monitor_mode` apply to new monitors only; an existing
  monitor keeps its own. `tags` are merged into the monitor.
- `max_items` defaults to 50 and is capped at 500 per feed.

## How a run works

1. One `aiolib.monitors.list`, used to skip titles already attached to the library.
2. Per feed (errors stay inside the feed): fetch with caps, `libraries.ensure`,
   then `aiolib.monitors.upsert` with `library_id`, tags, profile, mode and `enqueue`.
3. Titles carry a `feedsync-<library>` tag once attached, so a re-run upserts nothing.
4. The per-feed summary (fetched, added, attached, skipped, errors) is stored in
   plugin KV under `state:last_summary`.

A run makes at most 1500 upserts; the rest are reported as deferred and picked up
on the next run.

The Go integration test is `internal/app/feed_library_sync_plugin_test.go`.

## Extended TMDB Discover fields (`source: "tmdb_discover"`)

- `aired_within_days` (TV only): filters on TMDB `air_date.gte`/`air_date.lte` so returning multi-season shows with recent episodes are included (unlike `released_within_days`, which filters on `first_air_date`). Pair with `"monitor_mode": "latest_season"` on returning-TV feeds to avoid queueing decades of back-catalog episodes.
- `year_from` / `year_to`: filters on `primary_release_date` (movies) or `first_air_date` (TV) when `released_within_days` is not set, useful for non-overlapping decade slices.
- `sort_by`: one of `popularity.desc` (default), `vote_count.desc`, `vote_average.desc`, `primary_release_date.desc`, `first_air_date.desc`, `revenue.desc`.
- `max_items`: up to `2000` items per feed (100 TMDB pages; up to `2500` new monitor upserts per sync run, with overflow automatically deferred to the next run).
