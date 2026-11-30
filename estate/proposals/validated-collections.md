# Pre-validated releases for collections

A proposal for discussion with the Ether maintainer. Ether today picks and checks a release only when someone presses play. This doc compares that with a download-style pipeline (nzbvfs) that validates releases ahead of time. It proposes a way to get most of the benefit without searching the whole TMDB catalogue.

Code references are to Ether `main` at `c47da4e`. Measurements are from a home deployment (one Usenet account with several regional servers, three Newznab indexers). Provider and host names have been removed.

## 1. The gap

### How nzbvfs does it

In nzbvfs, the arr app (Sonarr/Radarr) picks a release when a title is added, the way a downloader would. Before the job is marked complete, nzbvfs:
- STATs every article of every file;
- decides whether PAR2 can repair any gaps;
- caches the head, the tail and the container index of each file.

It re-checks completed jobs on a schedule, because articles expire and get taken down. When you press play, the release is already known to be complete and its index is already on disk.

```mermaid
flowchart LR
    A[Title added in Sonarr/Radarr] --> B[Indexer search, quality profile]
    B --> C[Grab NZB]
    C --> D[STAT every article]
    D --> E{Complete or repairable?}
    E -- yes --> F[Cache head, tail, index]
    E -- no --> B
    F --> G[(Validated release)]
    G --> H[Periodic re-check]
    H -- articles gone --> B
    G --> P[Play: instant, already verified]
```

### How Ether does it

Ether's library is a catalogue of TMDB metadata. A release is chosen at play time, from an indexer search run when the viewer presses play:
- The resolver searches, ranks the candidates and fetches NZBs, then runs a sampled health check (`internal/resolver/resolver.go:936`, `internal/stream/health.go`).
- The check STATs about 24 articles per file: 12 at the head (about 9 MB), and 12 spread from the first article to the last, including both. It adds volume boundaries and 2 BODY probes (`health.go:230-421`).
- With `resolver.optimisticStart=true`, which is needed to fit Plex's ~5 s start deadline, the top candidate is played before any check (`resolver.go:1598-1625`). The check then runs in the background and only marks the release bad for the *next* resolve (`racing.go:84-110`).

```mermaid
flowchart LR
    P[Viewer presses play] --> S[Indexer search]
    S --> R[Rank candidates, fetch NZBs]
    R --> O{optimisticStart?}
    O -- yes --> PL[Play top candidate, unchecked]
    O -- no --> HC[Sampled check: ~24 articles]
    HC --> PL
    PL --> X{Missing article mid-stream?}
    X -- yes --> F[ffmpeg reconnects ~3 s, then failover]
    F --> D[Client often drops the stream]
    X -- no --> OK[Plays]
```

### What this costs in practice

| Symptom | Seen | Cause |
|---|---|---|
| Cold start over Plex's 5 s deadline | 8.8-9.2 s per cold resolve with defaults (serial check) | Search, NZB fetch and check all happen inside the start window |
| Start still slow after tuning | 2-3 s per resolve, but more than 10 s to first frame | The decision and start requests resolve separately, and the timeline request waits on the owner lock |
| Plays, then stops | Release missing an article at about 20 MB played unchecked | optimisticStart skips the check, and the sampled check wouldn't have covered 20 MB anyway |
| False pass in offline bench | 4 of 16 resolved 4K remuxes passed the check, then failed on read | Gaps between sample points |
| Failover is visible | about 3 s of ffmpeg reconnect retries before switching | ffmpeg's reconnect on Ether's own `/src/` input |

Every play pays the selection and verification cost on the playback path. nzbvfs pays it once, off the path.

## 2. Constraints specific to Ether

- **The catalogue is all of TMDB.** Validating everything ahead of time isn't reasonable. It would mean hundreds of thousands of searches against indexer API limits, millions of STATs, and results that go stale as articles expire.
- **Ether already has collections.** These are user-curated lists, such as "From Sonarr" with about 430 shows and "From Radarr" with about 1,400 movies in this deployment. They mark what a household actually intends to watch, so they are the natural boundary for ahead-of-time work.
- **Some state already exists.** Past outcomes are recorded in `resolver_reputation`, `resolver_availability` and `resolver_bad`, and there is a next-episode prefetch. These can be building blocks.

## 3. Proposal A: validate what's in a collection

Any title added to a collection gets its releases searched, fully checked and stored. They are re-checked on a schedule. Play then starts from a known-good release with no search or check in the start window.

```mermaid
flowchart TB
    subgraph Background["Background (off the playback path)"]
        A[Title added to a collection] --> Q[(Validation queue)]
        Q --> S[Indexer search: quality profile]
        S --> N[Fetch NZBs: top K candidates]
        N --> V[STAT all articles, pipelined]
        V --> E{Complete or repairable?}
        E -- yes --> K[(validated_releases:<br/>title, release, NZB, index, checked_at)]
        E -- no --> B[(resolver_bad)]
        K --> T[Re-check scheduler]
        T --> V
    end
    subgraph Play["Play time"]
        P[Press play] --> L{Validated release for title + profile?}
        L -- yes --> I[Open from stored NZB and index: no search]
        L -- no --> R[Today's resolver path]
    end
    K -.-> L
```

