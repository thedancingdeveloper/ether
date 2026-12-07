# Upstream-carry ledger

Every fork commit we run that upstream (`braedonsaunders/ether`) does not have yet. `estate/ether-align` reads this file: each table row is matched against deployed commits by the git SHA column (7+ chars; several may be comma-separated) or by the subject text, and the "Upstream PR" column is looked up live with `gh pr view`. Keep one row per line and keep the table header row.

How to edit:
- Changeset: the graft backlog-2 changeset ID (oldest first), or a PR number for the earlier carried PRs.
- Git SHA: the commit on ether-0.3.30-integration (filled by WI-5200 from `git log 56b3512e7..a3a4bb5640c5`, matched by subject).
- Upstream PR: `#NNNN`, `prNN` for a held fork branch not yet proposed, or `-`.
- Status is a hint only; the live PR state is authoritative.
- Drop-when: the condition after which the row goes away on the next rebase onto an upstream release.

## Graft backlog-2 changesets (oldest first)

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when |
| --- | --- | --- | --- | --- | --- |
| c4a77bd9b11d9 | bfb005952 | usenet body-fetch log fields | #1189 (pr/37) | open upstream | merged in a release |
| cdd92e442e922 | 74d66194b | telemetry package | #1193 (pr/41) | open upstream | merged in a release |
| c921f3e25f7ee | ef590ddaf | usenet tracing + per-provider metrics | pr/43 | held, not proposed | proposed upstream and merged, or abandoned |
| c505eb7ba379f | 73728e5e4 | HTTP spans + trace-id logs | pr/42 | held, not proposed | proposed upstream and merged, or abandoned |
| c3efe8a9a2bff | 7df3cee5f | viewer capacity 503 + prune expired | #1191 (pr/39) | open upstream | merged in a release |
| cf7b0418af62d | 999d0a3ae | ready/lazy path tracing | - | not sliced yet | slice and propose, or abandon |
| cf840d74b3524 | 5c6df6a61 | prepare-flight tracing | - | not sliced yet | slice and propose, or abandon |
| c7b10146cf3e8 | 34e40150a | STAT pipelines cap 16 + shallow live fan-out | #1190 (pr/38) | open upstream | merged in a release |
| cefd5481941c6 | fe1f1cdf8 | pinned ready releases from validated store | pr/45 | held, not proposed | proposed upstream and merged, or abandoned |
| ce679a91da1e0 | 9fb9bcb88 | WebDAV prepare bound 503 | #1192 (pr/40) | open upstream | merged in a release |
| cb3d4e2cc0c28 | d5549e2f2 | breaker trips after 3 read timeouts | #1190 (pr/38) | open upstream | merged in a release |
| c5bcb19b66bbf | 4f2eedfc8 | skip live health sample for validated auto plays | pr/45 | held, not proposed | proposed upstream and merged, or abandoned |
| c067793f0803b | 64143f19a | log identity-rejection clause | #1187 | upstream implementing via #1187 | drop on next upstream release |
| c0fbd28e3a55f | 84cfbb561 | expired delivery grants + capacity domain names | #1191 (pr/39) | open upstream | merged in a release |
| c8e0dc7e6e31a | daec80bec | WebDAV delivery grants 2 min | #1191 (pr/39) | open upstream | merged in a release |
| c030f7fe5fae4 | ba78f9d83 | episode-title matcher fixes | #1187 | upstream implementing via #1187 | drop on next upstream release |
| c6fa1454444da | c042465dc | NORDIC/VOSTFR/DOCU + numeric tails | #1187 | upstream implementing via #1187 | drop on next upstream release |
| c9e06796e1924 | 7dee089b0 | ready-file grace + decay logging | pr/46 | held, needs #1157 | #1157 merged, then propose; or abandoned |
| c9a29309835a0 | 979923ac2 | OTLP/HTTP metric export | pr/44 | held, not proposed | proposed upstream and merged, or abandoned |
| c7ae9848a3f17 | ec6ff5f9f | episode-title rule port of upstream #1187 | #1187 | upstream implementing via #1187 | drop on next upstream release |
| - | acecfe1a4, a3a4bb564 | route shape keeps credentials and free text out of telemetry labels | - | not sliced yet | slice and propose with pr/42, or abandon |
| - | eddb0c426 | fork AGENTS.md (branch, deploy, upstream process) | - | fork-only | never proposed |

