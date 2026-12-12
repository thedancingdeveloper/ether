# Deprecating Ether: what must move before it can be switched off

WI-5473 (design, read-only), 2026-12-12. Parent WI-5381.
Intended path `~/Working/notes/ether-deprecation-2026-12-12.md`; that
directory is read-only in the design pod, so the doc lives on the `estate-notes`
line beside the other Ether design notes.

## 0. Scope and answer in brief

**Revision 2 (2026-12-12): operator decisions applied.** The operator
answered Q1–Q7 on 2026-12-12 (WI-5473 comment). §3.3, §4, §5 and §6 now
follow those answers. Changed from the first draft: Q5 keeps a TMDB wanted
source on nzbvault's own TMDB client (ED-5); Q6 makes the connection budget
dynamic, with the engine preempting the verifier on demand (ED-8..ED-11);
Q7 deletes the Ether PVCs right after the Node B backup at cutover (ED-4).
Q3 and Q4 are their own small items (ED-6, ED-7).

**Operator scope (2026-12-12, decided).** The goal is to deprecate Ether
entirely. The only consumer that must keep working is an existing PMS (Plex
or Jellyfin) reading `/webdav` through an rclone mount. There is no Ether UI,
no Ether Plex frontend and no client app.

**Part 1 answer.** Today only two things truly depend on Ether:

1. **`/webdav/ready` serving.** Ether is the byte engine: NNTP, archives,
   seek, read-ahead and WebDAV. nzbvault already owns *which* release serves
   each slot.
2. **The media facts that make a slot eligible.** nzbvault's ready slots need
   a `nzb_media_facts` row (inner name, container, exact size), and only
   `ether-plan-probe` writes those. It is built from Ether's stream planner and
   runs inside nzbvault's verifier pod. Without it, no new slot is ever bound.

Nothing else needs Ether:

- **Wanted list.** The live wanted-feeder reads only Sonarr and Radarr. It has
  no `WANTED_SOURCES`, no `ETHER_URL`, and no egress to the ether namespace.
- **TMDB enrichment.** It runs inside nzbvault core with nzbvault's own key.
- **Health hub.** This is an nzbvault API. Ether only posts to it (27
  observations in the last 24 h, 126 in 7 days).
- **Collector.** Already retired.
- **nzbvault-lists plugin.** Only feeds Ether's own libraries.
- **Arr wiring.** Ether has none left: the `ether-arr-sync` secret is
  orphaned.

**Part 2 answer.** Recommend **nzbvfs** as the engine: Rust, archive-aware,
PAR2 repair, a tuned read-ahead and fetch-priority scheduler, and an
rclone-shaped HTTP/WebDAV crate already exists. Feed it from nzbvault's Ready
API, and have it compute the media facts as well (it replaces
`ether-plan-probe`), so the engine that reports a size is the engine that
serves it.

Keep Ether, frozen at the 0.3.33 clean build, as the live engine and the
rollback until nzbvfs passes the Appendix B suite at or above Ether's numbers.

## 1. Facts this rests on

