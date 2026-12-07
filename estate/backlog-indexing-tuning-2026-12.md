# AIO Library Backlog Indexing & NNTP Tuning (2026-12-07)

Reference log of root-cause findings, code/config changes, deployments, telemetry additions, and operational guardrails from the 2026-12-07 backlog-indexing investigation on `thedancingdeveloper/ether` (`ether-0.3.30-integration`).

---

## 1. Starting State (`0.3.30-e090fd17a9db`, WI-5209)

- **Deployed image:** `repo.indexarr.net/indexarr/ether:0.3.30-e090fd17a9db@sha256:41f5aeec838dac4de706df41fbd2a81fbe6278a58fbb8690d9d64a98d178a5da` ([ops#1916](https://repo.indexarr.net/indexarr/ops/pulls/1916))
- **Observed symptoms:**
  - Backlog depth: `52,811` → `51,871` over ~4h (~200–256 validated/hr — ~8.5 days to drain).
  - 5-minute `CandidateTimeout`s actually **increased** after WI-5209 (`3/hr → 8/hr → 14/hr`).
  - `/ether/activity/library` appeared to show `<20` releases indexed over 3–4h.
  - OTEL (Prometheus + Tempo) only covered HTTP, WebDAV, playback/resolve, `usenet.body`, `ether_usenet_pool_wait_seconds`, and `ether_usenet_breaker_transitions_total` — zero visibility into `aiolib` queue, `StatStream`/`statPipeLimit`, or `newznab`.

---

## 2. Root Causes Identified (Live Logs + Prometheus + Secondary Review)

A live log/Loki analysis plus an independent read-only secondary review (`ses_01M97EC4VQXNSYFB45R9S2VDEQ`, Claude Opus medium, posted on `WI-5209`) uncovered six compounding bottlenecks:

1. **Permanent one-way `statPipeLimit` ratchet (`internal/usenet/pool.go`):**
   - Two transient mid-batch read timeouts (`outcome=timeout`) permanently dropped `statPipeLimit` `64 → 16 → 1` until pod restart. Because `PriorityPrefetch` is already capped at `16`, the `16 → 1` drop was catastrophic.
2. **Goroutine storm in `Fetcher.StatStream` at `limit == 1` (`internal/usenet/fetcher.go`):**
   - With `statPipeLimit == 1`, `maxUseful = len(ids) = 256`, so `workers` expanded to the pool's entire `PrefetchMax` (~46–50 on Frugal main, 10 on `Frugal bonus`) × 8 validators = ~370 / 80 goroutines (10× above `DefaultConnectionsPerWorker = 4`).
   - Produced **2,173 `usenet: pool acquire wait` events in 8 minutes** (`p50 = 6.7s`, `p95 = 54.4s`, `max = 131.5s`).
3. **Sequential STAT re-acquired a connection every 8 IDs (`statSequentialBatchSize = 8`):**
   - A 25-ID chunk on `Frugal bonus` released and re-queued behind ~80 goroutines ~4 times (`p50 = 96–116s`, `p95 = 204–206s`, `max = 209s`).
4. **WI-5209 early-stop still checked all 256 IDs on main first (`internal/aiolib/validator.go`):**
   - `statPrimaryStream` passed all 256 sampled IDs into one `StatStream` call. Because `StatStream` walked pools sequentially and only reported misses on `lastPool`, every dead release STAT'd all 256 IDs on main and then needed 2 chunks (`≥32` misses) on `Frugal bonus`, taking **`1m42s–3m39s`** per dead candidate.
5. **Equal-priority servers were not pooled in `StatStream` (`internal/usenet/fetcher.go`):**
   - `f.route(...)` flattened `tiers` into a single slice and walked one pool at a time. When live readahead used `Frugal aunews` (15ms RTT), `StatStream` routed 100% of STATs onto higher-RTT `Frugal asnews`/`Frugal eunews` (16s chunk p95, 34–40s per healthy release).
6. **Why `/ether/activity/library` looked like `<20` indexed:**
   - The unfiltered queue table (`internal/aiolib/store.go:729`) sorts `running → queued → failed → done` (100 rows/page), so Page 1 only shows `≤16` running rows while `done` rows start around page ~520, and there is no "Recently Validated" list or throughput rate.

---

## 3. Chronological Changes & Deployments

### Wave 1 — STAT Fanout/Recovery + Two-Stage Probe + OTEL (`0.3.30-7eeb9bab3d11`)
- **Ops PR:** [indexarr/ops#1965](https://repo.indexarr.net/indexarr/ops/pulls/1965)
- **Image:** `repo.indexarr.net/indexarr/ether:0.3.30-7eeb9bab3d11@sha256:196e76e66e88b2ac4ba54b1a0edf4c84705d022ab7fb2d68f7954f509fe43639`
- **Changes:**
  - **WI-5213** (`3ee74afee` / `7fe2594c3`, upstream [braedonsaunders/ether#1224](https://github.com/braedonsaunders/ether/pull/1224)):
    - Cap `StatStream` `PriorityPrefetch` fanout at `prefetchStatFanout = 4`.
    - Hold one connection per sequential STAT chunk (`statSequential`, honoring `ctx.Err()` between STATs and single-reply breaker probes).
    - Add `statLimiter` (`internal/usenet/stat_limit.go`): require 2 stalls/5m (`64 → 16`) and 3 stalls/5m (`16 → 1`), with 10m cooldown recovery probe (`1 → 16 → 64`).
  - **WI-5214** (`09f783c41` / `29691824f`, upstream [braedonsaunders/ether#1225](https://github.com/braedonsaunders/ether/pull/1225)):
    - Two-stage strided probe (`splitStatProbe`) in `statPrimaryStream` through all pools before STATing the remainder, plus zero-found uncertain-timeout reject guard.
  - **WI-5215** (`54286bf6a` / `5355e43e8` + `7eeb9bab3`, held on `wi-5215-aiolib-otel`):
    - Prometheus metrics: `ether_aiolib_jobs_total`, `ether_aiolib_candidate_duration_seconds`, `ether_aiolib_queue_depth`, `ether_aiolib_stage_inflight`, `ether_usenet_stat_pipeline_limit`, `ether_usenet_stat_stepdown_total`, `ether_usenet_stat_chunk_duration_seconds`, `ether_usenet_stat_articles_total`, `ether_newznab_request_duration_seconds`, plus `priority` string label on `ether_usenet_pool_wait_seconds`.
    - Tempo spans: `aiolib.job → aiolib.search`, `aiolib.candidate → aiolib.validate.primary → usenet.stat.pool`.
- **Live effect:**
  - `statPipeLimit` stayed at `64` on all 5 providers (0 step-downs).
  - `pool_wait` p95 dropped **`54.4s → 0.05s–1.39s`** (~25× fewer pool waits).
  - Dead-release rejection dropped **`1m42s–3m39s → 27.8s–34.4s`** (~5× faster).
  - OTEL immediately revealed that `validate` was still **93.6%** of runtime (`fetch` 1.7%, `probe` 4.6%) because `MaxSampleArticles = 256` on 4 workers against high-RTT `asnews`/`eunews` took 34–40s per healthy release while `aunews` served `0` STATs.

### Wave 2 — Grafana Dashboard & GitOps Autosync
- **Ops PRs:** [indexarr/ops#1970](https://repo.indexarr.net/indexarr/ops/pulls/1970), [#1971](https://repo.indexarr.net/indexarr/ops/pulls/1971), [#1972](https://repo.indexarr.net/indexarr/ops/pulls/1972)
- Added **Ether — NNTP & Index Backlog** (`uid: ether-nntp-index-backlog`, folder: **Media**) combining Prometheus KPIs/histograms, Tempo TraceQL search tables, and Loki log panels.
- Enabled `automated: {prune: true, selfHeal: true}` on `clusters/estate/apps/grafanaloki.yaml`.

### Wave 3 — Equal-Priority Tier Pooling, Sample/Concurrency Tuning & Usenet Priority GUI (`0.3.30-2851dd2d7f6c`)
- **Ops PR:** [indexarr/ops#1976](https://repo.indexarr.net/indexarr/ops/pulls/1976)
- **Image:** `repo.indexarr.net/indexarr/ether:0.3.30-2851dd2d7f6c@sha256:abcc64e647bc85a147a90e9020ec8dca8f2f572eb7cda729b93eb69bf809a77b`
- **Changes (upstream PRs held for now):**
  - **WI-5217** (`f5474fe65` / `a89ff62f8`): `StatStream` walks tier-by-tier, pools connections across all healthy equal-priority providers in parallel (weighted by capacity), deduplicates `430`s by `backbone` within and across tiers, and cancels all tier chunks on early-stop.
  - **WI-5218** (`d1a568260` / `3e037bb03`): `DefaultMaxSampleArticles` `256 → 64`, `statProbeSize` `48 → 32`, `DefaultMaxValidationConcurrency` `8 → 16`, `DefaultMaxQueueConcurrency` `16 → 24`.
  - **WI-5219** (`2851dd2d7` / `44838847c`): Explicit numeric **Priority** field in **Sources → Usenet**, `Priority N · Pooled` row badges, and tier-aware drag-and-drop / reorder (no longer renumbering servers to `0..N-1`).
- **Live config update:** All 4 Frugal main servers (`aunews`, `asnews`, `eunews`, `news.frugalusenet.com`) set to `priority: 0`, `backfill: false`, `backbone: "frugal"`; `Frugal bonus` at `priority: 4`, `backfill: true`.
- **Live effect:**
  - `Frugal aunews` STATs jumped **`0/s → 5.8/s`** alongside `asnews` (`5.5/s`), `eunews` (`1.3/s`), `news.frugalusenet.com` (`1.1/s`).
  - **Validated/hr jumped `~171/hr → ~760/hr` (~4.5×)**, validate p50 dropped `46.1s → 27.8s` (healthy down to `10.6s–14.9s`), and validation dropped to `10/16` in-flight with `awaiting_validation = 0` — **NNTP was no longer the bottleneck**.

### Wave 4 — Prowlarr Per-Host Pacing, Timeouts & Scrollbar Fix (`0.3.30-5cee90b30bcf` → `0.3.30-4bd5603fa99d`)
- **Ops PRs:** [indexarr/ops#1977](https://repo.indexarr.net/indexarr/ops/pulls/1977) (`5cee90b30bcf`), [indexarr/ops#1978](https://repo.indexarr.net/indexarr/ops/pulls/1978) (`4bd5603fa99d`)
- **Current Image:** `repo.indexarr.net/indexarr/ether:0.3.30-4bd5603fa99d@sha256:d409cc0da8bdc10dc0102902f2686ea6b7ea448e88a3138120ede2da4c762f0a`
- **Findings & Changes:**
  - With NNTP unblocked, `DefaultMaxPerHost = 8` (background ceiling 7) caused ~500/min `host_busy` deferrals against Prowlarr (Prowlarr pod itself was idle at `16m` CPU / `184Mi` RAM).
  - Bumping `DefaultMaxPerHost` to `24` (`5cee90b30`) eliminated `host_busy` (`500/min → 0`), **but** revealed two Prowlarr/indexer realities:
    1. Prowlarr's internal `RateLimitService` queues ~1 req/2s per indexer, making Ether's HTTP calls to Prowlarr take 12–22s each (while Prowlarr's UI only measures the 1–2s upstream leg). Multi-fallback queries (`TVDbId → TmdbId → IMDbId → Term`) therefore hit Ether's `30s` `prowlarrAdaptiveFloor` and `60s` `prowlarrHTTPTimeout`, pausing `DrunkenSlug`.
    2. `omgwtfnzbs` enforces a **hard 300 req / 300s (1 req/s) IP rate limit with a 3600s (1h) ban** (`newznab error 102`). Unpaced bursts at `DefaultMaxPerHost = 24` exceeded that cap.
  - Final tuning (`816cab474`): dialed `DefaultMaxPerHost` to **`12`** (11 background + 1 interactive), raised `prowlarrAdaptiveFloor` **`30s → 60s`**, and raised `prowlarrHTTPTimeout` **`60s → 120s`**.
  - Cherry-picked `pr/51-subtab-nav-scrollbars` (`78b34ad44` → `4bd5603fa`, upstream [braedonsaunders/ether#1219](https://github.com/braedonsaunders/ether/pull/1219)) to fix persistent mini scrollbars on `SubtabNav` tab bars.

---

## 4. Operational Notes & Guardrails

- **Decoupling NZB search+download from validation:** Not needed while NNTP is the bottleneck; once NNTP was unblocked, the actual limiter was per-indexer rate limits (1 req/s on `omgwtfnzbs`), which decoupling cannot bypass.
- **Direct Newznab vs. Prowlarr:** Ether's native `internal/newznab/` has full parity (`/api?t=caps`, ID + season-pack + text fallbacks, 429/`Retry-After`, daily caps, 30m negative caching). Prowlarr's `/api/v1/indexer` redacts `apiKey` to `********`, so any future cutover to direct Newznab requires pasting keys manually in **Sources → Indexers** (disabled placeholder entries for `DrunkenSlug` and `omgwtfnzbs` already exist) **and** ensuring per-indexer pacing ≤1 req/s for `omgwtfnzbs`.
- **Usenet server configuration:** Keep all 4 Frugal main servers at the same `priority` (`0`) with `backbone: "frugal"` so they pool connections in parallel without duplicating `430` checks, and keep `Frugal bonus` at a higher `priority` (`4`) with `backfill: true`.

---

## 5. Open Follow-Ups

- **WI-5216** (`open`): Add a **Recently Validated** panel and **validated/hr** rate to `/ether/activity/library` (and keep `done` rows out of Page 1 of the active queue table).
- **WI-5069** (`open`, `pr/13-scoped-admin-api-keys` @ `aadb823e2`, closed upstream `#1052`): Scoped admin API keys backend + Settings UI (not carried on `ether-0.3.30-integration`).
- **Upstreaming held work:** `WI-5215` (OTEL), `WI-5217` (tier-pooled `StatStream`), `WI-5218` (sample/concurrency defaults), `WI-5219` (Usenet priority GUI), and `816cab474` (Prowlarr pacing/timeouts) remain held on the fork until ready to propose upstream.
