# PMS consolidation runbook: rclone mount, dual-folder libraries, disk retirement

This runbook moves a Plex Media Server (PMS) library from disk-only playback
to a mix of disk files (owned by Sonarr/Radarr) and Ether-validated Usenet
streams, mounted with `rclone mount :webdav:`. It covers the mount, the PMS
library settings, the Sonarr/Radarr ownership tags, the dry-run rollout of
the disk retirement reconciler (`internal/arrreconcile`), and the fail-back
and rollback procedures.

Test it on a separate test PMS first. Do not point any of this at a
production Plex server until the test PMS checklist at the end passes.

## 1. Architecture boundary

The work is split so the core is untouched unless each part is enabled:

| Part | Where | Opt-in |
| --- | --- | --- |
| `/webdav/ready` tree | `internal/frontends/webdav/ready.go`, adapter `internal/app/webdav_ready.go`, data from `aiolib.Library.ReadyEntries` | Mounted only when the WebDAV frontend has a `ReadyLibrary` (the AIO Library is enabled). Read-only. |
| Ownership tags | `internal/aiolib/arr_ownership.go` | Only titles carrying a `keep-local` or `ether-stream` tag in Sonarr/Radarr change behaviour. Untagged titles follow the Arr monitored flag as before. |
| Disk retirement and fail-back | `internal/arrreconcile/` | A self-contained package. It reads the AIO Library only through public `aiolib` APIs and changes Sonarr/Radarr only through their v3 HTTP APIs. Nothing in `aiolib` calls into it. Dry run is the default. |

`/webdav/ready` lists only ready, validated slots, never the catalogue:

```
/webdav/ready/Movies/<Title (Year)>/<Title (Year)>.mkv
/webdav/ready/TV/<Show>/Season NN/<Show> - SNNEMM.mkv
```

Each file reports the exact probed size, a stable ETag
(`"<release_id>-<size>"`) and `Last-Modified` from the validation time.
Ranged reads that fall inside the cached probe head/tail (ProbeBlobs) are
answered from local cache with no NNTP traffic. Any other range goes to the
normal playback path. `Depth: infinity` PROPFIND is refused (403).

## 2. rclone mount

The mount is read-only and authenticates with an app password: the
username is the viewer ID, the password is the app password from the viewer
portal (**Connect an app**).

The account must be the **owner/admin** (the owner acting as themselves, not
a delegated session). `/webdav/ready` lists every ready slot with no
per-viewer library filtering, so it answers `403 Forbidden` to any other
viewer on every method (`OPTIONS`, `PROPFIND`, `HEAD`, `GET`) and
`401 Unauthorized` without credentials. Regular viewers keep the rest of
`/webdav`. Use an owner app password reserved for the PMS host, so it can be
revoked on its own.

Store the password obscured, never in a command line or unit file in clear:

```sh
# On the PMS host, as the user that runs the mount.
rclone obscure - < /path/to/app-password-file > ~/.config/ether-webdav.pass
chmod 600 ~/.config/ether-webdav.pass
```

The mount (systemd `ExecStart=` or shell):

```sh
rclone mount :webdav: /mnt/ether \
  --webdav-url "https://ether.example.internal/webdav/ready" \
  --webdav-vendor other \
  --webdav-user "<viewer-id>" \
  --webdav-pass "$(cat ~/.config/ether-webdav.pass)" \
  --read-only \
  --allow-other \
  --dir-cache-time 15m \
  --poll-interval 0 \
  --attr-timeout 15m \
  --vfs-cache-mode full \
  --vfs-cache-max-size 50G \
  --vfs-cache-max-age 6h \
  --vfs-read-chunk-size 512K \
  --vfs-read-chunk-size-limit 64M \
  --vfs-read-ahead 0 \
  --buffer-size 16M \
  --transfers 4 \
  --low-level-retries 1 \
  --retries 1 \
  --timeout 10s \
  --contimeout 5s \
  --no-modtime \
  --log-level INFO \
  --log-file /var/log/rclone-ether.log
```

