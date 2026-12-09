# Live fork config mapped onto stock Ether v0.3.33 (WI-5369, C4)

Written 2026-12-09. Sources:

- **Live config.** ops `apps/ether/deployment.yaml` and `externalsecret.yaml`. The image is `0.3.30-f1dc08f0f824`.
- **Settings.** `estate/NOTES.md` ("Configuration in place") and `estate/backlog-indexing-tuning-2026-12.md`. The worker session had no owner token, so it did not read the live `/api/config`. Settings marked "per NOTES" come from these docs. Check them against the owner API at cutover, selecting fields only.
- **Upstream code.** Tag `v0.3.33` of braedonsaunders/ether. File:line references below are into that tag unless marked *fork*.

Secrets appear as `(set)`. No value appears in this file.

## 1. Sonarr and Radarr

The fork env is read in *fork* `internal/config/arr_sync.go:135-138`. Upstream has no `ETHER_SONARR_*` or `ETHER_RADARR_*` variables. Instead it uses `ArrIntegration` rows (`internal/config/arr.go:16-28`), declared either in `ETHER_SOURCES_FILE` under `arrIntegrations` (`internal/config/sources_file.go:27-30,45`) or as JSON in `ETHER_ARR_INTEGRATIONS` (`arr.go:13`).

| Live setting | Current value | v0.3.33 equivalent |
|---|---|---|
| `ETHER_SONARR_URL` | `https://sonarr.sprooty.com/sonarr/` | `arrIntegrations[id=sonarr-main].url`, kind `sonarr` (`arr.go:18-21`). The trailing `/` is trimmed and upstream appends `/api/v3/series` (`arr.go:153-161`). |
| `ETHER_SONARR_API_KEY` (secret `ether-arr-sync` ← Infisical apps/prod `PERSONAL_ARR_SONARR_API_KEY`) | (set) | `apiKeyFile: /run/secrets/ether/sonarr-api-key` (`sources_file.go:27-30`). Mount it from an ExternalSecret with the same remote key. |
| `ETHER_SONARR_SYNC_ENABLED` | `true` | No flag. A row that is present and not `disabled` (`arr.go:23`) is synced. |
| `ETHER_SONARR_SYNC_INTERVAL_MINUTES` | `60` | No equivalent. Upstream schedules the Arr catalogue resync adaptively, at 5–30 min depending on size (`internal/app/arr_catalogue.go:27`). For push updates, set `webhookBaseUrl` (`arr.go:32`). |
| `ETHER_RADARR_URL` | `https://radarr.sprooty.com/` | `arrIntegrations[id=radarr-main]`, kind `radarr`. |
| `ETHER_RADARR_API_KEY` (← `PERSONAL_ARR_RADARR_API_KEY`) | (set) | `apiKeyFile: /run/secrets/ether/radarr-api-key`. |
| `ETHER_RADARR_SYNC_ENABLED` / `_INTERVAL_MINUTES` | `true` / `60` | Same as Sonarr above. |
| Fork sync mode (import, no downloads queued) | read-only | `mode: "readonly"` (the default, `arr.go:140-145`). `full` mode adds Ether as a download client (`arr.go:80-82`), which we do not want. |

## 2–3. Usenet providers, indexers and nzbvault: `ETHER_SOURCES_FILE` draft

Set `ETHER_SOURCES_FILE=/run/ether/sources.json` (`sources_file.go:17`). The parser rejects unknown fields (`sources_file.go:169`). Rows declared in the file are locked against console edits, matched by `id` (`SourceFileLocks`, `sources_file.go:73-81`).

