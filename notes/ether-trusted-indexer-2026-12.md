# Trusting a pre-verified source on the clean branch (WI-5372, T1)

Date: 2026-12-09. Base read: upstream tag `v0.3.33` (e27f60480). Design only, no code.
Parent: WI-5381 (fork reset). Replaces fork issue #16 / WI-5245.

## Problem

In v0.3.33 a release only counts as verified after Ether's own check: archive
header inspection, a spread STAT sample across every volume, and an optional
PAR2 first-article check (`internal/stream/health.go:15-34`). A pass is cached
in `resolver_verified` for `healthTTL` (6 h; `internal/resolver/healthcache.go:60-111`).
The ready fast path only tries releases that are verified, known-cached or
vaulted (`internal/resolver/ready_auto.go:111`). So every cold nzbvault release
pays the full check at first play, even though nzbvault has already checked it
(`nzbvault:lastvalidated`, `nzbvault:status`, `nzbvault:verification_level`).

Nothing in v0.3.33 lets an outside party say "healthy": the Newznab indexer
config has no trust field (`internal/config/config.go:449-539`), `applyAttr`
parses no health attribute (`internal/newznab/parse.go:304-386`), and the
health hub lookup acts only on `unplayable`/`dead` (`internal/releasehealth/service.go:318`).

## What we already have for free

- Ether already **reports** `ok` outcomes to the hub (`service.go:420-440`), and
  the hub schema already carries `ok` with an `at` timestamp per key
  (`lookup` response `Results[key].{Status,At}`).
- The lookup is already done at play time on two keys: search keys from release
  metadata (`CheckSearch`, `service.go:213`) and a **content key** built from
  the NZB's message ids (`checkNZB`, `service.go:233-257`). The content key
  binds a verdict to the exact articles, not to a name.
- The hub URL (`releaseHealth.hubUrl`) and `lookup` switch are existing owner
  settings. nzbvault can serve the hub API (N5/N6).

## The three seams

### Seam 1: per-indexer `trustPrevalidated` + validated-at attribute

