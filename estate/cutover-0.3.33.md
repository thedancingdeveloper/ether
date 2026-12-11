# Cutover runbook: live Ether from the 0.3.30 fork to the clean 0.3.33 branch (WI-5374, C7)

Written 2026-12-11 for the operator. Nothing here has been run. Ends the fork reset
(WI-5381): the live Ether runs an image built from `ether-0.3.33-clean`, and
`ether-0.3.30-integration` stays in place, tagged, for rollback.

**Who runs what.** Steps marked **[operator]** are the operator's (project policy:
deploy by operator; production-style steps on the live instance). Steps marked
**[oversight]** may be done by an oversight session. A worker does none of them.
Never touch WinrarPlex: every Plex check below is read-only.

**Where a command runs.** `ssh winrarhost1 sudo -n k3s kubectl …` reaches the cluster
(from an operator or oversight host, not from a worker pod: the pod alias lands on
Node B, WI-4808). `winrarhost` is Node B (build host, Forgejo, backups). The Ether
PVCs are local-path volumes on the node `winrarhosttrig`.

## 0. The picture

| | Now (live) | After cutover |
|---|---|---|
| Image | `repo.indexarr.net/indexarr/ether:0.3.30-9ba7c531c2eb@sha256:aa11cc4ed08d5c2a5e53a30634cfffa0cb424376c3cfdb9f58d0b785233549dc` (head of `ether-0.3.30-integration`, `9ba7c531c2eb177394c9561804887d81edb5bc66`) | `repo.indexarr.net/indexarr/ether:0.3.33-7d0a1e80ecef@sha256:fee652509a524205ada742a9e1b36a37f32a76ae092f3aeb9e035e2bf6a82f75` (clean branch `7d0a1e80ecef1da2fe90573caf77a9f173e7a48a`) |
| `/config`, `/cache` | PVCs `ether-config`, `ether-cache` | the same PVCs, upgraded in place by the new image |
| Providers, indexers, owner, viewers | in `/config` (`config.json`, `ether.db`) | unchanged: the sources file is **not** introduced (section 4.3) |
| `/webdav/ready` | fork aiolib ready gate | stock Ether plus the carried `ETHER_READY_SOURCE=nzbvault` path |

The size of the carry, `git diff v0.3.33 7d0a1e80ecef --stat` (v0.3.33 is the upstream
tag `e27f6048…`, peeled commit `ba88bfb4acbc6da7318be6506b70edc9fc37aa8e`; the fork has
no tag of its own, so fetch it first, section 3):

```
78 files changed, 9488 insertions(+), 122 deletions(-)
```

Re-run it after the build (done-when 3) and post the result on WI-5374; if the deployed
SHA is not `7d0a1e80ecef`, the numbers above are stale.

## 1. Preconditions

Do not start until every row is true. Evidence is a Vogt work item or a file on
`estate-notes` unless a link says otherwise.

