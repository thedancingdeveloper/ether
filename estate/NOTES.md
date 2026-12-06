# Ether on the estate: operating notes

Long-lived notes for our Ether deployment: what we run, what broke, and what we learned. This branch (`estate-notes`) holds docs only and is never proposed upstream. Upstream code changes live on their own branches and PRs, listed below. Work tracking: Vogt WI-4976 (Ether), WI-4977 (ops app template), WI-4107 (`*.int` DNS), WI-3945 (Tailscale to `*.int`).

## Deployment

- k3s, namespace `ether`, Argo app from ops `apps/ether/`: ops PRs #1025 (deploy) and #1029 (fork image).
- Image: see "Deploying Ether" below and the live block under "Current live Ether deployment". History: `0.3.27-coexist-064cd00e8`, `0.3.27-uplift-1738fb7b4`, `0.3.27-pms-*`, then `0.3.30-otel-c7ae9848a` (a graft changeset tag, the last image not tied to a git SHA). Pulls with the `forgejo-pull` secret; `ETHER_TRUSTED_PROXIES="10.42.0.0/16"` is set for Traefik pods.
- Storage: local-path PVCs `ether-config` (2Gi, `/config`) and `ether-cache` (50Gi, `/cache`). They're node-bound to winrarhosttrig, which has no GPU.
- Access: `https://ether.int.sprooty.com/ether/`, an internal ingress on traefik-private (VIP 192.168.1.250) with a LAN and tailnet allowlist. Use the `/ether/` path; the site root returns 401.
- Owner: the operator's Plex account (claimed in setup). Ether's admin API accepts the owner's Plex token as a Bearer token. Mutating calls need `X-Ether-Request: 1` and a JSON content type.
- Backups: `/config` was taken before the 0.3.27 upgrade, at Node B `/mnt/24T/backups/ether/config-pre-0.3.27-*.tgz`.

## Gotchas we hit (2026-11-29/30)

1. **Setup lock.** Until setup is complete, Ether only opens setup on an IP literal or a local-only hostname (`.lan`, `.internal`, …) from the LAN, as a DNS-rebinding defence. `ether.int.sprooty.com` is refused. We used a temporary `kubectl port-forward --address 192.168.1.216 svc/ether 32400:80` and `http://192.168.1.216:32400/ether/`, then removed it.
2. **`*.int` DNS.** Cloudflare's `*.sprooty.com` wildcard answered for `*.int`, pointing at Node B's Caddy, so DoH clients failed. Fixed with a Cloudflare A record `*.int.sprooty.com → 192.168.1.250`, DNS only.
3. **Tailscale clients timed out on the VIP.** Node B is the subnet router, and kube-proxy there only delivers ETP=Local traffic to a local Traefik pod, of which there was none. Fixed in ops #1026 by running Traefik on Node B. LAN Windows machines that accept Node B's subnet route hit this too.
4. **Probe CIDR.** The ops app template admits only `10.42.0.1/32` for kubelet probes, which breaks on any other node. Fixed for Ether (`10.42.0.0/16`). The template itself is WI-4977.
5. **Ether evicted the real Plex server (WinrarPlex) from the account.** With remote access off, Ether registered with plex.tv on its listener port 32400 and no address. plex.tv paired that with the shared public IP, so Ether claimed WinrarPlex's `IP:32400`, and plex.tv dropped WinrarPlex (it got 403s, then "Not Published").
   - Fix: our fork's `fix/plex-coexist`, which registers `plex.publicPort` even with remote access off, plus `plex.publicPort=32450`.
   - Verified over 15 minutes with both servers present. Upstream: issue #993, PR #994.
   - To recover WinrarPlex: sign out locally (`DELETE /myplex/account`), then `POST /myplex/claim` with a plex.tv/claim code.