Why these values:

- `--read-only`: Plex never writes into the stream tree, and Ether refuses
  writes anyway. This also stops PMS from trying to delete files there.
- `--dir-cache-time 15m`, `--attr-timeout 15m`, `--poll-interval 0`: the
  tree changes only when a release becomes ready or decays. Long caching
  keeps library scans from re-listing on every stat. WebDAV has no change
  notification, so polling is off. New titles appear within 15 minutes; send
  `SIGHUP` to rclone (or `rclone rc vfs/refresh`) to see them sooner.
- `--vfs-read-chunk-size 512K`, `--vfs-read-ahead 0` and
  `--vfs-read-chunk-size-limit 64M` (validated live): small first reads keep
  Plex's aligned tail and header probes inside Ether's 2 MiB `ProbeBlobs`
  window, so scans never open an NNTP stream, while sequential playback still
  doubles its chunk size up to 64M. A single viewer seeking around cannot
  open a large range that pins NNTP connections for data it never plays.
- `--low-level-retries 1`, `--retries 1`, `--timeout 10s`,
  `--contimeout 5s`: a failing or slow read returns an I/O error within
  seconds instead of retrying for minutes. Plex holds its SQLite write lock
  while a scan reads a file, so a stuck FUSE read would otherwise stall the
  whole library. `/webdav/ready` already omits releases whose NZB or
  head/tail probe blobs were evicted, so such errors should be rare.
- `--buffer-size 16M`: enough to absorb jitter for one stream. Memory is
  roughly `buffer-size × open files`; with 50 concurrent streams this is
  800 MiB. Do not raise it (or read-ahead) to "fix" buffering; that makes
  every viewer fetch more and starves the shared NNTP connection pool.
- No `--vfs-cache-min-free-space`: older distro rclone packages reject the
  flag and the mount fails to start. `--vfs-cache-max-size` bounds the cache.
- `--vfs-cache-mode full` with a bounded `--vfs-cache-max-size` and
  `--vfs-cache-max-age`: Plex scans, thumbnails and repeat viewers of the
  same file reuse local bytes instead of refetching. The cap keeps the cache
  disk from filling. Size it for the hot set (a few hours of the most-watched
  titles), not the library.
- `--transfers 4`: bounds parallel uploads/downloads per file in rclone's
  cache writer.
- `--no-modtime`: modtimes come from Ether's `Last-Modified` and never change
  for a given release; skipping per-file modtime reads saves round trips.

Behind a reverse proxy or ingress (for example Traefik), set
`ETHER_TRUSTED_PROXIES` to the proxy's addresses so Ether takes the client IP
from forwarded headers; otherwise every rclone request appears to come from
the proxy.

Tuning for a large userbase: estimate concurrent streams × average bitrate
and compare with what the NNTP providers sustain. If streams buffer while
NNTP connections are saturated, lower `--vfs-read-chunk-size-limit`
first. If streams buffer with NNTP idle, the bottleneck is
elsewhere (network, Ether node CPU); look at Ether's playback metrics before
touching rclone.

Health check after mounting:

```sh
ls /mnt/ether/Movies | head
stat "/mnt/ether/Movies/<Title (Year)>/<Title (Year)>.mkv"   # exact size
head -c 1M "/mnt/ether/Movies/<Title (Year)>/<Title (Year)>.mkv" | wc -c
```

The `head` read should be answered from ProbeBlobs: Ether's log shows
`aiolib: probe head/tail cache hit` at debug level, and no new NNTP sessions.

## 3. PMS library configuration checklist

For each library that will receive streams (do this on the test PMS first):

- [ ] **Two root folders per library.** Add the stream folder as a second
      folder of the existing library, never as a separate library:
      - Movies: `/disk/Movies` and `/mnt/ether/Movies`
      - TV: `/disk/TV` and `/mnt/ether/TV`

      With both folders in one library, PMS merges the disk file and the
      stream file of the same title into one item with two versions. When
      the disk file is later deleted, the item keeps its watch history,
      collections, labels and Date Added.
