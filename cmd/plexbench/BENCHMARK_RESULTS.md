# `cmd/plexbench` Live Benchmark Results

- **Date:** 2026-12-02
- **Ether build:** `0.3.27-uplift-a819edef7` (branch `ether-uplift-integration`)
- **Tool:** `cmd/plexbench` (Phases 1–5: Direct Play, HLS Direct Stream/Transcode + `auto` fallback, scripted seek/skip/rewind, mid-stream quality/track/title switching, SLO assertions & baseline diffing)
- **Cluster pod:** single `ether` replica in k3s (`0` restarts across the entire campaign)

---

## 1. Regression Fixes Verified Live

### A. `HealthVerified` preservation across `playback_resume` (`9f9ee2060`, `146394554`)
Before this fix, replaying any pre-validated or previously health-verified title dropped `HealthVerified` to `false` in `playback_resume`, causing Ether to downgrade Direct Play to a remux (`remux for failover safety: health unverified`).

| Run | Title | Mode | Decision | TTFB | Chunk p95 | Avg Mbps | Stalls |
| --- | --- | --- | --- | --- | --- | --- | --- |
| First play | `The Bluff` (4K DV) | `directplay` | `200.3 ms` | `2.6 ms` | `1020.1 ms` | `20.13` | 1 |
| Replay (resume cache) | `The Bluff` (4K DV) | `directplay` | **`107.7 ms`** | **`2.5 ms`** | **`24.1 ms`** | `20.13` | **0** |

### B. Exhausted audio-language fallback cache (`fcb3ae6ad`, `a819edef7`)
Before this fix, foreign-language titles (e.g. `2DIE4`, Portuguese audio) repeated a 15–20 s Usenet failover loop on every play when `Prefer original audio` was off. With the 6 h TTL negative cache on exhausted fallback verdicts:

| Run | Title | Mode | Decision | TTFB | Head / Tail | Chunk p95 | Avg Mbps | Stalls |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Cold first play (checks candidates) | `2DIE4` (4K DV) | `directplay` | `18012.7 ms` | `3.6 ms` | `6.5 / 6.3 ms` | `14.4 ms` | `25.16` | 0 |
| Warm replay (fallback cached) | `2DIE4` (4K DV) | `directplay` | **`71.5 ms`** | **`1.6 ms`** | `4.2 / 3.0 ms` | `21.0 ms` | `25.16` | **0** |