6. **Custom builds have no TMDB key.** Official images bake in a TMDB key (`ETHER_TMDB_BUNDLED_KEY` via ldflags), and our fork build doesn't. Without one, the catalogue stalls ("waiting for TMDB") and playback fails. Fixed by setting `catalog.tmdbKey` from Infisical apps/prod `TMDB_READ_ACCESS_TOKEN`. The estate also has HOMELAB_STACKARR_TMDB_API_KEY, NZB_MIRROR_TMDB_BEARER_TOKEN and TMDB_API_KEY, all valid. Once our fork carries #984, move it to `ETHER_TMDB_API_KEY` via an ExternalSecret.
7. **Tags aren't collection rules.** "From Sonarr" (about 428 shows) and "From Radarr" (about 1,390 movies) are fixed lists built from the `sonarr`/`radarr` tags. Re-run the import to refresh them.

## Configuration in place

- Usenet: 4 Frugal servers (aunews, asnews, eunews at priorities 0/1/2, bonus backfill at 4), 20 connections each. The account is shared with nzbvfs and rustnzb.
- Indexers: a one-off Prowlarr import. DrunkenSlug, NZBFinder and omgwtfnzbs work. NinjaCentral has a daily API budget. TorrentLeech is off (no debrid).
- Plex: `customUrls=["https://ether.int.sprooty.com:443"]`, `publicPort=32450`, `remoteAccess=false`, `useUpnp=false`.
- Library: Sonarr and Radarr titles included via `PUT /api/catalog/title/{key}/library` and tagged `sonarr`/`radarr` (no downloads queued).

## Playback diagnosis (2026-11-30)

Symptoms: "An error occurred loading items to play" and "problem updating library", with roughly 1 in 10 titles playing. Searches return plenty (111–138 results) and nothing failed on missing articles. The causes are speed and resources:

1. **Slow start.** Health checks run one release at a time (`healthRace=0`, `maxCandidates=3`, `healthSamples=12`). A decision takes about 9 s against a 5 s start deadline, so Plex gives up. Most client requests were abandoned early (Traefik counted about 7,900 HTTP 499s).
2. **4K default with CPU-only transcoding.** `quality.default=4K` picks 4K HEVC remuxes. Firefox can't decode HEVC or EAC3, so it has to transcode, the node has no GPU, and the nvenc probe fails.
3. **Memory ceiling.** The 2Gi limit was hit once (heap about 1.45 GiB of a 1,843 MiB cap), ffmpeg runs in the same container, and the CPU request is only 100m.

Library slowness: `/hubs/*` takes 2–5 s, and the catalogue import held the database writer, making other writes wait about 4 s.

### Direct play

Direct play is Ether's main path: the original release streams byte-for-byte from usenet when the client can play its codecs.
- TV and streaming-box Plex apps (Shield, Apple TV, Fire TV, smart TVs) direct play 4K HEVC, HDR and EAC3/TrueHD.
- Mobile apps mostly direct play.
- Plex Web in Firefox is the worst case, since it has to transcode. Chrome or Edge are better.
- The slow start (cause 1) hurts every client, including direct play.

### Recommended changes (proposed, not all applied yet)

1. Faster start, config only: `resolver.healthRace=3`, `resolver.optimisticStart=true`, `usenet.minIdle=8`, `resolver.healthSamples=6`.
2. Resources, ops: requests 1 CPU / 1Gi, limit 4–6Gi.
3. Optional: `quality.default=1080p` for browser and phone use (TVs can still pick 4K).
4. Hardware transcoding, only if browsers or phones need 4K: move the pod to winrarhost4 (Iris Xe) or winrarhost1 (UHD 770) with `/dev/dri`. That needs a `/config` copy; the cache starts empty.
5. For more evidence: `server.logLevel=debug` (per-path status codes). Possibly `plex.fileCheckTimeout=5s`.

Test on a TV or streaming-box Plex app before deciding on hardware transcoding.

### Start-up and mid-stream failure findings (2026-11-30, WI-5005 / WI-5020)

Applied 2026-11-30 (WI-4989): `resolver.healthRace=3`, `resolver.optimisticStart=true`, `resolver.healthSamples=6`, `usenet.minIdle=8`. Cold resolver decisions dropped from 8.8-9.2 s to 2.1-3.2 s. A real play (Black Doves S02E04, Plex for Windows, 1080p) still took over 10 s to start and stopped at 38 s. From the code (ether main `c47da4e`) and pod logs:

