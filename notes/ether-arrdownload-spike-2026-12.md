# Spike: can upstream `internal/arrdownload` replace `/webdav/ready`? (WI-5353, 2026-12-09)

Goal: Ether content inside the existing Plex Media Server (WinrarPlex), not a
second Plex server. Today the fork does that with `/webdav/ready` + `rclone
mount :webdav:` (upstream #1157, open). Upstream v0.3.33 ships
`internal/arrdownload`: Ether registers itself in Radarr/Sonarr as a fake
SABnzbd / qBittorrent client.

Method: code read of upstream tag `v0.3.33` (paths below are on that tag
unless marked *fork*, which means `ether-0.3.30-integration`). **No live
test yet**: `ether-clean` (stock v0.3.33) is up but still unclaimed, waiting
for operator setup. Live confirmations still owed are marked **[live]**.

## 1. What a "completed download" is, and where it must be mounted

It is a folder of **`.strm` text files**: one per video file, no media bytes,
no symlink, no WebDAV path.

- `Add` prepares the grab, resolves its video files and calls `complete`
  (`internal/arrdownload/service.go:180-255`).
- `complete` makes `<CompletedPath>/<connection id>/<job id>/<name>/` and
  writes `<video name>.strm` holding a single line:
  `<EtherURL>/arr-download/<conn>/stream/<job>/<i>?token=<HMAC>`
  (`service.go:257-298`; `streamFilename` at `service.go:154-155`; token from
  `StreamToken`, `api.go:66-68`).
- The SAB `history` reply reports `status: Completed`, `storage` = the job
  path and `bytes` = the sum of the *real* video sizes
  (`internal/arrdownload/sab.go:76-106`); `get_config` / `fullstatus` give
  `complete_dir` = the connection path (`sab.go:30-38`).
- The stream URL is served by `api.go:93-118`: token check, then
  `Backend.Open` → `arrDownloadSource.Open` → `openVaultResolution`
  (`internal/app/arr_download_source.go:252-258`) and `http.ServeContent`
  with byte ranges. Routed at `internal/app/build_integrations.go:143-145`.

Mounts: the completed folder must be shared read/write by Ether and readable
by the Arr at a mapped path (`docs/hosting.md:479-488`, config
`downloadClient.completedPath` / `remotePath`). After import, the Arr's
library holds `.strm` files. Whatever plays them must reach `EtherURL` over
HTTP; the token is the only credential.

## 2. Can PMS scan and direct-play it? Scan cost?

**No.** Plex Media Server does not support `.strm` files. Upstream says so:
"A separate Plex Media Server cannot play these `.strm` files reliably.
Jellyfin, Kodi, and Infuse can use the authenticated links"
(`docs/hosting.md:492-494`). The user guide says to watch them "through Ether
with your Plex client" (i.e. Ether's own Plex-protocol server), or in a
`.strm`-capable player (`docs/user-guide.md:981-984`).

Ether itself consumes these files: its Arr library reader reads the `.strm`,
resolves the token back to the exact grabbed release and plays it
(`internal/app/arr_files.go:118-134`, `internal/app/arr_strm.go:21-100`,
`ResolveArrDownloadSTRM` in `internal/app/arr_download_registration.go:268-273`).
So the design target is "Arr manages, Ether serves", not "Arr manages,
existing PMS serves".

Scan cost: a PMS scan reads nothing from NNTP because it does not open the
`.strm` (it ignores the extension). If something *did* fetch the URL (Jellyfin,
Kodi, or a hand-made rclone http remote), every request runs a full
`openVaultResolution` with no head/tail probe cache in front
(`api.go:111-117`), so each header/tail probe becomes real NNTP article
reads; there is no equivalent of `/ready`'s cache-only probe serving
(*fork* `internal/frontends/webdav/ready.go:614-716`). The NNTP cost is paid
**at grab time** instead: `usenetFiles` runs `CheckRelease` (article
availability) on every selected video file before writing the `.strm`
(`arr_download_source.go:196-205`), and lists archive members
(`:179-195`). **[live]** Measure per-grab and per-open NNTP reads on
ether-clean once claimed.

## 3. What happens when the release dies later?

Nothing tells the Arr. `Failure` is only set inside `Add`
(`service.go:238-245`); no code re-checks a completed job, and SAB history
keeps reporting `Completed` (`sab.go:88-91`). The `.strm` stays imported, so
Radarr/Sonarr consider the title downloaded and will not re-grab. On play,
Ether's own resolver can fall back to other sources ("If a target is
unavailable, Ether can use its usual remote sources",
`docs/user-guide.md:520-524`; title check notes "A stream link can still fail
later if its provider no longer serves the release",
`internal/app/arr_files.go:152-153`). That fallback only helps playback
through Ether, not a PMS library entry.

