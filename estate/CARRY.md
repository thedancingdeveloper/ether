# Upstream-carry ledger

Every fork commit we run that upstream (`braedonsaunders/ether`) does not have yet. `estate/ether-align` reads this file: each table row is matched against deployed commits by the git SHA column (7+ chars; several may be comma-separated) or by the subject text, and the "Upstream PR" column is looked up live with `gh pr view`. Keep one row per line and keep the table header row.

## Active commits on `ether-0.3.33-clean` (base `v0.3.33` / `ba88bfb4a`)

| WI | Git SHA | Subject | Could go upstream | Status | Drop-when |
| --- | --- | --- | --- | --- | --- |
| WI-5366 (C1) | `9468a6848` | Document the fork's clean branch, carry rule and deploy process for agents (`AGENTS.md`) | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5367 (C2) | `07318bbf6` | Accept episode subtitles after VOSTFR/DOCU tags, drop-and series repeats and near-identical titles | yes (candidate issue, #1187 format) | landed on `ether-0.3.33-clean` | merged in a release |
| WI-5368 (C3) | `0f4088248` | Add newznab request duration metric (`ether_newznab_request_duration_seconds`) | yes | landed on `ether-0.3.33-clean` | merged in a release |
| WI-5368 (C3) | `59c4f928c` | Add Usenet STAT spans and metrics | yes | landed on `ether-0.3.33-clean` | merged in a release |
| WI-5382 (T2a) | `a1c6dbbc6` | Return a fresh positive hub verdict for content keys (`CheckNZBVerdict`) | yes (proposal E4 / WI-5378) | landed on `ether-0.3.33-clean` | merged in a release |
| WI-5383 (T2b) | `cd210bafe` | Let a fresh hub ok verdict replace the full health sample (3-article cheap live sample) | yes (proposal E4 / WI-5378) | landed on `ether-0.3.33-clean` | merged in a release |
| WI-5366 (C1) | `2d621222c` | Add fork `CLAUDE.md` pointing to `@AGENTS.md` | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5400 | `3dff0cf39` | Serve a WebDAV /ready tree of owner-pinned releases | no (stand-in for #1157) | landed on `ether-0.3.33-clean` | upstream #1157 or stock replacement ships |
| WI-5398 | `41ec943f8` | Add nzbvault-lists hosted list source plugin | no (estate-specific) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5427 (E-1) | `af2a6d959` | Add ether-plan-probe CLI for exact WebDAV stream media facts | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5428 (W-B4) | `91eafc5cb` | Add read-only wanted export API for nzbvault feeder | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5431 (E-5) | `b86189a9d` | Require exact plan size for owner-pinned WebDAV ready entries | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5435 (E-2) | `f7aca4821` | Add nzbvault ready mirror and ETHER_READY_SOURCE composition for WebDAV | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5438 (E-4) | `b39dba132` | Align ready mirror with NV-3 changes feed, warm catalogue in syncer, and key ready ETag and device on NZB sha | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |
| WI-5440 (E-3) | `b16609519` | Bind WebDAV ready playback to the exact nzbvault NZB and fail closed | no (fork-only) | landed on `ether-0.3.33-clean` | never (fork-only) |

Also added to legacy `ether-0.3.30-integration` (interim rollback line only; drop on cutover):
- WI-5363 (X1): `9ba7c531c` — Add `ETHER_AIOLIB_BACKGROUND` flag to pause library background loops (could go upstream: no, interim 0.3.30 switch).

## Carry list for the clean branch

Classified against upstream tag `v0.3.33` (WI-5349, 2026-12-09). Only these rows go onto the clean branch (C1). Every other row is `drop`, `superseded` or `stash` (see the Disposition column below).

| # | Git SHA | What | Files | Depends on aiolib? |
| --- | --- | --- | --- | --- |
| 1 | ba78f9d83 | releaseparse: no false episode-title rejections from streaming tags, repeated show titles, near-identical subtitles | `internal/releaseparse/episode_title.go`, `episode_title_test.go`, `internal/playback/release_identity_test.go` | No. Upstream rewrote `episode_title.go` in 5c8de2827 (#1187), so re-apply by hand onto that code, not a plain cherry-pick. |
| 2 | c042465dc | releaseparse: NORDIC/VOSTFR/DOCU tags and numeric tails count as no episode title | `internal/releaseparse/episode_title.go`, `episode_title_test.go` | No. Same rewrite caveat as row 1 (no `NORDIC` in v0.3.33). |
| 3 | 999d0a3ae | trace the WebDAV ready and lazy playback path and its waits | `internal/sessions/lazy.go`, `lazy_trace.go`, `lazy_trace_test.go`, `broker.go`, `internal/playback/playback.go`, `preresolve.go`, `wait_trace.go`, `internal/frontends/webdav/files.go`, `trace.go`, `ready.go` | Partly: the `internal/frontends/webdav/ready.go` hunks belong to the aiolib `/webdav/ready` tree (#1157, not in v0.3.33). Drop those hunks; the rest applies. Cannot be cherry-picked as is. |
| 4 | 5c6df6a61 | trace the playback prepare flight and the WebDAV ready routing | `internal/playback/failover.go`, `kind.go`, `playback.go`, `prepare_trace.go`, `prepare_trace_test.go`, `internal/sessions/lazy.go`, `internal/frontends/webdav/ready.go` | Partly: same `ready.go` caveat as row 3. Cannot be cherry-picked as is. |
| 5 | 54286bf6a, 5355e43e8, 7eeb9bab3 (newznab + usenet parts only) | newznab search and Usenet STAT metrics and spans (WI-5215) | `internal/newznab/telemetry.go`, `telemetry_test.go`, `client.go`; `internal/usenet/stat_telemetry.go`, `stat_telemetry_test.go`, `fetcher.go`, `pool.go`, `telemetry.go`; `internal/telemetry/instruments.go`, `telemetrytest/telemetrytest.go` | Partly: drop `internal/aiolib/telemetry*.go`, `queue.go`, `validator.go`. Cannot be cherry-picked as is; split out the non-aiolib files and rebase onto upstream `internal/usenet/telemetry.go` (78a38a733). |
| 6 | 5cee90b30, 816cab474 | newznab `DefaultMaxPerHost` 12, Prowlarr adaptive floor 60 s, HTTP timeout 120 s | `internal/newznab/host_limit.go`, `breaker.go`, `client.go` | No. v0.3.33 still has `DefaultMaxPerHost = 8` and `prowlarrHTTPTimeout = 60s`; re-check against learned pacing (72a5a8515) when applying. |
| 7 | eddb0c426 | fork `AGENTS.md` / `CLAUDE.md` | `AGENTS.md`, `CLAUDE.md` | No. Fork-only. |

Not carried although listed as candidates in WI-5349:

- 64143f19a (identity-rejection clause log): `superseded`. v0.3.33 logs the rejection reason itself (`internal/playback/release_identity.go:134`, `releaseIdentityRejection`, from 5c8de2827). The fork's span attribute `playback.release_identity_reason` is not upstream; re-add only if wanted.
- acecfe1a4, a3a4bb564 (route-shape redaction): `drop`. `routeShape` and `routeShapeMounts` are in v0.3.33 unchanged (d796eed1f); upstream then exports an even narrower `traceRoute` label.

Related closed upstream PRs read for this pass: #578 (yenc `=ypart` extents) was folded into upstream c523cd7e1, in v0.3.33; #994 (public port with remote access off) shipped in v0.3.28. Neither maps to a row here.

## Disposition key

- `drop: upstream has it` — the change is in `v0.3.33`; the upstream commit is cited.
- `superseded` — upstream solved it differently; the upstream commit is cited.
- `stash` — part of the declined AIO stack (aiolib, arrreconcile, plugin aiolib RPCs, AIO web UI, Plex library-only; see A1). Kept on `stash/aio-2026-12/*` tags.
- `carry` — not in `v0.3.33` and not declined; listed above.

How to edit:
- Changeset: the graft backlog-2 changeset ID (oldest first), or a PR number for the earlier carried PRs.
- Git SHA: the commit on ether-0.3.30-integration (filled by WI-5200 from `git log 56b3512e7..a3a4bb5640c5`, matched by subject).
- Upstream PR: `#NNNN`, `prNN` for a held fork branch not yet proposed, or `-`.
- Status is a hint only; the live PR state is authoritative.
- Drop-when: the condition after which the row goes away on the next rebase onto an upstream release.

## Graft backlog-2 changesets (oldest first)

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when | Disposition |
| --- | --- | --- | --- | --- | --- | --- |
| c4a77bd9b11d9 | bfb005952 | usenet body-fetch log fields | #1189 (pr/37) | shipped in v0.3.32 | merged in a release | drop: upstream has it (e83b7cbff, v0.3.32) |
| cdd92e442e922 | 74d66194b | telemetry package | #1193 (pr/41) | merged, v0.3.32 | merged in a release | drop: upstream has it (9f10d43e0, c83539a97, v0.3.32) |
| c921f3e25f7ee | ef590ddaf | usenet tracing + per-provider metrics | pr/43 | in v0.3.33 | proposed upstream and merged, or abandoned | drop: upstream has it (78a38a733, v0.3.33) |
| c505eb7ba379f | 73728e5e4 | HTTP spans + trace-id logs | pr/42 | shipped in v0.3.32 (d796eed1f) | drop on rebase to v0.3.32 | drop: upstream has it (d796eed1f, v0.3.32) |
| c3efe8a9a2bff | 7df3cee5f | viewer capacity 503 + prune expired | #1191 (pr/39) | shipped in v0.3.32 | merged in a release | drop: upstream has it (e2ca2cae9, v0.3.32) |
| cf7b0418af62d | 999d0a3ae | ready/lazy path tracing | - | not sliced yet | slice and propose, or abandon | carry (minus aiolib `webdav/ready.go` hunks) |
| cf840d74b3524 | 5c6df6a61 | prepare-flight tracing | - | not sliced yet | slice and propose, or abandon | carry (minus aiolib `webdav/ready.go` hunks) |
| c7b10146cf3e8 | 34e40150a | STAT pipelines cap 16 + shallow live fan-out | #1190 (pr/38) | shipped in v0.3.32 | merged in a release | drop: upstream has it (ed92720d6, v0.3.32) |
| cefd5481941c6 | fe1f1cdf8 | pinned ready releases from validated store | pr/45 | held, not proposed | proposed upstream and merged, or abandoned | stash (aiolib fast path) |
| ce679a91da1e0 | 9fb9bcb88 | WebDAV prepare bound 503 | #1192 (pr/40) | shipped in v0.3.32 | merged in a release | drop: upstream has it (cd47762d3, ff0b7d721, v0.3.32) |
| cb3d4e2cc0c28 | d5549e2f2 | breaker trips after 3 read timeouts | #1190 (pr/38) | shipped in v0.3.32 | merged in a release | drop: upstream has it (469daf948, 2d27d2680, v0.3.32) |
| c5bcb19b66bbf | 4f2eedfc8 | skip live health sample for validated auto plays | pr/45 | held, not proposed | proposed upstream and merged, or abandoned | stash (aiolib fast path) |
| c067793f0803b | 64143f19a | log identity-rejection clause | #1187 | issue #1187 shipped in v0.3.32 | drop on next upstream release | superseded (5c8de2827 logs the rejection reason, v0.3.32) |
| c0fbd28e3a55f | 84cfbb561 | expired delivery grants + capacity domain names | #1191 (pr/39) | shipped in v0.3.32 | merged in a release | drop: upstream has it (a1b8115ae, v0.3.32) |
| c8e0dc7e6e31a | daec80bec | WebDAV delivery grants 2 min | #1191 (pr/39) | shipped in v0.3.32 | merged in a release | drop: upstream has it (46d140e5e, v0.3.32) |
| c030f7fe5fae4 | ba78f9d83 | episode-title matcher fixes | #1187 | issue #1187 shipped in v0.3.32 | drop on next upstream release | carry (re-apply onto 5c8de2827) |
| c6fa1454444da | c042465dc | NORDIC/VOSTFR/DOCU + numeric tails | #1187 | issue #1187 shipped in v0.3.32 | drop on next upstream release | carry (re-apply onto 5c8de2827) |
| c9e06796e1924 | 7dee089b0 | ready-file grace + decay logging | pr/46 | held, needs #1157 | #1157 merged, then propose; or abandoned | stash (aiolib, `/webdav/ready`) |
| c9a29309835a0 | 979923ac2 | OTLP/HTTP metric export | pr/44 | shipped in v0.3.32 (e8a602032, 7fbeafbbc) | drop on rebase to v0.3.32 | drop: upstream has it (e8a602032, 7fbeafbbc, v0.3.32) |
| c7ae9848a3f17 | ec6ff5f9f | episode-title rule port of upstream #1187 | #1187 | issue #1187 shipped in v0.3.32 | drop on next upstream release | superseded (5c8de2827, v0.3.32) |
| - | acecfe1a4, a3a4bb564 | route shape keeps credentials and free text out of telemetry labels | - | in v0.3.32 | slice and propose with pr/42, or abandon | drop: upstream has it (d796eed1f, v0.3.32; `routeShape` identical) |
| - | eddb0c426 | fork AGENTS.md (branch, deploy, upstream process) | - | fork-only | never proposed | carry (fork-only) |

## Fork PRs on ether-0.3.30-integration

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when | Disposition |
| --- | --- | --- | --- | --- | --- | --- |
| PR #7 | d20224e729a7, 4916afbd12cd | aiolib: charge indexer budget only for uncached calls and support optional indexers | #1209 (pr/47) | open upstream | merged in a release | stash |
| PR #7 | 3e657c26558a, d7c715b8fae4, 16e59649ea63 | web: add Optional indexer toggle, badge, snapshot, and locale translations | #1209 (pr/47) | open upstream | merged in a release | stash |
| PR #9 | 97b3221becca | aiolib: allow speculative NZB grabs, recover stuck jobs on startup, and bound validation timeout | #1211 (pr/48) | open upstream | merged in a release | stash |
| PR #10 | 0fd6e50cedaa | aiolib: cap default queue concurrency, defer host-busy without burning attempts, and humanize queue errors | #1211 (pr/48) | open upstream | merged in a release (note: 16/8 caps need concurrent-worker PR) | stash |
| PR #11 | fa0fd2bcc231 | web: hotlink validation queue items on /ether/activity/library to their library monitor | #1210 (pr/49) | open upstream | merged in a release | stash |
| PR #12 | c888d5509e84 | aiolib: persist ranked search candidates so retries and decay_replace reuse runner-ups before re-searching indexers | #1211 (pr/48) | open upstream | merged in a release | stash |
| PR #13 | 76200e7c027b | aiolib: wire DefaultMaxSampleArticles (256) and fast-fail hopeless PAR2 STATs | #1215 (pr/50) | open upstream | merged in a release | stash |
| PR #14 | e090fd17a9db | aiolib: stream payload STATs in Validator and early-stop once provably unrepairable | #1215 (pr/50) | open upstream | merged in a release | stash |
| WI-5213 | 3ee74afee, 7fe2594c3 | usenet: cap StatStream prefetch fanout, hold conn on sequential STAT, and recover statPipeLimit | #1224 (pr/52) | shipped in v0.3.32 | drop on rebase to v0.3.32 | drop: upstream has it (d038c347c, 058d64b0d, v0.3.32) |
| WI-5214 | 09f783c41, 29691824f | aiolib: two-stage strided STAT probe in Validator to fast-fail dead releases in 48 STATs | #1225 (pr/53) | open upstream | merged in a release | stash |
| WI-5215 | 54286bf6a, 5355e43e8, 7eeb9bab3 | otel: add metrics and spans for aiolib validation queue, Usenet STAT, and newznab searches | - | held on fork (`wi-5215-aiolib-otel`) | split & propose after #1193/#1215 land | carry (newznab + usenet parts); stash (aiolib parts) |
| WI-5217 | f5474fe65, a89ff62f8 | usenet: pool connections across equal-priority servers in StatStream while deduplicating 430s by backbone | #1228 (pr/54) | shipped in v0.3.33 | merged in a release | drop: upstream has it (452da0903, 5d2ae8bc5, v0.3.33) |
| WI-5218 | d1a568260, 3e037bb03 | aiolib: lower DefaultMaxSampleArticles to 64 (statProbeSize=32) and raise DefaultMaxValidationConcurrency to 16 | - | held on fork (`wi-5218-aiolib-sample-concurrency`) | propose upstream or tune per-deployment | stash |
| WI-5219 | 2851dd2d7, 44838847c | web: allow explicit Usenet server priority and tier-aware drag-and-drop in Sources > Usenet | #1229 (pr/55) | shipped in v0.3.33 | merged in a release | drop: upstream has it (632517533, v0.3.33) |
| - | 5cee90b30, 816cab474 | newznab: dial DefaultMaxPerHost to 12 and raise Prowlarr adaptive floor (60s) and HTTP timeout (120s) | - | fork tuning | propose upstream or make configurable | carry |
| pr/51 | 4bd5603fa, 78b34ad44 | web: prevent persistent mini scrollbars on SubtabNav tab bars | #1219 (pr/51) | merged upstream | drop on rebase to v0.3.32 | drop: upstream has it (33658b665, v0.3.32) |
| WI-5220 | 8a22050dc, c024c9ad3 | newznab: add configurable per-indexer MaxRequestsPerMinute request pacing (config, client, GUI) | #1230 (pr/56) | shipped in v0.3.33, reworked | merged in a release | superseded (72a5a8515 learned per-host pacing, 8d44ea83e; merged as 191f32ca0, v0.3.33) |
| WI-5221 | 4b212ca18, ac813f5c5 | newznab/aiolib: priority pacer, single-turn host slot, budget pre-check, and paced retry wait | #1230 (pr/56, newznab core) | newznab core shipped in v0.3.33; aiolib slice held pending #1211 | merged in a release | drop: upstream has it (newznab core: e5644803d, 191f32ca0, v0.3.33); stash (aiolib slice) |
| WI-5222 | f1dc08f0f, 6ff817a30 | aiolib/web: add POST /api/library/queue/requeue, queue_deferred count, and Retry failed button | - | held on fork (`wi-5222-queue-requeue`) | propose upstream | stash |

## Earlier carried upstream PRs

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when | Disposition |
| --- | --- | --- | --- | --- | --- | --- |
| #1054 | | aiolib: add AIO library schema, store, and pipelined STAT/PAR2 release validator | #1054 | open upstream, declined direction | merged in a release | stash |
| #1055 | 01273900d | aiolib: add budget-aware background search and validation queue worker | #1055 | open upstream, declined direction | merged in a release | stash |
| #1056 | | aiolib: add resolver fast-path, periodic re-check scheduler, and Newznab RSS upgrades | #1056 | open upstream, declined direction | merged in a release | stash |
| #1057 | | aiolib: add head/tail probe caching and serve cached probe metadata to Plex and playback | #1057 | open upstream, declined direction | merged in a release | stash |
| #1058 | | aiolib: wire AIO Library admin HTTP API, startup services, and Plex Library-only default | #1058 | open upstream, declined direction | merged in a release | stash |
| #1059 | | web: add AIO Library Add-to-Library drawer, Library status/monitor views, and All tab | #1059 | open upstream, declined direction | merged in a release | stash |
| #1060 | | web: add AIO Library interactive search drawer, Activity validation queue, budgets, and Plex Discover toggle | #1060 | open upstream, declined direction | merged in a release | stash |
| #1061 | 95421693e, 9812e3b8f, 21415fd08, 245afddbf | arr: add Sonarr and Radarr v3 library import, ongoing sync, Services cards, and Libraries view | #1061 | open upstream, declined direction | merged in a release | stash |
| #1141 | | Store indexed NZB files durably under the data dir and heal evicted ready releases | #1141 | open upstream | merged in a release | stash |
| #1154 | | Bound and paginate the AIO library activity queue | #1154 | open upstream | merged in a release | stash |
| #1157 | | webdav: add hardened /webdav/ready tree of pre-validated AIO library releases | #1157 | open upstream | merged in a release | stash |
| #1158 | | aiolib: keep managed Arr titles monitored and honour ownership tags | #1158 | open upstream | merged in a release | stash |
| #1159 | | arrreconcile: add opt-in Arr disk retirement reconciler, runbook, and E2E pipeline test | #1159 | open upstream | merged in a release | stash |
| #1160 | | plugins: add permission-gated aiolib/libraries host RPCs and read-only plugin libraries UI | #1160 | open upstream | merged in a release | stash |
| #1161 | 12c87aedc | plugins: add self-contained feed-library-sync example plugin | #1161 | open upstream | merged in a release | stash (needs the #1160 aiolib RPCs) |
| #1167 | | aiolib: resolve title and year names in validation queue activity API and UI | #1167 | open upstream | merged in a release | stash |
| #1169 | | Allow updating installed plugins in place from a .etherpkg file | #1169 | shipped in v0.3.32 | merged in a release | drop: upstream has it (e125cb0a6, v0.3.32) |
| #1170 | 27295111e, 4e295371e, 21553b1bb | aiolib: search indexers concurrently, tag queue work as background, and expose idle validation capacity | #1170 | open upstream | merged in a release | stash |
| - | ba5fe31d8, f118a9cf3 | fork integration glue: port of the concurrent QueueWorker onto the merged PR stack, and drop of a duplicate ListQueueByKey | - | fork-only | the PR stack merges upstream | stash |