| # | Fact | Evidence |
|---|---|---|
| F1 | Live Ether image is `0.3.33-e8cc1fe2c872`, a commit on `ether-0.3.33-clean`. It is 1/1, with a single container, so no collector sidecar. | `kubectl -n ether get deploy,pods`; ops `apps/ether/deployment.yaml` |
| F2 | The carry over upstream base `ba88bfb4a` (v0.3.33) is 19 commits, 82 files, +9,987/−137 lines, about half of it tests. The biggest pieces are the WebDAV ready mirror (`internal/app/webdav_ready_nzbvault.go` 841, `internal/frontends/webdav/ready.go` 806), the wanted export (487 + 185), `cmd/ether-plan-probe` (362) and the nzbvault-lists plugin (333 TS). C7 recorded +9,488 at `7d0a1e80e`. | `git diff --stat ba88bfb4a origin/ether-0.3.33-clean`; WI-5374 verification comment |
| F3 | Ether's streaming engine is large and upstream-owned. Non-test Go lines: `internal/resolver` 36k, `playback` 30k, `sessions` 27.5k, `stream` 18k, `usenet` 11k, `archive` 4.6k, `nzb` 2.5k, `frontends/webdav` 1.6k. | `wc -l` on the clean branch |
| F4 | `/webdav/ready` is fed from nzbvault: `ETHER_READY_SOURCE=nzbvault`, `ETHER_NZBVAULT_URL`, a read token, and a verifier-role feedback token. 4,025 slots are bound now (2,347 at C7). | `apps/ether/deployment.yaml`; Loki `{namespace="ether"}` "ready slots bound … slots=4025" |
| F5 | Ether still warms its own TMDB catalogue for ready titles. In 24 h that was 30,977 TMDB requests, 6,035 cache misses and 24,339 "store: slow query" lines. Every "ready catalogue warm" attempt in the sample failed (`attempted=N failed=N`). | Loki, components `tmdb`, `store`, `webdav-ready` |
| F6 | Ether still runs its own Newznab feed polling: 2,522 "newznab search request purpose=feed" lines in 24 h. nzbvault counted only 96 `t=search` requests in the same window, so about 2.4k of those polls went to Ether's console indexers. The `apps/ether/kustomization.yaml` comment says the DrunkenSlug and omgwtfnzbs rows stay. The log line doesn't name the indexer, so this needs checking. It contradicts "all indexer traffic is the feeder's" on WI-5393. | Loki component `newznab`; Prometheus `nzbvault_newznab_requests_total` |
| F7 | 27 WebDAV playback sessions in 24 h, all user Sprooty with client `webdavwebdav-…`, so test reads rather than a PMS. 26 stream plans; 35 provider failovers. | Loki component `playback`, `stream`, `usenet` |
| F8 | Live wanted-feeder env: `NZBVAULT_URL`, `SONARR_*`, `RADARR_*`, `DS_*`, `OMG_*`, `WANTED_SHARE/DB/SPOOL/INTERVAL/TICK/METRICS_ADDR`, `WANTED_SOURCE`. There is no `WANTED_SOURCES`, which defaults to `sonarr,radarr`, and no `ETHER_URL`. Its NetworkPolicy egress has no ether namespace. | `kubectl -n nzbvault get deploy wanted-feeder`; ops `apps/nzbvault/wanted-feeder.yaml`; `cmd/nzbvault/feed_wanted.go:41-76` |
| F9 | The feeder's `ether` *and* `tmdb` sources both read Ether's wanted export ("needed for ether, tmdb"). The `tmdb` tier is Ether's TMDB-backed library lists, not a TMDB client of its own. | `cmd/nzbvault/feed_wanted.go:73-74`; `internal/feed/wanted/ether.go` |
| F10 | nzbvault has its own TMDB key (`envFrom: nzbvault-tmdb`) and enriches TV ids in core (WI-5453). | `kubectl -n nzbvault get deploy nzbvault`; `cmd/nzbvault/config.go:34`; `internal/core/idenrich.go` |
| F11 | Ready-slot eligibility joins `nzb_media_facts` and requires `f.video=1`, `f.size>0`, `facts_version>0` and `stale=0`. | `internal/core/readyslots.go:66-83` (nzbvault `181be63`) |
| F12 | The facts come only from the verify-bridge running `ether-plan-probe`: image `ether-plan-probe:0.3.33-b16609519f26`, its own 4×4 Frugal connections, concurrency 1 and a 30 s timeout. It uses a JSON contract with `facts_version`, `planner`, `kind`, `inner_name`, `container`, `size`, `video`, `head_sha256` and `articles_read`, and exit codes 1 = transient, 2 = bad input. | ops `apps/nzbvault/verifier.yaml`; `internal/verify/wd1/probe.go:21-46` |
| F13 | The health hub (lookup, observations) and the Ready API (`/ready`, `/ready/changes`, `/ready/feedback`) are nzbvault code. Their doc comments name Ether as the caller, but they are not Ether-specific. | `internal/core/health.go`, `internal/core/readyapi.go`, `internal/api/ready.go` |
| F14 | The nzbvault NetworkPolicy still admits the `ether` (collector, Newznab) and `ether-clean` namespaces. A second Ether still runs in `ether-clean`, image `0.3.33-7d0a1e80ecef`, for 3 days. | ops `apps/nzbvault/networkpolicy.yaml`; `kubectl -n ether-clean get deploy` |
| F15 | nzbvfs is live in namespace `nzbvfs` on the FUSE path, with no `NZBVFS_HTTP_LISTEN`. It has RAR4/5 (AES with the NZB password), stored 7z (single and split), a PAR2 repair cap of 512 MiB in memory or streamed above that, an intake completeness STAT, and an auditor. `crates/nzbvfs-http` is a working POC: PROPFIND plus Range, bearer or Basic, built for `rclone mount :webdav:`. Line counts include tests: engine 14.0k, article 7.0k, catalog 4.1k, http 1.6k. | nzbvfs `README.md`, `docs/current/design.md`, `docs/design/http-serving.md` (`f88c3fe`, 2026-11-29) |
| F16 | nzbvfs's known weak spots: p95 start of 12 s and cold seek of 3–11 s in the 12-viewer bench, plus WI-4457 (cold seek 5–7 s), WI-4445 (fetch failures at 12 streams) and WI-4503. The project is "incubating", lands through graft `backlog-1`, and was last touched 2026-11-29. | nzbvfs `docs/current/findings.md` §8; vogt `project_brief nzbvfs` |
| F17 | rustnzb's media library comes from the crates.io `nzbdav-*` 0.5.7 crates (repo `nzbdav-rs`, last commit 2026-10-23). They have RAR (`nzbdav-rar`), deobfuscation via the first segment and PAR2, and PAR2 repair. I found no 7z member streaming. rustnzb is first a SABnzbd-style downloader that extracts to disk. | `rustnzb/apps/rustnzb/Cargo.toml:58-61`; `nzbdav-rs/crates/*` |
| F18 | Appendix B baseline (`estate/cutover-0.3.33.md`): at C7 the size check was 12/12, reads 47/48 and files 11/12. The WI-5473 brief records the clean-branch rehearsal at 9/12 and 45/48, with the remaining failures from the connection cap. | WI-5374 verification; `estate/cutover-0.3.33.md` Appendix B |

## 2. Part 1: dependency inventory