### Lifecycle of a stored release

```mermaid
stateDiagram-v2
    [*] --> Queued: title added to collection
    Queued --> Checking: worker picks it up
    Checking --> Valid: all articles present (or PAR2 repairable)
    Checking --> Rejected: gaps not repairable
    Valid --> Rechecking: re-check due
    Rechecking --> Valid: still complete
    Rechecking --> Rejected: articles gone
    Rejected --> Queued: search for a replacement
    Valid --> Failed: missing article during playback
    Failed --> Queued
    Valid --> [*]: title removed from collection
```

### Details

- **Scope:** titles in a collection only. For shows, start with the aired episodes of seasons in progress and the next N episodes, not the whole back catalogue (see A2 below).
- **How many releases per title:** keep the top K valid candidates per quality profile, for example K=2. Playback then has an instant failover target too.
- **Cost of a check:**
  - STAT is cheap and pipelined. A 2 GB episode is about 2,700 articles, roughly 40 pipelined batches of 64, which takes seconds and almost no bandwidth.
  - Indexer API calls are the real limit, so the queue must respect each indexer's daily budget.
- **Re-check cadence:** frequent soon after posting, when takedowns happen, then rarer. For example: 1 day, then 7 days, then 30 days. Also re-check on demand when a play fails.
- **At play time:**
  - With a stored release, skip the search, the NZB fetch and the check. The start window is left with only opening the file.
  - Without one, fall back to today's path, so nothing regresses.
- **Storage:** small, about one row per stored release. The NZB and a few MB of head, tail and index cache per release are optional.

## 4. Alternatives

### A2. Validate on intent, not membership

Validate only what's likely to be played soon: in-progress titles, the next episode of anything watched in the last N days, and titles added to a watchlist or "Up next". This is the smallest cost and has the best hit rate per indexer call. It extends the existing next-episode prefetch, but titles that are first plays still pay today's cost.

### B. Cache verdicts lazily (no ahead-of-time search)

Keep today's play-time resolver, but persist the result of every full check, and run a full background STAT after each optimistic start (in batches of 64). The verdict is keyed by NZB/release id and stored with a time to live. The next play of that release, by anyone, is instant and safe. This costs no extra indexer calls and is the simplest change, but every first play is still slow and unverified.

### C. Make the play-time path safe enough

Leave pre-validation out and fix the start path instead:
- STAT the first ~60 MB in one pipelined batch even under optimisticStart (+100-300 ms);
- after the start, check the full article list in the background and switch release before the read head reaches a gap;
- fail over at once on the first article missing from every provider, with no ffmpeg reconnect;
- reuse the decision's resolve for the start request, and keep the timeline request off the owner lock.

This is needed whatever else is chosen, because titles outside any collection still play. On its own it doesn't remove search and selection from the start window.

### D. Arr-driven (nzbvfs-style)

Let Sonarr or Radarr choose the release, the way nzbvfs does: Ether acts as the download client and validates what's grabbed. That reuses mature quality-profile logic and existing users' setups, but it ties Ether to the arr stack, which is outside its current design.

### Comparison

| | Start time, title in scope | First play out of scope | Indexer cost | Effort |
|---|---|---|---|---|
| **A: collections** | Instant, verified | Today's path | Proportional to collection size, plus re-checks | M-L |
| **A2: intent** | Instant, verified | Today's path | Small | M |
| **B: lazy verdicts** | Instant after first play | Slow, unverified | None extra | S |
| **C: safer play path** | ~2-3 s, early gaps caught | Same | None extra | S-M |
| **D: arr-driven** | Instant, verified | Not playable until grabbed | Arr-managed | L |

```mermaid
flowchart LR
    C[C: safer play path<br/>baseline for everything] --> B[B: lazy verdict cache]
    B --> A2[A2: intent-driven pre-validation]
    A2 --> A[A: collection-wide pre-validation]
```

## 5. Recommendation

Stage it, so each step pays off on its own:
1. **C first.** It fixes failures every user sees, and the fixes are small.
2. **B next.** A persistent verdict cache costs nothing in indexer calls, and it is the storage that A and A2 need anyway.
3. **Then A as a per-collection option**, "Keep releases validated", off by default, with A2's "next N episodes" rule for shows. Users who care about instant, reliable starts turn it on for the collections they actually watch.

## 6. Open questions for the maintainer

1. Is there an existing place for per-release state, or should `validated_releases` be a new table next to `resolver_reputation`?
2. Should a stored release pin the quality profile at validation time, or be re-ranked when the profile changes?
3. How should the background queue share indexer API budgets with interactive searches? Should a reserved share go to play-time?
4. Should validation also cache the container index (moov/Cues) so the start path skips probing?
5. Would a per-collection option fit the UI, or should this be a global "pre-validate collections" setting?

---
*Prepared with AI assistance (Claude), from a read of Ether's code and measurements on one deployment.*