## 4. Does this path search indexers by itself?

No background searching. Releases are chosen by the Arr's own
monitoring/search. Ether touches an indexer only to fetch the NZB when the
Arr hands it an indexer URL instead of the file (`ResolveArrURL`,
`arr_download_source.go:31-40`, torrent at `:81-89`): one download per grab.
After completion, `Pin` records the grabbed release as the preferred release
for matching catalogue titles (`arr_download_source.go:209-250`, called at
`service.go:311,339`); that is a local preference write, not a search. The
indexer load the fork fights (WI-5221 pacer work) comes from Ether's own
resolver and AIO library, not from this path.

## 5. What `/webdav/ready` gives that `arrdownload` cannot

| `/webdav/ready` (*fork*) | `arrdownload` (v0.3.33) |
|---|---|
| Real files in a WebDAV tree PMS scans through rclone, with Plex-style `Movies/` and `TV/` paths and per-library groups (`ready.go:27-30,102-190`) | `.strm` text files PMS ignores (`hosting.md:492-494`) |
| Exact size and stable metadata before play (`ReadyEntry.Size`, `CheckedAt`; entries with no size are dropped, `ready.go:37-50,195`) | Size only in SAB history; the `.strm` itself has none (`core/release.go:203-204`) |
| Scanner probes served from a head/tail cache, never from NNTP (`ready.go:31-35,614-716`) | Every range request opens the release (`api.go:111-117`) |
| Owner-only gating (`readyAllowed`, `ready.go:808-812`) on Ether's auth | Bearer-style HMAC token in a URL in a file; anyone with the file can stream (`api.go:100-106`) |
| Per-file device IDs so concurrent files don't evict each other (`readyDevice`, `ready.go:739-753`) | One stream endpoint, no device scoping |
| Library exposure with no Arr download step: whatever the AIO library has validated appears (`internal/app/webdav_ready.go:24-52`) | Needs Radarr/Sonarr to grab every title first |
| Dead releases leave the tree when no longer ready (list is rebuilt every 15 s, `ready.go:245-305`) | Dead releases stay imported and "Completed" (Q3) |

What `arrdownload` gives that `/ready` does not: Overseerr/Jellyseerr see
titles as available through the Arr (`docs/user-guide.md:981-983`), and the
Arr's quality profiles and custom formats choose the release.

## Recommendation

**Keep `/webdav/ready` and carry it on the clean branch until #1157 is
settled upstream.** `arrdownload` cannot serve the existing PMS: its output
is `.strm`, which Plex does not play, and upstream documents that. It is a
useful addition for Jellyfin/Kodi users and for request-manager
availability, but it does not replace `/ready` for WinrarPlex. Do not drop
`/ready`. If upstream merges #1157 (or an equivalent), drop our carry on the
next release; if upstream rejects it, keep carrying it as a fork-only patch.

Optional follow-up once ether-clean is claimed: one Radarr grab to confirm
the `.strm` layout, measure grab-time NNTP reads, and confirm a PMS scan
skips the file. Not needed for the decision.

**Question for the operator:** confirm "carry `/webdav/ready` on the clean
v0.3.33 branch until #1157 is settled upstream" (and leave `arrdownload`
off for WinrarPlex)?