| Component | Depends on Ether today? | Evidence | Replacement before switch-off |
|---|---|---|---|
| a. Wanted list (feeder, WI-5390..5393, Track B) | **No.** The feeder is deployed and live on Sonarr + Radarr only. The `ether` and `tmdb` sources (WI-5436) exist in code but are not configured, and the NetworkPolicy would block them anyway. | F8, F9 | Sonarr/Radarr stay the Owned source. Per Q5 (decided): drop the `ether` source and Ether's `/api/admin/wanted/export` carry (WI-5428), and rebuild the `tmdb` (Discover) source on nzbvault's own TMDB client and key (ED-5). |
| b. TMDB sync and id enrichment | **No** for nzbvault. Enrichment runs in nzbvault core with its own key (WI-5453). Ether's own TMDB traffic (F5) exists only to warm Ether's catalogue for the ready tree, and it goes away with Ether. | F5, F10 | None. List sync (Ether `list_source` plugins, nzbvault-lists WI-5398/5399) only served Ether libraries; nothing outside Ether reads it. |
| c. `/webdav/ready` serving | **Yes, the core dependency.** nzbvault side: `ready_slots` binding, `/ready`, `/ready/changes` and `/ready/feedback` (F11, F13). Ether side: the NzbvaultReady mirror, syncer and ETag, the WebDAV tree, PinnedReadyRelease exact-NZB binding, and the whole byte engine (NNTP, yEnc, archives, seek, read-ahead) (F2–F4). | F2–F4, F11, F13 | A new engine fed by `/ready` + `/ready/changes` that posts `/ready/feedback`. Recommended: nzbvfs (§3). |
| d. Verifier's `ether-plan-probe` (WI-5427/5434/5447) | **Yes.** It is the only writer of `nzb_media_facts`, and slots need facts to be eligible (F11, F12). If Ether goes and the probe image is dropped, no new slot binds. The existing image would keep working (it is a standalone binary in an image volume), but it is built from Ether source we would no longer maintain. | F11, F12 | The engine provides the probe: `nzbvfs probe <nzb>` emits the same JSON contract and exit codes, with `planner: nzbvfs-<ver>` and a new `facts_version` so every NZB is re-probed once. Reason: PROPFIND size must equal the served `Content-Range` total, which is only guaranteed when one engine both plans and serves. |
| e. Health hub (WI-5386..5388) | **No for the hub, yes for the observations.** The hub is nzbvault code. Ether is the only poster: failed plays, 27 a day. Ready playback failures also go to `/ready/feedback`. | F13; `nzbvault_health_observations_total` | The engine posts `/ready/feedback` (slot-scoped; this rebinds) on a read that fails for good. `/health/observations` (nh1-key scoped) stays an optional second call. Rename the Ether wording in nzbvault docs and comments later; there is no API change. |
| f1. Ether's own indexer polling | **Ether spends quota.** About 2.4k feed polls a day to console indexers (F6, to confirm). | F6 | None needed; stops with Ether. Interim: disable those indexer rows now (Q3). |
| f2. Collector sidecar (WI-5365) | **No.** Retired; the pod has one container. | F1 | None. Remove the `ether` namespace rule in the nzbvault NetworkPolicy (F14). |
| f3. Arr wiring | **No.** The `ether-arr-sync` ExternalSecret (Sonarr/Radarr keys) is still in `apps/ether/externalsecret.yaml`, but no container references it (ops #2078 removed the envFrom). Sonarr/Radarr do not use Ether as a download client in any manifest I read. Not verified from the Arr side (no Arr API key in this session). | ops `apps/ether/*` | Delete with `apps/ether`. Confirm in the Sonarr/Radarr download-client lists before switch-off (ED-4 done-when 1). |
| f4. Network policies | Yes, but only as references to Ether. nzbvault admits `ether` and `ether-clean`. | F14 | Remove both rules after switch-off; add one for the engine's namespace. |
| f5. Secrets | Ether-only: `nzbvault-newznab` (`NZBVAULT_ETHER_NEWZNAB_KEY`), `nzbvault-health-hub` (`NZBVAULT_ETHER_HEALTH_HUB_TOKEN`), `ether-tmdb`, `ether-arr-sync`, `forgejo-pull`. | ops `apps/ether/externalsecret.yaml` | Revoke the two nzbvault tokens (users `ether`, `ether-health-hub`) after switch-off. The engine gets its own read+feedback token. |
| f6. Grafana / OTel | Ether exports OTLP to Node B (`OTEL_EXPORTER_OTLP_ENDPOINT`) and the `ether-stream-debug` skill reads it. No nzbvault dashboard reads Ether metrics that I found. | `apps/ether/deployment.yaml` | The engine's `/metrics` (nzbvfs already exports read-wait, fetch and cache metrics). Retire the Ether panels with the app. |
| f7. `ether-clean` (second instance) | **No.** It was a rehearsal stack (WI-5351). It still runs and still holds an nzbvault Newznab grant. | F14 | Retire now (Q4). |
| f8. Ingress `ether.int.sprooty.com` and the rclone remote on Node B | Yes, for the consumer: `~/.config/rclone/ether-webdav.conf` on `winrarhost` points at it. | Appendix B | A new internal ingress for the engine (`k8s-internal-ingress`), a new rclone remote, then repoint the PMS mount. |

**In one line:** to switch Ether off, replace the WebDAV byte engine and the
media-facts probe. Everything else is deletion.

## 3. Part 2: the engine options

### 3.1 What an rclone-mounted PMS needs

- **R1.** `PROPFIND` size equals the total in `Content-Range`, and both stay
  stable while a file is bound. The PMS analyses a file once and then reads it
  by offset.
- **R2.** Ranged GET at any offset (head, tail, mid-seek) and long sequential
  reads (seq64M), with no 503 on a re-range (the class of WI-5469).
- **R3.** Archive-aware seeking: stored RAR4/5 multi-volume, stored 7z, and
  plain files. Obfuscated file names, so the inner name comes from archive
  headers or PAR2, not from the subject.
- **R4.** Missing articles: PAR2 repair where possible, and a clean failure
  (I/O error, then feedback, then a rebind) otherwise. Mid-stream failover is
  only safe between byte-identical copies (nzbvfs `multi-candidate` §2).
  Different releases may be swapped only while nobody plays the file, and
  nzbvault's sticky binding already gives that.
- **R5.** A connection budget shared with the verifier (400 Frugal sockets)
  and the probe. Read-ahead that does not starve other viewers.
- **R6.** The Appendix B suite at or above the Ether C7 numbers: size 12/12,
  reads ≥47/48, files ≥11/12, run as `WD_N=6` on the same Node B host.

### 3.2 Comparison

| | A. Keep headless Ether | B. nzbvfs engine fed by nzbvault (**recommended**) | C. rustnzb / nzbdav-rs | D. nzbvault builds its own (Go) |
|---|---|---|---|---|
| R1 size = Content-Range | Yes, since E-5 and E-3 (exact PlanSize, pinned NZB) | Yes. `getattr` is the exact member size from the layout. Facts come from the same layout (ED-2). | Estimated from NZB size for obfuscated posts (`nzbdav-core models.rs:239`). Risky. | Must be built |
| R2 ranges and re-range | Fixed after WI-5468/5469; 47/48 | POC handles Range; not yet run against the suite | DAV crate, untested here | Must be built |
| R3 RAR/7z and obfuscation | Yes (upstream planner) | RAR4/5 including AES; stored 7z single or split; compressed 7z refused at intake. **Obfuscated names: to prove in ED-1** (PAR2 names are in the layout, §6) | RAR yes; 7z streaming not found; deobfuscation yes | Must be built (RAR and 7z header walkers) |
| R4 missing articles | Provider failover; release failover via feedback; fails closed on a pinned NZB | Intake STAT completeness, PAR2 repair (in memory or streamed), auditor, `suspect` marking on a read failure | PAR2 background repair | Must be built |
| R5 budget and read-ahead | Its own providers in `/config`; the baseline failures came from the cap | Fetch-priority classes (urgent > read-ahead > audit), fair share, `NZBVFS_PREFETCH_*` knobs; intake STATs capped at `min(16, conns/4)` | Downloader-oriented | Must be built |
| Perf evidence | C7: 11/12 files, 47/48 reads | 12-viewer bench: start p50 1.8 s / p95 12 s, seek p50 3.1 s; open perf bugs (F16) | None on the estate | None |
| Upkeep | The 9.5–10k carry on a fast upstream; 51 GB `/config`; TMDB catalogue churn (F5); its own indexer polling (F6); 6 GiB memory limit; upstream may change the WebDAV and stream internals we patch | A repo we own; an rclone-shaped HTTP crate already designed for this; adds one intake crate | An abandoned fork of a C# port; frozen since 2026-10-23 | 8–15k new Go lines (NNTP pool, yEnc, cache, RAR/7z maps, PAR2, WebDAV, read-ahead), 6–10 worker items, a long tuning tail (nzbvfs tuned from 2026-11-18 to 11-29 and still has open perf bugs, F16) |
| Risk | Low now; rises with each upstream release we don't take | Medium: perf under real PMS load is unproven via HTTP | High | High |

### 3.3 Recommendation

**B, staged behind A.**

1. **Freeze Ether now.** No more upstream upgrades and no new carry. It
   stays the live `/webdav` engine and the rollback. Reasons: it works (C7
   numbers), and the WebDAV path has no consumer today, so an upgrade buys
   nothing.
2. **Build the nzbvfs "ready" intake and probe** (ED-1, ED-2), stand it up
   beside Ether, and run the Appendix B suite against both from the same host
   (ED-3).
3. **Switch the consumer** by repointing the rclone remote, then, in the
   same window, scale Ether to 0, back it up to Node B and delete it with
   its PVCs (Q7, ED-4).

Why not A for good: the carry patches upstream's resolver, sessions and
WebDAV internals (F2). Each upstream release is a re-port, and Ether also
brings a TMDB catalogue, its own indexer polling and a 51 GB database that do
nothing for a headless engine.

Why not D: nzbvfs already *is* option D, written once, in a repo we own.

Why not C: no 7z, size estimates on obfuscated posts, and frozen.

Design constraints for B:

- **One planner.** The engine that serves bytes produces the facts. The
  verifier calls `nzbvfs probe` in place of `ether-plan-probe`, with the same
  JSON and exit-code contract (F12), so the nzbvault bridge only swaps
  `--plan-probe-bin`. A `facts_version` bump marks old Ether facts stale for
  re-probing. During the A/B period both planners' facts are compared per NZB
  (ED-3 done-when 3), so a size disagreement is found before any PMS
  analyses a file.
- **Slot-named tree.** Paths are `Movies/<Title> (<Year>)/<Title> (<Year>).<ext>`
  and `TV/<Show>/Season NN/<Show> - SxxEyy.<ext>`, built from the `/ready`
  item fields. The same layout as Ether's tree, so the PMS's library paths
  survive the cutover unchanged.
- **Rebind only while idle.** A rebind from `/ready/changes` replaces the file
  atomically. If a reader has the file open, the old binding keeps serving
  until it closes (R4).
- **Budget (Q6, decided: dynamic).** There is no fixed engine share. The
  engine may take any part of the Frugal account limit `L` on demand, and
  the verifier gives sockets back when it does. See §3.4.

### 3.4 Dynamic connection budget (Q6)

**Today.** `verify-bridge` runs `nzb-scanner` (wd1_and_nh1_maker) as a
child process (`internal/verify/wd1/scanner.go`). The scanner spawns exactly
`servers[].connections` worker tasks per server at start
(`src/engine.rs:567-581`) and never resizes. It already writes live
`worker_stats(server_id, configured, active, in_flight)` about once a second
(WI-5251). The probe has its own 4×4 sockets (F12). nzbvfs sizes its Atlas
pool from its provider file, and its fetch classes (urgent > read-ahead >
intake > background, `nzbvfs-article/src/priority.rs`) only order work inside
that pool.

**Design.** nzbvault arbitrates, because both sides already hold a token for
it (the engine its ready+feedback token, the bridge its verifier token).

- **Engine demand.** nzbvfs-ready reports, per provider server, the sockets
  it wants: urgent plus read-ahead fetches in flight and queued, rounded up,
  plus a small idle keep-warm. It reports at least once every 2 s while any
  reader is open, and with a TTL of 10 s.
- **Verifier usage.** verify-bridge reports the scanner's live `active` per
  server from `worker_stats`, plus the probe's sockets.
- **Allowances.** nzbvault computes, per server, with `L` and a headroom `H`
  from its config:
  - verifier allowance = `L − H − engine_demand`, floored at 0;
  - engine grant = `min(engine_demand, L − H − verifier_active)`.
  The engine opens sockets only up to its grant. The grant grows as the
  scanner parks workers, so the account limit is never exceeded on the way.
  When the engine's demand lapses (TTL, crash), the verifier allowance goes
  back to `L − H` on the next poll.
- **Scanner.** A runtime cap per server. The scanner re-reads a small limits
  file (written by the bridge, atomic rename) at most once a second. A worker
  above the cap finishes its in-flight pipeline, sends `QUIT`, and parks until
  the cap rises. The scanner config's `connections` becomes the ceiling.
- **Fail-safe.** If the bridge cannot reach nzbvault, it holds the last
  allowance for 30 s and then drops to a configured floor (default 25% of
  `L − H`), so a dead arbiter never lets the verifier hog the account. If the
  engine cannot reach nzbvault, it uses a configured floor grant (default 8
  per server) so playback still starts.
- **Preemption latency.** Engine first-byte waits for the scanner to park. The
  target is p95 ≤ 2 s from a demand rise to the grant, measured in ED-3.

`L` per server comes from the Frugal account limit that ED-3 confirms. The
contract (API shape, units, TTLs, the formulas above) is its own interface
item, ED-8; the scanner (ED-9), the bridge (ED-10) and nzbvfs (ED-11)
implement it.

## 4. Migration and cutover order, with rollback

| Step | What | Rollback |
|---|---|---|
| 0 | Freeze Ether at 0.3.33 (Q2, decided). Disable Ether's console indexer rows (Q3, ED-6). Retire `ether-clean` with its namespace and PVC (Q4, ED-7). | Q3: re-enable the rows. Q4: none for the data (decided); the manifests come back by ops revert. |
| 1 | In parallel: ED-1 → ED-2 on nzbvfs; ED-8 (budget contract) on nzbvault; ED-9 on the scanner; ED-5 (TMDB wanted source) on nzbvault. Then ED-10 (bridge) and ED-11 (nzbvfs grant client). | n/a (not deployed) |
| 2 | ED-3: deploy `nzbvfs-ready` (a second nzbvfs Deployment in HTTP mode, its own PVC and internal ingress) with the dynamic budget on (new scanner image, bridge and nzbvault with ED-8/ED-10). Verifier stays on `ether-plan-probe`; `nzbvfs probe` runs in **shadow** and only logs comparisons. Run Appendix B against both. Confirm the Frugal account limit `L`. | Delete the shadow deployment. Set the bridge to its static floor (budget off). |
| 3 | Gate: Appendix B on nzbvfs ≥ Ether (R6) on 3 runs over 2 days, probe agreement ≥99% on sizes with every disagreement explained, no provider "too many connections" refusals, and grant latency p95 ≤ 2 s. | Stay on Ether. |
| 4 | Swap the verifier's `--plan-probe-bin` to `nzbvfs probe` and bump `facts_version`. Ether's tree keeps working while re-probing completes, because slots rebind only when the facts change. | Revert the ops PR; the old facts version is still accepted. |
| 5 | Cutover: repoint the PMS rclone remote to the nzbvfs ingress. One movie and one episode play through the PMS. | Repoint the remote back (one config line on Node B) while Ether still runs. |
| 6 | Same change window (Q7, decided): scale Ether to 0, take the Node B backup of `ether-config` and `ether-cache`, verify it (size and a `sqlite3 … 'PRAGMA integrity_check'` on the copied database), then delete `apps/ether`, its namespace and PVCs. No 14-day wait. | From here, only by restoring the Node B backup into a re-applied `apps/ether` (hours, not minutes). |
| 7 | Cleanup: the nzbvault NetworkPolicy rules, the Ether ExternalSecrets, the `planprobe` volume, the `ether` and `ether-health-hub` nzbvault users, the feeder's `ether` source, and a tag of the fork's carry. | n/a |

## 5. Work items (worker-sized)

Eleven items in three tracks. Models follow `worker-brief` model routing,
and for nzbvault the project's own rule (Claude Opus, effort low, for every
implement and review session; operator directive 2026-12-08).

