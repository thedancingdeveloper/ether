# Ether Upstream PR Handoff — State of Play & Way of Working

> Snapshot taken: **2026-12-03 00:23 UTC** (post-`v0.3.29` sync + review fixes on `#1046`, `#1051`, `#1084`, `#1085`, `#1086`)
> Upstream repo: `braedonsaunders/ether` (base branch `main`, currently `v0.3.29` @ `b6a22ac22`)
> Fork repo: `thedancingdeveloper/ether` (integration branches `main` and `ether-uplift-integration` @ `e752cdd86`)

---

## 1. Goal & Non-Negotiable Rules

We are upstreaming work from `thedancingdeveloper/ether` (`main` / `ether-uplift-integration`) to `braedonsaunders/ether:main`.

1. **Small, dependency-ordered slices** — never open one big PR.
2. **Explicit dependency ordering** — every PR description states its prerequisites; stacked PRs stay **Draft** until their upstream dependencies merge into `upstream/main` and the branch is rebased/restacked onto `upstream/main`.
3. **Structured commit & PR descriptions** — every commit and PR must clearly list:
   - **User-facing changes**
   - **Backend changes**
   - **Breaking changes**
4. **Reply on GitHub after every fix or rebase** — push updates to the PR branch, then post a concise comment on the PR summarizing what changed and what was verified locally.
5. **Do not touch unrelated work** — keep `/home/vogt/Working/session` (the `vogt` repo) clean; all Ether git work happens in `/home/vogt/Working/session/.scratch/ether-build`.

---

## 2. Repository & Environment

| Item | Value |
|---|---|
| Local Ether checkout | `/home/vogt/Working/session/.scratch/ether-build` (clean on `ether-uplift-integration`) |
| `origin` remote | `https://github.com/thedancingdeveloper/ether.git` |
| `upstream` remote | `https://github.com/braedonsaunders/ether.git` |
| Synced integration commit | `fa15a402b` (`v0.3.29` merged into `ether-uplift-integration`; both `origin/ether-uplift-integration` and `origin/main` updated to `fa15a402b`; tag `v0.3.29` pushed to `origin`) |
| PR branch naming | `pr/01-...` through `pr/26-...` on `origin` (note: `pr/13` closed as duplicate; `pr/15` unused) |
| GitHub CLI | `gh` is authenticated as `thedancingdeveloper` |

### Environment Caveats
- **Go toolchain (`WI-5046`)**: `go` is **not** installed in the current pod image yet. Double-check Go imports, struct/method signatures, and `gofmt` formatting carefully, and note in PR comments that Go tests rely on upstream CI.
- **Web tests (`web/`)**: `node` (`v22.23.5`) and `pnpm` (`10.12.4`) **are** installed. Always pass `--pool=threads` to Vitest (`forks` pool fails with `kill EACCES` in this sandbox):
  ```bash
  cd /home/vogt/Working/session/.scratch/ether-build/web
  pnpm typecheck
  pnpm exec prettier --check <changed-files>
  pnpm exec vitest run --pool=threads src/i18n/catalog.test.ts <targeted-tests>
  ```
- **i18n catalogues**: Any new `t(...)` string in `web/` uses hashed IDs (`m_<14hex>`). Run `pnpm i18n sync`, populate all 19 non-English `web/src/i18n/locales/*.json` files, and verify with `vitest run --pool=threads src/i18n/catalog.test.ts`.

---

## 3. Current State of Play (25 PRs: `#1042`–`#1063`, `#1083`–`#1085`)

Upstream **`v0.3.29`** (`b6a22ac22`) shipped on 2026-12-02 with 4 of our PRs (`#1042`, `#1043`, `#1044`, `#1047`) plus upstream `#1002`. All remaining ready PRs and non-AIO draft PRs are clean against `v0.3.29` and queued for **`v0.3.30`**.

### A. Shipped in `v0.3.29` (4 PRs)
| PR | Branch | Status | Notes |
|---|---|---|---|
| **#1042** | `pr/01-usenetbench-concurrent-streams` | **MERGED** | Shipped in `v0.3.29`. |
| **#1043** | `pr/02-stream-health-sample-scaling` | **CLOSED (shipped)** | Cherry-picked onto `v0.3.29` release branch with authorship preserved. |
| **#1044** | `pr/03-plex-play-start-latency` | **CLOSED (shipped)** | Cherry-picked onto `v0.3.29` release branch with authorship preserved. |
| **#1047** | `pr/06-tmdb-disk-cache` | **CLOSED (shipped)** | Cherry-picked onto `v0.3.29` release branch with authorship preserved. |