| Live setting | Current value (per NOTES) | v0.3.33 equivalent |
|---|---|---|
| Frugal aunews / asnews / eunews | priorities 0/1/2, 20 connections each | `usenet.providers[]` with ids `frugal-au`, `frugal-as`, `frugal-eu` (`config.go:423-447`). The draft also sets `backbone: "frugal"` (`config.go:446`), so that a "no such article" from one Frugal server is not asked again of the others. |
| Frugal bonus backfill | priority 4, backfill, 20 connections | `frugal-bonus`, `backfill: true` (`config.go:434`). |
| Usenet usernames | (set) | A literal `username` field. Only `password` takes a file (`passwordFile`, `sources_file.go:35`), so the username is written into the file when it is rendered. |
| Usenet password | (set) | `passwordFile: /run/secrets/ether/frugal-password` (and `frugal-bonus-password`). |
| Indexers: one-off Prowlarr import (DrunkenSlug, NZBFinder, omgwtfnzbs working; NinjaCentral budgeted; TorrentLeech off) | Prowlarr | The draft uses direct Newznab rows for the two indexers in scope: `drunkenslug` and `omgwtfnzbs` (`sources_file.go:52-70`). Prowlarr redacts keys, so the keys must come from the indexer sites themselves (`backlog-indexing-tuning-2026-12.md:92`). NZBFinder and NinjaCentral can be added the same way if they are kept. TorrentLeech is dropped. |
| nzbvault indexer (N2) | `http://nzbvault.nzbvault.svc:8080` (newznab `/api`); key from Infisical cicd/prod `NZBVAULT_ETHER_NEWZNAB_KEY` (secret `nzbvault-newznab`) | `indexers[id=nzbvault]`, priority 0, `unlimitedDailyLimit: true` (`config.go:458`), `apiKeyFile: /run/secrets/ether/nzbvault-newznab-key`. The NetworkPolicy must keep egress to `nzbvault.nzbvault.svc:8080`. |
| Per-indexer `maxRequestsPerMinute` (*fork* `config.go:468-470`) | e.g. 60 for omgwtfnzbs | No field. Upstream learns pacing per host from 429/`Retry-After` (`internal/newznab/pacer.go:70-95`) and caps by `dailyLimit` (`config.go:454`). If omgwtfnzbs still trips at 1 req/s on stock, that becomes a carry item. |
| Per-indexer `optional` (*fork* `config.go:472-477`) | set on budgeted indexers | No equivalent. It only affects fork aiolib library validation, so it goes with C6 (see the carry note below). |

The draft (`ETHER_SOURCES_FILE`). Username placeholders are uppercase. Secrets come from files under `/run/secrets/ether/`, one key per file, projected from ExternalSecrets.

```json
{
  "arrIntegrations": [
    {"id": "sonarr-main", "kind": "sonarr", "name": "Sonarr", "url": "https://sonarr.sprooty.com/sonarr",
     "mode": "readonly", "apiKeyFile": "/run/secrets/ether/sonarr-api-key"},
    {"id": "radarr-main", "kind": "radarr", "name": "Radarr", "url": "https://radarr.sprooty.com",
     "mode": "readonly", "apiKeyFile": "/run/secrets/ether/radarr-api-key"}
  ],
  "usenet": {
    "providers": [
      {"id": "frugal-au", "name": "Frugal AU", "host": "aunews.frugalusenet.com", "port": 563, "tls": true,
       "username": "FRUGAL_USERNAME", "passwordFile": "/run/secrets/ether/frugal-password",
       "connections": 20, "priority": 0, "backbone": "frugal"},
      {"id": "frugal-as", "name": "Frugal AS", "host": "asnews.frugalusenet.com", "port": 563, "tls": true,
       "username": "FRUGAL_USERNAME", "passwordFile": "/run/secrets/ether/frugal-password",
       "connections": 20, "priority": 1, "backbone": "frugal"},
      {"id": "frugal-eu", "name": "Frugal EU", "host": "eunews.frugalusenet.com", "port": 563, "tls": true,
       "username": "FRUGAL_USERNAME", "passwordFile": "/run/secrets/ether/frugal-password",
       "connections": 20, "priority": 2, "backbone": "frugal"},
      {"id": "frugal-bonus", "name": "Frugal bonus backfill", "host": "bonus.frugalusenet.com", "port": 563, "tls": true,
       "username": "FRUGAL_BONUS_USERNAME", "passwordFile": "/run/secrets/ether/frugal-bonus-password",
       "connections": 20, "priority": 4, "backfill": true}
    ]
  },
  "indexers": [
    {"id": "nzbvault", "name": "nzbvault", "url": "http://nzbvault.nzbvault.svc:8080",
     "apiKeyFile": "/run/secrets/ether/nzbvault-newznab-key", "priority": 0, "enabled": true,
     "unlimitedDailyLimit": true},
    {"id": "drunkenslug", "name": "DrunkenSlug", "url": "https://api.drunkenslug.com",
     "apiKeyFile": "/run/secrets/ether/drunkenslug-api-key", "priority": 1, "enabled": true},
    {"id": "omgwtfnzbs", "name": "omgwtfnzbs", "url": "https://api.omgwtfnzbs.org",
     "apiKeyFile": "/run/secrets/ether/omgwtfnzbs-api-key", "priority": 2, "enabled": true}
  ]
}
```

Check the hostnames against the live provider rows at cutover: the bonus host is inferred from Frugal's naming, not read from the owner API.

**Load check (done).** On a v0.3.33 checkout, `config.Open` was run with `ETHER_SOURCES_FILE` pointing at this draft and the secret files replaced by test values (a scratch test, not committed). It passed: 2 Arr rows, 4 providers and 3 indexers loaded; every `*File` secret resolved; and all rows came back locked by id. Loading it on the `ether-clean` pod is still to do: that needs the operator's owner claim on B1 and a mounted secret volume.