| Item | Track | Project | Depends on | Can start |
|---|---|---|---|---|
| ED-6 Q3 indexer rows | Ether teardown | ether (oversight) | none | now |
| ED-7 Q4 retire `ether-clean` | Ether teardown | none (ops) | none | now |
| ED-5 TMDB wanted source | wanted list | nzbvault | none | now |
| ED-1 ready intake | engine | nzbvfs | none | now |
| ED-2 probe + feedback | engine | nzbvfs | ED-1 | after ED-1 |
| ED-8 budget contract (interface) | budget | nzbvault | none | now |
| ED-9 scanner runtime cap | budget | nzbvault (repo wd1_and_nh1_maker) | ED-8 | after ED-8 |
| ED-10 bridge applier | budget | nzbvault | ED-8, ED-9 | after both |
| ED-11 nzbvfs grant client | budget | nzbvfs | ED-8, ED-2 | after both |
| ED-3 shadow deploy + A/B gate | gate | none (ops) | ED-2, ED-10, ED-11 | after those |
| ED-4 cutover and teardown | teardown | ether (ops + nzbvault) | ED-3, ED-5 | after gate |

ED-2 and ED-11 stack because both touch `crates/nzbvfs` (wiring) and
`crates/nzbvfs-ready`. ED-10 stacks on ED-8 because both touch
`internal/verify/wd1/client.go`.

