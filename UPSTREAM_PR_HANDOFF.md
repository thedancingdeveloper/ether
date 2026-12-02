# Ether Upstream PR Handoff — State of Play & Way of Working

> Snapshot taken: **2026-12-02 04:01 UTC**
> Upstream repo: `braedonsaunders/ether` (base branch `main`)
> Fork repo: `thedancingdeveloper/ether` (integration branch `ether-uplift-integration`)

---

## 1. Goal & Non-Negotiable Rules

We are upstreaming work from `thedancingdeveloper/ether:ether-uplift-integration` to `braedonsaunders/ether:main`.

1. **Small, dependency-ordered slices** — never open one big PR.
2. **Explicit dependency ordering** — every PR description states its prerequisites; stacked PRs stay **Draft** until their upstream dependencies merge into `upstream/main` and the branch is rebased/restacked onto `upstream/main`.
3. **Structured commit & PR descriptions** — every commit and PR must clearly list:
   - **User-facing changes**
   - **Backend changes**
   - **Breaking changes**
4. **Reply on GitHub after every fix** — push fixes to the PR branch, then post a concise comment on the PR summarizing each change made and what was verified locally.
5. **Do not touch unrelated work** — keep `/home/vogt/Working/session` (the `vogt` repo) clean; all Ether git work happens in `/home/vogt/Working/session/.scratch/ether-build`.

---

## 2. Repository & Environment

| Item | Value |
|---|---|
| Local Ether checkout | `/home/vogt/Working/session/.scratch/ether-build` (currently clean on `ether-uplift-integration`) |
| `origin` remote | `https://github.com/thedancingdeveloper/ether.git` |
| `upstream` remote | `https://github.com/braedonsaunders/ether.git` |
| Synced integration commit | `b2cc39d03` (`upstream/main` merged into `ether-uplift-integration`, pushed to `origin`; 2 already-upstreamed commits dropped) |
| PR branch naming | `pr/01-...` through `pr/23-...` on `origin` (note: `pr/13` closed as duplicate; `pr/15` unused) |
| GitHub CLI | `gh` is authenticated as `thedancingdeveloper` |

### Environment Caveats
- **Go toolchain (`WI-5046`)**: `go` is **not** installed in the current pod image yet (`WI-5046` has landed on `rust-2` in `engine/Dockerfile.pod`, awaiting image build/deploy). Until a pod with Go is rolled out:
  - Double-check Go imports, struct/method signatures, and `gofmt` formatting by reading surrounding files carefully before committing.
  - Note in PR replies when Go tests/race checks rely on upstream CI.
- **Web tests (`web/`)**: `node` and `pnpm` **are** installed. Vitest's default `forks` pool fails with `kill EACCES` in this sandbox — always pass `--pool=threads`:
  ```bash
  cd /home/vogt/Working/session/.scratch/ether-build/web
  pnpm typecheck
  pnpm exec prettier --check <changed-files>
  pnpm exec vitest run --pool=threads src/i18n/catalog.test.ts <targeted-tests>
  ```
- **i18n catalogues**: Any new `t(...)` string in `web/` uses hashed IDs (`m_<14hex>`). Always run `pnpm i18n sync`, populate translations across all 19 non-English `web/src/i18n/locales/*.json` files, and verify with `vitest run --pool=threads src/i18n/catalog.test.ts`.

---

## 3. Current State of Play (22 PRs: `#1042`–`#1063`)

Upstream `v0.3.29` ships tonight; `braedonsaunders` has queued our ready/updated PRs for **`v0.3.30`** immediately after `v0.3.29` releases.

### A. Approved / Ready to Merge for `v0.3.30`
| PR | Branch | Head | Status | Notes |
|---|---|---|---|---|
| **#1042** | `pr/01-usenetbench-concurrent-streams` | `22cf49055` | Open | Maintainer confirmed: *"This looks good to merge."* |
| **#1043** | `pr/02-stream-health-sample-scaling` | `5a1519b06` | Open | Maintainer confirmed: *"this lands in v0.3.30."* |
| **#1045** | `pr/04-usenet-conn-limit-form` | `eababa011` | Open | Ready for `v0.3.30` pending screenshot review. |