1. **`optimisticStart` bypasses the health check.** The top candidate goes to the player straight after the NZB fetch, with no check (`internal/resolver/resolver.go:1598-1625`). `healthRace` only applies in `validateCandidates` (`resolver.go:1655`), so it does nothing while optimistic start is on. The background check (`racing.go:84-110`) only marks a release bad for later resolves and never warns the stream already playing. The decision log shows the other candidates as `not_checked`.
2. **The 20 MB gap.** The check samples about 24 articles: 12 at the head (about 9 MB), 12 spread from the first to the last article, plus volume ends and 2 BODY probes (`internal/stream/health.go:230-421`). The missing article was at about 20 MB (part 14). That is after the head window and before the first spread sample, so even a completed check would very likely have passed the release.
3. **The 3 s ffmpeg reconnect.** Ether fails the read on the first all-provider miss (`internal/stream/fetch.go:581-588`). But ffmpeg's input uses `-reconnect -reconnect_on_network_error` with retries (`internal/transcode/probe.go:45-48`), so it re-reads the same offset for about 3 s before failover starts (`playback/failover.go:2798`). By then Plex has dropped the stream. Inferred from the code.
4. **The 12.9 s timeline lock and the second resolve.** The Plex decision request resolves the title. `start.m3u8` reuses that session only if the session id and every play setting match (`frontends/plex/playback.go:452-472, 2092-2104`); otherwise it resolves again. Resolve only merges concurrent calls (`resolver.go:934-970`) and keeps no recent result. `/:/timeline` takes the same per-user/client owner lock (`handlers_state.go:53-59`), which start holds for its whole prepare, so the timeline request waits 12.9 s.

Possible fixes, recorded but not scheduled (operator: document only):
- fail over on the first all-provider miss;
- a byte-sized head STAT (~60 MB) before play, even under optimistic start;
- a background full-list STAT with a switch before a gap;
- timeline updates without the owner lock;
- a short-TTL reuse of a finished resolve.

Client note: Plex for Windows' quality setting capped the bitrate, so 36 of the 39 4K releases were rejected as "too large for the client's connection". Set it to Original/Maximum for 4K.

## Upstream items we raised (braedonsaunders/ether)

- PRs: #984 `ETHER_TMDB_API_KEY`, #985 `ETHER_TVDB_API_KEY`, #986 `ETHER_TRUSTED_PROXIES`, #994 Plex coexistence (fixes #993).
- Issues: #987 usenet/debrid from file or env, #988 indexers from file, #989 Plex claim/token without the console, #990 published URLs from env, #991 more single-value keys, #992 cache-path docs, #993 Plex eviction.

Drop our fork image once #994 is released, and go back to the official image, which also restores the bundled TMDB key.

## PMS consolidation via hardened `/webdav/ready` + `rclone` (2026-12-04, WI-5155–WI-5166)

Goal: surface Ether's pre-validated `aiolib` Usenet streams inside the existing Plex Media Server (`personal-media/plex` on `node-b`) via a read-only `rclone mount :webdav:` with **zero on-disk deletion** (first validation stage: standalone read-only Ether libraries in existing PMS).

### Fork branch stack (isolated from `main` and `ether-uplift-integration`)

All changes live on isolated worker branches cut from `origin/ether-uplift-integration` (`f07e3000`); the combined tip is `wi-5166-webdav-ready-direct-release` (`292491341`):

