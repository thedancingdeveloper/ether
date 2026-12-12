# Deprecating Ether: what must move before it can be switched off

WI-5473 (design, read-only), 2026-12-12. Parent WI-5381.
Intended path `~/Working/notes/ether-deprecation-2026-12-12.md`; that
directory is read-only in the design pod, so the doc lives on the `estate-notes`
line beside the other Ether design notes.

## 0. Scope and answer in brief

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
| a. Wanted list (feeder, WI-5390..5393, Track B) | **No.** The feeder is deployed and live on Sonarr + Radarr only. The `ether` and `tmdb` sources (WI-5436) exist in code but are not configured, and the NetworkPolicy would block them anyway. | F8, F9 | Nothing to replace. Sonarr/Radarr stay the wanted source. Drop the `ether` and `tmdb` sources and Ether's `/api/admin/wanted/export` carry (WI-5428). If a curated or discover tier is wanted later, build it on nzbvault's own TMDB client (Q5). |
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
3. **Switch the consumer** by repointing the rclone remote, then retire Ether
   in two steps: scale to 0, then delete (ED-4).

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
- **Budget.** The engine takes a fixed share of the Frugal pool (Q6). The
  verifier's 400 sockets and the probe's 16 stay as they are.

## 4. Migration and cutover order, with rollback

| Step | What | Rollback |
|---|---|---|
| 0 | Freeze Ether (Q2). Disable Ether's console indexer rows (Q3, F6). Retire `ether-clean` (Q4). | Re-enable the rows; `ether-clean` has an ops revert. |
| 1 | ED-1, ED-2 land on nzbvfs (graft line, oversight batch). | n/a (not deployed) |
| 2 | ED-3: deploy `nzbvfs-ready` (a second nzbvfs Deployment in HTTP mode, its own PVC and internal ingress). Verifier stays on `ether-plan-probe`; `nzbvfs probe` runs in **shadow** and only logs comparisons. Run Appendix B against both. | Delete the shadow deployment. Nothing consumes it. |
| 3 | Gate: Appendix B on nzbvfs ≥ Ether (R6) on 3 runs over 2 days, and probe agreement ≥99% on sizes with every disagreement explained. | Stay on Ether. |
| 4 | Swap the verifier's `--plan-probe-bin` to `nzbvfs probe` and bump `facts_version`. Ether's tree keeps working while re-probing completes, because slots rebind only when the facts change. | Revert the ops PR; the old facts version is still accepted. |
| 5 | Repoint the PMS rclone remote to the nzbvfs ingress. Ether stays at 1 replica for 7 days. | Repoint the remote back (one config line on Node B). |
| 6 | Scale Ether to 0 (ops PR) for 14 days. The `/config` PVC and the Node B backup are kept. | Scale back to 1. |
| 7 | Delete `apps/ether`, the nzbvault NetworkPolicy rules, the Ether ExternalSecrets, and the `planprobe` volume. Revoke the `ether` and `ether-health-hub` nzbvault users. Archive the fork's carry (tag). | PVC deletion is **operator-only** (destroying data). Until then, a re-apply of the old manifests restores Ether. |

## 5. Work items (worker-sized)

### ED-1: nzbvfs ready intake: a slot-named tree from nzbvault's Ready API

- **Project / route:** nzbvfs, graft `backlog-1`, oversight batch.
- **Model:** Opus, effort medium (new crate, concurrency).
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
- **Model:** Sonnet.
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
- **Model:** Sonnet (ops); Haiku is enough for the test runs.
- **Files:** new `apps/nzbvfs-ready/` (Deployment, PVC, ExternalSecrets for
  Frugal and an nzbvault read+feedback token, NetworkPolicy, Service,
  internal ingress `nzbvfs-ready.int.sprooty.com`); `apps/nzbvault/networkpolicy.yaml`
  (admit `nzbvfs-ready`); `apps/nzbvault/verifier.yaml` (mount the nzbvfs
  image and run `nzbvfs probe` in shadow, compare-only).
- **Depends on:** ED-1, ED-2 merged and an image built.
- **Done when:**
  1. Argo Synced/Healthy; the ready tree count is within 1% of Ether's.
  2. Appendix B (`WD_N=6`, both scripts, a new rclone remote) is run 3
     times over 2 days against both engines from Node B. Results are posted
     on the item; nzbvfs ≥ Ether on size, reads and files.
  3. The probe comparison reports per-NZB agreement on `size` and
     `inner_name`; any disagreement is listed with its cause.
  4. Connection use (nzbvfs plus verifier plus probe) stays under the
     provider cap (Q6) during the runs, with no NNTP 502 (too many connections) refusals.

