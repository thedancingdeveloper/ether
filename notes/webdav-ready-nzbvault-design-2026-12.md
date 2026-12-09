# Track A: `/webdav/ready` backed by nzbvault validated releases

WI-5422 · design · 2026-12-09 · status: proposal for oversight review

## 0. Summary

- **Source of truth moves to nzbvault.** Ether stops deciding *which*
  release is ready. nzbvault picks one winner per slot from its `available`
  releases and serves a **ready catalog** with exact inner-file facts. Ether
  mirrors it into memory and builds `/webdav/ready` from that mirror. A
  `PROPFIND` does no indexer, Usenet or nzbvault I/O.
- **Exact size comes from Ether's own stream planner, run in the verifier
  pipeline.** A small `ether-plan-probe` binary, built from the Ether fork
  so it uses the same `internal/stream` planner that serves the bytes, runs
  next to `nzbvault-verifier`. It reads the archive or yEnc headers of the
  first few articles and posts `media_facts` (inner name, exact size,
  container, plan kind, facts version) to nzbvault. **A release without
  facts is never listed.** There is no lazy "NZB size now, real size
  later" listing, because a size change makes rclone and Plex re-scan or
  return a size mismatch.
- **Playback is bound to the release.** Opening a ready file streams the
  exact nzbvault release and NZB sha (`PinnedRelease`, carried over from
  0.3.30 `e693b8eee`), never a re-search. If Ether's live plan size differs
  from the advertised size, it fails closed and reports the mismatch to
  nzbvault. It never serves bytes of another length.
- Every 0.3.30 aiolib invariant carries over (table in §1). None of
  aiolib's background search or validation loops come back into Ether.

## 1. Invariant checklist

Sources: 0.3.30 = `origin/ether-0.3.30-integration`; 0.3.33 =
`origin/ether-0.3.33-clean` (`3dff0cf39`, `a1c6dbbc6`, `cd210bafe`,
`41ec943f8`).