- **WI-5156** (`wi-5156-pms-consolidation` @ `f07e3000`): clean isolated base branch cut from `origin/ether-uplift-integration`.
- **WI-5157** (`wi-5157-webdav-ready` @ `b21fcc91`): opt-in `/webdav/ready` sub-tree (`internal/frontends/webdav/ready.go`, `webdav.ReadyLibrary` interface, no-op when `Frontend.Ready == nil`). Lists only `aiolib` `ReleaseReady` slots under `/Movies/<Title (Year)>/<Title (Year)>.mkv` and `/TV/<Show>/Season NN/<Show> - SNNEMM.mkv` with exact `MediaInfo.Size`, strong ETag `"<release_id>-<size>"`, `Last-Modified`, `ProbeBlobs` head/tail fast-path, and RFC 9110 `206`/`416`/`304`/`If-Range` (`Depth: infinity` → `403`).
- **WI-5158** (`wi-5158-arr-ownership-tags` @ `52c28230`): opt-in `internal/aiolib/arr_ownership.go` + schema v5: preserves managed `aiolib` monitors when unmonitored in Sonarr/Radarr, supports `keep-local` and `ether-stream` tags, tracks `HasFile` (`ArrHasFile` / `EpisodeMonitor.HasFile`), and exposes `ExposeOverWebDAV()` / `MayRetireDiskCopy()`.
- **WI-5159** (`wi-5159-arr-reconciler` @ `b703e7b1`): wires `ExposeOverWebDAV()` into `aiolib.ReadyEntries` (excluding `keep-local`) and adds self-contained, opt-in `internal/arrreconcile/` (dry-run default, persistent daily cap, age threshold, PMS partial scan → Arr unmonitor → file delete, automatic decay fail-back). **Not wired into the Ether runtime/scheduler**, so nothing can delete on-disk files.
- **WI-5160** (`wi-5160-pms-runbook-validation` @ `5d0e7423`): adds `docs/pms-consolidation-runbook.md` and race-tested cross-package E2E suite `internal/e2e/pmsconsolidation/pipeline_test.go`.
- **WI-5161** (`wi-5161-webdav-ready-owner-gate` @ `c8f02864a`): restricts `/webdav/ready` to `IsOwner && !Delegated` (`403` for regular/delegated viewers, `401` for anonymous).
- **WI-5163** (`wi-5163-webdav-ready-per-file-device` @ `07e14451f`): scopes `device.ID` per ready release in `readyStream` so concurrent `rclone` file streams (scanner + playback, or multiple Plex viewers) do not evict each other's playback sessions.
- **WI-5165** (`wi-5165-webdav-ready-tree-cache` @ `efe5416bf`): caches the built `*readyNode` tree in memory (15s default TTL, coalesced refresh, errors never cached) to eliminate per-request 3,704-row SQLite scans.
- **WI-5166** (`wi-5166-webdav-ready-direct-release` @ `292491341`): opt-in `PlanRequest.PinnedRelease` → `ClientCaps.PinnedReadyRelease` → `aiolib.Library.ReadyReleaseByID` so `readyStream` opens the exact validated `e.ReleaseID` advertised in `PROPFIND`/`HEAD` (eliminating resolver search latency and `416` size mismatches).
- **WI-5167** (`wi-5167-webdav-ready-blob-filter` @ `1932ed7be`): adds presence-only `blobcache.Namespace.Has` and filters out `ready` releases with evicted NZB/probe blobs from `/webdav/ready` so FUSE never presents unplayable stale entries.
- **WI-5168** (`wi-5168-durable-nzb-store` @ `b9b3a5afc`): moves validated `.nzb` files out of the ephemeral LRU `/cache` `blobcache` into durable gzipped files under `<DataDir>/aiolib/nzb/<sha[:2]>/<sha>.nzb.gz` (`file:<sha256>` keys, no LRU eviction, transparent `blob:` fallback/migration on read, refcount-safe cleanup on monitor delete), runs `HealMissingNZBs` on queue leader startup (detected and re-queued 3,259 previously evicted `ready` releases on first boot), and gates `/webdav/ready` strictly on durable `HasNZB` (never `ProbeBlobs` eviction). Also ported onto `ether-uplift-integration` (`d54c849af`) and opened upstream as PR #1141 (`pr/28-aiolib-durable-nzb-store`).

Plugin-vs-core note: Ether's plugin system (`docs/plugin-kinds.md`, `internal/plugins`) is sandboxed and has no access to `aiolib` (`validated_releases`, `ProbeBlobs`, Arr sync). Rather than adding a large new plugin host API, core changes were kept minimal and opt-in (`Frontend.Ready`, `arr_ownership.go`, `PlanRequest.PinnedRelease`, self-contained `internal/arrreconcile/`).

