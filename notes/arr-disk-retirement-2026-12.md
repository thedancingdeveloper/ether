# Arr disk retirement and fail-back, outside Ether (design, WI-5379)

Status: design only, 2026-12-09. No code, no deletions, no Sonarr/Radarr
changes were made for this note. Every deletion step below stays
operator-approved.

## Goal and boundary

The operator's goal (2026-12-08): import the existing library, let the index
backfill availability, delete the local copy once an item is streamable, and
hand the item back to Sonarr/Radarr if availability later fails.

Upstream declined the in-Ether reconciler (#1159): "Ether never deletes the
owner's files without the owner choosing those specific files." So this tool
lives **outside Ether**, beside nzbvault, and talks to Ether not at all. In
the fork, `internal/arrreconcile` is only imported by
`internal/e2e/pmsconsolidation/pipeline_test.go`; it never ran in production.
It stays stashed (`stash/aio-2026-12/deploy-0.3.30`) and is not revived in
Ether.

The new tool, working name **`arr-retire`**, is a `nzbvault retire`
subcommand (or a separate small binary in the nzbvault repo) that reads
nzbvault's availability and the Arr inventory, and acts only through the
Sonarr/Radarr v3 APIs.

## 1. Inputs

### nzbvault availability (per title and per episode)

Real fields, from nzbvault `internal/store/migrations/0004` and
`internal/core/verifier.go`:

| Need | nzbvault field |
| --- | --- |
| Title identity | `titles.media_type` (`movie`/`tv`), `tmdb_id`, `tvdb_id`, `imdb_id` |
| Slot | `releases.title_id`, `season`, `episode` (movies `0/0`) |
| Status | `releases.status` ∈ `unverified`, `available`, `superseded`, `unavailable`, `deleted`; `deleted_at` |
| Last validated | `releases.last_validated_at` (unix s), `next_check_at` |
| Verification level | `releases.verification_level`, `verifier`, `total_articles`, `verified_articles`, `missing_articles`, `corrupt_articles` (a verdict is Good only when verified == total > 0, no missing/corrupt) |
| Resolution / quality | `releases.quality_profile` (parsed by `internal/quality`), `size_bytes`, `release_name` |
| Verification history | `events` rows with `entity='release'`, `action` validate/status, `diff_json` (append-only) — gives "re-verified N times over M days" |
| Password / risk | `releases.password_flag` (must be 0) |

Existing API: `GET /api/v1/titles/available?type=movie|tv` (WI-5396, on
graft line `backlog-1`, not yet on GitHub `main`) returns titles with ≥1
available release, with `first_seen` and `last_verified`. It is title-level
only and is not a deletion feed. Retirement needs **slot-level** evidence, so
one new read endpoint is required (work item A below):

`GET /api/v1/slots/evidence?type=…&tmdb_id|tvdb_id=…` → per
`(season, episode)`: best available release id, `quality_profile`,
resolution, `verification_level`, `last_validated_at`, good-verdict count
and first/last good verdict time (from `events`), and `status` of every
release in the slot. Read role only.

### Arr inventory

From the Sonarr/Radarr v3 APIs (already coded in stashed `arr.go`):

- Radarr `GET /api/v3/movie` (tmdbId, monitored, hasFile, movieFile.id,
  movieFile.dateAdded, movieFile.quality, movieFile.mediaInfo resolution,
  `tags`).
- Sonarr `GET /api/v3/series` (tvdbId, `tags`), `GET /api/v3/episode?seriesId=`
  (monitored, hasFile, episodeFileId), `GET /api/v3/episodefile?seriesId=`
  (dateAdded, quality, mediaInfo).
- `GET /api/v3/tag` to resolve `keep-local` to its id.

Join key: TMDB id for movies, TVDB id + season + episode for TV.

## 2. Retirement rule

A local file is a **candidate** only when all hold:

1. Not tagged `keep-local` (series or movie), and the Arr item is not in a
   series/movie with any tag listed in `protect_tags`.
2. nzbvault has an `available` release for the exact slot, `deleted_at`
   null, `password_flag = 0`.
3. **Quality floor:** that release's resolution ≥ the local file's
   resolution (2160 > 1080 > 720 > SD; from `quality_profile` vs Arr
   `quality.quality.resolution`). Same resolution counts. No HDR/remux
   comparison in v1: a local remux or HDR file is skipped unless the
   operator lists it as acceptable (decision 3).
4. **Verification evidence**, either:
   - the release has a Good verdict at the strongest level (`downloaded` /
     full-body read), last validated ≤ 7 days ago; **or**
   - at least **N = 3** Good verdicts spread over at least **M = 14** days
     (first and last ≥ 14 days apart), the latest ≤ 7 days ago, and no bad
     verdict on this release in that window.
5. **Age on disk:** the Arr file's `dateAdded` is ≥ 21 days ago (stashed
   `DefaultMinAge`, "hot on disk, cold on stream").