### B. Review Fixes Pushed & Replied — Queued for `v0.3.30` Re-Review
| PR | Branch | Head | Draft? | Depends On | Summary of Latest Fixes |
|---|---|---|---|---|---|
| **#1046** | `pr/05-newznab-configurable-timeout` | `09b287e1a` | No | — | `config.Defaults(t.TempDir())`; single overall `context.WithTimeout` in `Client.Search()`; 20-locale i18n sync (`catalog.test.ts` + `indexer-timeout.test.tsx` 24/24 passed). |
| **#1048** | `pr/07-usenet-ipv4-breaker-recovery` | `df3855645` | No | — | Dual-stack reuses `dctx` & skips IP literals; `warmLoop` routed through `admit()` + `c.Date(p.ctx)` before `connectOK()`; added `TestWarmRecoveryProbeHeldUntilFirstCommandSucceeds`. |
| **#1049** | `pr/08-usenet-hedge-limit-fix` | `3261f9a12` | No | — | Added `"errors"` import; `established <= 0` checked before `ErrConnectionLimit`; added `connLimit.closeWake` wait/wake in `dialConn`/`finishClose`. |
| **#1050** | `pr/09-usenet-stat-pipeline-prefetch` | `9edc8638d` | **Draft** | `#1048`, `#1049`, `#1002` | `core.WithBackgroundBudget(...)` in `fetcher_test.go`; matched normalized `"fail@x"`; 20-locale i18n sync + `web/src/lib/health.test.ts` (25/25 passed). |
| **#1051** | `pr/10-logging-plumbing-store` | `6ccda8580` | No | — | Fixed `blobcache` `n.libraryKey` race under `n.mu`, nil `App.log` panic, ungated `time.Now()`, and hashed SQL/cache keys. |
| **#1053** | `pr/14-disable-default-tmdb-libraries` | `b8567847d` | No | — | Fixes pushed in Round 2; queued for `v0.3.30` re-review. |
| **#1062** | `pr/11-debug-logging-usenet-newznab` | `531f4bba8` | **Draft** | `#1051` | Fixed undefined `hedge`, stale `aiolib` import, missing `"log/slog"`; scrubbed message IDs / NNTP commands / hosts / IPs / release names / filenames. |
| **#1063** | `pr/12-debug-logging-admin-catalog-tmdb` | `2c89362ff` | **Draft** | `#1051`, `#1053` | Fixes pushed in Round 2; queued for `v0.3.30` re-review. |

### C. Awaiting Initial Maintainer Review (No Fixes Requested Yet)
| PR | Branch | Head | Draft? | Depends On | Scope |
|---|---|---|---|---|---|
| **#1044** | `pr/03-plex-play-start-latency` | `709d8c606` | No | — | Plex play-start latency (avoid owner-lock contention on timeline progress). |
| **#1047** | `pr/06-tmdb-disk-cache` | `9fe5a2baf` | No | — | Persistent TMDB JSON response & ETag disk cache. |
| **#1054** | `pr/16-aiolib-store-validator` | `45895e176` | **Draft** | `#1050` | AIO Library 1/8: schema, store, pipelined STAT/PAR2 validator. |
| **#1055** | `pr/17-aiolib-validation-queue` | `490e1672b` | **Draft** | `#1054` | AIO Library 2/8: budget-aware background search & validation queue. |
| **#1056** | `pr/18-aiolib-resolver-recheck-rss` | `18193dfde` | **Draft** | `#1055` | AIO Library 3/8: resolver fast-path, re-check scheduler, Newznab RSS upgrades. |
| **#1057** | `pr/19-aiolib-probe-cache-serve` | `ccb9df8be` | **Draft** | `#1056` | AIO Library 4/8: head/tail probe caching & serving to Plex/playback. |
| **#1058** | `pr/20-aiolib-admin-api-wiring` | `e646f04cf` | **Draft** | `#1057`, `#1053` | AIO Library 5/8: admin HTTP API, startup services, Plex Library-only default. |
| **#1059** | `pr/21-aiolib-ui-library-status` | `006e4e471` | **Draft** | `#1058` | AIO Library 6/8: Web Add-to-Library drawer, status/monitor views, All tab. |
| **#1060** | `pr/22-aiolib-ui-search-activity` | `9ba38bf87` | **Draft** | `#1059` | AIO Library 7/8: Web interactive search drawer, Activity queue, budgets, Plex Discover toggle. |
| **#1061** | `pr/23-sonarr-radarr-integration` | `92750d311` | **Draft** | `#1058`, `#1060` | AIO Library 8/8: Sonarr & Radarr v3 import/sync, Services cards, Libraries view. |