## Fork PRs on ether-0.3.30-integration

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when |
| --- | --- | --- | --- | --- | --- |
| PR #7 | d20224e729a7, 4916afbd12cd | aiolib: charge indexer budget only for uncached calls and support optional indexers | #1209 (pr/47) | open upstream | merged in a release |
| PR #7 | 3e657c26558a, d7c715b8fae4, 16e59649ea63 | web: add Optional indexer toggle, badge, snapshot, and locale translations | #1209 (pr/47) | open upstream | merged in a release |
| PR #9 | 97b3221becca | aiolib: allow speculative NZB grabs, recover stuck jobs on startup, and bound validation timeout | #1211 (pr/48) | open upstream | merged in a release |
| PR #10 | 0fd6e50cedaa | aiolib: cap default queue concurrency, defer host-busy without burning attempts, and humanize queue errors | #1211 (pr/48) | open upstream | merged in a release (note: 16/8 caps need concurrent-worker PR) |
| PR #11 | fa0fd2bcc231 | web: hotlink validation queue items on /ether/activity/library to their library monitor | #1210 (pr/49) | open upstream | merged in a release |
| PR #12 | c888d5509e84 | aiolib: persist ranked search candidates so retries and decay_replace reuse runner-ups before re-searching indexers | #1211 (pr/48) | open upstream | merged in a release |
| PR #13 | 76200e7c027b | aiolib: wire DefaultMaxSampleArticles (256) and fast-fail hopeless PAR2 STATs | #1215 (pr/50) | open upstream | merged in a release |
| PR #14 | e090fd17a9db | aiolib: stream payload STATs in Validator and early-stop once provably unrepairable | #1215 (pr/50) | open upstream | merged in a release |
| WI-5213 | 3ee74afee, 7fe2594c3 | usenet: cap StatStream prefetch fanout, hold conn on sequential STAT, and recover statPipeLimit | #1224 (pr/52) | open upstream | merged in a release |
| WI-5214 | 09f783c41, 29691824f | aiolib: two-stage strided STAT probe in Validator to fast-fail dead releases in 48 STATs | #1225 (pr/53) | open upstream | merged in a release |
| WI-5215 | 54286bf6a, 5355e43e8, 7eeb9bab3 | otel: add metrics and spans for aiolib validation queue, Usenet STAT, and newznab searches | - | held on fork (`wi-5215-aiolib-otel`) | split & propose after #1193/#1215 land |
| WI-5217 | f5474fe65, a89ff62f8 | usenet: pool connections across equal-priority servers in StatStream while deduplicating 430s by backbone | - | held on fork (`wi-5217-statstream-tier-pooling`) | propose upstream after #1224 |
| WI-5218 | d1a568260, 3e037bb03 | aiolib: lower DefaultMaxSampleArticles to 64 (statProbeSize=32) and raise DefaultMaxValidationConcurrency to 16 | - | held on fork (`wi-5218-aiolib-sample-concurrency`) | propose upstream or tune per-deployment |
| WI-5219 | 2851dd2d7, 44838847c | web: allow explicit Usenet server priority and tier-aware drag-and-drop in Sources > Usenet | - | held on fork (`wi-5219-usenet-priority-tiers`) | propose upstream alongside WI-5217 |
| - | 5cee90b30, 816cab474 | newznab: dial DefaultMaxPerHost to 12 and raise Prowlarr adaptive floor (60s) and HTTP timeout (120s) | - | fork tuning | propose upstream or make configurable |
| pr/51 | 4bd5603fa, 78b34ad44 | web: prevent persistent mini scrollbars on SubtabNav tab bars | #1219 (pr/51) | open upstream | merged in a release |
| WI-5220 | 8a22050dc, c024c9ad3 | newznab: add configurable per-indexer MaxRequestsPerMinute request pacing (config, client, GUI) | - | held on fork (`wi-5220-newznab-request-pacing`) | propose upstream alongside #1226 |
| WI-5221 | 4b212ca18, ac813f5c5 | newznab/aiolib: priority pacer, single-turn host slot, budget pre-check, and paced retry wait | - | held on fork (`wi-5221-pacer-queue-interaction`) | propose upstream alongside WI-5220 |
| WI-5222 | f1dc08f0f, 6ff817a30 | aiolib/web: add POST /api/library/queue/requeue, queue_deferred count, and Retry failed button | - | held on fork (`wi-5222-queue-requeue`) | propose upstream |