6. **Settle time:** the slot has been a candidate in at least two passes
   ≥ 24 h apart (recorded in state), so one transient verdict cannot trigger
   a delete.

Candidates are ordered oldest `dateAdded` first (as stashed) and limited by
the daily cap.

**Dry-run mode** (the default, and the only mode until decision 1): a pass
computes the full plan and writes a report — every candidate, every skip with
its reason (`keep_local`, `too_new`, `below_quality`, `weak_evidence`,
`not_settled`, `daily_cap`, `no_slot_in_vault`, `arr_item_not_found`) and
the evidence for each would-be deletion. It calls no mutating Arr endpoint.
It does write the "seen as candidate" timestamps needed for settle time,
marked dry-run, so a switch to live mode does not reset the clock.

## 3. Fail-back

For each slot in phase `retired`:

- **Trigger:** nzbvault has no `available` release for the slot that meets
  the quality floor recorded at retirement (the best one turned
  `unavailable`/`deleted`/`superseded` with no qualifying replacement), for
  two consecutive passes (or 1 pass if the retired release went
  `unavailable` with missing articles). Unlike the stash, there is no Ether
  `decay_replace` queue to wait on; the grace period replaces it.
- **Action:** Sonarr `PUT /api/v3/episode/monitor {episodeIds,
  monitored:true}` then `POST /api/v3/command {name:EpisodeSearch}`;
  Radarr `PUT /api/v3/movie/{id}` with `monitored:true`, then
  `MoviesSearch`. Phase → `restoring`.
- **Close:** when the Arr item `hasFile` again, phase → `restored`, record
  kept in the tombstone log (not deleted, unlike the stash).
- **Stuck restore:** still `restoring` after 7 days → listed in the daily
  report as needing the operator; no further automatic action.
- Fail-back runs **even in dry-run and with deletion off**: it only adds
  monitoring and searches, it never deletes. (Decision 4 confirms.)

Fail-back is never capped by the deletion cap; it has its own search cap
(e.g. 50/day) to avoid flooding indexers (the wanted-feeder, WI-5361, owns
search quota).

## 4. Safety

- **`keep-local`** — any item whose series/movie carries the tag is never a
  candidate, never unmonitored, never deleted. Re-checked against the live
  Arr item immediately before each delete, not only at plan time.
- **Explicit switch** — deletion requires both `ARR_RETIRE_MODE=live` in
  config **and** a per-day arming file/flag the operator sets
  (`arr-retire arm --until <date>`); with either missing, the pass is a dry
  run. Default config is `dry-run`.
- **Daily deletion cap** — `daily_cap` default 5 for the first two weeks,
  hard maximum 100 in code. Counted per UTC day from the tombstone log,
  including partial (pending) deletions.
- **Byte cap** — optional `daily_bytes_cap` (e.g. 500 GiB) as a second
  limit.
- **Tombstone log** — append-only JSONL (and a copy in the state DB), one
  row per action: time, mode, Arr app/id, tmdb/tvdb/season/episode, local
  path, size, local quality, file `dateAdded`, the nzbvault release id,
  release name, quality, verification level, verdict count and times, and
  the rule clause that passed. Every deletion can be explained from one row.
- **Order of steps** (from the stash): record `pending` intent → unmonitor
  → `DELETE /api/v3/episodefile|moviefile/{id}` → `retired`. Idempotent and
  resumable; a 404 on delete counts as done.
- **Kill switch** — `daily_cap: -1` or mode `dry-run` stops deletions at
  once; fail-back continues.
- **No Plex calls** in v1 (the stash's PMS partial scan is dropped: the
  tool must not touch WinrarPlex; Plex picks up the stream copy through its
  own scan of the stream mount).