| # | aiolib learning | 0.3.30 commit | 0.3.33-clean today | Track A |
|---|---|---|---|---|
| 1 | Bounded tree: only ready releases, never the whole catalogue. Plex layout `Movies/T (Y)/T (Y).mkv`, `TV/Show/Season XX/Show - SXXEXX.mkv`, deterministic `libpath` collision names | `e693b8eee` | Kept (`buildReadyTree`, `readyGroupNames`) | Kept unchanged. Entries come from the nzbvault mirror |
| 2 | Listing does zero search, verify or fetch work; `readyCache` (15 s TTL, one rebuild at a time, errors never cached) | `e693b8eee` | Kept | Kept. `ReadyEntries` reads only the in-memory mirror. The mirror syncs in the background with ETag/304 (§3) |
| 3 | Owner-only (`readyAllowed`: owner, not delegated) | `e693b8eee` | Kept | Kept |
| 4 | **Exact file size**, never an estimate: the probed `MediaInfo.Size` of the inner video, not the NZB total | `e693b8eee`, `1c3f5ca2d` | **Regressed.** `readyPins` uses `pin.Release.Size`, the indexer/NZB size. For RAR and obfuscated releases this is not the streamed size | `media_facts.size` from the Ether planner (§2). The entry is left out without it |
| 5 | Never mass-drop entries when `ProbeFactsVersion` bumps (`decodeReadyProbeSize` accepts any positive version) | `56b3512e7` | Not needed (no probe facts) | `media_facts.facts_version` is stored. Listing needs only `size>0`, `video=true` and `facts_version>0`. A newer version **re-probes in place** and never hides the row. If a re-probe gets a *different* size, that is a mismatch (§4.4), not a silent swap |
| 6 | Revision-bound validators: strong ETag = release id + size. `Last-Modified` stable while the binding stands (pinned-at, not checked-at) | `e5af7466d`, `ce68f7625` | Kept (`readyETag`, `PinnedAt`) | ETag = `"<release_id>-<nzb_sha[:12]>-<size>"`. `Last-Modified` = `slot_since`, the time this release *won the slot*. Re-verification does not move it |
| 7 | `Accept-Ranges` and ETag on `HEAD`, RFC 9110 precondition order, strong `If-Range` | `ce68f7625`, `e5af7466d` | Kept (`readyFile`) | Kept unchanged |
| 8 | Per-file playback slot and device ID, so concurrent rclone/Plex probes don't evict active streams; mount identity kept | `22b577410`, `f6a769293` | Kept (`readyDevice` hashes `ReleaseID`) | Kept. The hash input becomes `release_id+nzb_sha`, so a re-bound slot gets a fresh session |
| 9 | Grace serving: a file streamed in the last 2 min keeps resolving after it leaves the tree (bounded to 256, credential digested). Every decay is logged | `7dee089b0` | Kept (`readyGrace`). Decay logging was dropped with aiolib | Kept. The grace entry holds the **whole binding** (release id, sha, size), so a stream that is playing finishes on the same bytes even after nzbvault re-binds the slot. A mirror diff logs every removal or re-bind with its reason (§3.5) |
| 10 | Head/tail probe cache: serve small ranged GETs (Plex/ffprobe header and `moov`/cues reads) from cached windows without opening Usenet; cached stream metadata | `1c3f5ca2d` | Not present | Phase 2 (§2.4). Ether caches head/tail windows **on first play** in its blobcache, keyed by `nzb_sha`. A cold Plex scan reads only PROPFIND and size, so it does not need them |
| 11 | Exact-release binding: `PlanRequest.PinnedRelease` → `ClientCaps.PinnedReadyRelease` → `resolvePinnedValidated`, with no substitute and slot checks | `e693b8eee` | Partial: through owner pins (`core.IsOwnerPinnedRelease`), with strict pins only | `PinnedRelease` restored. The resolver gets the NZB **by sha** from nzbvault, checks the slot, and never falls back to search (§4) |
| 12 | Durable NZBs; startup heals ready rows whose NZB was evicted | `18041ce10` | n/a | nzbvault stores NZBs durably (`nzb_blobs`, immutable `release_nzbs`). Ether keeps a sha-keyed local NZB cache. On a miss it fetches `GET /releases/{id}/nzb?sha=`. No NZB, no listing: the mirror keeps only rows with `current_nzb_sha` |
| 13 | OTel spans on the ready routing, the lazy playback waits and the prepare flight | `999d0a3ae`, `5c6df6a61` | Kept (`startWebDAVSpan`, `trace.go`) | Kept. New spans: `webdav.ready.mirror.sync` and `webdav.ready.bind` (with release id, sha prefix and size-match attributes) |
| 14 | Health trust: a fresh Health Hub `ok` (content key, ≤6 h) plus a 3-article live sample replaces the full STAT spread. Any miss falls back to the full check | — | `a1c6dbbc6`, `cd210bafe` | Kept on the open path (§4.2). nzbvault `available` is an extra positive signal. It never replaces the live check |
| 15 | Playback-miss decay: stop serving and queue a replacement | `7dee089b0` (aiolib `decayValidated`) | Via pin status `PinUnhealthy` | Ether **reports** to nzbvault (`POST /ready/feedback`) and drops the entry from its mirror at once. nzbvault sets `next_check_at` (WI-5402 path), and its slot winner moves on. Ether does no search and queues no replacement |
| 16 | keep-local / Arr-owned titles are not exposed | `e693b8eee` (`ExposeOverWebDAV`) | n/a | nzbvault catalog filter `exclude_ether_present=1` is optional (operator decision D3) |

## 2. Exact inner file size and RAR releases

### 2.1 The problem