| # | Precondition | State on 2026-12-11 | Evidence |
|---|---|---|---|
| 1 | C4: live config mapped onto v0.3.33 | done (review) | `estate/config-map-0.3.33.md`, WI-5369 |
| 2 | C5: upgrade rehearsal passed | **Partly.** Passed on a seeded synthetic DB: boots cleanly, 21 migrations applied, fork tables ignored, rollback proven. **Not yet run on a copy of the real live `/config`** (real timing of `catalog/90`, owner login, providers, history). | WI-5370; `estate/db-upgrade-0.3.33/`. Run section 2.5 before section 4, or accept the gap in writing. |
| 3 | X2: background loops off on live | done | WI-5364 (the three env vars in section 4.2) |
| 4 | X3: collector sidecar gone, `ether` source retired in nzbvault | done (no sidecar in `apps/ether/deployment.yaml` on `main`) | WI-5365 |
| 5 | B2 decision: carry `/webdav/ready`, nzbvault-backed, until upstream #1157 settles; upstream `arrdownload` rejected (it writes `.strm` files Plex cannot play) | decided 2026-12-09 | WI-5353 comment `dec_01M9CKRKA0VDZK4Y639QDNYJHE` |
| 6 | C6 decision: Option 2, a hosted `list_source` plugin fed by nzbvault (Movies and TV split under the 2,000 cap, a `nzbvault-catalog` Service, 60-day movie gate) | decided 2026-12-09. **The plugin is a follow-up and is not part of this cutover** (section 7). | WI-5371 comment `dec_01M9CMZEWGEHX66BPMQ0HVFH8E` |
| 7 | T2 merged: hub `ok` verdict trusted (T2a releasehealth, T2b resolver) | T2a (WI-5382) and T2b (WI-5383) done; both are on `ether-0.3.33-clean`. T2c (WI-5384, cold-start measurement) is a measurement, not a gate. | WI-5382, WI-5383 |
| 8 | WebDAV direct test on ether-clean passed after WI-5468 and WI-5469 | passed on `0.3.33-7d0a1e80ecef`: repeat ranges 4/4 return 206, size match 12/12, full-pass files 9/12 (live 0.3.30: 1/10), reads 45/48. The 3 failures are the scratch instance's 16-connection cap (one stream per 8 connections). | WI-5374 notes of 2026-12-10 23:45Z, 2026-12-11 00:15Z and 2026-12-11 01:50Z; WI-5468; WI-5469 (the 503 bug is also on live 0.3.30) |
| 9 | The image exists in the registry with this digest | built; `0.3.33-7d0a1e80ecef@sha256:fee652509a524205ada742a9e1b36a37f32a76ae092f3aeb9e035e2bf6a82f75` runs on ether-clean now | `apps/ether-clean/deployment.yaml` on ops `main` |
| 10 | Image revision label is a commit on `ether-0.3.33-clean` | `7d0a1e80ecef…` is the branch head today | `git merge-base --is-ancestor 7d0a1e80ecef origin/ether-0.3.33-clean` (section 3) |
| 11 | ops secrets exist upstream of Ether: Infisical `apps/prod` `TMDB_API_KEY` (already used by ether-clean), `cicd/prod` `NZBVAULT_ETHER_NEWZNAB_KEY` and `NZBVAULT_ETHER_HEALTH_HUB_TOKEN` (already used by live) | present | `apps/ether-clean/externalsecret.yaml`, `apps/ether/externalsecret.yaml` |
| 12 | Operator decision on the known behaviour changes in section 6 (the ready-only library filter is not part of this build) | **open: ask** | section 6 |

If the live image has changed since 2026-12-11, re-read `apps/ether/deployment.yaml`
on ops `main` and use that pin as the rollback target (section 8).

## 2. Backup of `/config` **[operator]**

Rule from the delivery notes: the upstream migrations may not be reversible, so the
rollback is the old image **plus** a restored `/config`. A pre-migration snapshot also
sits inside the new image (`ether.db.pre-migrate.bak`), but it is on the same volume;
the Node B copy is the real backup.

### 2.1 Find the volume

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether get pvc ether-config ether-cache -o wide'
PV=$(ssh winrarhost1 "sudo -n k3s kubectl -n ether get pvc ether-config -o jsonpath='{.spec.volumeName}'")
ssh winrarhost1 "sudo -n k3s kubectl get pv $PV -o jsonpath='{.spec.local.path}{\"\n\"}{.spec.hostPath.path}{\"\n\"}'"
```

The path is `/var/lib/rancher/k3s/storage/<pv>_ether_ether-config` on `winrarhosttrig`.
Call it `$CFG` below.

### 2.2 Quiesce the pod

A copy of SQLite files under a running pod can be inconsistent. Scale to zero for the
copy (a few minutes, which is also the window the operator should pick: no playback).
Check first whether Argo would undo it:

```sh
ssh winrarhost1 "sudo -n k3s kubectl -n argocd get app ether -o jsonpath='{.spec.syncPolicy}{\"\n\"}'"
```

If `selfHeal` is on, pause it for the window (`argocd app set ether --sync-policy none`,
or the equivalent in the Argo UI) and set it back at the end of section 4. Then:

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=0'
ssh winrarhost1 'sudo -n k3s kubectl -n ether wait --for=delete pod -l app=ether --timeout=180s'
```

### 2.3 Copy to Node B

Run from a host that can ssh to both `winrarhosttrig` and `winrarhost`. The tarball
holds `config.json`, `ether.db` and the owner's state, so it is private: mode 0600,
never printed, never copied into Git.

```sh
TS=$(date -u +%Y%m%dT%H%MZ)
ssh winrarhost 'umask 077; mkdir -p /mnt/24T/backups/ether'
ssh winrarhosttrig "sudo tar -C '$CFG' -czpf - ." \
  | ssh winrarhost "umask 077; cat > /mnt/24T/backups/ether/config-pre-0.3.33-$TS.tgz"
ssh winrarhost "cd /mnt/24T/backups/ether && ls -l config-pre-0.3.33-$TS.tgz && tar -tzf config-pre-0.3.33-$TS.tgz | head -20 && sha256sum config-pre-0.3.33-$TS.tgz"
```