- **Pre-flight sanity** — a pass aborts with no deletions if nzbvault or
  either Arr API errors, if nzbvault reports fewer available slots than 80 %
  of the previous pass (mass-unavailability guard), or if the plan exceeds
  the cap by more than 10× (suspicious join).

## 5. Where it runs and what it reuses

**Runs:** a k8s CronJob in the nzbvault namespace (every 6 h), image built
from the nzbvault repo, read-only nzbvault token (role `read`), Sonarr and
Radarr API keys from Infisical via the usual secret wiring. State: a small
SQLite file on a PVC (or a table in a separate DB; not inside nzbvault's DB,
so nzbvault stays free of Arr writes). Optional `arr-retire report` prints
the last plan as Markdown for the operator.

**Reused from the stash** (`stash/aio-2026-12/deploy-0.3.30`), copied into
nzbvault as a new package, with the `aiolib` imports removed:

| Stash piece | Reuse |
| --- | --- |
| `arr.go` `ArrClient` (`do`, `lookup`, `get`, `setMonitored`, `deleteFile`, `search`, movie raw echo on PUT) | As is, plus quality/mediaInfo and tag fields |
| `state.go` `SlotKey`, `Record`, phases `pending/retired/restoring`, `StateStore`, `FileState` | Keep the interface; back it with SQLite and add `restored` + settle timestamps |
| `reconciler.go` structure: fail-back first then retire, dry-run default via `DisableDryRun`, `DailyCap` and `MinAge` defaults, oldest-first sort, resume of `pending`, skip-reason report | Keep; replace the `Source` interface (aiolib) with an nzbvault evidence client |
| `reconciler_test.go` mock Arr servers | Port as the base of the new tests |
| Runbook §4 ownership tags, §5 rollout (dry run → cap 5 → raise), §6 roll-back-everything | Re-use the text in the new tool's runbook |

**Dropped:** `PMSClient`/`PMSPath`, `/webdav/ready`, `aiolib` ownership tag
logic (`ether-stream` tag), `decay_replace` queue checks.

## Sketched work items

- **A. nzbvault: slot evidence endpoint.** `GET /api/v1/slots/evidence`
  (read role) returning per-slot best available release, resolution,
  verification level, last validated, Good-verdict count and window from
  `events`. Core query + API tests + openapi. Graft `backlog-1`. (s)
- **B. arr-retire core, dry run only.** New package in nzbvault ported from
  the stash (`ArrClient`, state on SQLite, rule evaluation, skip reasons,
  tombstone/report writer), `nzbvault retire --dry-run` CLI. No delete code
  path reachable without mode `live`. Unit tests with mock Arr. (m)
- **C. Fail-back and live deletion behind the switch.** Fail-back
  (re-monitor + search, restoring/restored, search cap), live retirement
  with arming, caps, pre-flight guards, `keep-local` re-check before delete.
  Tests for every guard. (m)
- **D. Deploy as dry-run CronJob + runbook.** ops PR: CronJob, PVC, secrets
  wiring, mode `dry-run`; runbook adapted from the stashed
  `pms-consolidation-runbook.md` §4–6. Operator reads two weeks of reports
  before decision 1. (s)

## Operator decisions

1. **When may deletion go live?** Recommend: only after two weeks of
   dry-run reports reviewed by you, then `live` with `daily_cap 5` for a
   week, then 25. Alternative: stay dry-run permanently and delete by hand
   from the report.
2. **Evidence threshold.** Recommend: Good verdict at the strongest
   (`downloaded`) level within 7 days, **or** 3 Good verdicts over ≥14 days;
   plus 21 days on disk and 24 h settle. Stricter option: require both.
3. **Quality floor.** Recommend: stream resolution ≥ local resolution, and
   local remux/HDR/Dolby Vision files are never retired in v1 (treated like
   `keep-local`). Alternative: resolution-only comparison.
4. **Fail-back without approval?** Recommend: yes — re-monitor and search
   run automatically even in dry-run, since they never delete and restore
   your local copy; capped at 50 searches/day.
5. **Where it lives.** Recommend: a `nzbvault retire` subcommand run as a
   CronJob beside nzbvault (reuses its auth and deploy). Alternative: a
   separate repo/binary, if you want nzbvault to stay read-only toward the
   Arr stack.