`releases.size_bytes` and `nzb_blobs.size_bytes` are NZB totals. They
include par2, nfo, sample and RAR overhead. The byte length Ether streams
is `stream.plan.size`: for a stored RAR set it is the unpacked size of the
main video member; for a direct release it is the sum of the yEnc `size=`
of that file. nested, obfuscated and ISO plans differ again. rclone VFS
caches the PROPFIND size. If the stream then ends early or late, rclone
reports EIO or a short read, Plex marks the file corrupt, and a later size
change makes Plex re-analyse or drop the item.

### 2.2 Options

| Option | Plex/rclone behaviour | Cost | Risk |
|---|---|---|---|
| (a) Probe inner name and size in the verifier pipeline, store on nzbvault, list only when known | Exact from the first PROPFIND. Never flaps | A few articles per release (archive headers), done once per NZB sha | Divergence if the prober is not Ether's planner |
| (b) List direct releases right away; lazy-probe RAR on first open | RAR entries show the wrong size, or are missing until opened. Size changes cause re-scans or 416s | Moves Usenet I/O into the Plex scan path or an Ether background loop | High. This is the failure aiolib's `56b3512e7` fixed |
| (c) Hybrid: (a) for everything, plus a live check on open | Same as (a), and fails closed on a mismatch | (a) + the plan Ether builds anyway | Lowest |

### 2.3 Recommendation: (c), with the prober built from Ether's code

1. **`ether-plan-probe`** (new `cmd/` in the fork, `ether-0.3.33-clean`).
   It reads an NZB on stdin and Usenet provider config from a file, calls
   `stream.Engine.OpenForProbe` (the same planner `Open` uses), and prints
   JSON:
   ```json
   {"facts_version": 1, "planner": "ether-0.3.33-<sha12>",
    "kind": "direct|rar_store|nested|iso|encrypted|unplayable",
    "inner_name": "Movie.2019.1080p.mkv", "container": "mkv",
    "size": 8123456789, "video": true,
    "head_sha256": "<sha of first 64 KiB>", "articles_read": 4}
   ```
   It does no ffprobe and reads no codecs: only the plan. That is a few
   articles (the first volume's header segment for each RAR volume, or the
   first yEnc header). Compressed or solid archives, `encrypted` without a
   known password, and plans without video give `kind=unplayable`. They are
   never listed.
2. The **verifier bridge** (`nzbvault/internal/verify/wd1`) runs it after a
   good verdict, and again when `facts_version` or the planner major
   changes. It posts the result with the release's current sha. The bridge
   already holds provider credentials and downloads articles, so it adds no
   new Usenet principal.
3. **nzbvault stores facts per NZB, not per release** (the same articles
   give the same plan): new table `nzb_media_facts(sha256 PK → nzb_blobs,
   facts_version, planner, kind, inner_name, container, size, video,
   head_sha256, probed_at)`. Duplicates of the same article set
   (`articles_sha256`) inherit it, as with the verdict rules.
4. **Ether verifies on open** (§4.3). The planner runs anyway to stream. If
   `plan.size != advertised size`, Ether fails closed and posts feedback
   `size_mismatch`.

Why not probe inside nzbvault in its own code: nzbvault would need a
second RAR, nested, obfuscation and ISO planner that has to agree
byte-for-byte with Ether's. One planner removes that class of bug. The
planner version is recorded, so a planner change that alters sizes can be
detected and re-probed.

### 2.4 Head/tail windows (phase 2)

Not needed for a correct listing. Plex's scanner reads the container
header and the index (the mkv cues at the tail, the mp4 `moov`). Today
those reads go through the lazy path, with one Usenet open per file per
scan. Phase 2: on the **first real open**, Ether saves the first and last
4 MiB windows in its blobcache under `ready-ht:<nzb_sha>` (the
`readyCached` logic from `1c3f5ca2d`, with `maxCachedRange`). Later small
ranged GETs inside those windows are served locally. This is not a
background loop: it only keeps bytes Ether has already fetched for a
request.

## 3. Ready catalog contract (nzbvault → Ether)

### 3.1 Endpoint