Check that the listing shows `./config.json` and the SQLite files (`ether.db`, and
`-wal`/`-shm` if present), and that the size is plausible against the earlier
`config-pre-0.3.27-*.tgz` in the same directory. Write down the file name and sha256.
(`ether-cache` is a cache and is not backed up.)

Scale back up only if you are stopping here; otherwise leave it at zero and carry on
to section 4, where the new pod replaces it:

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=1'   # abort path only
```

### 2.4 Restore command (used by section 8)

With the deployment at zero replicas:

```sh
BK=/mnt/24T/backups/ether/config-pre-0.3.33-<TS>.tgz      # the file you wrote down
ssh winrarhost "sha256sum $BK"                                  # must equal the recorded sum
ssh winrarhosttrig "sudo find '$CFG' -mindepth 1 -delete"
ssh winrarhost "cat $BK" | ssh winrarhosttrig "sudo tar -C '$CFG' -xzpf - --numeric-owner"
ssh winrarhosttrig "sudo ls -ln '$CFG' | head"                 # owner must be 999:999 as in the backup
```

### 2.5 Rehearsal on a copy of the live `/config` (closes precondition 2)

Optional but recommended once, before the window. Restore the tarball above into the
`ether-clean` namespace's config volume (not the live one), boot the 0.3.33 image
there, and check: startup time with `catalog/90` on real data, owner login, providers
and indexers visible, watch history and viewers present. The optional prep script
`estate/db-upgrade-0.3.33/prep-0.3.33.sql` removes the stale fork `libraries/17`
migration row (`DELETE FROM schema_migrations WHERE component='libraries' AND
version=17`). It is idempotent. Run it on the live DB only with the pod at zero, after
the backup, and only if the rehearsal shows the new image is happy with it. The default
is to skip it: without it v0.3.33 boots with a WARN (`libraries 17 > 16`) and
the data is untouched.

## 3. Build **[oversight or operator, on Node B]**

The build is already done for `7d0a1e80ecef`. Only rebuild if the branch has moved
and the operator wants the newer commit; then repeat the preconditions that depend on
the code (rows 8 to 10).

```sh
# on winrarhost (Node B), in any checkout of the fork
git fetch origin ether-0.3.33-clean
git merge-base --is-ancestor 7d0a1e80ecef origin/ether-0.3.33-clean && echo on-clean
estate/deploy.sh 7d0a1e80ecef1da2fe90573caf77a9f173e7a48a      # prints tag@sha256 digest
```

`deploy.sh` refuses a SHA that is not on `origin/ether-0.3.33-clean`, builds from a clean
worktree and tags `0.3.33-<sha12>`. A rebuild of the same SHA gives a new digest;
keep the pinned digest above unless there is a reason to change it (it is the one the
direct tests ran against). Check the label on what you will deploy:

```sh
docker inspect --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}' \
  repo.indexarr.net/indexarr/ether:0.3.33-7d0a1e80ecef