Upstream design discussion raised at [braedonsaunders/ether#1071](https://github.com/braedonsaunders/ether/discussions/1071).

---

## 2. Five-Scenario Mixed & Peak Throughput Suite

| Scenario | Workload | Result | Decision | TTFB | Throughput | Stalls | Notes |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **A. Mixed sustained** | 4K movie + 4K Sonarr ep (`25s` paced) | **2/2 PASS** | `180.7 ms` / `12.66 s` (cold ep) | `2.7–4.1 ms` | `20.1` + `26.2 Mbps` (`140 MiB`) | **0** | Chunk p95 `14.8–16.1 ms` |
| **B. Unpaced stress** | 2× 4K movies, 4 MiB chunks, `-pace=false` (`15s`) | **2/2 PASS** | `113.0–158.0 ms` | `2.6–3.2 ms` | **`229.68 Mbps` agg** (`127.9` + `105.0 Mbps`, `422 MiB`) | 4 | Peak Usenet + Ether ceiling |
| **C. Sonarr multi-ep** | 2× TV episodes (`15s` paced) | **1/2 PASS** *(directplay-only)* | `252.7 ms` (warm 4K ep) / `3.13 s` | `2.5 ms` | `26.8 Mbps` (`49 MiB`) | **0** | Ep 1 dropped from `12.66 s` → `252.7 ms`; Ep 2 remuxed |
| **D. Channel surfing** | 5 sequential Radarr 4K movies (`5s` each) | **4/5 PASS** | `97.9–922.1 ms` | `3.1–4.5 ms` | `20.1–50.3 Mbps` (`72 MiB`) | 0–5 | Clean session teardown; `Cold Storage` (50 Mbps 4K) had 5 warmup stalls |
| **E. Stream limit** | 3 concurrent streams with 2-stream viewer cap (`8s`) | **2/3 PASS** *(expected)* | `91.7–143.5 ms` / `12.6 ms` reject | `3.7–3.9 ms` | `42.29 Mbps` agg (`46 MiB`) | **0** | 3rd stream cleanly rejected (`code 2000: Stream limit reached`) |

- **Pod after >700 MiB:** `1/1 Running`, `0` restarts, `1184m` CPU, `1235Mi` RAM.

---

## 3. Phase 2 (HLS) & Phase 3 (Seek / Skip / Rewind) Suite

| Test | Mode & Workload | Result | Decision | TTFB | Seeks | Throughput | Stalls |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **1. Concurrent 4K Direct Play seeks** | `The Bluff` + `2DIE4` (`+10m,+20m,-15m,+30m`, `22s`) | **2/2 PASS** | `63.6–138.5 ms` | `1.9–2.5 ms` | **8/8** (`p50=894.4 ms`, `p95=1.15 s` agg; max `6.0 s` cold jump) | `22.49 Mbps` (`78 MiB`) | 5 |
| **2. Auto Direct Play + HLS remux** | `The Bluff` (`directplay`, 4K) + `Apex` (`hls`, 4K), `18s` | **2/2 PASS** | `42.8–118.9 ms` | `3.0–3.5 ms` | — | `35.60 Mbps` (`104.7 MiB`) | **0** |
| **3. Forced 8 Mbps HLS transcode + seeks** | `The Bluff` (`hls` → `1080p`, `+5m,+10m,-5m`, `22s`) | **1/1 PASS** | `159.3 ms` | `796.4 ms` | **3/3** (`p50=2.72 s`, `p95=3.33 s`) | `5.84 Mbps` (`19.6 MiB`) | 1 |

- **Pod after transcode + seeks:** `1/1 Running`, `0` restarts, `1927m` CPU, `2572Mi` RAM.

---

## 4. Phase 4 (Mid-Stream Switching) & Phase 5 (SLO + Baseline Diff) Suite

| Test | Workload | Result | Decision | TTFB | Switches | Throughput | Stalls |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **1. HLS quality + subtitle switch** | `The Bluff` (`8000 → 4000 → 12000 kbps`, subtitle switch, `22s`) | **1/1 PASS** | `113.0 ms` | `788.1 ms` | **2** (`p95=1903.7 ms`) | `5.56 Mbps` (`14.7 MiB`) | **0** |
| **2. Concurrent title switching** | 2 workers × 4 titles (`The Bluff`, `2DIE4`, `Bodycam`, `Apex`, `20s`) | **2/2 PASS** | `68.6–115.4 ms` | `2.1–3.5 ms` | **6** (`p95=92.2 ms`) | `48.27 Mbps` (`127.3 MiB`) | **0** |
| **3. SLO gates + baseline diff** | 2× 4K (`decision<=1000ms`, `ttfb<=50ms`, `stalls<=0`, `agg>=25Mbps`) | **2/2 PASS (0 SLO violations)** | `62.9–120.0 ms` (`p50 -6.7 ms`, `p95 +5.4 ms`) | `1.9–2.4 ms` (`p95 +0.3 ms`) | — | `39.28 Mbps` (`+0.00 Mbps`) | **0** |

- **Pod after Phase 4+5:** `1/1 Running`, `0` restarts, `542m` CPU, `1663Mi` RAM.

---

## 5. High-Concurrency Ramp-Up (`4 → 6 → 8` Streams, Unlimited Viewer Limit)

Eight distinct ready Radarr titles streamed across three escalating stages (`>1.1 GiB` total):

| Stage | Workload | Result | Decision | TTFB | Seeks | Throughput | Stalls |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **1. 4 streams** | 3× 4K Direct Play + 1× 4K HLS remux (`20s` paced) | **4/4 PASS** | `p50=34.2 ms`, `p95=110.8 ms` | `p50=2.9 ms`, `p95=4.3 ms` | — | `67.84 Mbps` (`210.7 MiB`) | **0** |
| **2. 6 streams + seeks** | 5× 4K + 1× 1080p (`+5m,-2m` seeks, `20s` paced) | **6/6 PASS** | `p50=101.8 ms`, `p95=395.1 ms` | `p50=1.5 ms`, `p95=2.3 ms` | **12/12** (`p50=700.6 ms`, `p95=4568.8 ms`) | **`128.40 Mbps`** (`405.7 MiB`) | 11 *(post-seek, 7 on 61 Mbps `Cold Storage`)* |
| **3. 8 streams** | 5× 4K + 1× 1080p + 1× SD + 1 cold title (`20s` paced) | **7/8 PASS** | `p50=101.3 ms`, `p95=357.4 ms` | `p50=2.7 ms`, `p95=3.6 ms` | — | `103.15 Mbps` (`479.7 MiB`) | **0** *(across all 7 active streams)* |

- **Stream 8 note:** Timed out at `30 s` on a cold decision while 7 other streams were simultaneously pulling `>100 Mbps` (including `Cold Storage` 4K at `100.66 Mbps`).
- **Pod after >1.1 GiB ramp-up:** `1/1 Running`, `0` restarts, `2191m` CPU, `2261Mi` RAM.

---

## Example Commands

```bash
# Mixed auto Direct Play + HLS remux with baseline diff and SLO gates
go run ./cmd/plexbench \
  -url https://ether.example.com \
  -token-file /path/to/plex.token \
  -section Radarr \
  -mode auto -concurrency 4 -ramp-step 1 -ramp-interval 2s -duration 20s \
  -seeks "+5m,-2m" -seek-every 6s \
  -max-decision-p95-ms 1000 -max-ttfb-p95-ms 50 -max-stalls 0 \
  -output report.json

# Forced HLS transcode with mid-stream quality & subtitle switching
go run ./cmd/plexbench \
  -url https://ether.example.com \
  -token-file /path/to/plex.token \
  -mode hls -switch-bitrates "8000,4000,12000" -switch-subtitle \
  -switch-every 6s -duration 22s
```