### ED-1: nzbvfs ready intake: a slot-named tree from nzbvault's Ready API

- **Project / route:** nzbvfs, graft `backlog-1`, oversight batch.
- **Model:** Opus, effort medium (engine, new crate, concurrency); reviewer
  Sonnet medium.
- **Files:** new `crates/nzbvfs-ready` (client for `/ready` and
  `/ready/changes`, the bind/unbind applier); `crates/nzbvfs-catalog` (a
  `ready` tree with schema v7: slot → nzb sha → member); `crates/nzbvfs`
  (wiring, env `NZBVFS_READY_URL`, `NZBVFS_READY_TOKEN_FILE`);
  `crates/nzbvfs-http` (serve the `ready` tree).
- **Depends on:** none.
- **Done when:**
  1. A full sync pages `/ready`; a delta sync follows `/ready/changes` from
     the stored seq with ETag. A restart resumes from the stored seq without
     a full re-open.
  2. Each bound slot is opened from the NZB fetched by sha from nzbvault,
     through the existing `Engine::open_named` and completeness check. It
     appears at the slot path in §3.3 with its exact member size. An
     unrecoverable NZB is not published and is reported to `/ready/feedback`.
  3. A rebind swaps the path atomically. An open reader keeps the old member
     until it closes (test with the fixture server).
  4. Obfuscated postings (random volume names, PAR2 present) resolve to the
     right inner file (fixture test).
  5. `cargo nextest run -p nzbvfs-ready -p nzbvfs-catalog -p nzbvfs-http`
     passes, with clippy clean.

### ED-2: `nzbvfs probe` (facts contract) and read-failure feedback

- **Project / route:** nzbvfs, graft; stacks on ED-1 (`crates/nzbvfs`).
- **Model:** GPT (Codex), multi-file protocol work; reviewer Claude Opus low.
- **Files:** `crates/nzbvfs` (subcommand `probe`), `crates/nzbvfs-ready`
  (feedback poster), `crates/nzbvfs-engine` (read only: layout to facts).
- **Depends on:** ED-1.
- **Done when:**
  1. `nzbvfs probe --providers <file> <nzb>` prints exactly the
     `ProbeFacts` JSON of nzbvault `internal/verify/wd1/probe.go:36-46`
     (`planner: "nzbvfs-<version>"`), exits 1 on transient and 2 on bad
     input, and never prints credentials (a test greps stderr).
  2. For the same NZB fixtures, `size` and `inner_name` equal what the
     HTTP server serves (the PROPFIND size equals the Content-Range total).
  3. A read that fails for good on a ready path posts `/ready/feedback`
     once per slot and binding rev, with reason `missing_articles` or
     `size_mismatch`.
  4. Tests for 1–3 pass; nzbvault's `verify-bridge` probe tests pass with
     the new binary given as `--plan-probe-bin` (one cross-repo test run,
     recorded on the item).