```

Record the size of the carry for done-when 3:

```sh
git fetch https://github.com/braedonsaunders/ether.git tag v0.3.33 --no-tags
git diff ba88bfb4acbc6da7318be6506b70edc9fc37aa8e 7d0a1e80ecef --stat | tail -1
```

## 4. The ops change **[oversight opens and merges the PR; operator runs the deploy]**

### 4.1 What the diff does

The full patch is in Appendix A. It changes `apps/ether/deployment.yaml` and
`apps/ether/externalsecret.yaml` in `indexarr/ops`. Neither path is under CODEOWNERS
(`prod/`, `personal/vogt-prod/`, `personal/caddyv2/`, `infra/`), but the deploy itself is
the operator's call.

### 4.2 Env: what goes, what stays, what is added

Removed (each is read only by fork code, which the clean image does not contain):

| Variable | Why it goes |
|---|---|
| `ETHER_AIOLIB_BACKGROUND=0`, `ETHER_SONARR_QUEUE_SEARCH=0`, `ETHER_RADARR_QUEUE_SEARCH=0` | WI-5364 (X2) switches off the fork's aiolib background loops. The clean image has no aiolib, so there is nothing to switch off. Stock Ether does no background indexer search by default (availability monitoring is off). |
| `ETHER_SONARR_URL`, `ETHER_SONARR_SYNC_ENABLED`, `ETHER_SONARR_SYNC_INTERVAL_MINUTES`, and the three `RADARR` equivalents | Read in fork `internal/config/arr_sync.go`. Upstream has no such variables (config map section 1). |
| `envFrom: secretRef ether-arr-sync` (`ETHER_SONARR_API_KEY`, `ETHER_RADARR_API_KEY`) | Same: unused by stock. The `ether-arr-sync` ExternalSecret stays in the file for the Arr follow-up (section 7). |

Kept unchanged: `TZ`, `ETHER_RELEASE_HEALTH_DEFAULTS=lookup,report`,
`ETHER_TRUSTED_PROXIES=10.42.0.0/16`, `ETHER_OTEL=1`, `OTEL_EXPORTER_OTLP_ENDPOINT`,
`OTEL_TRACES_SAMPLER_ARG`, `OTEL_RESOURCE_ATTRIBUTES`, `envFrom: nzbvault-health-hub`
(it still supplies `ETHER_RELEASE_HEALTH_HUB_URL`), probes, resources, volumes, PVCs.
Nothing else in `apps/ether/` changes (service, ingress, network policy).

Added (exactly as on ether-clean, ops #2073):

| Variable | Source |
|---|---|
| `ETHER_READY_SOURCE=nzbvault` | literal |
| `ETHER_NZBVAULT_URL=http://nzbvault.nzbvault.svc:8080` | literal. The network policy only restricts ingress, so egress to nzbvault needs no change. |
| `ETHER_NZBVAULT_READY_TOKEN` | secret `nzbvault-newznab`, key `apikey` (Infisical `cicd/prod` `NZBVAULT_ETHER_NEWZNAB_KEY`; exists on live already) |
| `ETHER_NZBVAULT_HEALTH_TOKEN` | secret `nzbvault-health-hub`, key `ETHER_NZBVAULT_HEALTH_TOKEN`. **New key:** the live ExternalSecret template only has `ETHER_RELEASE_HEALTH_HUB_URL`; the patch adds the key (same token, `NZBVAULT_ETHER_HEALTH_HUB_TOKEN`). |
| `ETHER_TMDB_API_KEY` | new ExternalSecret `ether-tmdb` (Infisical `apps/prod` `TMDB_API_KEY`, the entry ether-clean uses). Required: a custom build has no bundled TMDB key (NOTES gotcha 6). |

Deliberately **not** added: `ETHER_PUBLIC_URL` and `ETHER_PLEX_CLAIM`. See 4.4.

### 4.3 Sources file: do not introduce `ETHER_SOURCES_FILE` at cutover

Decision, with the reason. Live keeps `/config`, so `config.json` still holds the
providers, indexers and `defaultStreamLimit: 0` (no stream limit change needed) that the live
instance already plays with. The clean image reads the same file (fork-only keys are
ignored by `json.Unmarshal`; this is a code read, not yet tested on the real file,
precondition 2). A sources file would add rows that are **locked** against console edits and
matched by `id`; rows it declares would collide with or shadow the live rows, and it
would change provider connection counts and indexer set (the ether-clean file has
2 providers at 8 connections each and nzbvault as the only indexer) in the same step
as an engine upgrade. Changing too many things at once makes a failed cutover hard to
read. So: sources file is a follow-up (section 7), done after the cutover is stable.

Consequence the operator should know: live keeps its existing indexers
(DrunkenSlug, omgwtfnzbs and others) until N2 (WI-5355) adds nzbvault and the others
are disabled. Stock Ether uses them on play, as it does today. The aiolib background
search is gone either way.

### 4.4 Plex guard