`GET /api/v1/ready?type=movie|tv&cursor=&limit=` (read token; max 2000),
plus `GET /api/v1/ready/changes?since=<seq>`.
`/titles/available` stays as it is for the `nzbvault-lists` plugin.

Item:
```json
{"slot": "movie:tmdb:603" | "tv:tvdb:81189:s01e02",
 "title_id": "01J…", "type": "movie", "tmdb_id": 603, "imdb_id": "tt0133093",
 "tvdb_id": null, "title": "The Matrix", "year": 1999,
 "season": 0, "episode": 0,
 "release_id": "01J…", "nzb_sha256": "…64hex…",
 "inner_name": "…mkv", "container": "mkv", "size": 8123456789,
 "facts_version": 1, "slot_since": 1765280000, "binding_rev": 3}
```
Rows are ordered by `slot`. The cursor is opaque (the last slot).

### 3.2 Slot winner (deterministic and sticky)

A row is a candidate when `status='available'`, `deleted_at IS NULL`,
`password_flag=0`, `current_nzb_sha` is set, its `nzb_media_facts` has
`video=1`, `kind<>'unplayable'` and `size>0`, and the title has the right
id (`tmdb_id` for movies; `tvdb_id`, else `tmdb_id`, for TV, with `episode>0`).

**Stickiness first:** the current winner (table `ready_slots(slot PK,
release_id, nzb_sha, size, slot_since, binding_rev)`) keeps the slot while
it is still a candidate. A better release appearing does **not** displace
it, because a displacement changes size and ETag and makes Plex re-analyse
the file and can reset watch state.

A new winner is picked only when there is no winner yet or the winner
stops being a candidate. The order is:
1. quality rank (`quality_profile` order: 2160p > 1080p > 720p > other;
   operator decision D1);
2. higher `verification_level` and a more recent `last_validated_at` bucket
   (day granularity);
3. smaller `missing_articles` + `corrupt_articles` (0 in practice);
4. lower `release_id` (ULID: older first). Total order, no ties.

Selection runs in nzbvault on a verdict, facts, status or feedback change
for the affected slot (trigger-free; done in the `ApplyVerdict`/facts
transaction). It never runs on read. Every change bumps `binding_rev` and
appends an `events` row (`entity='release'`, `action='ready_bind'` or
`'ready_unbind'`, diff with the old and new release and the reason).

### 3.3 ETag / 304 / deltas

- A page's ETag is a hash of the page body (same pattern as
  `/titles/available`). Ether sends `If-None-Match` and gets 304.
- A collection-level `ready_seq` (max events id among `ready_*` events) is
  returned as the `X-Ready-Seq` header. `/ready/changes?since=` returns the
  bind and unbind rows after it (≤ 2000; `410 Gone` when too old → full
  resync). Ether syncs every 60 s through `changes`, and a full resync runs
  every 6 h as a safety net.

### 3.4 Consumer in Ether: `NzbvaultReady`

`internal/app/webdav_ready_nzbvault.go` (new), which implements
`webdav.ReadyLibrary` and `ReadyGroupSource`:
- `mirror`: `map[slot]ReadyBinding`, swapped atomically. Filled by one
  syncer goroutine that is HTTP-only to nzbvault and does no Usenet I/O.
  It is persisted to a small JSON file in the data dir, so a restart lists
  at once and never shows an empty tree while nzbvault is unreachable.
  **If nzbvault is down, the last mirror stays served** (never cleared on
  an error).
- `ReadyEntries` maps a binding to `ReadyEntry` through the cached catalogue
  (`catalog.CachedGetMany` on the tmdb/tvdb key). Unknown keys are skipped
  and counted (metric `ready_unmapped`), and never fetched in a PROPFIND.
  A mapping-warm step in the syncer uses the normal catalogue fetch,
  rate-limited (metadata only, not indexer).
- `ReadyEntry` gains `NZBSHA string` and `Container string` (for the file
  extension: `.mkv`, `.mp4`, …).