### ED-3: deploy nzbvfs-ready in shadow and run the A/B gate

- **Project / route:** ops `indexarr/ops` PR (exempt from graft); oversight
  merges.
- **Model:** Sonnet (ops); reviewer Opus high (new tokens, NetworkPolicy).
  Haiku is enough for the test runs.
- **Files:** new `apps/nzbvfs-ready/` (Deployment, PVC, ExternalSecrets for
  Frugal and an nzbvault read+feedback+budget token, NetworkPolicy, Service,
  internal ingress `nzbvfs-ready.int.sprooty.com`); `apps/nzbvault/networkpolicy.yaml`
  (admit `nzbvfs-ready`); `apps/nzbvault/verifier.yaml` (mount the nzbvfs
  image and run `nzbvfs probe` in shadow, compare-only; new scanner image;
  budget flags on the bridge); `apps/nzbvault/deployment.yaml` (`L` and `H`
  per server).
- **Depends on:** ED-2, ED-10, ED-11 merged and images built (ED-1 and ED-8,
  ED-9 through them).
- **Done when:**
  1. Before deploy: the Frugal account connection limit is confirmed
     (provider account page or support answer, posted on the item) and set
     as `L`. After deploy: Argo Synced/Healthy; the ready tree count is within 1% of Ether's.
  2. Appendix B (`WD_N=6`, both scripts, a new rclone remote) is run 3
     times over 2 days against both engines from Node B. Results are posted
     on the item; nzbvfs ≥ Ether on size, reads and files.
  3. The probe comparison reports per-NZB agreement on `size` and
     `inner_name`; any disagreement is listed with its cause.
  4. Dynamic budget (Q6, §3.4): during the runs, total sockets (nzbvfs plus
     scanner plus probe, from `/metrics`) never exceed `L` per server, there
     are no NNTP "too many connections" refusals, and the demand-to-grant
     latency is p95 ≤ 2 s. The verifier's throughput recovers within one poll
     after the engine goes idle.

### ED-4: switch the consumer, back up and delete Ether (Q7)

- **Project / route:** ops PRs (oversight merges; PVC deletion is decided by
  Q7, so no further question), plus nzbvault (graft `backlog-2`) for the
  code removal and wording.
- **Model:** Haiku for the ops PRs; nzbvault code Claude Opus low (project
  rule). Reviewer Opus high for the ops PR that revokes tokens and deletes
  PVCs.
- **Files:** ops `apps/ether/` (delete), `apps/nzbvault/networkpolicy.yaml`,
  `apps/nzbvault/verifier.yaml` (`planprobe` volume, `nzbvfs probe`,
  `facts_version`); the Node B rclone remote config; nzbvault
  `internal/feed/wanted/ether.go` (delete), `cmd/nzbvault/feed_wanted.go`,
  `internal/core/health.go`, `internal/core/readyapi.go` (wording); ether
  `estate/CARRY.md`, `estate/NOTES.md` on `estate-notes`.
- **Depends on:** ED-3 gate passed; ED-5 merged (so removing the `ether`
  source leaves the TMDB source working).
- **Done when:**
  1. Sonarr and Radarr download-client lists show no Ether entry (checked
     and posted). The verifier runs `nzbvfs probe` with `facts_version`
     bumped, and the re-probe backlog drains.
  2. Cutover: the PMS rclone remote points at nzbvfs-ready, and one movie
     and one episode play through the PMS.
  3. Same window (Q7): Ether scaled to 0; `ether-config` and `ether-cache`
     copied to Node B and verified (byte size matches, `PRAGMA
     integrity_check` = ok on the copied database, the path posted on the
     item); then `apps/ether`, the `ether` namespace and its PVCs deleted.
     No 14-day wait.
  4. ops cleanup: no `ether` rule in the nzbvault NetworkPolicy, the
     `planprobe` volume gone, the nzbvault users `ether` and
     `ether-health-hub` revoked.
  5. nzbvault: the feeder's `ether` source and `ETHER_*` settings removed,
     and the Ether wording in the health/ready docs renamed (`go test
     ./internal/feed/... ./internal/core/... ./internal/api/...`). Ether
     fork: the wanted-export carry rows in `estate/CARRY.md` marked dropped,
     `estate/NOTES.md` and stack-docs `stacks/nzb-index` describe the new
     shape, and the carry is tagged `stash/ether-final-2026-12`.

### ED-5: TMDB wanted source on nzbvault's own TMDB client (Q5)

- **Project / route:** nzbvault, graft `backlog-2`, oversight batch.
- **Model:** Claude Opus low (project rule); reviewer Opus low.
- **Files:** `internal/tmdb/client.go` (discover/popular lists for movie and
  TV, TV season episode lists); new `internal/feed/wanted/tmdb.go` (a
  `TierDiscover` source); `cmd/nzbvault/feed_wanted.go` (`tmdb` no longer
  needs `ETHER_URL`; new `TMDB_API_KEY_FILE`, `TMDB_BASE_URL`, rate);
  `internal/feed/wanted/source_test.go`, `tier_test.go`;
  `docs/wanted-feeder-multi-source.md`.
- **Depends on:** none. Today's `tmdb` source reads Ether's
  `ExportCatalogue`/`ExportEpisodes` (`internal/feed/wanted/ether.go:132-160`,
  F9); this replaces that read.
- **Done when:**
  1. `WANTED_SOURCES=sonarr,radarr,tmdb` works with no `ETHER_URL`: the
     `tmdb` source reads TMDB directly with nzbvault's key (the
     `nzbvault-tmdb` secret, read from a file, never logged), through the
     existing rate limiter in `internal/tmdb`.
  2. Movie and series wants come out as `TierDiscover` with TMDB ids, title,
     year and release date, within the existing Discover bounds
     (`WANTED_DISCOVER_MAX_MOVIES/_SERIES/_EPISODES`). Series expand from
     TMDB season data with the same `ExpandMode` rules as today.
  3. The Discover share and grab caps behave as before (tier tests); an
     Owned want from Sonarr/Radarr still wins over a Discover want for the
     same slot.
  4. A TMDB outage or 429 makes the source fail that cycle (with backoff),
     never return an empty want list that would release slots.
  5. Tests with a fake TMDB server cover 1–4; `gofmt -l`, `go vet`,
     `GOMAXPROCS=2 go test -p 2 -parallel 2 ./internal/tmdb/...
     ./internal/feed/... ./cmd/...` and staticcheck pass. The ops change for
     oversight (feeder `envFrom: nzbvault-tmdb`, egress to
     `api.themoviedb.org:443`, `WANTED_SOURCES`) is written out on the item.