Live registers with plex.tv using `plex.customUrls` and `plex.publicPort=32450`
from `/config`, with remote access and UPnP off. Stock v0.3.33 honours
`plex.publicPort` with remote access off (config map section 5; commit `d8ccc8cbd`, our
#994, an ancestor of v0.3.33). So it needs no env change, and the PR does not add
`ETHER_PUBLIC_URL`: setting it would change the published connections on a live
instance. The post-deploy check in 5.5 (both servers still published after 15 minutes) is
the proof. If WinrarPlex shows "Not Published" or 403s at any point, roll back (section 8) first
and diagnose afterwards.

### 4.5 Split the PR, in this order

A pod that references a secret key that does not exist yet fails with
`CreateContainerConfigError`, and the deployment strategy is `Recreate`, so the old pod
is already gone. So land the secrets first:

1. **PR 1** (`apps/ether/externalsecret.yaml` only: the new `ETHER_NZBVAULT_HEALTH_TOKEN`
   key and `ether-tmdb`). Merge, let Argo sync, then check both secrets exist and the
   key is present, without printing values:

   ```sh
   ssh winrarhost1 'sudo -n k3s kubectl -n ether get secret ether-tmdb nzbvault-newznab nzbvault-health-hub'
   ssh winrarhost1 "sudo -n k3s kubectl -n ether get secret nzbvault-health-hub -o jsonpath='{.data}'" \
     | python3 -c 'import json,sys; print(sorted(json.load(sys.stdin)))'
   ```

   Expected keys include `ETHER_NZBVAULT_HEALTH_TOKEN` and `ETHER_RELEASE_HEALTH_HUB_URL`.
   Both ExternalSecrets are read-only to Ether and the old image ignores the new key,
   so PR 1 does not change the running instance.
2. **PR 2** (`apps/ether/deployment.yaml`: image pin and env). Merge during the window,
   after the backup in section 2. If the pod was left at zero, the Argo sync brings it up
   at one replica (the manifest says `replicas: 1`); if you paused Argo, resume it now.

Branch and PR as in the ops-repo skill (fork `vogt-agent/ops`, head
`vogt-agent:<branch>`, rebase merge once checks are green). No `WIP:` in the title.

## 5. Checks after the deploy **[operator, with oversight reading logs]**

All of these must pass. Start the clock at the moment the new pod is Ready.

### 5.1 Pod, image, health

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether rollout status deploy/ether --timeout=600s'
ssh winrarhost1 "sudo -n k3s kubectl -n ether get pod -l app=ether -o jsonpath='{.items[0].spec.containers[0].image}{\"\n\"}'"
curl -s -o /dev/null -w '%{http_code}\n' https://ether.int.sprooty.com/ether/api/health      # expect 200
ssh winrarhost1 'sudo -n k3s kubectl -n ether logs deploy/ether --tail=200' | grep -i -E 'migrat|schema|WARN|ERROR' | head -30
```

Expected log lines (from the rehearsal): a snapshot `ether.db.pre-migrate.bak`, about 21
migrations applied, and a WARN `libraries 17 > 16` unless the prep SQL was run. No
`CreateContainerConfigError`, no restart loop. Startup can take longer on the real DB
than on the synthetic one (the probe allows 10 minutes).

### 5.2 `/webdav/ready` answers

```sh
rclone --config ~/.config/rclone/ether-webdav.conf lsd ether:ready        # PROPFIND on Node B, the live remote `ether:`
rclone --config ~/.config/rclone/ether-webdav.conf lsf ether:ready/movies | head
```

Expect the tree to list (movies and TV directories with sizes) and the PROPFIND to be
no slower than before (6.7 to 8.6 s on live 0.3.30 for the whole tree).

### 5.3 Direct tests on Node B

Same method that produced the 2026-12-10 and 2026-12-11 results (rclone as a plain
WebDAV client, no Plex, no FUSE):

```sh
# on winrarhost (Node B)
/tmp/webdav-test2.sh        # 12 files (6 movies, 6 episodes): first 1 MiB, last 1 MiB, mid 1 MiB, 64 MiB sequential
/tmp/webdav-sizecheck.sh    # advertised size vs plan size; adapt the remote to `ether:` on the live URL first
```

Pass line (carried from the cutover-build result): repeat ranges all return 206 (no
`503 "404 page not found"`), sizes 12/12 exact, no `409`, no HTTP/2 resets, full-pass
files at least 9/12. The live instance has no 16-connection cap, so it should do
better than the scratch result; any `416` on the last MiB means the plan size and the
advertised size disagree again: treat as a fail. If a script is missing on Node B,
recreate it from the method in the WI-5374 note of 2026-12-10 23:45Z; do not skip the
step.

### 5.4 Playback: one movie, one episode

Through the real path: Plex client on WinrarPlex libraries that use the rclone mount,
and through Ether's own Plex frontend. Play a movie for a minute and an episode for a
minute each (start within about 10 s, seeking works). Pick titles marked ready by
nzbvault; one that was also in the direct test is best. In the Ether console check the
decision log for a **pinned ready** release (not a substitute).

### 5.5 Plex: libraries visible, both servers still published after 15 minutes

Read-only checks; do not change anything in WinrarPlex.

- A Plex client still lists the Ether libraries and their counts are not empty.
- At t=0, and again at **t=15 minutes**: both WinrarPlex and live Ether are listed as
  published servers on the Plex account, and WinrarPlex logs show no `403`,
  `myplex` errors or "Not Published". Live Ether should publish its two connections as
  before (customUrls on 32450).
- Check Ether's own log for what it registers: no `IP:32400` registration.

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether logs deploy/ether --since=20m' | grep -i -E 'plextv|publish|register|403' | head -20
```

### 5.6 `estate/ether-align`

```sh
# from a checkout of the fork with remotes origin and upstream, on a host with
# `ssh winrarhost1 sudo -n k3s kubectl` access
estate/ether-align --branch ether-0.3.33-clean       # must exit 0
```

It must report the deployed SHA as on `ether-0.3.33-clean` and nothing deployed that is
missing from `estate/CARRY.md`. Then confirm the image label with the command in
section 3.

### 5.7 Close out the window

Resume Argo's sync policy if it was paused (section 2.2). Record on WI-5374: the
backup file name and sha256, the image digest, the results of 5.1 to 5.6, and the
diff stat. Then do section 6 (tag the old line).

## 6. Known behaviour changes, and the one decision to take first

Be explicit about what the operator gets after the cutover:

- **Ready-only library filter is gone until the C6 plugin ships.** The fork showed Plex
  only titles with a validated release (the aiolib ready gate). Stock does not. The
  existing libraries and collections in `/config` are unchanged, but new titles are not
  gated by readiness, and `plex.exposeTmdbDiscover=false` has no stock equivalent (config
  map section 4). Check in 5.5 that TMDB Discover rows have not appeared in Plex.
  Playback of non-ready titles goes through the normal resolver, not the pinned ready
  path.
- **`/webdav/ready` is nzbvault-backed:** it lists what nzbvault's Ready API says is
  ready (about 1,500 slots on ether-clean), not the fork's `validated_releases`
  table. The fork tables stay in `ether.db`, ignored.
- **Arr sync stops.** There are no `ETHER_SONARR_*` variables on stock, and the live
  DB has no `ArrIntegration` rows. The "From Sonarr"/"From Radarr" collections stay as
  they are (static lists) and stop refreshing, until Arr is re-added (section 7).
- **Per-indexer `maxRequestsPerMinute` and `optional`** are ignored (upstream learns
  pacing from 429s); revisit only if omgwtfnzbs rate-limits.

**Decision for the operator before the window (ask via AskUserQuestion):** cut over
now with these changes (recommended: the live instance's `/webdav/ready` is broken for
repeat reads today, WI-5469, and the clean build fixes it), or wait for the C6 plugin
first. Recommendation: cut over now; the plugin is additive.

## 7. After the cutover

1. **Tag the legacy line (done-when 4).** Nothing is deleted. From any checkout:

   ```sh
   git fetch origin ether-0.3.30-integration
   git tag -a legacy/ether-0.3.30-final 9ba7c531c2eb177394c9561804887d81edb5bc66 \
     -m "Last deployed 0.3.30 fork image before the 0.3.33 cutover (WI-5374)"
   git push origin refs/tags/legacy/ether-0.3.30-final
   ```

   Leave `ether-0.3.30-integration` and the `stash/aio-2026-12/*` tags as they are. Update the branch
   table in `AGENTS.md` and `estate/NOTES.md` (live image, "legacy line kept for
   rollback") and the Vogt project base branch if it still names the old line.
2. **Follow-up items to file** (each worker-sized): add Arr rows (Sonarr and Radarr,
   `readonly` mode) through the console or a sources file, using the existing
   `ether-arr-sync` secrets; introduce `ETHER_SOURCES_FILE` for providers and
   indexers once the cutover has been stable, with nzbvault as an indexer (N2, WI-5355)
   and live indexers disabled in the same PR; the C6 list-source plugin and its
   nzbvault endpoint (WI-5371); delete the unused `ether-arr-sync` ExternalSecret when
   Arr is re-added; T2c measurement (WI-5384).
3. **Hold the rollback ability** until the next upstream release or two quiet weeks:
   keep the backup tarball and the old digest.

## 8. Rollback **[operator]**

Triggers: the pod does not become Ready or loops; `/webdav/ready` fails section 5.3;
playback fails 5.4; **any sign WinrarPlex is unpublished**; or data looks wrong in the
UI. Roll back first, diagnose after.

Because the new image may have applied upstream migrations the old image cannot
read, do **both** steps:

1. **Repin the previous digest.** Open an ops PR reverting PR 2 (image pin and env;
   keep PR 1's secrets, they are harmless) so `apps/ether/deployment.yaml` pins
   `repo.indexarr.net/indexarr/ether:0.3.30-9ba7c531c2eb@sha256:aa11cc4ed08d5c2a5e53a30634cfffa0cb424376c3cfdb9f58d0b785233549dc`
   (`git revert` of the PR 2 commit does this). If Argo is slow and the situation is
   urgent, the operator may set the image by hand first, then land the PR so Argo does
   not undo it:

   ```sh
   ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=0'
   ```

2. **Restore `/config`** from the backup with the command in section 2.4 (deployment
   at zero replicas), then scale back up once the old pin is in place:

   ```sh
   ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=1'
   ```

   The C5 rehearsal showed the old fork image also opens a database that v0.3.33 had
   already upgraded (it logs `schema_ahead` and works), so if the restore itself is the
   problem, repin alone gets a working instance. Restore anyway when data was changed
   after the cutover that you do not want to keep.

3. Verify as 5.1 and 5.5 (health 200, both Plex servers published, libraries visible)
   and run `estate/ether-align --branch ether-0.3.30-integration` (exit 0). Note what
   was lost since the backup (watch progress and any console changes).

Never use a restore to "fix" a half-written database while the pod is running.

---

## Appendix A: ops patch for `indexarr/ops` `apps/ether/` (not opened)

Prepared against ops `main` of 2026-12-11. Do not open it from this file by hand: have
oversight create the branch, split it by file as in section 4.5 (the `externalsecret.yaml`
hunks are PR 1, the `deployment.yaml` hunks are PR 2), and open the PRs. Apply with
`git apply -p1`; it was round-trip checked against the files as read.

```diff
diff --git a/apps/ether/deployment.yaml b/apps/ether/deployment.yaml
index 621530c..b93e714 100644
--- a/apps/ether/deployment.yaml
+++ b/apps/ether/deployment.yaml
@@ -1,19 +1,17 @@
-# Ether (https://github.com/braedonsaunders/ether), built from our fork
-# https://github.com/thedancingdeveloper/ether/tree/fix/plex-coexist (commit
-# 064cd00e8 = upstream main at v0.3.27 plus one fix), pinned by digest in the
-# estate registry. Was ghcr.io/braedonsaunders/ether:0.3.26.
+# Ether (https://github.com/braedonsaunders/ether), built from our fork's clean
+# branch ether-0.3.33-clean (upstream v0.3.33 plus the carry list in
+# estate/CARRY.md on the estate-notes branch), by estate/deploy.sh on Node B and
+# pinned by digest in the estate registry. WI-5374 (fork reset C7). Roll back to
+# the legacy line with 0.3.30-9ba7c531c2eb@sha256:aa11cc4ed08d5c2a5e53a30634cfffa0cb424376c3cfdb9f58d0b785233549dc
+# AND a restore of /config (estate/cutover-0.3.33.md).
 #
-# Why the fork: with remote access off, upstream Ether registered with plex.tv
-# using the listener port (32400) paired with the request's source IP, whatever
-# plex.publicPort said. Ether shares the home public IP and Plex account with
-# WinrarPlex (the real Plex Media Server), so plex.tv took Ether's registration
-# as WinrarPlex's public address:port and dropped WinrarPlex from the account's
-# resources. The fix registers plex.publicPort when remote access is off; set a
-# public port other than WinrarPlex's (e.g. 32450) under Apps > Away from home >
-# More options. Return to the upstream image once the fix is released there.
+# Plex guard (NOTES.md gotcha 5): Ether shares the home public IP and Plex account
+# with WinrarPlex. The published address and port (plex.customUrls, plex.publicPort
+# 32450, remote access off) live in /config; do not add ETHER_PUBLIC_URL here
+# without checking WinrarPlex afterwards.
 #
-# No secrets: the TMDB key and provider credentials are entered in the web
-# console and stored in /config (WI-4976 tracks an env option upstream).
+# Secrets: the TMDB key and nzbvault tokens come from ExternalSecrets; providers
+# and indexers stay in /config (no ETHER_SOURCES_FILE at cutover).
 apiVersion: apps/v1
 kind: Deployment
 metadata:
@@ -41,30 +39,29 @@ spec:
         seccompProfile: {type: RuntimeDefault}
       containers:
         - name: ether
-          image: repo.indexarr.net/indexarr/ether:0.3.30-9ba7c531c2eb@sha256:aa11cc4ed08d5c2a5e53a30634cfffa0cb424376c3cfdb9f58d0b785233549dc
+          image: repo.indexarr.net/indexarr/ether:0.3.33-7d0a1e80ecef@sha256:fee652509a524205ada742a9e1b36a37f32a76ae092f3aeb9e035e2bf6a82f75
           ports:
             - {name: http, containerPort: 32400}
           env:
             - {name: TZ, value: Australia/Sydney}
-            # WI-5364: stop Ether background indexing loops; nzbvault owns background search/verification.
-            - {name: ETHER_AIOLIB_BACKGROUND, value: "0"}
-            - {name: ETHER_SONARR_QUEUE_SEARCH, value: "0"}
-            - {name: ETHER_RADARR_QUEUE_SEARCH, value: "0"}
             # WI-5388: Ether release-health hub (nzbvault lookup + failed-play observations).
             - {name: ETHER_RELEASE_HEALTH_DEFAULTS, value: "lookup,report"}
             - {name: ETHER_TRUSTED_PROXIES, value: "10.42.0.0/16"}
-            - {name: ETHER_SONARR_URL, value: "https://sonarr.sprooty.com/sonarr/"}
-            - {name: ETHER_SONARR_SYNC_ENABLED, value: "true"}
-            - {name: ETHER_SONARR_SYNC_INTERVAL_MINUTES, value: "60"}
-            - {name: ETHER_RADARR_URL, value: "https://radarr.sprooty.com/"}
-            - {name: ETHER_RADARR_SYNC_ENABLED, value: "true"}
-            - {name: ETHER_RADARR_SYNC_INTERVAL_MINUTES, value: "60"}
+            # WI-5374: /webdav/ready served from nzbvault's Ready API, one sticky release
+            # per slot, pinned exact-NZB playback. As apps/ether-clean (ops #2073).
+            - {name: ETHER_READY_SOURCE, value: nzbvault}
+            - {name: ETHER_NZBVAULT_URL, value: "http://nzbvault.nzbvault.svc:8080"}
+            - name: ETHER_NZBVAULT_READY_TOKEN   # read-only ether user (same key as Newznab)
+              valueFrom: {secretKeyRef: {name: nzbvault-newznab, key: apikey}}
+            - name: ETHER_NZBVAULT_HEALTH_TOKEN  # verifier-role token: ready feedback
+              valueFrom: {secretKeyRef: {name: nzbvault-health-hub, key: ETHER_NZBVAULT_HEALTH_TOKEN}}
+            - name: ETHER_TMDB_API_KEY           # custom builds have no bundled TMDB key (NOTES gotcha 6)
+              valueFrom: {secretKeyRef: {name: ether-tmdb, key: tmdb}}
             - {name: ETHER_OTEL, value: "1"}
             - {name: OTEL_EXPORTER_OTLP_ENDPOINT, value: "http://192.168.1.75:14318"}
             - {name: OTEL_TRACES_SAMPLER_ARG, value: "1.0"}
             - {name: OTEL_RESOURCE_ATTRIBUTES, value: "deployment.environment=estate"}
           envFrom:
-            - secretRef: {name: ether-arr-sync}
             - secretRef: {name: nzbvault-health-hub}
           startupProbe:
             httpGet: {path: /ether/api/health, port: http}
diff --git a/apps/ether/externalsecret.yaml b/apps/ether/externalsecret.yaml
index 362aa9e..e2908ca 100644
--- a/apps/ether/externalsecret.yaml
+++ b/apps/ether/externalsecret.yaml
@@ -71,6 +71,23 @@ spec:
       engineVersion: v2
       data:
         ETHER_RELEASE_HEALTH_HUB_URL: "https://nzbvault.int.sprooty.com/?apikey={{ .token }}"
+        ETHER_NZBVAULT_HEALTH_TOKEN: "{{ .token }}"
   data:
     - secretKey: token
       remoteRef: {key: NZBVAULT_ETHER_HEALTH_HUB_TOKEN}
+---
+# WI-5374: TMDB key for the custom build (no bundled key; NOTES gotcha 6). Same
+# Infisical entry apps/ether-clean uses (apps/prod TMDB_API_KEY).
+apiVersion: external-secrets.io/v1
+kind: ExternalSecret
+metadata:
+  name: ether-tmdb
+spec:
+  refreshInterval: 1h
+  secretStoreRef: {kind: ClusterSecretStore, name: infisical-apps-prod}
+  target:
+    name: ether-tmdb
+    creationPolicy: Owner
+  data:
+    - secretKey: tmdb
+      remoteRef: {key: TMDB_API_KEY}
```