### ED-4: switch the consumer and retire Ether

- **Project / route:** ops PRs (oversight), plus nzbvault (graft) for the
  code removal and wording.
- **Model:** Haiku for the ops PRs; Sonnet for the nzbvault removal.
- **Depends on:** the ED-3 gate passed and Q1 answered.
- **Done when:**
  1. Sonarr and Radarr download-client lists show no Ether entry (checked
     and posted). The verifier runs `nzbvfs probe` with the `facts_version`
     bumped, and the re-probe backlog drains.
  2. The PMS rclone remote points at nzbvfs-ready; one movie and one episode
     play through the PMS. Ether stays up 7 days, then goes to 0 replicas
     for 14 days.
  3. ops: `apps/ether` and `apps/ether-clean` removed (PVC deletion asked
     separately). The nzbvault NetworkPolicy has no `ether`/`ether-clean`
     rules. The `planprobe` volume is gone. The nzbvault users `ether` and
     `ether-health-hub` are revoked.
  4. nzbvault: the feeder's `ether`/`tmdb` sources and the Ether wording in
     the health/ready docs are removed or renamed (`go test ./internal/feed/...
     ./internal/core/... ./internal/api/...`).
  5. stack-docs `stacks/nzb-index` and `estate/NOTES.md` describe the new
     shape; the fork's carry is tagged `stash/ether-final-2026-12`.

## 6. Operator decisions

- **Q1. Engine.** Recommended: **nzbvfs fed by nzbvault** (B), with Ether
  frozen as the live engine and rollback until the ED-3 gate passes.
  - A (keep Ether for good) costs a re-port of about 10k carried lines per
    upstream release, plus Ether's TMDB, indexer and 51 GB database
    overhead for a headless use.
  - D (build in nzbvault) costs 8–15k new lines and months of tuning that
    nzbvfs has already done.
  - C (rustnzb/nzbdav-rs) lacks 7z streaming and exact sizes, and is
    frozen.
- **Q2. Freeze Ether at the 0.3.33 clean build until switch-off.**
  Recommended: yes; no upstream upgrades and no new carry. The cost of not
  freezing: each release means re-porting the ready mirror, the pinned
  binding and the lazy-stream fixes (WI-5468/5469), with nothing for the
  consumer to gain.
- **Q3. Stop Ether's own indexer polling now.** Recommended: yes. Disable the
  DrunkenSlug and omgwtfnzbs rows in Ether's `/config`, keeping only the
  nzbvault indexer, after confirming F6 on the indexer side. It is a live
  Ether config change. The cost of leaving it: about 2.4k polls a day against
  the same caps the feeder already overruns (WI-5393 note).
- **Q4. Retire `ether-clean` now.** Recommended: yes, via an ops PR removing
  `apps/ether-clean` and its nzbvault NetworkPolicy rule, keeping the PVC
  until Q7. It was a rehearsal stack, and C7 is done. The cost of keeping
  it: a second Ether's TMDB and indexer traffic, plus an open nzbvault grant.
- **Q5. Wanted list without Ether.** Recommended: **Sonarr + Radarr only**,
  as live today. Delete the feeder's `ether` and `tmdb` sources and Ether's
  wanted export. Build a TMDB discover tier on nzbvault's own TMDB client
  only if you ask for one later. The cost of keeping the code: dead config
  surface and a source that can't be reached.
- **Q6. Connection budget for the engine.** Recommended: a fixed 40
  connections per Frugal server for nzbvfs-ready (160 total). The verifier
  keeps 400 and the probe 16, so the total stays inside the account limit.
  This needs the account's real connection limit, which I could not read.
  Ether's own provider counts live in `/config`, which I could not read
  either. The cost of sharing without a cap: the C7 rehearsal's failures
  came from the connection cap.
- **Q7. Deleting Ether's data** (`ether-config` 51 GB, `ether-cache`, the
  `ether-clean` PVCs, and the Node B backup `wi5374-parts`). Recommended:
  delete the PVCs 14 days after step 6. Keep the Node B backup until 30 days
  after switch-off. This destroys data, so it is your call at that time.

## 7. Not verified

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