### ED-6: disable Ether's console indexer rows (Q3)

- **Project / route:** ether; **oversight only**. It is a live Ether config
  change, and the live instance is read-only for workers.
- **Model:** none (oversight does it by hand in the Ether console).
- **Files:** none in git apart from the comment in ops
  `apps/ether/kustomization.yaml`. Ether `/config` indexer rows (console).
- **Depends on:** none.
- **Done when:**
  1. F6 confirmed on the indexer side: DrunkenSlug and omgwtfnzbs API-hit
     counts for Ether's keys over 24 h (or the console's per-indexer stats),
     posted on the item.
  2. The DrunkenSlug and omgwtfnzbs rows in Ether are disabled (not
     deleted); the nzbvault indexer row stays.
  3. 24 h later, Loki `{namespace="ether"} |= "purpose=feed"` shows no feed
     polls to those indexers, and the WebDAV ready tree count is unchanged.
  4. The `apps/ether/kustomization.yaml` comment that says those rows stay
     is corrected by a one-line ops PR.

### ED-7: retire `ether-clean`: namespace, PVC and grants (Q4)

- **Project / route:** none (ops-only), ops PR, oversight merges. PVC
  deletion is decided by Q4.
- **Model:** small config, 4 done-when: Haiku or a DLab model may write the
  PR; reviewer Opus high (it removes a NetworkPolicy rule and a grant).
- **Files:** ops `apps/ether-clean/` (delete) and its Argo Application,
  `apps/nzbvault/networkpolicy.yaml` (drop the `ether-clean` rule).
- **Depends on:** none.
- **Done when:**
  1. Argo shows the `ether-clean` Application gone, and `kubectl get ns
     ether-clean` returns NotFound.
  2. Its PVCs and their PVs are deleted (checked with `kubectl get pv`).
  3. The nzbvault NetworkPolicy has no `ether-clean` rule, and the nzbvault
     Newznab user or token that `ether-clean` used is revoked (named on the
     item, the value never printed).
  4. The live `ether` instance is untouched: still 1/1, same image, ready
     tree count unchanged.

### ED-8: connection-budget contract in nzbvault (interface, Q6)

- **Project / route:** nzbvault, graft `backlog-2`. Interface item first
  (`design-breakdown` §3): ED-9, ED-10 and ED-11 build on it.
- **Model:** Claude Opus low (project rule; auth and protocol); reviewer
  Opus low.
- **Files:** new `internal/core/budget.go` (in-memory arbiter, §3.4
  formulas); new `internal/api/budget.go` (`PUT /budget/demand`, `PUT
  /budget/usage`, `GET /budget/allowance`); `internal/auth` (a `budget`
  capability for the verifier role and the engine token);
  `cmd/nzbvault/config.go` (`NZBVAULT_BUDGET_LIMITS` = per-server `L`,
  `NZBVAULT_BUDGET_HEADROOM` = `H`); `internal/verify/wd1/client.go` (Go
  client); new `docs/connection-budget.md` (the contract: JSON shapes,
  units, TTLs, formulas, fail-safe floors, version `v1`).