- **Composition:** `PinnedReady` stays. An owner pin overrides the
  nzbvault binding for the same item, but only a strict, healthy pin with
  plan-derived size (row 4). The pin path also needs the real size: a pin
  size is accepted only once a play has recorded the plan size
  (`Release.PlanSize`). Until then the nzbvault entry is used.
- Feature flag `ETHER_READY_SOURCE=pins|nzbvault|both` (default `pins`, so
  nothing changes until it is switched on).

### 3.5 Decay and change logging

Each mirror diff logs one line per removed or re-bound slot: slot, old and
new release, sizes, nzbvault reason and `binding_rev`. This replaces the
aiolib decay log (`7dee089b0`).

## 4. Playback binding

### 4.1 Path

`readyStream(e)` → `streamItem(..., e.Item, PinnedRelease=e.ReleaseID+"@"+e.NZBSHA)`
→ the broker sets `ClientCaps.PinnedReadyRelease` → resolver
`resolvePinnedNzbvault`:
1. Check the binding is still in the mirror **or** in grace for this
   viewer and path (the grace entry carries the binding).
2. Load the NZB by sha: from the local sha cache, else
   `GET /api/v1/releases/{id}/nzb?sha=` (with a sha check on receipt).
3. Return a `Resolution{Release{ID, Size: e.Size}, NZB}` with **no search
   and no substitute**. Any failure returns 503 to WebDAV. It never falls
   back to normal ranking, which could choose different bytes.

### 4.2 Health

On open, the 0.3.33 path is unchanged: hub `ok` (fresh, content key) →
3-article cheap sample (first, middle and last article of the main video),
otherwise the full STAT spread. nzbvault `available` alone does not count
as hub `ok`: it is a separate system, and its verdict may be hours old. A
failed check gives 503, `POST /ready/feedback {release_id, sha,
reason:"health"}`, removal from the mirror, and keeps the grace entry for
viewers already playing.

### 4.3 Size guard

After the plan is built, `plan.size` must equal `e.Size`. If it does not:
503, feedback `size_mismatch` (with both sizes and the planner version),
and removal from the mirror. nzbvault then marks those facts `stale` and
re-probes. It never streams a length other than the one advertised. A
range request is clamped to the advertised size by `parseRange`.

### 4.4 Re-bind while playing

nzbvault may re-bind a slot mid-play. The tree shows the new size and ETag
on the next cache refresh. A viewer already playing keeps its grace entry
(old binding, old sha) for up to 2 min after its last request, so its
range requests finish on the same bytes. `If-Range` with the old ETag no
longer matches the new tree entry, so rclone re-reads the file cleanly
instead of mixing bytes from two releases.

## 5. Layout

- Unchanged from `3dff0cf39`: `Movies/Title (Year)/Title (Year).<ext>`,
  `TV/Show (Year)/Season 01/Show (Year) - S01E02.<ext>`. `<ext>` comes
  from `container` (default `mkv`).
- Specials go to `Season 00` (nzbvault `season=0, episode>0` for tv).
  Multi-episode releases (S01E01E02) are bound to the **first** episode
  slot only in phase 1, and the file name stays `S01E01`. Plex reads it as
  one episode. The proper `S01E01-E02` naming is deferred (decision D2).
- Names are made safe with `libpath.Safe` and collision handling as today.
  Names come from Ether's catalogue (TMDB titles), not from nzbvault
  `titles.name`, so they match the names Plex's agent gives. The
  nzbvault name is used only when the catalogue mapping is missing, and
  then the entry is skipped (not listed with a provisional name that would
  later be renamed).
- Library groups (`ReadyGroupSource`) are kept: the nzbvault-lists library
  (`41ec943f8`) is a catalogue library with sources, so it already appears
  as its own folder. No per-source folders otherwise.

## 6. Implementation split

Order matters: facts must exist before Ether can list anything.