- [ ] **Settings → Library → Empty trash automatically after every scan =
      OFF.** With it on, a brief WebDAV outage or a decayed release makes PMS
      delete the item and its watch state. With it off, the item is only
      marked unavailable until the file returns.
- [ ] **Full-file maintenance tasks OFF on streamed libraries.** Each of these
      reads whole files and would pull every title over NNTP:
      - [ ] Library → Advanced → *Enable video preview thumbnails* = off
      - [ ] Library → Advanced → *Enable intro detection* = never
      - [ ] Library → Advanced → *Enable credits detection* = never
      - [ ] Library → Advanced → *Enable ad detection* = never
      - [ ] Library → Advanced → *Enable loudness analysis* (Sonic / loudness
            leveling) = off
      - [ ] Settings → Scheduled Tasks → *Perform extensive media analysis
            during maintenance* = off
      - [ ] Settings → Scheduled Tasks → *Generate chapter thumbnails* = never
      - [ ] Settings → Scheduled Tasks → *Analyze audio tracks for loudness* =
            off
- [ ] **Scanner settings.** *Scan my library automatically* may stay on for
      `/disk`; FUSE mounts do not raise inotify events, so new streams are
      picked up by the periodic scan or by the reconciler's partial scan
      (`/library/sections/<id>/refresh?path=...`).
- [ ] Note each library's section ID (`/library/sections` on the PMS API);
      the reconciler's PMS path mapping needs it.

## 4. Sonarr/Radarr ownership tags

Create two tags in each Sonarr and Radarr instance (labels compare
case-insensitively; the labels can be overridden with
`ArrImportOptions.OwnershipTags`):

| Tag | Meaning |
| --- | --- |
| `keep-local` | The title stays on disk. Ether never lists it on `/webdav/ready` and the reconciler never retires its file. A title Ether does not already manage is skipped at import (`skipped_keep_local`). |
| `ether-stream` | Ether manages the title even when the Arr app has it unmonitored. |
| (none) | Follows the Arr monitored flag. A slot Ether already manages (it has a validated release) is never unmonitored by a sync. |

On each Arr sync, Ether records the ownership and `HasFile` for every title it
manages. When the reconciler unmonitors a title and deletes its disk file,
the next sync keeps the AIO Library monitor and its ready release (it counts
the title under `preserved`), so the stream stays on `/webdav/ready`.

Typical use: tag favourites, 4K/HDR remuxes and anything kids rewatch daily
`keep-local`. Leave the long tail untagged.

## 5. Reconciler rollout (`internal/arrreconcile`)

A pass does two things:

- **Retirement.** For each slot on `/webdav/ready` whose Arr app holds a disk
  file older than `MinAge`, and which is not `keep-local`: ask PMS to scan
  the WebDAV path (so PMS merges the stream version into the item), then
  unmonitor the episode/movie, then delete the disk file. Oldest files go
  first. At most `DailyCap` slots start retirement per UTC day.
- **Fail-back.** For each slot it retired whose stream decayed with no ready
  replacement and no `decay_replace` job still queued or running:
  re-monitor and send `EpisodeSearch` / `MoviesSearch` so Sonarr/Radarr
  download a disk copy again. The record is closed once the Arr app has a
  file again.

Every step is re-checked against the Arr app and recorded in the state file
(`OpenFileState`, atomic JSON rewrite), so an interrupted pass is safe to run
again.

Configuration (`arrreconcile.Config`):

| Field | Default | Notes |
| --- | --- | --- |
| `DisableDryRun` | false (dry run) | Leave false for the first passes. |
| `MinAge` | 21 days | "Hot on disk, cold on Ether": recently added files are still being watched from disk. |
| `DailyCap` | 25 | Negative disables retirement; fail-back still runs. |
| `Sonarr`, `Radarr` | nil | nil skips that media type. |
| `PMS` + `PMSPath` | nil | `PMSPath` maps a slot to `(sectionID, path as PMS sees it)`, e.g. `1, "/mnt/ether/Movies/Heat (1995)"`. |