- **Depends on:** none.
- **Done when:**
  1. `docs/connection-budget.md` defines the v1 contract, names the scanner
     (ED-9) and nzbvfs (ED-11) as implementers, and says what each does on
     an unknown field (ignore) and an unknown version (fall back to its
     floor).
  2. The engine's `PUT /budget/demand` per server with a TTL, and the
     verifier's `PUT /budget/usage` per server, update the arbiter. `GET
     /budget/allowance?holder=engine|verifier` returns the grant or the
     allowance by the §3.4 formulas, with an ETag.
  3. Demand that lapses past its TTL returns the verifier allowance to
     `L − H`; engine grants never push `engine + verifier_active` above
     `L − H` (property test over random sequences).
  4. The routes need the `budget` capability; a read-only or append token
     gets 403. The arbiter writes nothing to the events table (it holds no
     stored data).
  5. `gofmt -l`, `go vet`, `GOMAXPROCS=2 go test -p 2 -parallel 2
     ./internal/core/... ./internal/api/... ./internal/verify/...` and
     staticcheck pass.

### ED-9: scanner runtime connection cap (wd1_and_nh1_maker)

- **Project / route:** Vogt project nzbvault (as WI-5251); repo
  `TheDancingDeveloper-org/wd1_and_nh1_maker`, git branch `wi-<n>-<slug>`;
  oversight opens and merges the PR, and the image workflow publishes
  `wd1-nh1-scanner`.
- **Model:** GPT (Codex), Rust concurrency; reviewer Claude Opus low.
- **Files:** `src/config.rs` (`limits_file` key), `src/engine.rs`
  (per-server cap, park and resume workers), `src/network.rs` (`QUIT` on
  park), `src/db.rs` (`worker_stats` gains `cap` and `parked`),
  `tests/network_engine.rs`.
- **Depends on:** ED-8 (its contract doc fixes the limits-file shape).
- **Done when:**
  1. With `limits_file` set, the scanner reads `{server_id: cap}` at start
     and when the file changes (checked at most once a second). The config's
     `connections` stays the ceiling; a missing or bad file means "ceiling",
     with one warning.
  2. Lowering a cap parks the workers above it: each finishes its in-flight
     pipeline, records its results, sends `QUIT` and closes the socket.
     Raising it reconnects parked workers. No article is lost or counted
     twice (test with the fake NNTP server).
  3. Park latency (cap lowered → socket closed) is under 2 s at full
     pipeline depth and `DOWNLOADED` level in the fake-server test.
  4. `worker_stats` reports `configured`, `cap`, `active` and `parked` per
     server each tick, so the bridge can report live usage.
  5. `cargo test` and `cargo clippy` pass; a config with no `limits_file`
     behaves exactly as before.

### ED-10: verify-bridge applies the budget

- **Project / route:** nzbvault, graft `backlog-2`; stacks on ED-8
  (`internal/verify/wd1/client.go`).
- **Model:** Claude Opus low (project rule); reviewer Opus low.
- **Files:** new `internal/verify/wd1/budget.go` (poll the allowance, write
  the limits file, report usage), `internal/verify/wd1/bridge.go` (run it
  beside the scan), `internal/verify/wd1/telemetry.go` (read `cap` and
  `parked`), `internal/verify/wd1/metrics.go`, `cmd/nzbvault/verify.go`
  (`--budget`, `--limits-file`, `--budget-floor`, `--budget-poll`).
- **Depends on:** ED-8, ED-9.
- **Done when:**
  1. With `--budget` on, the bridge polls
     `GET /budget/allowance?holder=verifier` (default every 1 s) and writes
     the scanner's limits file by atomic rename, only when a cap changes.
  2. It reports live usage (`active` from `worker_stats` plus the probe's
     sockets) with `PUT /budget/usage` on the same cadence.
  3. If nzbvault is unreachable it keeps the last allowance for 30 s, then
     writes the floor (`--budget-floor`, default 25% of `L − H`). It never
     writes a cap above the scanner config's `connections`.
  4. The probe's sockets count against the verifier allowance: while a
     probe runs, the scanner cap is lowered by the probe's connections.
  5. `/metrics` adds `nzbvault_verify_budget_allowance{server}` and
     `nzbvault_verify_nntp_workers_parked{server}`; tests with a fake
     nzbvault cover 1–4; the Go checks pass. With `--budget` off nothing
     changes.

### ED-11: nzbvfs asks for a grant before opening sockets

- **Project / route:** nzbvfs, graft `backlog-1`; stacks on ED-2
  (`crates/nzbvfs`, `crates/nzbvfs-ready`).
- **Model:** GPT (Codex), concurrency and protocol; reviewer Claude Opus
  low.
- **Files:** `crates/nzbvfs-ready` (budget client: demand, grant poll),
  `crates/nzbvfs-article` (`priority.rs`, `atlas.rs`: an elastic per-server
  socket limit that follows the grant), `crates/nzbvfs` (env
  `NZBVFS_BUDGET_URL`, `NZBVFS_BUDGET_FLOOR`), metrics.
- **Depends on:** ED-8, ED-2.
- **Done when:**
  1. nzbvfs computes demand per server from urgent plus read-ahead fetches
     in flight and queued, and sends `PUT /budget/demand` at least every
     2 s while any reader is open; it stops when idle so the TTL lapses.
  2. The live socket count per server never exceeds the current grant. A
     rising grant opens sockets; a falling one closes idle sockets first.
     Urgent fetches get new sockets before read-ahead; intake and background
     use only what is left.
  3. With nzbvault unreachable it uses `NZBVFS_BUDGET_FLOOR` (default 8 per
     server) and still serves.
  4. A test with a fake arbiter and the fixture NNTP server shows demand →
     grant → socket count, and the first-byte latency of an urgent read when
     the grant arrives late.
  5. `cargo clippy --workspace -D warnings` and `cargo nextest run -p
     nzbvfs-ready -p nzbvfs-article -p nzbvfs` pass; with no
     `NZBVFS_BUDGET_URL` the pool behaves as before.

## 6. Operator decisions (answered 2026-12-12)

The first draft's questions were answered on WI-5473 on 2026-12-12. These
answers are the scope; workers don't re-open them.

- **Q1 + Q2. Engine: nzbvfs fed by nzbvault's Ready API**, with `nzbvfs
  probe` replacing `ether-plan-probe`. Ether stays frozen at 0.3.33 as the
  live engine and rollback until nzbvfs passes the Appendix B gate (ED-3).
  As recommended. Items ED-1, ED-2, ED-3.
- **Q3. Disable Ether's console indexer rows now.** As recommended. Item
  ED-6 (oversight, live Ether config).
- **Q4. Retire `ether-clean` now, including its namespace and PVC.** As
  recommended, with the PVC deleted now rather than held for Q7. Item ED-7.
- **Q5. Wanted sources: Sonarr + Radarr, and a TMDB source** re-pointed at
  nzbvault's own TMDB data and key instead of Ether's export. Drop the
  `ether` source and Ether's `/api/admin/wanted/export` carry. Changed from
  the recommendation. Items ED-5 (TMDB source) and ED-4 done-when 5
  (removal).
- **Q6. Connection budget: dynamic.** The streaming engine preempts the
  verifier's connections on demand; there is no fixed share. ED-3 still
  confirms the Frugal account limit `L`. Changed from the recommendation.
  Design §3.4; items ED-8 (contract), ED-9 (scanner), ED-10 (bridge) and
  ED-11 (nzbvfs).
- **Q7. Ether data: take the Node B backup at cutover, then delete the
  Ether PVCs right away** (no 14-day wait). Changed from the
  recommendation. §4 steps 5–6 and ED-4 done-when 3. Rollback after that
  point is a restore from the backup.

No operator questions are open. One fact is still to collect, not decide:
the Frugal account connection limit (ED-3 done-when 1).

## 7. Not verified

Added in revision 2 (dynamic budget, §3.4):

- How fast Frugal frees an account slot after `QUIT`. If the provider counts
  a closed socket for a while, the grant formula needs a release delay;
  ED-3 done-when 4 measures it.
- The scanner's real park latency at production pipeline depth; ED-9
  measures it only against the fake server.

From the first draft:

- F6: which indexer Ether's 2.4k feed polls hit. The log line has no
  indexer field, and Ether's `/config` was not read (live is read-only for
  this session).
- Sonarr/Radarr download clients (no Arr API key in this session).
- The Frugal account's total connection limit and Ether's own provider
  connection counts.
- Whether nzbvfs resolves fully obfuscated postings with no PAR2. ED-1
  done-when 4 covers it with PAR2; without PAR2 the RAR header walk must
  identify volumes by magic bytes.
- The "ready catalogue warm failed" lines (F5) were not investigated. They
  matter only while Ether stays.
- Loki on Node B was not reachable directly from the pod; all log and metric
  reads went through the Grafana datasource proxy.
