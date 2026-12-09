# Ether: show only streamable titles on stock v0.3.33 (WI-5371 spike)

Date: 2026-12-09. Code read of upstream `v0.3.33` (`ba88bfb4a`, = `origin/main`).
All `file:line` refs are against that commit.

**Status of measurements:** none yet. `ether-clean` (B1, WI-5351) still awaits
the owner claim and nzbvault is not wired as its indexer (N2, WI-5355). Every
answer below is from code; the "Live measurement still owed" section lists what
to measure once B1 + N2 are live.

## Goal

The fork shows Plex users only titles that have a validated release. Find the
stock mechanism that gives the same result, fed by nzbvault.

## Option 1 — Availability gating (`IndexerIDs=[nzbvault]`)

How it works:

- Config: `internal/config/availability.go:5-48`. `Monitor`/`Verify` off by
  default; `IndexerIDs` empty = all indexers (`:12`).
- Feed polling: empty `t=search` head polls every 30 min, ≤100 releases/page,
  gap pages up to `MaxPages`; ≥3 s between requests to one indexer; default
  budget 10% of the indexer's daily limit (else 1,000 → 100 requests/day)
  (`internal/availability/README.md`, "Owner controls", "Sticky release gate").
  Due-retry searches: ≤10 titles/min on the ladder 0…8h then 24h.
- Gate opens permanently on verified evidence, or on an unverified match once
  the official date has passed.

**Disqualifying limit: the gate only covers recent titles.**

- Movies: only titles released within `MovieEvidenceDays` (default 60, max 366,
  `internal/admin/validate.go:333`) are gated. The SQL lets every older movie
  through: `released_ts<=cutoff OR …` (`internal/catalog/availability_gate_sql.go:95-100`,
  cutoff set at `internal/availability/hidden_sql.go:230-232`).
- Shows/episodes: window is 24 h (`internal/availability/discovery.go:47`,
  `hidden_sql.go:233-236`); shows premiered before that bypass the check
  (`availability_gate_sql.go:138-142`).
- The README is explicit: availability "never removes catalogue/search results
  because evidence is missing".

So a 2019 film with no release on nzbvault is still shown. Option 1 hides only
"too new to be out yet" titles. It is a useful complement, not the answer.

Cost when enabled with nzbvault as the only feed: ~48 head polls/day plus gap
pages and ≤ due-retry searches within the default 100/day budget (to be
confirmed live; nzbvault reports its own `apilimits`).

## Option 2 — Hosted `list_source` plugin fed by nzbvault

How it works:

- `list_source` is allowed on `integration` and `extension` kinds
  (`internal/plugins/manifest.go:110`; constant `contract.go:59`).