### B. Open & Ready for `v0.3.30` Review/Merge (9 independent PRs — all clean vs `v0.3.29`)
| PR | Branch | Head | Draft? | Notes |
|---|---|---|---|---|
| **#1045** | `pr/04-usenet-conn-limit-form` | `eababa011` | No | Clean vs `v0.3.29`; ready for `v0.3.30` pending screenshot review. |
| **#1046** | `pr/05-newznab-configurable-timeout` | `2ce03f223` | No | Review fixes pushed & replied (`SearchRequest` IDs, breaker counts whole-search timeout, fallback + playback ceiling tests, `SearchRescue` budget; `go test -race` passed). |
| **#1048** | `pr/07-usenet-ipv4-breaker-recovery` | `df3855645` | No | Clean vs `v0.3.29`; queued for `v0.3.30` re-review. |
| **#1049** | `pr/08-usenet-hedge-limit-fix` | `3261f9a12` | No | Clean vs `v0.3.29`; queued for `v0.3.30` re-review. |
| **#1051** | `pr/10-logging-plumbing-store` | `31e065e8b` | No | Review fixes pushed & replied (`Put` size arg + unified logging test, store timing gate w/ real logger stack, grouped masking preserved, `sql_op` allowlist; `go test -race` passed). |
| **#1053** | `pr/14-disable-default-tmdb-libraries` | `b8567847d` | No | Clean vs `v0.3.29`; queued for `v0.3.30` re-review. |
| **#1083** | `pr/24-playback-resume-health-verified` | `fa1c0fd8f` | No | **Approved / Queued for `v0.3.30`** (maintainer added small in-memory follow-up commit). |
| **#1084** | `pr/25-playback-audio-fallback-cache` | `7e1a850f1` | No | Review fixes pushed & replied (candidate-set + all-languages key, completed-search-only caching, repeat-play/invalidation/incomplete tests; `go test -race` passed). |
| **#1085** | `pr/26-plexbench-cli` | `6aa34c753` | No | Review fixes pushed & replied (moved to `tools/plexbench`, origin-scoped token redirect stripping, `206` + `Content-Range` verification, individual-seek percentiles, bounded discovery, `gofmt`; `go test -race` passed). |
| **#1086** | `pr/27-plex-artwork-caching-reliability` | `6e860894a` | No | Review fixes pushed & replied (finite 512 MiB budget w/ async eviction + restart test, bounded pending fetches + `Close()` cancel, slow success won't clear newer 429 pause, visibility-aware lookup + version-checked 7d cache; `go test -race` passed). |

### C. Open Draft Stacked Non-AIO PRs (3 PRs — all restacked cleanly on `v0.3.29`)
| PR | Branch | Head | Draft? | Depends On | Notes |
|---|---|---|---|---|---|
| **#1050** | `pr/09-usenet-stat-pipeline-prefetch` | `ad407bb6a` | **Draft** | `#1048`, `#1049` (`#1002` shipped in `v0.3.29`) | Rebased onto `v0.3.29` (`newPool` conflict resolved); `typecheck` + 23/23 i18n tests passed. |
| **#1062** | `pr/11-debug-logging-usenet-newznab` | `7dc2f897b` | **Draft** | `#1051` | Restacked strictly on updated `#1051` (dropped old `#1046`/`#1050` merges). |
| **#1063** | `pr/12-debug-logging-admin-catalog-tmdb` | `b6beb6808` | **Draft** | `#1051`, `#1053` | Restacked on updated `#1051` + `#1053` (preserved `MeasureSearch`, `buildURLs`, `egress.WithOperatorCredential`, disk cache). |

### D. Open Draft AIO Library Stack (`#1054`–`#1061` — paused pending maintainer design feedback)
| PR | Branch | Head | Draft? | Depends On | Summary |
|---|---|---|---|---|---|
| **#1054** | `pr/16-aiolib-store-validator` | `45895e176` | **Draft** | `#1050`, `#1053` | AIO Library 1/8: schema, store, pipelined STAT/PAR2 validator. |
| **#1055** | `pr/17-aiolib-validation-queue` | `490e1672b` | **Draft** | `#1054` | AIO Library 2/8: budget-aware background search & validation queue worker. |
| **#1056** | `pr/18-aiolib-resolver-recheck-rss` | `18193dfde` | **Draft** | `#1055` | AIO Library 3/8: resolver fast-path, periodic re-check scheduler, Newznab RSS upgrades. |
| **#1057** | `pr/19-aiolib-probe-cache-serve` | `ccb9df8be` | **Draft** | `#1056` | AIO Library 4/8: head/tail probe caching & serving to Plex/playback. |
| **#1058** | `pr/20-aiolib-admin-api-wiring` | `f472626c6` | **Draft** | `#1057`, `#1053` | AIO Library 5/8: admin HTTP API, startup services, Plex Library-only default. |
| **#1059** | `pr/21-aiolib-ui-library-status` | `006e4e471` | **Draft** | `#1058` | AIO Library 6/8: Web Add-to-Library drawer, status/monitor views, All tab. |
| **#1060** | `pr/22-aiolib-ui-search-activity` | `9ba38bf87` | **Draft** | `#1059` | AIO Library 7/8: Web interactive search drawer, Activity queue, budgets, Plex Discover toggle. |
| **#1061** | `pr/23-sonarr-radarr-integration` | `3cac6e3c6` | **Draft** | `#1058`, `#1060` | AIO Library 8/8: Sonarr & Radarr v3 import/sync, Services cards, Libraries view. |

