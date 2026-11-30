# Ether AIO Library — Target Design Document

**Status:** Approved direction (fork-first on `thedancingdeveloper/ether` via **Graft**, upstream PRs later)  
**Target codebase:** `thedancingdeveloper/ether` (fork of `braedonsaunders/ether`, `main` tracks upstream fast-forward only). All AIO Library work lands sequentially on our **Graft line** via `g clone ether <dir> --line <line>` and `g land` (no git branches or PRs from workers; oversight batches with `graft-mirror pr-batch`, and cuts upstream PRs to `braedonsaunders/ether` when requested).

---

## 1. Purpose & Architectural Boundary

Turn Ether into a standalone **all-in-one (AIO) Usenet media server** that replaces Sonarr, Radarr, and `nzbvfs` for household libraries while staying strictly within Ether's native Go NNTP streaming boundary:

- **TMDB is a discovery & metadata source** (like Sonarr/Radarr's "Add New" search), not the default playable library.
- **Library is user-curated & monitored:** Movies, shows, seasons, and episodes explicitly added by the user (or imported one-way from Sonarr/Radarr) are backed by pre-validated `.nzb` releases and cached container head/tail indexes.
- **No FUSE, no download-client emulation, no `nzbvfs` dependency:** Ether streams directly from stored `.nzb` files via `internal/usenet`, `internal/yenc`, `internal/par2`, and `internal/stream`.
- **Plex is Library-first by default:** Plex Movies/TV sections expose only Library titles by default. Exposing TMDB Discover (with play-time fallback) in Plex is an **opt-in setting (`off` by default)**.

```mermaid
flowchart TB
    subgraph Discover["Discover Plane (TMDB source)"]
        T[Search / Browse TMDB] -->|Add to Library| M
        T -.->|Opt-in only, off by default| FALLBACK[Play-time resolver fallback]
    end
    subgraph Library["Library Plane (internal/aiolib)"]
        M[Monitored Movies / Shows / Episodes] --> Q[(Budget-capped Search & Validation Queue)]
        Q --> S[Indexer Search + Ranking]
        S --> V[Full pipelined STAT + PAR2 check]
        V -->|Complete / Repairable| P[Fetch Head+Tail & Container Probe]
        P -->|Valid media| VR[(validated_releases + blobcache LRU)]
        V -->|Unrepairable| BL[(Blocklist / resolver_bad)]
        P -->|Corrupt / Encrypted / Non-video| BL
        BL --> Q
        VR --> RC[Tiered Re-check Scheduler: 1d / 7d / 30d]
        RC -->|Decayed| BL
    end
    subgraph Playback["Playback Path"]
        PLAY[Press Play] --> HIT{Ready release in validated_releases?}
        HIT -->|Yes| STREAM[Instant stream via internal/usenet + cached probe]
        HIT -->|No| FALLBACK
    end
    VR -.-> HIT
```

---

## 2. Backend Design (Grounded in Ether's Codebase)

### 2.1 Fork Hygiene & Package Isolation
To keep future rebases against upstream `braedonsaunders/ether` clean and low-conflict:
- Place new AIO domain logic in a dedicated package: **`internal/aiolib/`**.
- Register database migrations under a **dedicated store namespace** (`store.Register("aio_library", 1, ...)`) so migration version numbers never collide with upstream `resolver` or `catalog` migrations.
- Keep edits to existing packages (`internal/resolver`, `internal/frontends/plex`, `internal/admin`, `internal/config`) thin and surgical, delegating logic to `internal/aiolib`.

### 2.2 Persistent Schema (`store.Register("aio_library", ...)`)
Must be standard SQLite-compatible DDL that `internal/store` cleanly translates for Postgres as well:

1. **`library_monitors`**
   - `catalog_key INTEGER PRIMARY KEY` (Ether's catalog title key / TMDB-backed key)
   - `media_type TEXT NOT NULL` (`movie` | `show`)
   - `tmdb_id INTEGER NOT NULL`, `tvdb_id INTEGER NOT NULL DEFAULT 0`
   - `monitor_mode TEXT NOT NULL` (`all` | `future` | `missing` | `existing` | `recent` | `pilot` | `first_season` | `latest_season` | `none`)
   - `monitor_specials INTEGER NOT NULL DEFAULT 0`
   - `quality_profile TEXT NOT NULL DEFAULT ''`
   - `added_at INTEGER NOT NULL`, `updated_at INTEGER NOT NULL`
2. **`library_episode_monitors`**
   - `catalog_key INTEGER NOT NULL`, `season INTEGER NOT NULL`, `episode INTEGER NOT NULL`
   - `monitored INTEGER NOT NULL DEFAULT 1`
   - `air_date INTEGER NOT NULL DEFAULT 0`
   - `PRIMARY KEY (catalog_key, season, episode)`
3. **`validated_releases`**
   - `id INTEGER PRIMARY KEY`
   - `catalog_key INTEGER NOT NULL`, `season INTEGER NOT NULL DEFAULT 0`, `episode INTEGER NOT NULL DEFAULT 0`
   - `release_id TEXT NOT NULL`, `release_title TEXT NOT NULL`, `indexer TEXT NOT NULL`
   - `quality_profile TEXT NOT NULL`, `size_bytes INTEGER NOT NULL DEFAULT 0`
   - `nzb_blob_key TEXT NOT NULL` (stored in `internal/blobcache` or durable store)
   - `status TEXT NOT NULL` (`ready` | `decayed` | `failed`)
   - `par2_repairable INTEGER NOT NULL DEFAULT 0`
   - `probe_json TEXT NOT NULL DEFAULT ''` (cached container tracks/codecs/audio/subtitles/duration)
   - `head_blob_key TEXT NOT NULL DEFAULT ''`, `tail_blob_key TEXT NOT NULL DEFAULT ''`
   - `checked_at INTEGER NOT NULL`, `next_check_at INTEGER NOT NULL`, `check_stage INTEGER NOT NULL DEFAULT 0`
   - `UNIQUE (catalog_key, season, episode, quality_profile)` (active slot per title/episode/profile)
4. **`validation_queue`**
   - `id INTEGER PRIMARY KEY`
   - `catalog_key INTEGER NOT NULL`, `season INTEGER NOT NULL DEFAULT 0`, `episode INTEGER NOT NULL DEFAULT 0`
   - `reason TEXT NOT NULL` (`initial` | `aired` | `manual` | `recheck` | `decay_replace`)
   - `state TEXT NOT NULL` (`queued` | `running` | `failed` | `done`)
   - `attempts INTEGER NOT NULL DEFAULT 0`, `last_error TEXT NOT NULL DEFAULT ''`
   - `not_before INTEGER NOT NULL DEFAULT 0`, `created_at INTEGER NOT NULL`, `updated_at INTEGER NOT NULL`
5. **`indexer_budget_usage`**
   - `indexer TEXT NOT NULL`, `day_utc TEXT NOT NULL` (`YYYY-MM-DD`)
   - `background_calls INTEGER NOT NULL DEFAULT 0`, `interactive_calls INTEGER NOT NULL DEFAULT 0`
   - `PRIMARY KEY (indexer, day_utc)`

### 2.3 Full Validator & Head/Tail Container Index Cache
1. **Full `STAT` + PAR2 check (`internal/aiolib/validator.go`):**
   - Parse `.nzb` via `internal/nzb`.
   - Pipeline `STAT` across **all articles** in batches (e.g. 64) via `internal/usenet` across configured providers.
   - If any articles are missing, evaluate repairability via `internal/par2` (available recovery blocks >= missing blocks).
   - Reject unrepairable releases and record them in Ether's existing blocklist/bad-release store (`resolver_bad`).
2. **Head/Tail & Container Probe Cache (`internal/aiolib/probe_cache.go`):**
   - Once `STAT`/PAR2 passes, fetch head (~2–4 MB) and tail (~2–4 MB) covering MP4 `moov` and MKV EBML/Tracks/`Cues`.
   - Probe container metadata via `internal/container` / Ether's existing probe path.
   - Reject password-protected archives, corrupt containers, or non-video payloads.
   - Store head/tail ranges in `internal/blobcache` (LRU-evictable under `/cache`) and persist parsed track/codec/duration JSON in `validated_releases.probe_json`.
   - At play time and during Plex library inspection, serve `probe_json` + cached head/tail so Plex gets exact MediaInfo upfront and skips cold NNTP probe round-trips.

### 2.4 Budget-Aware Queue & Resolver Fast-Path
- **Indexer budgets:** Background queue enforces per-indexer daily caps and reserves a configurable share (e.g. 20%) strictly for interactive/play-time searches.
- **Resolver fast-path (`internal/resolver`):** Before running any indexer search, check `validated_releases` for a `ready` row matching `(catalog_key, season, episode, quality_profile)`. If found, load the stored `.nzb` and stream immediately via `internal/usenet`. If absent or `decayed`, fall back to the existing play-time resolver.
- **Playback failure feedback:** If playback hits an all-provider missing article on a stored release, mark the row `decayed` and enqueue a `decay_replace` job.

### 2.5 Show Monitoring Modes
Default when adding a show: **`latest_season`**. Full Sonarr-style option set supported in API and UI:
`latest_season` (default), `all`, `future`, `missing`, `existing`, `recent`, `pilot`, `first_season`, `none`, plus independent `monitor_specials` boolean and per-season/per-episode toggles.

### 2.6 Plex Frontend Visibility
- Config key: `plex.exposeTmdbDiscover` (bool, **default `false`**).
- When `false`, Plex Movies/TV libraries expose only titles in `library_monitors` (and any explicit user collections backed by library items).
- When `true`, Plex additionally exposes the TMDB Discover hub with on-demand play-time fallback.

### 2.7 Admin HTTP API (`internal/admin/`)
All mutating routes enforce Ether's existing owner auth (`Bearer` token + `X-Ether-Request: 1` + `application/json`):
- `GET /api/library/monitors` (filter by `media_type`, `status`, `quality_profile`, `tag`)
- `POST /api/library/monitors` (add movie/show with monitor mode, specials, quality profile, `search_now`)
- `PATCH /api/library/monitors/{key}` / `DELETE /api/library/monitors/{key}`
- `PATCH /api/library/monitors/{key}/episodes` (bulk/single season & episode monitor toggles)
- `POST /api/library/monitors/{key}/search` (auto-search & validate)
- `GET /api/library/monitors/{key}/candidates` (interactive search results with score/size/age/indexer)
- `POST /api/library/monitors/{key}/grab` (manual grab & validate specific candidate)
- `POST /api/library/monitors/{key}/reverify` (immediate full `STAT` + PAR2 check)
- `POST /api/library/monitors/{key}/blocklist` (blocklist current release & queue replacement)
- `GET /api/library/activity` (validation queue + per-indexer daily budget meters + decayed items)
- `POST /api/library/import/arr` (one-way import from Sonarr/Radarr v3 API URL + API key)

---

## 3. Mandatory Ether GUI & Styling Rules

**Every frontend work item MUST follow these rules without exception.**

1. **Use Ether's AppKit Design System — no ad-hoc styling frameworks:**
   - Use `@braedonsaunders/appkit-ui`, `@braedonsaunders/appkit-dashboard`, `@braedonsaunders/appkit-tokens`, and Tailwind CSS v4 utilities that reference semantic tokens.
   - Do **not** install new UI component libraries, CSS-in-JS libraries, or alternative icon packs. Use `lucide-react` for all icons.
2. **Semantic CSS tokens only — full Dark & Light theme parity:**
   - Never hardcode hex, `rgb()`, or raw Tailwind color palettes (`bg-zinc-900`, `text-gray-400`, `#1a1a1a`, etc.).
   - Use existing semantic tokens (`var(--color-bg)`, `var(--color-surface)`, `var(--color-fg)`, `var(--color-fg-subtle)`, `var(--color-border-strong)`, `var(--color-primary)`, `var(--color-primary-fg)`, `var(--on-scrim)`, and AppKit status tokens).
   - Dark is default (`.dark`, `web/src/theme.ts`), and the owner can switch to light mode from the header — every new view and status badge must be legible in **both** themes.
3. **Reuse existing `web/src/components/` primitives:**
   - Drawers/modals: `Drawer.tsx` (respects `--drawer-top: 0px`)
   - Status & health badges: `HealthPill.tsx`, `status.tsx`
   - Cards, posters & artwork: `Poster.tsx`, `Artwork.tsx`, `Kpi.tsx`
   - Toolbars, pickers, tabs, forms & actions: `ToolbarPicker.tsx`, `OverflowTabs.tsx`, `ActionMenu.tsx`, `BulkBar.tsx`, `SaveBar.tsx`, `SettingsRow.tsx`, `ConfigSection.tsx`, `fields.tsx`, `pickers.tsx`, `feedback.tsx`, `layout.tsx`, `workspace.tsx`
   - External app import UI: follow `ProwlarrImport.tsx` and `IntegrationAppCard.tsx` patterns.
4. **Match existing page architecture:**
   - Extend `web/src/pages/libraries/` (and `libraries/browser/`), `web/src/pages/releases/` (`Search.tsx`, `Blocklist.tsx`, `SeasonPinDrawer.tsx`), `web/src/pages/activity/`, and `web/src/pages/settings/` rather than inventing disconnected navigation or divergent layouts.
5. **Strict i18n compliance:**
   - Never hardcode user-visible English copy in JSX. Add translation keys via `web/src/i18n/` (`en.json`) using `@braedonsaunders/appkit-i18n`.
6. **Required validation gates (every UI branch):**
   - `cd web && pnpm format:check && pnpm typecheck && pnpm test && pnpm i18n status`
   - **Never** commit `internal/admin/dist/`.

---

## 4. Phased Backlog Plan (Small-Agent Sized)

Each item is scoped to a single agent session (`S` effort, except the `M` stretch goal) and lands on Ether's Graft line via `g land` (no git branches or PRs from workers).

| Phase | Ref | Slice | Effort | Depends On |
|---|---|---|---|---|
| **Prereq** | `WI-5043` | Onboard `ether` fork onto Graft (mirror + line + Vogt landing policy) | S | — |
| **1a** | `WI-5028` | Schema & store (`internal/aiolib/store.go`, `aio_library` migrations) | S | `WI-5043` |
| **1a** | `WI-5029` | Full pipelined `STAT` + PAR2 validator (`internal/aiolib/validator.go`) | S | `WI-5028` |
| **1a** | `WI-5030` | Budget-aware background search & validation queue (`internal/aiolib/queue.go`) | S | `WI-5028`, `WI-5029` |
| **1a** | `WI-5031` | Resolver fast-path for `validated_releases` (`internal/resolver/`) | S | `WI-5028` *(relates to `WI-5005`, `WI-5020`)* |
| **1b** | `WI-5032` | Head/tail & container index/probe caching (`internal/aiolib/probe_cache.go`) | S | `WI-5029` |
| **1b** | `WI-5033` | Serve cached probe metadata & head/tail to Plex & playback | S | `WI-5031`, `WI-5032` |
| **2** | `WI-5034` | Admin HTTP API for monitoring, queue & manual actions (`internal/admin/`) | S | `WI-5028`, `WI-5030` |
| **2** | `WI-5035` | Plex Library-only default + opt-in TMDB Discover toggle | S | `WI-5028` |
| **2** | `WI-5036` | Web UI: Discover → "Add to Library" modal (default *Latest season*, full list) | S | `WI-5034` |
| **2** | `WI-5037` | Web UI: Library status views & Show/Episode monitor detail | S | `WI-5034`, `WI-5036` |
| **2** | `WI-5038` | Web UI: Interactive Search & Manual Grab drawer | S | `WI-5037` |
| **2** | `WI-5039` | Web UI: Activity validation queue, indexer budgets & Plex Discover toggle | S | `WI-5034`, `WI-5035` |
| **2** | `WI-5040` | One-way Sonarr/Radarr v3 API library importer (backend + Settings UI) | S | `WI-5034` |
| **3** | `WI-5041` | Tiered periodic re-check scheduler & auto-replacement on decay | S | `WI-5030`, `WI-5031` |
| **Stretch** | `WI-5042` | Newznab RSS sync & automatic quality upgrades | M | `WI-5041` |