- A library can take its titles from configured sources:
  `LibraryCatalog` (owner-selected catalogue sources, list sources keyed
  `list:`) or `LibraryCollection` (exactly one collection's titles)
  (`internal/core/library.go:33-55`, `Library.Sources []string` at `:480`).
  That gives a real "only these titles" library, which option 1 cannot.
- One list sync reads at most 2,000 titles: `MaxListItems = stremio.MaxCatalogItems`
  (`internal/plugins/list_items.go:10-22`, `internal/stremio/addon.go:34`);
  owner may lower, never raise (`runtime_limits.go:68,190`).

### Can a hosted `.etherpkg` plugin reach `nzbvault.nzbvault.svc:8080`?

**Only if that hostname is not a configured indexer host. Once N2 adds nzbvault
as an indexer at that URL, every plugin fetch to it is refused, whatever the
owner grants.**

Path for `http.fetch` from a hosted plugin (`internal/plugins/hosted.go:498`
→ host fetch):

1. `internal/plugins/host.go:493` calls `CheckIndexerNetwork(u.Hostname())`
   first. `host.go:262-264` returns `errIndexerNetwork` ("configured indexers
   must use the indexer host API", `host.go:259`) when `IsIndexerHost` matches.
   `IsIndexerHost` is wired to `App.isConfiguredIndexerHost`
   (`internal/app/plugins.go:100,956-985`), which compares the hostname of
   every Newznab indexer URL (`internal/newznab/plugin_nzb.go:65-77`), the
   Prowlarr URL, and built-in site links. Exact hostname, port ignored.
   This runs before any grant check; the same guard is in
   `local_hosts.go:237`, `addon_bridge.go:42`, `preview_host.go:43`, and the
   remote-plugin factory (`app/plugins.go:369`).
2. If the host is not an indexer: the URL must be declared in
   `permissions.network` or covered by an owner grant
   (`host.go:500-515`). Owner grants (`Grants.LocalHosts`) accept any exact
   host or `host:port` (`local_hosts.go:36-45`, via
   `safefetch.NormalizeTrustedHost`), so `nzbvault-x.nzbvault.svc:8080` can be
   granted.
3. Granted hosts become trusted for the dial (`host.go:523-525`,
   `operator_hosts.go:134-151`); a trusted host may resolve to a private
   ClusterIP (only unspecified/multicast/loopback-without-grant/metadata are
   refused, `internal/safefetch/safefetch.go:282-297,306-325`). An *untrusted*
   host resolving to 10.x is refused (`safefetch.go:315-317`), so a manifest
   `network` entry alone is not enough: the owner grant is required.
4. Note: `*.svc` names are not "local network hosts" to Ether
   (`local_hosts.go:124-147` treats only dotless, `.local`, `.lan`,
   `.home.arpa` and private IP literals as local), so the plugin settings page
   will not offer the one-click "allow" prompt; the owner types the grant.

Answer: **yes with an owner exact-host grant, provided the plugin talks to a
hostname that is not the indexer's.** Running both Newznab and the list
endpoint behind the single hostname `nzbvault.nzbvault.svc` does not work.
Fix: give the list endpoint its own Service name (e.g.
`nzbvault-catalog.nzbvault.svc:8080`). Using a second name for the same API
would be routing around a deliberate guard; a separate Service that serves
only the non-Newznab catalogue endpoint is the honest shape. **Operator
decision.**

Not yet run: a live fetch from a scratch plugin on `ether-clean` (needs B1).

### Does nzbvault need a new endpoint?

Yes. Newznab has no "list every title with a release" call: `t=search`,
`t=movie`, `t=tvsearch` are per-query and paged by release, not by title. The
plugin needs e.g. `GET /api/v1/titles/available?type=movie|tv&cursor=…&limit=…`
returning `{tmdb_id|imdb_id|tvdb_id, type, first_seen, last_verified}` with a
stable order and an etag/`updated_since` filter. (nzbvault source was not in
this checkout; if such an endpoint already exists, this item shrinks to wiring.)

### Is 2,000 per sync enough?

Today: Radarr ≈ 1,390 movies + Sonarr ≈ 428 shows ≈ 1,818. One combined list
is already at 91% of the cap and would silently truncate as it grows. Split by
type, which libraries are anyway (Movies = 1, TV = 2, `library.go:18-19`):
movies 1,390/2,000 (70%), shows 428/2,000. Plan a third list (e.g. movies by
year band) once movies pass ~1,800; a `LibraryCatalog` library takes several
sources (`Sources []string`), so the split stays invisible to viewers.

## Option 3 — Arr-mirrored libraries (+ option 1)

- An Arr-backed library takes membership from one Radarr/Sonarr connection
  (`library.go:27-31`), snapshot in `arr_titles`
  (`internal/catalog/arr_snapshot.go:17-21`), synced by
  `internal/app/arr_catalogue.go:44`.
- Membership is everything in Arr, not "has a release": `hasFile`/
  `episodeFileCount` are only used for playback paths
  (`internal/app/arr_files.go:20,160`, `arr_snapshot.go:62`).
- **It cannot be combined with option 1:** `PagingFilter` returns early for a
  library whose only source is an Arr catalogue
  (`internal/availability/hidden_sql.go:208-210`), so no gate applies.

So option 3 shows "what Arr wants", including titles nzbvault has nothing for.
It does not meet the goal.

## Comparison

| | 1 Availability gate | 2 list_source plugin | 3 Arr library (+1) |
|---|---|---|---|
| Hides old titles with no release | No (window ≤366 d / 24 h) | **Yes** | No |
| Source of truth | Ether's own feed polls | nzbvault | Radarr/Sonarr |
| Freshness | ~30 min poll | hourly list refresh | Arr webhook/sync |
| New code | none | plugin + nzbvault endpoint | none |
| Blocker | — | indexer-host guard: needs separate hostname | gate bypassed for Arr libraries |
| Load on nzbvault | ≤~100 req/day default | ~24–48 list calls/day | none |

## Recommendation

**Option 2**, with option 1's movie gate left on (default 60 days) as a
cheap guard for brand-new titles in the built-in catalogue. Option 2 is the
only stock mechanism that gives "only titles with a release".

## Follow-up items (worker-sized)

1. **nzbvault: available-titles endpoint** — paged, by type, stable cursor,
   `updated_since`; unit tests. (nzbvault repo, S–M.)
2. **ops: separate Service `nzbvault-catalog`** in namespace `nzbvault`
   exposing only that endpoint (or the whole pod, path-limited by auth key),
   distinct from the Newznab indexer hostname. (ops PR, S.)
3. **Plugin skeleton `nzbvault-lists`** — hosted `.etherpkg`, kind
   `integration`, `list_source` with two lists (movies, shows), `network`
   declaring `nzbvault-catalog.nzbvault.svc:8080`, API key as a plugin secret,
   paging to 2,000, refresh 1h. Kept fork-local (estate-specific). (M.)
4. **ether-clean install + live measurement** — install the package, owner
   grants the exact host, create catalogue libraries Movies/TV from the two
   lists; measure sync time, item counts, nzbvault request rate, and time from
   a new release to appearing. Also measure option 1 numbers below. (S, after B1+N2.)
5. **Overflow split** — add a third movie list when the movie count passes
   ~1,800. (S, later.)

## Live measurement still owed (after B1 + N2)

- Option 1: nzbvault requests/day with `Monitor` on and `IndexerIDs=[nzbvault]`;
  time from a release appearing in nzbvault to the gate opening.
- Option 2: confirm a plugin fetch to the indexer hostname fails with
  `errIndexerNetwork` and to a second Service name succeeds with an owner grant.

## Question for the operator

Confirm option 2 (nzbvault list-source plugin, with a separate
`nzbvault-catalog` Service hostname so Ether's indexer-host guard does not
block it), plus option 1's 60-day movie gate as a complement?