### Live mount & deployment setup (`node-b` + `ops`)

- **WebDAV frontend:** enabled (`PUT /ether/api/frontends/webdav/enabled`); dedicated owner app password (`user=1`, label `pms-rclone-readonly`) stored obscured (`chmod 600`) in `~/.config/rclone/ether-webdav.conf` on `node-b`.
- **Systemd user mount on `node-b`:** `~/.config/systemd/user/rclone-ether.service` (`--read-only`, UID/GID 1000 matching Plex `PUID=1000`, 50 GiB VFS cache at `/mnt/4tnvme/rclone-ether-cache`, `--vfs-read-chunk-size 512K --vfs-read-chunk-size-limit 64M --vfs-read-ahead 0`, log `~/.local/state/rclone-ether.log`) mounted at `/mnt/4tnvme/nzbvfs/ether`.
- **Zero-restart Plex visibility:** `apps/personal-media/plex.yaml` already mounts `/mnt/4tnvme/nzbvfs` at `/mnt/nzbvfs-root` with `readOnly: true, mountPropagation: HostToContainer`, so `/mnt/nzbvfs-root/ether/Movies` and `/mnt/nzbvfs-root/ether/TV` appear inside the running Plex pod without restarting Plex.

### Live gotchas found and fixed during testing

1. **Chunk-size tail alignment with 2 MiB `ProbeBlobs`:** `--vfs-read-chunk-size 16M` (and even `2M`) caused `rclone --vfs-cache-mode full` tail reads near EOF to round down below `size - 2 MiB`, missing the 2 MiB `ProbeBlobs` tail window on scanner `ffprobe` reads. Setting `--vfs-read-chunk-size 512K --vfs-read-ahead 0` keeps both head and aligned tail reads strictly inside the 2 MiB windows while sequential playback still ramps up to 64 MiB.
2. **Traefik `ClientIP` rejection (`503 Unavailable`):** Traefik DaemonSet pods (`10.42.0.0/16`) send `X-Forwarded-For`; without `10.42.0.0/16` in `ETHER_TRUSTED_PROXIES`, `clientnet.ClientNet` rejected them and `webdav/files.go` returned `503` on every stream past 2 MiB. Fixed declaratively in `ops` `apps/ether/deployment.yaml` (`934a81e17`).
3. **Shared `device.ID` session eviction (`404` during concurrent reads):** All `rclone` requests shared one `webdav-<sha256(token)>` `device.ID`, so concurrent scanner + playback streams evicted each other every ~1.5s. Fixed in **WI-5163**.
4. **Per-request SQLite scan (~107 ms) & resolver `416` mismatch:** Fixed in **WI-5165** (15s tree TTL cache) and **WI-5166** (direct `e.ReleaseID` pinning).

### Benchmark results (`nzbvfs-bench` WI-5164, 6 concurrent streams × 90s @ 15 Mbps on `/mnt/4tnvme/nzbvfs/ether`)

- **`PROPFIND /webdav/ready/TV/`:** ~107 ms → **5.9 ms p50** (3.9 ms min) (~18× faster).
- **Aggregate read latency (949 reads, 995 MB, 0 read errors):** p50 `4.7 ms` → **2.8 ms**; p95 `1,676 ms` → **84.0 ms** (~20× faster).
- **Underruns:** `2 (11.85s)` → **0 (0.000s)** across all active streams (`Zoolander` went from `fail` to `pass` at `0.62s` p99; `Your Friends & Neighbors S02E01` passed at `2.8 ms` p50, `0` underruns).
- **Cold random seek TTFB p95 (5 seeks, first 64 KiB):** `12.22s` → **6.89s** (44% faster).

### Current live Ether deployment & upstream PRs

