# Upstream-carry ledger

Every fork commit we run that upstream (`braedonsaunders/ether`) does not have yet. `estate/ether-align` reads this file: the first column of each table row is matched against deployed commits, and the "Upstream PR" column is looked up live with `gh pr view`. Keep one row per line; keep the table header row.

How to edit:
- First column: a git SHA (7+ chars) once the change is on `deploy/0.3.30`, else the graft changeset ID. A row may list several, comma-separated.
- Upstream PR: `#NNNN`, or `-` when none is open.
- Status is a hint only; the live PR state is authoritative.
- Drop-when: the condition after which the row (and the carried commit) goes away on the next rebase onto an upstream release.

Mapping graft changesets to git SHAs: not done yet. `deploy/0.3.30` does not exist until oversight configures the graft mirror export (WI-5198). Once it does, replace each changeset ID with the SHA of the matching commit.

| Fork commit / changeset | Subject | Upstream PR | Status | Drop-when |
| --- | --- | --- | --- | --- |
| pr/37 (changeset TBD) | Log provider, pool wait and outcome on usenet body fetches | #1189 | open upstream | merged in a release |
| pr/38 (changeset TBD) | usenet: cap prefetch STAT pipelines and stop single read timeouts tripping the breaker | #1190 | open upstream | merged in a release |
| pr/39 (changeset TBD) | sessions: answer viewer capacity with 503 and stop expired grants saturating a viewer | #1191 | open upstream | merged in a release |
| pr/40 (changeset TBD) | sessions: bound WebDAV prepare waits under the client timeout | #1192 | open upstream | merged in a release |
| pr/41 (changeset TBD) | telemetry: add an off-by-default OpenTelemetry package | #1193 | open upstream | merged in a release |
| pr/42 | held branch, not yet proposed | - | held | proposed upstream and merged, or abandoned |
| pr/43 | held branch, not yet proposed | - | held | proposed upstream and merged, or abandoned |
| pr/44 | held branch, not yet proposed | - | held | proposed upstream and merged, or abandoned |
| pr/45 | held branch, not yet proposed | - | held | proposed upstream and merged, or abandoned |
| pr/46 | held branch, not yet proposed | - | held | proposed upstream and merged, or abandoned |
| c030f7fe5fae4 | matcher change | #1187 (upstream implementing) | upstream implementing via #1187 | drop on next upstream release |
| c6fa1454444da | matcher / episode-title change | #1187 (upstream implementing) | upstream implementing via #1187 | drop on next upstream release |
| c067793f0803b | matcher / episode-title change | #1187 (upstream implementing) | upstream implementing via #1187 | drop on next upstream release |
| c7ae9848a3f17 | episode-title change (tip of backlog-2 at 0.3.30-otel) | #1187 (upstream implementing) | upstream implementing via #1187 | drop on next upstream release |
| c4a77bd9b11d9 | first of the 20 backlog-2 changesets (c4a77bd9b11d9 … c7ae9848a3f17); remaining 15 IDs TBD from `g log --repo ether --at backlog-2` | - | seed incomplete | map to git SHAs once `deploy/0.3.30` exists |
| #1054 | aiolib: add AIO library schema, store, and pipelined STAT/PAR2 release validator | #1054 | open upstream | merged in a release |
| #1055 | aiolib: add budget-aware background search and validation queue worker | #1055 | open upstream | merged in a release |
| #1056 | aiolib: add resolver fast-path, periodic re-check scheduler, and Newznab RSS upgrades | #1056 | open upstream | merged in a release |
| #1057 | aiolib: add head/tail probe caching and serve cached probe metadata to Plex and playback | #1057 | open upstream | merged in a release |
| #1058 | aiolib: wire AIO Library admin HTTP API, startup services, and Plex Library-only default | #1058 | open upstream | merged in a release |
| #1059 | web: add AIO Library Add-to-Library drawer, Library status/monitor views, and All tab | #1059 | open upstream | merged in a release |
| #1060 | web: add AIO Library interactive search drawer, Activity validation queue, budgets, and Plex Discover toggle | #1060 | open upstream | merged in a release |
| #1061 | arr: add Sonarr and Radarr v3 library import, ongoing sync, Services cards, and Libraries view | #1061 | open upstream | merged in a release |
| #1141 | Store indexed NZB files durably under the data dir and heal evicted ready releases | #1141 | open upstream | merged in a release |
| #1154 | Bound and paginate the AIO library activity queue | #1154 | open upstream | merged in a release |
| #1157 | webdav: add hardened /webdav/ready tree of pre-validated AIO library releases | #1157 | open upstream | merged in a release |
| #1158 | aiolib: keep managed Arr titles monitored and honour ownership tags | #1158 | open upstream | merged in a release |
| #1159 | arrreconcile: add opt-in Arr disk retirement reconciler, runbook, and E2E pipeline test | #1159 | open upstream | merged in a release |
| #1160 | plugins: add permission-gated aiolib/libraries host RPCs and read-only plugin libraries UI | #1160 | open upstream | merged in a release |
| #1161 | plugins: add self-contained feed-library-sync example plugin | #1161 | open upstream | merged in a release |
| #1167 | aiolib: resolve title and year names in validation queue activity API and UI | #1167 | open upstream | merged in a release |
| #1169 | Allow updating installed plugins in place from a .etherpkg file | #1169 | open upstream | merged in a release |
| #1170 | aiolib: search indexers concurrently, tag queue work as background, and expose idle validation capacity | #1170 | open upstream | merged in a release |