- **Change.** `config.Indexer` gets `TrustPrevalidated bool` (+ sources-file
  validation, API/console parity per the #1226 rule, i18n). `applyAttr` parses
  `validated`/`lastvalidated` + status onto `core.Release`. Resolver: when the
  indexer is trusted and the stamp is fresh, `markVerified` before the check.
  Files: `config/config.go`, `config/sources_file.go`, settings API + `web/`
  console control, `newznab/parse.go`, `core/release.go`, `resolver/healthcache.go`,
  `resolver/ready_auto.go`. About 150-250 lines incl. console, ~10 files.
- **Play-time checks kept.** Head/tail probe on Open; segment reads fail over.
  Full STAT sample is skipped for fresh claims.
- **Staleness bound.** min(attribute age bound, `healthTTL`); attribute is per
  search result, so it can be hours stale at play.
- **Wrong claim.** Binds trust to a release *name/guid*, not content: a
  reposted or different NZB under the same guid inherits trust. Failure at play
  → MarkBad as today, but the indexer is trusted again next result.
- **Upstream.** Low. It is a new owner setting (the #1226 "no new settings"
  rule) and a non-standard Newznab attribute for one indexer.

### Seam 2: positive `ok` verdict from the release-health hub (recommended)

- **Change.** In `releasehealth.lookup`, return a positive result when every
  queried content key is `ok`, `response.Complete` is true and `At` is within a
  bound; the resolver treats that as a verified pass for that release
  (`markVerifiedKeys` with a hub-sourced flag) and skips the full STAT sample.
  Files: `releasehealth/service.go` (+ an `OK` return / small result type),
  `resolver/healthcache.go` (accept hub verdict), the resolver call site that
  runs `CheckNZB` before `checkHealthCachedKeys`, tests. About 60-120 lines,
  3-4 files, **no config, no console, no i18n**.
- **Play-time checks kept.** Archive header inspection (needed for Open anyway,
  cached), the head/tail probe, and a **cheap live sample**: STAT of the first
  and last article of the main video plus one middle article (3 STATs instead
  of the full spread). Any miss falls back to the full check.
- **Staleness bound.** `At` must be within `min(healthTTL, 6h)`; a hub `ok`
  older than that is ignored. Trust is only taken on the **content key**
  (message ids), never on search keys alone.
- **Wrong claim.** Cheap sample or open fails → `noteFailedHealth` + MarkBad as
  today, the hub-sourced verified row is deleted, and Ether reports `dead`/`incomplete`
  back to the hub (already wired), which flips the hub's own verdict. The same
  content key is not trusted again for `failedHealthTTL` and, after MarkBad,
  not at all.
- **Upstream.** Medium-high. It completes a feature the maintainer already
  shipped (the hub records `ok`), adds no setting, follows "behaviour from data
  Ether already has" (#1054 item list) and is symmetric with dead verdicts.
  Risk: maintainer may want trust limited to `verification_level` or provider
  overlap (hosts already sent in the lookup).

### Seam 3: push NZBs into Ether's vault with health set

- **Change.** `vault.PutRequest` and the import path get a health field and
  title ids (`internal/vault/contract.go:165-179`; importer and
  `internal/app/vault_admin.go:143,210-246` give imported records unknown
  health and no title ids). nzbvault would bulk-push via `POST /vault/import`.
  Files: vault contract, importer, admin handler, resolver vault lookups,
  probably the store schema. 200-400 lines, 5-8 files.
- **Play-time checks kept.** Same as today for vaulted releases (open-time
  probe); vaulted releases already bypass the verified gate in `ready_auto`.
- **Staleness bound.** None natural: a vault record is durable. Would need a
  re-push or expiry job — background work Ether should not own.
- **Wrong claim.** A bad vault record keeps being chosen until play fails;
  stale health with no refresh path. Duplicates nzbvault's store in Ether.
- **Upstream.** Low. Looks like the declined "separate NZB store" in #1054.

## Recommendation: seam 2

Smallest diff, no setting, content-bound trust, an existing correction loop
(Ether reports failures back to the same hub), and the best upstream fit. It
also pairs with N5/N6 (nzbvault speaking the hub API), which we need anyway for
dead verdicts. Seam 1 stays as a fork-only fallback if the maintainer refuses.

### Rules

1. Trust only a `complete` response whose **content key** status is `ok`.
2. `At` present and `now - At <= min(healthTTL, 6h)`; future `At` (> 5 min skew) is ignored.
3. Never trust in speculative / background contexts (`lookupEnabled` already excludes them).
4. Always run archive inspection + head/tail probe + 3-article cheap sample.
5. A failure at play drops the verified row, MarkBads as today, and reports to the hub.
6. Hub down, timeout, slot busy, budget exhausted → behave exactly as v0.3.33.

### Failure cases

- F1 Hub says `ok` but articles expired since → cheap sample misses → full check → fails → MarkBad + `dead` report.
- F2 Hub stale (`At` old) → ignored, full check.
- F3 Hub returns `ok` for search keys but no content key / mismatched NZB → ignored.
- F4 Hub lies or is compromised → bounded by the cheap sample and probe; worst case one failed open and failover, same as a 6 h-old local verdict today.
- F5 Provider mismatch (hub checked on a different backbone) → the lookup already sends Ether's provider hosts; hub must answer for them, else `unknown`.
- F6 Hub slow → lookup deadline/slot rules unchanged; no wait added to the play path.
- F7 Clock skew → rule 2.

### Tests (numbered)

1. Lookup disabled or no hub → identical behaviour to v0.3.33 (existing resolver and releasehealth suites pass unchanged).
2. Fresh complete `ok` on content key → release marked verified with hub source; full STAT sample not run; cheap sample (first, middle, last) run.
3. `ok` with `At` older than the bound → full check runs.
4. `ok` with missing or future `At` → full check runs.
5. `ok` only on search keys, not content key → full check runs.
6. `Complete=false` with `ok` → full check runs.
7. Cheap-sample miss after hub `ok` → full check runs; on failure release is MarkBad, verified row removed, `dead`/`incomplete` reported to hub.
8. Speculative/background context → hub `ok` ignored.
9. Hub `dead`/`unplayable` behaviour unchanged (existing tests).
10. Ready fast path (`ready_auto`) treats a hub-verified release as `verified`.
Each test must fail without its change.

## Build split (replaces placeholder WI-5373)

- **T2a — releasehealth: return a fresh positive hub verdict.** `service.go`
  lookup/`CheckNZB` report `ok`+`At` for content keys under rules 1-3, 6.
  Tests 1, 3-6, 8, 9. Sonnet; small.
- **T2b — resolver: honour the hub verdict with a cheap live sample.** Use T2a's
  result in the health path and `ready_auto`; add the 3-article sample;
  failure path rule 5. Tests 2, 7, 10. Sonnet; Opus review (data integrity).
  Depends on T2a, C1.
- **T2c — measure on ether-clean.** Cold play-start time for nzbvault releases
  before/after, with nzbvault serving the hub API (N5/N6). Depends on T2b, N5/N6.

## Draft upstream proposal (for E3; not posted)

> **Title:** Release health: let a fresh `ok` verdict from the hub skip the full sample
>
> **Problem**
> Ether already reports `ok` outcomes to the release-health hub, and the hub
> returns them with a timestamp, but lookup only acts on `dead` and
> `unplayable`. A release that another instance checked minutes ago still pays
> the full STAT sample on first play, which is most of the time to playable for
> a cold release.
>
> **Change**
> When lookup is on and the hub returns a complete `ok` for the release's
> content key (built from the NZB's message ids) that is newer than the verified
> cache TTL, treat it as a passed check. Ether still inspects the archive
> headers, runs the head/tail probe and STATs the first, a middle and the last
> article of the main video; any miss falls back to the full check. A failure at
> play time is marked bad as today and reported back to the hub, so the hub's
> verdict corrects itself. Search-key matches alone are never trusted. No new
> settings: it follows the existing hub URL and lookup switch.
>
> **Checks**
> New unit tests for fresh, stale, future-dated, incomplete and search-key-only
> verdicts, the cheap-sample fallback and the failure report; existing
> releasehealth and resolver suites unchanged. `go vet`, `make lint`.
>
> **AI assistance**
> This change was designed and written with help from an AI coding assistant
> (Claude). I reviewed and tested it.