## Earlier carried upstream PRs

| Changeset | Git SHA | Subject | Upstream PR | Status | Drop-when |
| --- | --- | --- | --- | --- | --- |
| #1054 | | aiolib: add AIO library schema, store, and pipelined STAT/PAR2 release validator | #1054 | open upstream | merged in a release |
| #1055 | 01273900d | aiolib: add budget-aware background search and validation queue worker | #1055 | open upstream | merged in a release |
| #1056 | | aiolib: add resolver fast-path, periodic re-check scheduler, and Newznab RSS upgrades | #1056 | open upstream | merged in a release |
| #1057 | | aiolib: add head/tail probe caching and serve cached probe metadata to Plex and playback | #1057 | open upstream | merged in a release |
| #1058 | | aiolib: wire AIO Library admin HTTP API, startup services, and Plex Library-only default | #1058 | open upstream | merged in a release |
| #1059 | | web: add AIO Library Add-to-Library drawer, Library status/monitor views, and All tab | #1059 | open upstream | merged in a release |
| #1060 | | web: add AIO Library interactive search drawer, Activity validation queue, budgets, and Plex Discover toggle | #1060 | open upstream | merged in a release |
| #1061 | 95421693e, 9812e3b8f, 21415fd08, 245afddbf | arr: add Sonarr and Radarr v3 library import, ongoing sync, Services cards, and Libraries view | #1061 | open upstream | merged in a release |
| #1141 | | Store indexed NZB files durably under the data dir and heal evicted ready releases | #1141 | open upstream | merged in a release |
| #1154 | | Bound and paginate the AIO library activity queue | #1154 | open upstream | merged in a release |
| #1157 | | webdav: add hardened /webdav/ready tree of pre-validated AIO library releases | #1157 | open upstream | merged in a release |
| #1158 | | aiolib: keep managed Arr titles monitored and honour ownership tags | #1158 | open upstream | merged in a release |
| #1159 | | arrreconcile: add opt-in Arr disk retirement reconciler, runbook, and E2E pipeline test | #1159 | open upstream | merged in a release |
| #1160 | | plugins: add permission-gated aiolib/libraries host RPCs and read-only plugin libraries UI | #1160 | open upstream | merged in a release |
| #1161 | 12c87aedc | plugins: add self-contained feed-library-sync example plugin | #1161 | open upstream | merged in a release |
| #1167 | | aiolib: resolve title and year names in validation queue activity API and UI | #1167 | open upstream | merged in a release |
| #1169 | | Allow updating installed plugins in place from a .etherpkg file | #1169 | open upstream | merged in a release |
| #1170 | 27295111e, 4e295371e, 21553b1bb | aiolib: search indexers concurrently, tag queue work as background, and expose idle validation capacity | #1170 | open upstream | merged in a release |
| - | ba5fe31d8, f118a9cf3 | fork integration glue: port of the concurrent QueueWorker onto the merged PR stack, and drop of a duplicate ListQueueByKey | - | fork-only | the PR stack merges upstream |