## 4. Library scope

| Live behaviour | v0.3.33 equivalent |
|---|---|
| `plex.exposeTmdbDiscover=false` (*fork* `config.go:293-296`): Plex lists only titles in the Library, not TMDB Discover | No field. Upstream libraries are built from catalogue sources: the built-in TMDB sources plus one source per Arr connection (`internal/app/catalogue_sources.go:52-67`). To match, back the Plex Movies and TV libraries with the `arr:radarr-main` and `arr:sonarr-main` sources only, and take the TMDB sources out of those libraries. |
| "Plex shows only monitored, **ready** titles" (fork aiolib: `validated_releases` ready gate, `/webdav/ready`) | Partly covered. Upstream's Arr snapshot keeps the titles Arr has *downloaded*: movies with `hasFile`, shows with `episodeFileCount>0` (`internal/catalog/arr_snapshot.go:60-69`). It has no "validated on usenet / ready" state: aiolib is fork-only. Keep or drop is decision C6. |
| Tags `sonarr`/`radarr` and the "From Sonarr/Radarr" collections (NOTES gotcha 7) | Replaced by the Arr-sourced libraries above, which resync themselves (`arr_catalogue.go:27`). The tags and the one-off import are no longer needed. |

## 5. Plex published port and WinrarPlex coexistence: definite answer

**v0.3.33 registers `plex.publicPort` with remote access off.** `fix/plex-coexist` is not needed, and no carry item is raised for it.

- `internal/plextv/registrar.go:1214`: `reg.Port = r.wanPort(cfg)` is set unconditionally, before the `EffectiveRemoteAccess()` block. Only `reg.Address` is gated, at `:1215-1219`. `wanPort` returns `plex.publicPort` when it is set (`:819-821,831-840`).
- The commit is `d8ccc8cbd` ("Register the configured public port with remote access off"), our #994, which the maintainer merged via the v0.3.28 release branch. It is an ancestor of `v0.3.33`.
- The regression test `internal/plextv/coexist_registration_test.go:14` `TestRegistrarRegistersPublicPortWithoutRemoteAccess` passes on v0.3.33.

| Live setting | Value | v0.3.33 |
|---|---|---|
| `plex.publicPort` | 32450 | Same key (`config.go:292`), honoured with remote access off. |
| `plex.remoteAccess` / `plex.useUpnp` | false / false | Same keys (`config.go:290-291`). |
| `plex.customUrls` | `["https://ether.int.sprooty.com:443"]` | Same key. Alternatively `ETHER_PUBLIC_URL` (`internal/config/public_url_env.go:17`), which is what `ether-clean` uses: it then publishes only that URL (`registrar.go:896-908`), and the registered port becomes its port, 443 (`public_url_env.go:161-180`, `registrar.go:832-834`). Either way, Ether no longer registers `IP:32400`. |

## 6. OTel, trusted proxies, TMDB

| Live setting | Value | v0.3.33 |
|---|---|---|
| `ETHER_OTEL` | `1` | Same name (`internal/config/telemetry.go:9`). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://192.168.1.75:14318` | Same name (`telemetry.go:14`). |
| `OTEL_TRACES_SAMPLER_ARG`, `OTEL_RESOURCE_ATTRIBUTES` | `1.0`, `deployment.environment=estate` | Standard OTel SDK env, read by the SDK. Keep both. |
| `ETHER_TRUSTED_PROXIES` | `10.42.0.0/16` | Same name (`internal/config/trusted_proxies_env.go:15`; our #986 is upstream). |
| `catalog.tmdbKey` (set from Infisical apps/prod `TMDB_READ_ACCESS_TOKEN`, gotcha 6) | (set) | On stock: the official image `ghcr.io/braedonsaunders/ether:0.3.33` bakes in the bundled key, so nothing is needed. To pin our own key, use `ETHER_TMDB_API_KEY` (`internal/tmdb/tmdb.go:72`; operator lock `operator_policy.go:283`) from an ExternalSecret. If we ever build a custom image again, this env is required. |
| `TZ` | `Australia/Sydney` | Unchanged. |
| nzbvault collector sidecar (`collect ether`, reads `ether.db` and `aiolib/nzb`) | running | Not Ether config. On stock it has no `aiolib/nzb` to read, so it goes with C6. |

## Carry items

- **None for Plex coexistence**: it is upstream (item 5).
- **Indexer `optional`** has no upstream equivalent and only matters if aiolib is carried. It is raised in Vogt as part of the C6 decision (see the WI-5369 handoff).
- **`maxRequestsPerMinute`**: not carried for now. The upstream learned pacer replaces it; revisit only if omgwtfnzbs rate-limits on stock.