- **Deployed image (read from k3s 2026-12-06):** `repo.indexarr.net/indexarr/ether:0.3.30-otel-c7ae9848a@sha256:3040fa5efaec6f317acd7db73f9855dc8c28e7e903502e72a5dd6e03b189b4c3`. It was built from a graft tree and tagged with a graft changeset, so no git ref contains it. The earlier `0.3.27-pms-b9b3a5afc` image is superseded. Run `estate/ether-align` for the current state.
- **`rclone-ether.service` retry cap:** added `--low-level-retries 1 --retries 1 --timeout 10s --contimeout 5s` so transient FUSE read errors fail fast instead of stalling Plex's SQLite write lock.
- **Upstream PRs opened on `braedonsaunders/ether`:**
  - [#1135](https://github.com/braedonsaunders/ether/pull/1135) (`fix/webdav-per-item-device`)
  - [#1136](https://github.com/braedonsaunders/ether/pull/1136) (`fix/webdav-clientip-log`)
  - [#1137](https://github.com/braedonsaunders/ether/pull/1137) (`fix/webdav-head-accept-ranges-etag`)
  - [#1141](https://github.com/braedonsaunders/ether/pull/1141) (`pr/28-aiolib-durable-nzb-store`, stacked on #1061)

## Deploying Ether (from git SHAs, WI-5198, 2026-12-06)

Live images used to be built from a graft tree and tagged with graft changeset IDs, which no git ref contains. From now on every image comes from a git SHA.

1. **Land.** Workers keep landing on graft `backlog-2`. The graft mirror exports `backlog-2` to the git branch `deploy/0.3.30` on `github.com/thedancingdeveloper/ether`. That is the intended flow, but the graft mirror service never runs export lines, and the first backlog-2 batch exported 729 old commits (WI-5199). **Until WI-5199 is fixed, `deploy/0.3.30` is maintained by hand**, and `estate/deploy.sh` accepts any SHA reachable from `origin/deploy/0.3.30` or `origin/ether-0.3.30-integration`.
2. **Build.** On Node B (winrarhost) run `estate/deploy.sh <git-sha>`. It refuses a SHA not reachable from `origin/deploy/0.3.30`, builds in a clean temporary worktree, tags `repo.indexarr.net/indexarr/ether:0.3.30-<gitsha12>`, labels it `org.opencontainers.image.revision=<full sha>` and `org.opencontainers.image.source=https://github.com/thedancingdeveloper/ether`, pushes it, and prints the `@sha256` digest.
3. **Roll out.** A PR to `indexarr/ops` `apps/ether/deployment.yaml` with the printed `tag@digest`; Argo syncs.
4. **Record.** Batch PRs `deploy/0.3.30` to `ether-0.3.30-integration` are review records, not the deploy source.
5. **Ledger.** `estate/CARRY.md` lists every fork commit carried over upstream, with its upstream PR, status and drop-when. Add a row when a commit lands that upstream doesn't have.
6. **Check.** `estate/ether-align` (read-only) prints the deployed image and revision, its ahead/behind counts against `origin/deploy/0.3.30`, `origin/ether-0.3.30-integration` and `upstream/main`, each ledger row with its live upstream PR state, and deployed commits missing from the ledger. It exits non-zero if the deployed SHA isn't on `deploy/0.3.30` or anything deployed is unledgered. It needs `origin` (the fork) and `upstream` (`braedonsaunders/ether`) remotes and `ssh winrarhost1 sudo -n k3s kubectl` access; `ETHER_IMAGE` overrides the image.

### Rebase procedure when upstream releases

1. `git fetch upstream --tags` and pick the release tag `vX.Y.Z`.
2. Run `estate/ether-align` and read the CARRY rows. A row whose upstream PR is MERGED, or whose drop-when has happened, is dropped. The rest are still carried.
3. Cut a new integration branch from the tag: `git switch -c ether-X.Y.Z-integration vX.Y.Z`. Re-apply only the rows still open (cherry-pick their commits; held branches pr/42 to pr/46 only if still wanted).
4. Oversight points the graft mirror export at a new `deploy/X.Y.Z` branch. Update `deploy_ref` and `ETHER_VERSION` in the scripts, and move the surviving CARRY rows to the new SHAs.
5. Build with `estate/deploy.sh`, ship via an ops PR, and confirm with `estate/ether-align`. If #994 and the TMDB key changes have shipped upstream, go back to the official image.