**nzbvault**
1. **NV-1 `nzb_media_facts` table + `POST /api/v1/verifier/facts`**
   (verifier capability, sha must be current, duplicates inherit). AC:
   migration 0012; facts are visible on `GET /releases/{id}`; a stale-sha
   post gets 409.
2. **NV-2 slot binding (`ready_slots`) + sticky winner** in the verdict,
   facts and status transactions, with `ready_bind`/`ready_unbind` events.
   AC: table tests for determinism (shuffled insert order gives the same
   winner), stickiness (a better release does not displace the winner) and
   unbind on unavailable.
3. **NV-3 `GET /ready` + `/ready/changes` + `POST /ready/feedback`**.
   AC: 304 on an unchanged page; 410 on an old seq; feedback sets
   `next_check_at`, and `size_mismatch` marks facts stale.
4. **NV-4 bridge runs `ether-plan-probe`** after good verdicts and stale
   facts (needs E-1's image). AC: facts posted for direct and RAR-store
   testdata NZBs (`testdata/ether-f1dc08f`).

**Ether (`ether-0.3.33-clean`, `wi-<n>-*` branches)**
1. **E-1 `cmd/ether-plan-probe`** around `Engine.OpenForProbe`. AC: on the
   fixture NZBs its size equals `source.Size()` from `Engine.Open`;
   unit-tested plan kinds; released as a small image.
2. **E-2 `NzbvaultReady` mirror + syncer + persisted snapshot**, flag
   `ETHER_READY_SOURCE`. AC: PROPFIND makes zero outbound calls (test with
   a failing transport); the mirror survives an nzbvault outage and a
   restart.
3. **E-3 `PinnedRelease` binding restore + size guard + feedback**
   (port of the `e693b8eee` resolver and broker pieces). AC: a mismatched
   plan size gives 503 plus feedback; no search is called (fake resolver
   asserts it).
4. **E-4 grace carries the binding; `readyDevice` hashes release+sha; ETag
   includes the sha prefix.** AC: a re-bind mid-play keeps old bytes for a
   grace viewer; a new viewer gets the new ETag.
5. **E-5 fix row 4 for pins:** list a pin only with the plan-derived size.
   AC: a RAR pin whose release size ≠ plan size is not listed until played.
6. **E-6 (phase 2) head/tail window cache on first open.** AC: a second
   Plex-style tail read makes no Usenet fetch.

**ops**
1. **OPS-1** nzbvault read token for Ether (`NZBVAULT_READY_TOKEN`) in
   Infisical, plus an agent-auth/env line; Ether env `ETHER_READY_SOURCE`
   and `ETHER_NZBVAULT_URL`.
2. **OPS-2** add the `ether-plan-probe` image to the verifier pod; it uses
   the provider config the bridge already has.
3. **OPS-3** rclone mount flags for the Plex host stay as they are
   (`--vfs-cache-mode full`, dir-cache ≥ the 60 s sync). Documented only,
   with no change to WinrarPlex by workers.

### Operator decisions

- **D1 Quality rank for slot winners:** recommend 2160p first, for Plex
  direct-play clients that can play it. The alternative is 1080p first for
  remote bandwidth.
- **D2 Multi-episode releases:** recommend binding the first episode only
  in phase 1. The alternative is to leave them out.
- **D3 Arr/keep-local overlap:** recommend listing every slot (Plex shows
  duplicates only if both libraries are mounted). The alternative is an
  nzbvault filter on `ether_present`.
- **D4 Running the planner in the verifier pod** (a new Ether-built image
  there): recommended. The alternative, nzbvault's own RAR parser, carries
  the divergence risk in §2.3.

## 7. Explicitly not done

- No indexer search, RSS, validation loop or replacement queue in Ether.
  All of that stays in nzbvault and its verifier.
- No lazy listing with estimated sizes.
- No mass removal on version bumps. Re-probing happens in place in nzbvault.
