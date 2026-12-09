# AIO Library stash (WI-5347)

Upstream declined the AIO Library stack (`braedonsaunders/ether` #1054–#1061
and the stacked PRs), verdict comment of 2026-12-07 on #1054. The work is kept
as annotated tags, not branches. Nothing was deleted or force-pushed: the
branches below stay where they were.

Every tag is `stash/aio-2026-12/<name>`, annotated, pointing at the branch tip
as of 2026-12-09. Restore a branch with
`git branch <new> <tag>` (or `git switch -c <new> <tag>`).

## Verdict categories

- **declined**: the maintainer rejects the piece as written, or it is a
  separate store, queue, importer, file store or toggle that Ether already
  covers. Named in the verdict under "What we're not taking, and why", or
  implied by it.
- **wanted as small PR, piece N**: the maintainer asks for the idea rebuilt
  as a small PR on today's code. N is the numbered piece in the verdict
  (1–10).
- **to discuss**: the verdict asks for a separate conversation, or does not
  name the item.

The verdict mentions the stack as a whole and the ten pieces. It does not give
a category per PR number. Each row's category is this fork's reading of the
verdict text, and the notes column gives the reason.

## Rows

| Tag | Branch | SHA | Upstream PR | Verdict | Notes |
|---|---|---|---|---|---|
| `stash/aio-2026-12/ether-0.3.30-integration` | `ether-0.3.30-integration` | f1dc08f0f8240e8c4bfb4b65d7e721fc0885509c | none (fork deployed line) | declined | Fork line that carries the AIO stack. The verdict covers the stack as a whole. |
| `stash/aio-2026-12/ether-uplift-integration` | `ether-uplift-integration` | 1f24c933c6c7975cf21b6bbc25ca87abe99a0b98 | none (fork line) | declined | Fork integration line carrying the AIO stack. |
| `stash/aio-2026-12/deploy-0.3.30` | `deploy/0.3.30` | aaf22499739c457e72d997ee62a131d1198b5766 | none (fork line) | declined | Fork deploy line carrying the AIO stack. |
| `stash/aio-2026-12/integration-0313` | `integration/0313` | ceeea28c3221330c0c194c0cf6150ea540d9448c | none (fork line) | declined | Fork integration line carrying the AIO stack. |
| `stash/aio-2026-12/integration-0314` | `integration/0314` | c3f2ca632654552fdf4d1ecf3c45e8e8597e557a | none (fork line) | declined | Fork integration line carrying the AIO stack. |
| `stash/aio-2026-12/graft-batch-3` | `graft/batch-3` | 66a07ffe9869950ffde3a19947d34cb01741f8be | none (graft batch line) | declined | Graft batch line carrying the AIO stack. |
| `stash/aio-2026-12/pr-16-aiolib-store-validator` | `pr/16-aiolib-store-validator` | 79a410d2160a4b441d94e69309c648adca554975 | #1054 | declined | Separate AIO store (replaced by the vault). Validator sampling ideas go to piece 2 via #1215 and #1225. |
| `stash/aio-2026-12/pr-17-aiolib-validation-queue` | `pr/17-aiolib-validation-queue` | 685a82235ec4824331425edafca658e9a9b51e0a | #1055 | declined | Separate AIO validation queue. |
| `stash/aio-2026-12/pr-18-aiolib-resolver-recheck-rss` | `pr/18-aiolib-resolver-recheck-rss` | b90ce50f9d4e3dedef95e6bb1307736665fa1c34 | #1056 | declined | Resolver fast-path, re-check scheduler and RSS upgrades are separate machinery. Ideas go to pieces 3 and 5. |
| `stash/aio-2026-12/pr-19-aiolib-probe-cache-serve` | `pr/19-aiolib-probe-cache-serve` | 1c3f5ca2d675827c0f4e45e7302e062678eaa604 | #1057 | wanted as small PR, piece 1 | Faster starts from bytes already read, keyed to the existing probe store. |
| `stash/aio-2026-12/pr-20-aiolib-admin-api-wiring` | `pr/20-aiolib-admin-api-wiring` | f8c904fb24c6e9e6b7d781cb306ab23a075e4caf | #1058 | declined | AIO admin API and startup services. The Plex library-only default is declined. |
| `stash/aio-2026-12/pr-21-aiolib-ui-library-status` | `pr/21-aiolib-ui-library-status` | 800accfff25e8afb6bc49cc62374e7b67f3a9df3 | #1059 | declined | Add-to-Library drawer and All tab are tied to the separate AIO library store. Follow state is piece 8. |
| `stash/aio-2026-12/pr-22-aiolib-ui-search-activity` | `pr/22-aiolib-ui-search-activity` | 1ed5eb4c2b6c4dbd60032593d4879490ed73cb46 | #1060 | declined | Includes the "Expose TMDB Discover" toggle (declined) and the separate AIO queue. |
| `stash/aio-2026-12/pr-23-sonarr-radarr-integration` | `pr/23-sonarr-radarr-integration` | 245afddbfd8e1a5a37599f6a3a735daa293e49ae | #1061 | declined | Separate Sonarr/Radarr importer. Ether already has Arr sync. Ownership tags are piece 6. |
| `stash/aio-2026-12/pr-28-aiolib-durable-nzb-store` | `pr/28-aiolib-durable-nzb-store` | 18041ce1041370435bb451aad3a9c0af1b450197 | #1141 | declined | Separate AIO NZB file store. All NZBs go through the one vault. |
| `stash/aio-2026-12/pr-29-aiolib-activity-pagination` | `pr/29-aiolib-activity-pagination` | 21553b1bb6d771e549be7c7defb316a93e976916 | #1154 | wanted as small PR, piece 9 | Server-side pages for activity (named in piece 9). |
| `stash/aio-2026-12/pr-30-webdav-ready-tree` | `pr/30-webdav-ready-tree` | 075938688a55a31297cd315e7a8f32168ebb5bed | #1157 | to discuss | The maintainer asked for a separate talk about the owner-only `/webdav/ready` folder. |
| `stash/aio-2026-12/pr-31-arr-ownership-tags` | `pr/31-arr-ownership-tags` | a1e38963302479cf7510e25fd1267ca8ef0b3acd | #1158 | wanted as small PR, piece 6 | Arr ownership tags (`keep-local`, `ether-stream`). |
| `stash/aio-2026-12/pr-32-arr-reconciler-and-runbook` | `pr/32-arr-reconciler-and-runbook` | ecacbe1636b92ce830c327f3fa5440e95892a09a | #1159 | declined | Disk-retirement reconciler, named as declined. Ether never deletes owner files without the owner choosing them. |
| `stash/aio-2026-12/pr-33-plugin-aiolib-host-and-readonly-libraries` | `pr/33-plugin-aiolib-host-and-readonly-libraries` | 2b02aceb6f14bea2fd1436876b22c9ad8a3170a7 | #1160 | wanted as small PR, piece 10 | Plugin source ownership and read-only plugin libraries. Piece 10 asks for grant-checked calls, not new RPCs. |
| `stash/aio-2026-12/pr-34-feed-library-sync-plugin` | `pr/34-feed-library-sync-plugin` | 12c87aedced853f65557f5cc4a41dcc413e49513 | #1161 | to discuss | Not named in the verdict. Adding titles from a list must not start searches (verdict bullet on background work). |
| `stash/aio-2026-12/pr-35-aiolib-activity-titles` | `pr/35-aiolib-activity-titles` | 6376fa3f70a152bc662be5a2d71c3bf0d2e481ba | #1167 | wanted as small PR, piece 9 | Title and year names in activity (the #1167 idea named in piece 9). |
| `stash/aio-2026-12/pr-36-aiolib-validation-throughput` | `pr/36-aiolib-validation-throughput` | 4e295371e9dd031d26426904d9244a81e6fe2630 | #1170 | declined | Background indexer search queue. The verdict declines background searches that happen without a play or an owner request. |
| `stash/aio-2026-12/pr-47-aiolib-optional-indexers-budget` | `pr/47-aiolib-optional-indexers-budget` | 9f2861951c184d54a9808f83c1c035d4c2546087 | #1209 | wanted as small PR, piece 4 | Fairer indexer budget: charge only for requests that go out. |
| `stash/aio-2026-12/pr-48-aiolib-queue-resilience-and-history` | `pr/48-aiolib-queue-resilience-and-history` | 74e72c77ff71b1c297b0d9dcaee0c9db980cfbea | #1211 | declined | Speculative NZB grabs and the separate AIO queue are declined. Refund and host-busy ideas are in piece 4. |
| `stash/aio-2026-12/pr-49-aiolib-activity-hotlinks` | `pr/49-aiolib-activity-hotlinks` | a05c191dc9863d2e924a1b4cb0c9028c66b204e5 | #1210 | wanted as small PR, piece 9 | Hotlinks from activity to titles (the #1210 idea named in piece 9). |
| `stash/aio-2026-12/pr-50-aiolib-validator-sampling-and-earlystop` | `pr/50-aiolib-validator-sampling-and-earlystop` | 799987c14dd849f508f6c9eec8290ff4869b4574 | #1215 | wanted as small PR, piece 2 | Early stop (the #1215 idea named in piece 2). |
| `stash/aio-2026-12/pr-53-aiolib-two-stage-stat-probe` | `pr/53-aiolib-two-stage-stat-probe` | d9a5ad4e957646613c14725311bae64706f9c5d0 | #1225 | wanted as small PR, piece 2 | Two-stage strided sample (named in piece 2). |
| `stash/aio-2026-12/wi-5215-aiolib-otel` | `wi-5215-aiolib-otel` | 5355e43e8554ff479f6cba651ca6fca5fdc32334 | none (held fork branch) | declined | AIO OpenTelemetry work, held. Part of the AIO stack. |
| `stash/aio-2026-12/wi-5218-aiolib-sample-concurrency` | `wi-5218-aiolib-sample-concurrency` | 3e037bb034d86206db5223e0fc620faa5575cb9a | none (held fork branch) | declined | AIO sample concurrency, held. The sampling idea goes to piece 2 via #1225. |
| `stash/aio-2026-12/wi-5222-queue-requeue` | `wi-5222-queue-requeue` | 6ff817a30da4b7fba66fee4f607013f042387670 | none (held fork branch) | declined | Bulk requeue for AIO library jobs. Part of the separate AIO queue. |
| `stash/aio-2026-12/main` | `main` | 8846eb1de482404282dbb1113124a24fc21c6559 | none (fork `main`) | declined | Pre-reset non-mirror `main` (a merge into `ether-uplift-integration`); `main` reset to upstream v0.3.33 per operator approval (WI-5366). |