*Paused intentionally until maintainer gives design/scope feedback on the AIO Library series. Two newer AIO/Libraries perf commits on the integration branch are waiting to be folded in when `#1054`–`#1061` are next rebased:*
- `a4317189a` — `aiolib: fix validation_queue claim bottleneck and sample large NZB STATs` (folds into `#1054`/`#1055`)
- `212442f71` — `libraries: batch-enrich monitors, virtualize list, and use native lazy posters` (folds into `#1058`/`#1059`, plus `web/src/lib/api.ts` lazy poster exemption)

### E. Closed
| PR | Branch | Reason |
|---|---|---|
| **#1052** | `pr/13-scoped-admin-api-keys` | Closed as duplicate of `#1034`/`#1039`. Maintainer invited contributing the Settings UI on top of `#1039` via `#1034` if desired. |

---

## 4. Dependency & Restack Order

```mermaid
flowchart LR
  subgraph Independent["Independent (Ready for v0.3.30)"]
    P1045["#1045"]
    P1046["#1046"]
    P1048["#1048"]
    P1049["#1049"]
    P1051["#1051"]
    P1053["#1053"]
    P1083["#1083"]
    P1084["#1084"]
    P1085["#1085"]
  end

  P1048 --> P1050["#1050 (Draft)"]
  P1049 --> P1050

  P1051 --> P1062["#1062 (Draft)"]
  P1051 --> P1063["#1063 (Draft)"]
  P1053 --> P1063

  P1050 --> P1054["#1054..#1061 (Draft AIO Stack)"]
  P1053 --> P1054
```

### Next Restack Triggers
1. **When `#1048` and `#1049` merge into `upstream/main`**:
   - Rebase `pr/09-usenet-stat-pipeline-prefetch` (`#1050`) onto `upstream/main`, force-push with `--force-with-lease`, and mark `#1050` ready (`gh pr ready 1050 --repo braedonsaunders/ether`).
2. **When `#1051` merges**:
   - Rebase `pr/11-debug-logging-usenet-newznab` (`#1062`) onto `upstream/main`, push, and mark ready.
3. **When `#1051` and `#1053` both merge**:
   - Rebase `pr/12-debug-logging-admin-catalog-tmdb` (`#1063`) onto `upstream/main`, push, and mark ready.
4. **AIO Library stack (`#1054`–`#1061`)**:
   - Wait for maintainer's architectural feedback on design/scope before rebasing onto `v0.3.29`+ and folding in `a4317189a` and `212442f71`.

---

## 5. Way of Working (Playbook for Next Agent)

### Step 1 — Poll for New Comments / Merges
```bash
gh pr list --repo braedonsaunders/ether --author thedancingdeveloper --state all --limit 50 \
  --json number,state,isDraft,headRefName,updatedAt,comments \
  --jq 'sort_by(.number) | .[] | select(.number >= 1042) | {number, state, isDraft, updatedAt, lastBy: (.comments[-1].author.login // null), lastAt: (.comments[-1].createdAt // null)}'
```
To inspect full issue comments and inline review comments on a specific PR `<N>`:
```bash
gh pr view <N> --repo braedonsaunders/ether --comments
gh api repos/braedonsaunders/ether/pulls/<N>/comments --jq '.[] | {path, line, user: .user.login, created_at, body}'
```

### Step 2 — Check Out, Fix, Verify, Push
```bash
cd /home/vogt/Working/session/.scratch/ether-build
git fetch origin upstream --tags
git checkout <branch>
# apply edits...
# if web/ changed:
cd web && pnpm typecheck && pnpm exec vitest run --pool=threads src/i18n/catalog.test.ts <tests>
# if Go is available in the pod (post WI-5046 rollout):
# go test -race <touched-packages>
git commit -m "<clear message with User-facing / Backend / Breaking changes>"
git push --force-with-lease origin <branch>
```

### Step 3 — Reply on the PR
```bash
gh pr comment <N> --repo braedonsaunders/ether --body "<concise bullet list of fixes + verification>"
```

### Step 4 — Keep `ether-uplift-integration` Clean
Return to `ether-uplift-integration` when done so the checkout isn't left dangling on a PR branch.
