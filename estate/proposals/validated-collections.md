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

## 4. Proposal B: Sonarr and Radarr as the source of a user's content

Many Ether users already keep their library in Sonarr and Radarr: those apps hold the list of shows and movies the household wants, with quality profiles, monitored seasons and release preferences. This deployment imports about 430 shows and 1,400 movies from them into the "From Sonarr" and "From Radarr" collections. Today that import is a one-off copy of titles, and Ether still picks releases itself at play time.

Proposal B makes the arr apps the source of truth for *which titles and which releases*:
- Ether registers as a **download client** in Sonarr and Radarr, the same way nzbvfs does. The arr's own search, quality profile and release rules pick an NZB and send it to Ether.
- Ether validates the grabbed NZB fully: STAT every article, check PAR2 repairability, cache the head, tail and index. It then reports "complete" back to the arr, or "failed" so the arr blacklists the release and grabs another.
- Ether re-checks stored releases on a schedule. When one decays, Ether reports it, so the arr searches for a replacement.
- Ether keeps its own catalogue and play-time resolver for everything else. A title the arr manages plays from the validated release; any other title plays as today.

```mermaid
flowchart TB
    subgraph Arr["Sonarr / Radarr (user's library)"]
        M[Monitored shows and movies<br/>quality profiles, release rules] --> AS[Arr search on indexers]
        AS --> G[Grab NZB]
        BL[Blocklist release, search again]
    end
    subgraph Ether["Ether as download client"]
        G --> V[STAT all articles, PAR2 check]
        V --> E{Complete or repairable?}
        E -- yes --> K[(Validated release:<br/>NZB, index cache, checked_at)]
        E -- no --> FAIL[Report failed]
        K --> RC[Periodic re-check]
        RC -- decayed --> FAIL
        K --> DONE[Report complete: import path]
    end
    FAIL --> BL --> AS
    DONE --> IMP[Arr imports, marks title available]
    subgraph Play["Play time"]
        P[Press play] --> L{Arr-managed title?}
        L -- yes --> I[Open validated release: no search, no check]
        L -- no --> R[Ether's own resolver path]
    end
    K -.-> I
```

**Why it's attractive**
- **No new selection logic:** quality profiles, preferred words, custom formats, upgrades and episode monitoring already exist in the arr and are tuned by users.
- **Scope is the user's real intent:** only monitored titles are validated, which is the same boundary as collections without a new UI.
- **Indexer cost is managed by the arr:** RSS sync and searches already respect indexer limits. Ether adds no searches of its own for these titles.
- **Failure handling is built in:** "failed download" makes the arr blocklist a bad release and grab the next, which is exactly the replacement loop nzbvfs relies on.
- **Proven:** nzbvfs (and other streaming download clients) work this way today with the same arr setups.

**Costs and open points**
- Ether needs to implement the download-client API the arrs speak, for example the SABnzbd or NZBGet API subset: add NZB, queue, history, delete.
- The arr expects a file path to import. Ether has to expose a virtual library path (or an import shim) that the arr can see, without copying data.
- Users without Sonarr/Radarr get nothing from B, so Ether's own path (and C/D below) still matters.
- Upgrades: when the arr grabs a better release, Ether should swap the stored release and drop the old one.

## 5. Other alternatives

### A2. Validate on intent, not membership

Validate only what's likely to be played soon: in-progress titles, the next episode of anything watched in the last N days, and titles added to a watchlist or "Up next". This is the smallest cost and has the best hit rate per indexer call. It extends the existing next-episode prefetch, but titles that are first plays still pay today's cost.

### C. Cache verdicts lazily (no ahead-of-time search)

Keep today's play-time resolver, but persist the result of every full check, and run a full background STAT after each optimistic start (in batches of 64). The verdict is keyed by NZB/release id and stored with a time to live. The next play of that release, by anyone, is instant and safe. This costs no extra indexer calls and is the simplest change, but every first play is still slow and unverified.

### D. Make the play-time path safe enough

Leave pre-validation out and fix the start path instead:
- STAT the first ~60 MB in one pipelined batch even under optimisticStart (+100-300 ms);
- after the start, check the full article list in the background and switch release before the read head reaches a gap;
- fail over at once on the first article missing from every provider, with no ffmpeg reconnect;
- reuse the decision's resolve for the start request, and keep the timeline request off the owner lock.

This is needed whatever else is chosen, because titles outside any collection still play. On its own it doesn't remove search and selection from the start window.

### Comparison

| | Start time, title in scope | Title out of scope | Who picks the release | Indexer cost | Effort |
|---|---|---|---|---|---|
| **A: collections** | Instant, verified | Today's path | Ether | Proportional to collection size, plus re-checks | M-L |
| **B: Sonarr/Radarr** | Instant, verified | Today's path | The arr (user's profiles) | Arr-managed, none extra from Ether | L |
| **A2: intent** | Instant, verified | Today's path | Ether | Small | M |
| **C: lazy verdicts** | Instant after first play | Slow, unverified | Ether | None extra | S |
| **D: safer play path** | ~2-3 s, early gaps caught | Same | Ether | None extra | S-M |

```mermaid
flowchart LR
    D[D: safer play path<br/>baseline for everything] --> C[C: verdict cache<br/>shared storage]
    C --> B[B: Sonarr/Radarr download client<br/>for arr users]
    C --> A[A: collection pre-validation<br/>for everyone else]
```

## 6. Recommendation

Stage it, so each step pays off on its own:
1. **D first.** It fixes failures every user sees, and the fixes are small.
2. **C next.** A persistent store of validated releases and verdicts costs nothing in indexer calls, and both A and B need it.
3. **Then B and A, side by side.** B gives users who already run Sonarr/Radarr instant, verified starts with no new selection logic and no extra indexer load. A ("Keep releases validated" per collection, with A2's "next N episodes" rule for shows) covers users without an arr stack, and curated collections that aren't in an arr.

## 7. Open questions for the maintainer

1. Is there an existing place for per-release state, or should `validated_releases` be a new table next to `resolver_reputation`?
2. Should a stored release pin the quality profile at validation time, or be re-ranked when the profile changes?
3. How should the background queue share indexer API budgets with interactive searches? Should a reserved share go to play-time?
4. Should validation also cache the container index (moov/Cues) so the start path skips probing?
5. Would a per-collection option fit the UI, or should this be a global "pre-validate collections" setting?
6. For B: is a download-client API (SABnzbd/NZBGet subset) in scope for Ether? How should the arr see an importable path without copying data?

---
*Prepared with AI assistance (Claude), from a read of Ether's code and measurements on one deployment.*