*(Note: Maintainer is reviewing the overall ~40k LOC design/scope of `#1054`–`#1061` before line-by-line review.)*

### D. Closed
| PR | Branch | Reason |
|---|---|---|
| **#1052** | `pr/13-scoped-admin-api-keys` | Closed as duplicate of `#1034`/`#1039`. Maintainer invited contributing the Settings UI on top of `#1039` via `#1034` if desired. |

---

## 4. Dependency & Restack Order

```mermaid
flowchart LR
  subgraph Independent["Independent (Ready)"]
    P1042["#1042"]
    P1043["#1043"]
    P1044["#1044"]
    P1045["#1045"]
    P1046["#1046"]
    P1047["#1047"]
    P1048["#1048"]
    P1049["#1049"]
    P1051["#1051"]
    P1053["#1053"]
  end

  U1002["Upstream #1002"] --> P1050
  P1048 --> P1050["#1050 (Draft)"]
  P1049 --> P1050

  P1051 --> P1062["#1062 (Draft)"]
  P1051 --> P1063["#1063 (Draft)"]
  P1053 --> P1063

  P1050 --> P1054["#1054..#1061 (Draft AIO Stack)"]
  P1053 --> P1054
```

### Next Restack Triggers
1. **When `#1048`, `#1049`, and upstream `#1002` merge into `upstream/main`**:
   - Rebase/restack `pr/09-usenet-stat-pipeline-prefetch` (`#1050`) onto `upstream/main` (resolving the `newPool` conflict with `#1002`), force-push with `--force-with-lease`, and mark `#1050` ready (`gh pr ready 1050 --repo braedonsaunders/ether`).
2. **When `#1051` merges**:
   - Rebase `pr/11-debug-logging-usenet-newznab` (`#1062`) onto `upstream/main`, push, and mark ready.
3. **When `#1051` and `#1053` both merge**:
   - Rebase `pr/12-debug-logging-admin-catalog-tmdb` (`#1063`) onto `upstream/main`, push, and mark ready.
4. **AIO Library stack (`#1054`–`#1061`)**:
   - Wait for maintainer's architectural feedback on design/scope before doing heavy rebases or splitting/reshaping.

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
git fetch origin upstream
git checkout <branch>
# apply edits...
# if web/ changed:
cd web && pnpm typecheck && pnpm exec vitest run --pool=threads src/i18n/catalog.test.ts <tests>
# if Go is available in the pod (post WI-5046 rollout):
# go test -race <touched-packages>
git commit -m "<clear message with User-facing / Backend / Breaking changes>"
git push origin <branch>   # or --force-with-lease after a rebase
```

### Step 3 — Reply on the PR
```bash
gh pr comment <N> --repo braedonsaunders/ether --body "<concise bullet list of fixes + verification>"
```

### Step 4 — Keep `ether-uplift-integration` Clean
Return to `ether-uplift-integration` when done so the checkout isn't left dangling on a PR branch.

---

## 6. Upstream Conventions & Lessons Learned

- **Config in tests**: Use `config.Defaults(t.TempDir())` (not `config.Default()`).
- **NNTP test server (`nntptest`)**: Normalizes `<msgid>` to `msgid` without angle brackets.
- **Background check context**: Use `core.WithBackgroundBudget(ctx, fn)` (not `core.WithBackgroundCheck`).
- **Privacy / log scrubbing**: Never log raw SQL, cache keys, message IDs, raw NNTP commands, hosts/IPs, release names, or filenames in debug logs; hash or omit sensitive fields.
- **Logging hot paths**: Gate `time.Now()` behind `log.Enabled(ctx, slog.LevelDebug)` and guard against nil loggers.
- **Upstream CI**: Fork PRs require maintainer approval before GitHub Actions workflows run.