The reconciler is a library; scheduling it (a periodic job, a CLI, or an
admin action) is a separate wiring step not covered here.

Rollout:

1. Tag `keep-local` titles in Sonarr/Radarr and run an Arr sync. Confirm in
   the AIO Library that those titles are absent from `/webdav/ready`.
2. Run a **dry-run** pass. Read the report: `Actions` (all `DryRun: true`),
   `Skipped` (`keep_local`, `too_new`, `daily_cap`, `no_disk_file`,
   `arr_item_not_found`) and `Errors`. A dry run calls no mutating endpoint
   and writes no state.
3. Check a few planned `delete_file` actions by hand: the title plays from
   `/mnt/ether` in the test PMS, and PMS already shows two versions.
4. Enable with `DisableDryRun: true` and a low cap (`DailyCap: 5`) for a few
   days. After each pass, check in PMS that the retired items kept their
   watch state and Date Added, and that they play.
5. Raise `DailyCap` gradually (25, then 100). Lower `MinAge` only if disk
   pressure requires it.

## 6. Decay fail-back and rollback

Fail-back is automatic (section 5). To watch it, look for `remonitor` and
`search` actions in pass reports and for records in phase `restoring` in the
state file. A slot whose `decay_replace` job is still queued or running is
left alone until the job finishes.

To roll back one title: remove it from the state file's retired records (or
let fail-back handle it), tag it `keep-local`, re-monitor it in Sonarr/Radarr
and run a search. The next sync hides it from `/webdav/ready`.

To roll back everything:

1. Set `DailyCap` negative (stops new retirements) and stop scheduling
   passes.
2. For each record in the state file in phase `retired`, re-monitor the item
   in Sonarr/Radarr and run *Search monitored* (or *Missing*) to restore disk
   copies.
3. Leave the `/mnt/ether` folders in PMS until disk copies are back, so
   playback continues; then remove the second folder from each library. With
   *Empty trash* off, nothing is lost while files move.

## 7. Validation

### Automated (in-repo)

`internal/e2e/pmsconsolidation/pipeline_test.go` runs the whole pipeline
against a real AIO Library store and probe blob cache, with mock
Sonarr/Radarr and PMS servers:

- Arr import with `keep-local`, `ether-stream`, `HasFile`, and a managed title
  becoming `keep-local` (ownership refreshed, monitor kept).
- `/webdav/ready` walked with Depth 1 PROPFINDs as rclone does; keep-local
  titles absent; HEAD reports exact size and ETag; head and tail `206`
  reads byte-exact; 32 concurrent readers × 8 ranged reads; zero NZB loads
  and zero playback sessions for head/tail reads; a mid-file range never
  answered from cache.
- Reconciler dry run (no mutation, no state), live pass (PMS scan before
  unmonitor and delete, keep-local and too-new files untouched), idempotent
  second pass, post-retirement Arr sync keeping the stream listed.
- Decay: fail-back held while a `decay_replace` job is queued, then
  `MoviesSearch` / `EpisodeSearch` with re-monitor, then `restored` once the
  Arr apps hold files again.

Run: `go test ./internal/e2e/pmsconsolidation/`.

### Test PMS (operator, before any production use)

Never against the production Plex server.

- [ ] Mount as in section 2 on the test PMS host; full library scan of
      `/mnt/ether` completes. Record wall time and the count of NNTP
      sessions opened during the scan (expected: none beyond probe misses).
- [ ] Dual-folder merge: a title with both a disk file and a stream shows
      two versions. Delete the disk file through the reconciler; the item
      keeps watch history, collections and Date Added, and plays the stream.
- [ ] 10+ concurrent streams of different titles play without buffering;
      NNTP connection use stays within provider limits.
- [ ] Force a decay on a retired test title (mark its release decayed, no
      replacement): the next pass re-monitors and searches it in the Arr app,
      and PMS plays the restored disk copy without losing watch state.
