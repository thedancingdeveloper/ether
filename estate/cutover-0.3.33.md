# Cutover runbook: live Ether from the 0.3.30 fork to the clean 0.3.33 branch (WI-5374, C7)

Written 2026-12-11 for the operator. Nothing here has been run. Ends the fork reset
(WI-5381): the live Ether runs an image built from `ether-0.3.33-clean`, and
`ether-0.3.30-integration` stays in place, tagged, for rollback.

**Who runs what.** Steps marked **[operator]** are the operator's (project policy:
deploy by operator; production-style steps on the live instance). Steps marked
**[oversight]** may be done by an oversight session. A worker does none of them.
Never touch WinrarPlex: no step here reads or changes it (section 6).

**Where a command runs.** Commands in sections 2, 4.5, 4.7, 5 and 8 run in one shell on an
operator or oversight **host** session `H` (not a worker pod: the pod alias lands on
Node B, WI-4808), which reaches `winrarhost1`, `winrarhosttrig` and `winrarhost` by ssh.
`ssh winrarhost1 sudo -n k3s kubectl …` reaches the cluster. `winrarhost` is Node B (build host, Forgejo, backups). The Ether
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
| 2 | C5: upgrade rehearsal passed | **Partly.** Passed on a seeded synthetic DB: boots cleanly, 21 migrations applied, fork tables ignored, rollback proven. **Not yet run on a copy of the real live `/config`** (real timing of `catalog/90`, owner login, providers, history). | WI-5370; `estate/db-upgrade-0.3.33/`. No rehearsal on real data in this runbook (section 2.5): the gap is covered by the backup, a 30-minute startup probe and a rollback. |
| 3 | X2: background loops off on live | done | WI-5364 (the three env vars in section 4.2) |
| 4 | X3: collector sidecar gone, `ether` source retired in nzbvault | done (no sidecar in `apps/ether/deployment.yaml` on `main`) | WI-5365 |
| 5 | B2 decision: carry `/webdav/ready`, nzbvault-backed, until upstream #1157 settles; upstream `arrdownload` rejected (it writes `.strm` files Plex cannot play) | decided 2026-12-09 | WI-5353 comment `dec_01M9CKRKA0VDZK4Y639QDNYJHE` |
| 6 | C6 decision: Option 2, a hosted `list_source` plugin fed by nzbvault (Movies and TV split under the 2,000 cap, a `nzbvault-catalog` Service, 60-day movie gate) | decided 2026-12-09. **The plugin is a follow-up and is not part of this cutover** (section 7). | WI-5371 comment `dec_01M9CMZEWGEHX66BPMQ0HVFH8E` |
| 7 | T2 merged: hub `ok` verdict trusted (T2a releasehealth, T2b resolver) | T2a (WI-5382) and T2b (WI-5383) done; both are on `ether-0.3.33-clean`. T2c (WI-5384, cold-start measurement) is a measurement, not a gate. | WI-5382, WI-5383 |
| 8 | WebDAV direct test on ether-clean passed after WI-5468 and WI-5469 | passed on `0.3.33-7d0a1e80ecef`: repeat ranges 4/4 return 206, size match 12/12, full-pass files 9/12 (live 0.3.30: 1/10), reads 45/48. The 3 failures are the scratch instance's 16-connection cap (one stream per 8 connections). | WI-5374 notes of 2026-12-10 23:45Z, 2026-12-11 00:15Z and 2026-12-11 01:50Z; WI-5468; WI-5469 (the 503 bug is also on live 0.3.30) |
| 9 | The image exists in the registry with this digest | built; `0.3.33-7d0a1e80ecef@sha256:fee652509a524205ada742a9e1b36a37f32a76ae092f3aeb9e035e2bf6a82f75` runs on ether-clean now | `apps/ether-clean/deployment.yaml` on ops `main` |
| 10 | Image revision label is a commit on `ether-0.3.33-clean` | `7d0a1e80ecef…` is the branch head today | `git merge-base --is-ancestor 7d0a1e80ecef origin/ether-0.3.33-clean` (section 3) |
| 11 | ops secrets exist upstream of Ether: Infisical `apps/prod` `TMDB_API_KEY` (already used by ether-clean), `cicd/prod` `NZBVAULT_ETHER_NEWZNAB_KEY` and `NZBVAULT_ETHER_HEALTH_HUB_TOKEN` (already used by live) | present | `apps/ether-clean/externalsecret.yaml`, `apps/ether/externalsecret.yaml` |
| 12 | Operator decision on the known behaviour changes in section 6 | **decided 2026-12-11:** cut over now and accept the gaps in Ether's own Plex frontend | section 6 |

If the live image has changed since 2026-12-11, re-read `apps/ether/deployment.yaml`
on ops `main` and use that pin as the rollback target (section 8).

## 2. Backup of `/config` **[operator]**

Rule from the delivery notes: the upstream migrations may not be reversible, so the
rollback is the old image **plus** a restored `/config`. A pre-migration snapshot also
sits inside the new image (`ether.db.pre-migrate.bak`), but it is on the same volume;
the Node B copy is the real backup.

**Run all of section 2 (and section 8) in one shell on one host session** (the operator's
host or an oversight host, never a worker pod: the pod alias lands on Node B, WI-4808),
because `$CFG`, `$CACHE`, `$TS` and `$BK` are shell variables. Call it host `H`. `H` must
reach `winrarhost1` (cluster, `sudo -n k3s kubectl`), `winrarhosttrig` (the node that holds
the local-path volumes) and `winrarhost` (Node B, backups) by ssh.

### 2.0 Pause and resume Argo (used by sections 2, 4 and 8)

Two Argo apps both reconcile Ether: `ether`, and its parent `estate-root`. **Both** have
automated prune and selfHeal. Pausing only `ether` does not hold: `estate-root` re-applies
the `ether` Application and turns automation back on, and a bare
`kubectl scale --replicas=0` is reverted by selfHeal within minutes. Pause both, parent
first, then check.

**Pause**, on `H`:

```sh
for a in estate-root ether; do
  ssh winrarhost1 "sudo -n k3s kubectl -n argocd patch app $a --type merge -p '{\"spec\":{\"syncPolicy\":{\"automated\":null}}}'"
done
```

**Check both are off** (each line must read `automated=` with nothing after it):

```sh
ssh winrarhost1 "sudo -n k3s kubectl -n argocd get app estate-root ether -o jsonpath='{range .items[*]}{.metadata.name}{\" automated=\"}{.spec.syncPolicy.automated}{\"\n\"}{end}'"
```

If either line shows `prune`/`selfHeal`, run the patch again and recheck before going on.

While `estate-root` is paused, **no** Application spec under `clusters/estate/apps` syncs.
Any other ops PR that merges during the window lands all at once when `estate-root` is
resumed, so keep the window short and look at `estate-root`'s diff in the Argo UI before
resuming it.

**Resume**, on `H`, only when ops `main` holds the state you want live (PR 2 on the way
forward, the revert PR on the way back). Resuming makes Argo sync git onto the cluster, so
on the way forward it **is** the deploy:

```sh
for a in ether estate-root; do
  ssh winrarhost1 "sudo -n k3s kubectl -n argocd patch app $a --type merge -p '{\"spec\":{\"syncPolicy\":{\"automated\":{\"prune\":true,\"selfHeal\":true}}}}'"
done
ssh winrarhost1 "sudo -n k3s kubectl -n argocd get app estate-root ether -o jsonpath='{range .items[*]}{.metadata.name}{\" automated=\"}{.spec.syncPolicy.automated}{\" sync=\"}{.status.sync.status}{\" health=\"}{.status.health.status}{\"\n\"}{end}'"
```

Expect `automated={"prune":true,"selfHeal":true}` on both lines, then `sync=Synced
health=Healthy` within a few minutes (re-run the check; do not hold the shell on a long
wait). Never leave either app paused after the window.

### 2.1 Find the volumes

On `H`:

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether get pvc ether-config ether-cache -o wide'
pvpath() {   # $1 = pvc name; prints the host path of its local-path volume
  local pv; pv=$(ssh winrarhost1 "sudo -n k3s kubectl -n ether get pvc $1 -o jsonpath='{.spec.volumeName}'")
  ssh winrarhost1 "sudo -n k3s kubectl get pv $pv -o jsonpath='{.spec.local.path}{.spec.hostPath.path}'"
}
CFG=$(pvpath ether-config);  CACHE=$(pvpath ether-cache)
echo "CFG=$CFG"; echo "CACHE=$CACHE"
ssh winrarhosttrig "sudo -n ls -ld '$CFG' '$CACHE'"
```

Both paths must be non-empty, look like
`/var/lib/rancher/k3s/storage/<pv>_ether_ether-config` (and `..._ether-cache`) on
`winrarhosttrig`, and the `ls` must succeed. If a variable is empty, stop: a later
`find '' -delete` would act on the wrong directory.

### 2.2 Quiesce the pod

A copy of SQLite files under a running pod can be inconsistent. Scale to zero for the copy
(a few minutes, which is also the window the operator should pick: no playback). Pause
Argo first (2.0), then, on `H`:

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=0'
ssh winrarhost1 'sudo -n k3s kubectl -n ether wait --for=delete pod -l app=ether --timeout=180s'
ssh winrarhost1 'sudo -n k3s kubectl -n ether get pod -l app=ether --no-headers' | wc -l     # must print 0
```

Do not copy until `wait` has returned and the count is 0.

### 2.3 Copy to Node B

On `H`. The tarball holds `config.json`, `ether.db` and the owner's state, so it is
private: mode 0600, never printed, never copied into Git.

```sh
TS=$(date -u +%Y%m%dT%H%MZ)
BK=/mnt/24T/backups/ether/config-pre-0.3.33-$TS.tgz
ssh winrarhost 'umask 077; mkdir -p /mnt/24T/backups/ether'
ssh winrarhosttrig "sudo -n tar -C '$CFG' -czpf - ." | ssh winrarhost "umask 077; cat > $BK"
ssh winrarhost "ls -l $BK && tar -tzf $BK | head -20"
SUM=$(ssh winrarhost "sha256sum $BK" | cut -d" " -f1); echo "BK=$BK SUM=$SUM"   # write both down
```

Check that the listing shows `./config.json` and the SQLite files (`ether.db`, and
`-wal`/`-shm` if present), and that the size is plausible against the earlier
`config-pre-0.3.27-*.tgz` in the same directory. Write down `BK` and `SUM` exactly as printed: they are lost with the shell and section
2.4 refuses to run without both. (`ether-cache` is a cache and is not
backed up; section 8 explains why it is wiped on rollback.)

Leave the deployment at zero and carry on to section 4; the new pod replaces it when Argo
is resumed. To abort here instead, on `H`: scale back to 1
(`ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=1'`), resume
Argo (2.0), check health (5.1).

### 2.4 Restore command (used by section 8)

On `H`, with the deployment at zero replicas, both Argo apps paused (2.0) and `$CFG` set
(2.1):

```sh
# Set BK and SUM from your notes first (2.3), e.g.
#   BK=/mnt/24T/backups/ether/config-pre-0.3.33-20261211T090000Z.tgz
#   SUM=<the 64-hex sha256 printed in 2.3>
# Nothing below deletes anything unless every check passes.
(
  set -eu
  [ -n "${BK:-}" ] && [ -n "${SUM:-}" ] && [ -n "${CFG:-}" ] || { echo "BK, SUM and CFG must all be set"; exit 1; }
  ssh winrarhost "test -s '$BK'"                                   # backup exists and is non-empty
  echo "$SUM  $BK" | ssh winrarhost "sha256sum -c -"               # matches the recorded sum
  ssh winrarhost "tar -tzf '$BK' | grep -qx './config.json'"       # archive is readable and has config.json
  ssh winrarhosttrig "sudo -n find '$CFG' -mindepth 1 -delete"
  ssh winrarhost "cat '$BK'" | ssh winrarhosttrig "sudo -n tar -C '$CFG' -xzpf - --numeric-owner"
  ssh winrarhosttrig "sudo -n ls -ln '$CFG' | head"                # owner must be 999:999 as in the backup
)
```

### 2.5 No rehearsal on real data; a longer startup probe covers the migration

This runbook has no rehearsal on a copy of the live `/config`. C5 (WI-5370) passed on a
seeded synthetic DB; what is untested is the real timing of the `catalog/90` migration and
the real owner, provider and history rows. Booting a copy safely needs a separate throwaway
namespace with a NetworkPolicy that denies all egress (plex.tv and NNTP above all: a copy
carries the Plex token, identity and provider logins), those stripped from the copied
config, and its own volume (never `ether-clean`'s). That is a follow-up (section 7), not a
step here.

What the runbook does instead:

- The backup (2.3) plus the restore (2.4) is the safety net, and section 8 is exact.
- PR 2 raises `startupProbe.failureThreshold` from 60 to 180 (10 s period: 10 minutes
  becomes 30), so a long catalog migration on real data is not killed and restarted
  mid-migration (4.6).
- The optional prep SQL (`estate/db-upgrade-0.3.33/prep-0.3.33.sql`) is **not** used.
  Without it v0.3.33 boots with a WARN (`libraries 17 > 16`) and the data is untouched.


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

## 4. The ops change **[oversight opens both PRs and merges PR 1; operator merges PR 2 and resumes Argo]**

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
instance. The proof is Ether's own log (5.5, checked again at 15 minutes), and 4.7
recommends switching Ether's Plex frontend off so that Ether registers nothing with plex.tv.
If plex.tv publication is ever disturbed, roll back (section 8) and use NOTES gotcha 5
**[operator]**; this runbook never reads or changes WinrarPlex.

### 4.5 Split the PR, in this order

A pod that references a secret key that does not exist yet fails with
`CreateContainerConfigError`, and the deployment strategy is `Recreate`, so the old pod
is already gone. So land the secrets first:

1. **PR 1** (`apps/ether/externalsecret.yaml` only: the new `ETHER_NZBVAULT_HEALTH_TOKEN`
   key and `ether-tmdb`). Merge, let Argo sync (Argo is still running at this point), then
   check the secrets exist and the key is present. List key **names** cluster-side with a
   go-template; never fetch or print `.data` values:

   ```sh
   # on H
   for s in ether-tmdb nzbvault-newznab nzbvault-health-hub; do
     echo "== $s"
     ssh winrarhost1 "sudo -n k3s kubectl -n ether get secret $s -o go-template='{{range \$k, \$v := .data}}{{\$k}}{{\"\n\"}}{{end}}'"
   done
   ```

   Expected: `ether-tmdb` has `tmdb`; `nzbvault-newznab` has `apikey`;
   `nzbvault-health-hub` has `ETHER_NZBVAULT_HEALTH_TOKEN` and `ETHER_RELEASE_HEALTH_HUB_URL`.
   The template prints keys only. Both ExternalSecrets are read-only to Ether and the old
   image ignores the new key, so PR 1 does not change the running instance.
2. **PR 2** (`apps/ether/deployment.yaml`: image pin, env, startup probe). **[operator]
   Merging PR 2 is the live deploy, because `ether` auto-syncs.** Merge it only inside the
   window, in this order: pause both Argo apps (2.0), back up (2), merge PR 2 with Argo
   paused (nothing deploys yet), check `main` pins the new digest, then resume Argo (2.0).
   The sync brings the pod up at one replica (the manifest says `replicas: 1`).

Branch and PR as in the ops-repo skill (fork `vogt-agent/ops`, head
`vogt-agent:<branch>`, rebase merge once checks are green). No `WIP:` in the title.

### 4.6 Startup probe (in PR 2)

Raise `startupProbe.failureThreshold` from `60` to `180` in `apps/ether/deployment.yaml`
(period stays 10 s: 10 minutes becomes 30). Appendix A shows the surrounding lines but not
this value (it was not read when the patch was prepared), so change it by hand in PR 2 and
keep that hunk to the one number. The startup probe only gates the first start; liveness
and readiness are unchanged. The revert PR (section 8) takes it back with the rest of PR 2.

### 4.7 Disable Ether's Plex frontend (recommended, operator confirms) **[operator]**

Nobody uses Ether's own Plex server, and while it is enabled it registers with plex.tv from
the same public IP and Plex account as WinrarPlex (NOTES gotcha 5). Switching the frontend
off means Ether registers nothing with plex.tv, which removes the eviction risk entirely.
It is a runtime setting stored in `/config`, not an env change, so it is **not** in the ops
patch. Do it once, right after the 5.1 health check passes (the new pod registers with the
old `/config` settings in the minutes before):

In Ether's web console (`https://ether.int.sprooty.com/ether/`, signed in as the owner),
switch the **Plex** frontend off: **Apps → Overview → Plex → switch off**
(`https://ether.int.sprooty.com/ether/apps/overview`; the Plex tab at `/ether/apps/plex`
has the same switch, shown read-only if operator policy locks `frontends.plex.enabled`). No token or
command line is needed. Then, on `H`, confirm Ether stopped publishing to plex.tv (the
registrar cancels publication on the config change):

```sh
ssh winrarhost1 "sudo -n k3s kubectl -n ether logs deploy/ether --since=5m" | grep -iE 'registrar|frontend' | tail -5
# expect no new "published connections" lines after the change
```

(The console calls `PUT /ether/api/frontends/plex/enabled {"enabled":false}`; doing it
through the API would need an owner token, which there is no clean way to obtain from a
shell, so the console is the documented route.)

The route is `PUT /api/frontends/{id}/enabled` (`internal/admin/admin.go`, handler
`frontendToggle`; mutating admin calls need `X-Ether-Request: 1` and a JSON content type).
The WebDAV frontend is separate and keeps running: re-run 5.2 and 5.3 after the toggle.
To undo, switch Plex back on in Apps.

## 5. Checks after the deploy **[operator, with oversight reading logs]**

All of these must pass. Start the clock at the moment the new pod is Ready. Commands run
on `H` (section 2) unless a line says Node B. Every Plex-related check is about Ether
itself; nothing here reads or changes WinrarPlex.

### 5.1 Pod, image, health

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether rollout status deploy/ether --timeout=600s'
ssh winrarhost1 "sudo -n k3s kubectl -n ether get pod -l app=ether -o jsonpath='{.items[0].spec.containers[0].image}{\"\n\"}'"
curl -s -o /dev/null -w '%{http_code}\n' https://ether.int.sprooty.com/ether/api/health      # expect 200
ssh winrarhost1 'sudo -n k3s kubectl -n ether logs deploy/ether --tail=200' | grep -i -E 'migrat|schema|WARN|ERROR' | head -30
```

Expected log lines (from the rehearsal): a snapshot `ether.db.pre-migrate.bak`, about 21
migrations applied, and a WARN `libraries 17 > 16`. No `CreateContainerConfigError`, no
restart loop. Startup can take longer on the real DB than on the synthetic one (the probe
now allows 30 minutes). `rollout status` waits up to 10 minutes: if it times out while the
log still shows migrations running, wait and re-check rather than rolling back; roll back
if the pod restarts or the log shows an error.

Then do section 4.7 (disable Ether's Plex frontend, recommended, operator confirms).

### 5.2 `/webdav/ready` answers

On Node B (`winrarhost`), where the rclone config lives; the live remote `ether:` points
at `/webdav/ready`:

```sh
rclone --config ~/.config/rclone/ether-webdav.conf lsd ether:
rclone --config ~/.config/rclone/ether-webdav.conf lsf ether:Movies | head
rclone --config ~/.config/rclone/ether-webdav.conf lsf ether:TV | head
```

Expect the `Movies` and `TV` trees to list (directories with sizes) and the PROPFIND to
be no slower than before (6.7 to 8.6 s on live 0.3.30 for the whole tree).

### 5.3 Direct tests on Node B

Same method that produced the 2026-12-10 and 2026-12-11 results (rclone as a plain
WebDAV client, no Plex, no FUSE). The scripts are in Appendix B, verbatim; save them on
Node B (they do not depend on `/tmp` copies any more):

```sh
# on winrarhost (Node B)
./webdav-test2.sh          # 12 files (6 movies, 6 episodes): first 1 MiB, last 1 MiB, mid 1 MiB, 64 MiB sequential
./webdav-sizecheck-live.sh # advertised size vs served size, made from Appendix B.2 by the sed line there
```

Pass line (carried from the cutover-build result): repeat ranges all return 206 (no
`503 "404 page not found"`), sizes 12/12 exact, no `409`, no HTTP/2 resets, full-pass
files at least 9/12. The live instance has no 16-connection cap, so it should do
better than the scratch result; any `416` on the last MiB means the plan size and the
advertised size disagree again: treat as a fail.

### 5.4 Playback: one movie, one episode

Through Ether's own path: play a movie for a minute and an episode for a minute each,
using the WebDAV mount path the operator normally uses (or `rclone cat` of a 64 MiB window
if no player is at hand): start within about 10 s, seeking works. Pick titles marked ready
by nzbvault; one that was also in the direct test is best. In the Ether console check the
decision log for a **pinned ready** release (not a substitute). Plex clients of Ether's own
Plex frontend are not part of the check once 4.7 is done (the frontend is off).

### 5.5 Plex: Ether registers nothing

Read-only, and only on Ether's side:

```sh
ssh winrarhost1 'sudo -n k3s kubectl -n ether logs deploy/ether --since=20m' | grep -i -E 'plextv|publish|register|403' | head -20
```

After 4.7 there must be no plex.tv registration or publish lines newer than the toggle, and
no `IP:32400` registration. Re-run the grep at **t=15 minutes**. If the operator chose not
to disable the frontend, the same grep must show only the two customUrls connections
(32450 as before) and nothing else. If anything ever disturbs plex.tv publication, the
recovery is NOTES gotcha 5 (`estate/NOTES.md` on `estate-notes`) **[operator]**: Ether
cannot and must not fix WinrarPlex.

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

Confirm both Argo apps are back to automated prune and selfHeal (section 2.0, "Resume").
Record on WI-5374: the backup file name and sha256, the image digest, the results of 5.1
to 5.6, and the diff stat. Then do section 7 (tag the old line).

## 6. Known behaviour changes (decided)

**Decided (operator, 2026-12-11): cut over now and accept the gaps in Ether's own Plex
frontend** (ready-only filter, TMDB Discover, Arr sync). Nobody uses Ether's Plex server,
so the impact is accepted. There is no open question. The work that restores these is in
the follow-up list (section 7).

**WinrarPlex is not affected.** WinrarPlex has no Ether WebDAV libraries (operator,
2026-12-11: they were removed a few days ago), so `/webdav/ready` no longer feeds it and
this cutover does not change it. The runbook never acts on WinrarPlex: no API call, setting
check or library count. NOTES gotcha 5 stays as an **[operator]** pointer in 5.5, in case
plex.tv publication is ever disturbed.

What changes:

- **Ready-only library filter is gone until the C6 plugin ships.** The fork showed Plex
  only titles with a validated release (the aiolib ready gate). Stock does not. Existing
  libraries and collections in `/config` are unchanged, but new titles are not gated by
  readiness, and `plex.exposeTmdbDiscover=false` has no stock equivalent (config map
  section 4). Playback of non-ready titles goes through the normal resolver, not the pinned
  ready path. With the Plex frontend disabled (4.7) this has no audience.
- **`/webdav/ready` is nzbvault-backed.** It lists what nzbvault's Ready API says is ready
  (about 1,500 slots on ether-clean), not the fork's `validated_releases` table (about
  3,700 aiolib slots). Titles nzbvault lacks disappear from the tree. The fork tables stay
  in `ether.db`, ignored. Before the window, note the movie and TV directory counts from
  5.2 on live (old) and again after the deploy, so the drop is on record. An unexpectedly
  large drop (for example the ready tree under 1,000 slots, or empty) is an abort trigger:
  roll back (section 8) and investigate nzbvault's Ready API.
- **Arr sync stops.** There are no `ETHER_SONARR_*` variables on stock, and the live DB has
  no `ArrIntegration` rows. The "From Sonarr"/"From Radarr" collections stay as they are
  (static lists) and stop refreshing, until Arr is re-added (section 7).
- **Per-indexer `maxRequestsPerMinute` and `optional`** are ignored (upstream learns pacing
  from 429s); revisit only if omgwtfnzbs rate-limits.
- **TMDB key source changes.** `ETHER_TMDB_API_KEY` (Infisical `apps/prod` `TMDB_API_KEY`)
  takes over from the key stored in `/config` as `catalog.tmdbKey` (set from
  `TMDB_READ_ACCESS_TOKEN`, NOTES gotcha 6), and the console's TMDB key field becomes
  locked. A different key behind the same catalogue is expected to be harmless; if the
  catalogue stalls ("waiting for TMDB"), check the secret first (4.5).

### Fork behaviour that is lost, in full

Every fork commit on `ether-0.3.30-integration` is one of: upstream already has it (in
v0.3.33), carried on the clean branch (the table in `estate/CARRY.md`), or **neither**.
The "neither" set is the declined AIO stack and the interim 0.3.30 switch, all listed in
`CARRY.md` with disposition `stash` or `superseded` and kept as `stash/aio-2026-12/*` tags
(index: `estate/STASH.md`). After the cutover the live instance no longer has:

- the **aiolib library**: validated-release store, background search and validation queue,
  resolver fast path (skip the live health sample for validated auto plays), periodic
  re-check, head/tail probe caching, durable NZB storage and ready-release healing (PRs
  #1054 to #1060, #1141, #1154, #1170 and the fork integration glue); the "validated ready"
  gate that drove the `/webdav/ready` tree;
- **`/webdav/ready` from validated releases** (#1157, pr/45, pr/46, 7dee089b0 ready-file
  grace and decay logging), replaced by the nzbvault-backed tree;
- the **AIO web UI**: Add-to-Library drawer, library monitor, validation queue activity
  view with title names (#1059, #1060, #1167, #1210), "Retry failed" and
  `POST /api/library/queue/requeue` (WI-5222), the Optional indexer toggle (#1209);
- **Arr import, ongoing sync, Services cards and Libraries view** (#1061) and the opt-in
  Arr disk-retirement reconciler `arrreconcile` (#1159), including Arr tag ownership
  (#1158);
- **plugin RPCs** for aiolib and libraries and the read-only plugin libraries UI (#1160,
  #1161 feed-library-sync example);
- **Plex library-only default** and the Plex Discover toggle;
- queue tuning: speculative NZB grabs, stuck-job recovery, queue concurrency caps,
  persisted ranked candidates, `DefaultMaxSampleArticles` and strided-STAT validator
  tuning (WI-5214, WI-5218, PRs #9 to #14);
- the interim `ETHER_AIOLIB_BACKGROUND` switch (WI-5363, `9ba7c531c`), meaningless without
  aiolib.

Also dropped but replaced: per-indexer pacing (`maxRequestsPerMinute`) by upstream's
learned pacing (72a5a8515), the identity-rejection log clause by upstream's
`releaseIdentityRejection` log, and the episode-title rule port by upstream's 5c8de2827.

To regenerate the list of fork commits that are neither upstream nor carried, on a
checkout with `origin` and the `v0.3.33` tag (section 3):

```sh
git log --no-merges --format='%h %s' v0.3.33..origin/ether-0.3.30-integration | sort > /tmp/ahead.txt
git log --no-merges --format='%h %s' v0.3.33..origin/ether-0.3.33-clean | sort > /tmp/carried.txt
comm -23 /tmp/ahead.txt /tmp/carried.txt            # 78 commits on the legacy line; subjects the clean line re-created differ in SHA, so match by subject against CARRY.md
```

(The legacy line has 78 non-merge commits above `v0.3.33`.) Anything in that output with no
row in `estate/CARRY.md` or `estate/STASH.md` is a gap in the ledger: file it, do not
discover it after the cutover.

## 7. After the cutover

1. **Tag the legacy line (done-when 4)** **[oversight or operator]**. Nothing is deleted. From any checkout:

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
   Arr is re-added; T2c measurement (WI-5384); restore the Ether Plex-frontend gaps accepted
   in section 6 if the Plex frontend is ever used again (ready-only filter via the C6 plugin,
   TMDB Discover off, Arr sync); a safe rehearsal of the upgrade on a copy of the real
   `/config` in a throwaway namespace with all egress denied (section 2.5); record any
   fork commit the section 6 comparison shows missing from `CARRY.md`/`STASH.md`.
3. **Hold the rollback ability** until the next upstream release or two quiet weeks:
   keep the backup tarball and the old digest.

## 8. Rollback **[operator]**

Triggers: the pod does not become Ready or restart-loops; `/webdav/ready` fails 5.3 or the
ready tree is far smaller than expected (section 6); playback fails 5.4; Ether registers
with plex.tv in a way you did not expect; or data looks wrong in the UI. Roll back first,
diagnose after.

Because the new image may have applied upstream migrations the old image cannot read, a
rollback is **old image plus restored `/config`**, in this exact order. Run it on `H`
(section 2), with `$CFG` and `$CACHE` set (2.1) and `$BK` set to the backup file from 2.3
(re-set it from your notes if the shell is new). The old digest is the one in section 0
and in the current `apps/ether/deployment.yaml` on ops `main` before PR 2; if that file
has changed since, use the pin from the revert PR's own diff.

```sh
OLD=repo.indexarr.net/indexarr/ether:0.3.30-9ba7c531c2eb@sha256:aa11cc4ed08d5c2a5e53a30634cfffa0cb424376c3cfdb9f58d0b785233549dc
```

1. **Pause both Argo apps** (`estate-root`, then `ether`) and check both are off: section
   2.0. Until then nothing below holds: selfHeal and the parent app revert hand changes.
2. **Scale to 0** and **wait for the pod to be gone**:

   ```sh
   ssh winrarhost1 'sudo -n k3s kubectl -n ether scale deploy/ether --replicas=0'
   ssh winrarhost1 'sudo -n k3s kubectl -n ether wait --for=delete pod -l app=ether --timeout=180s'
   ssh winrarhost1 'sudo -n k3s kubectl -n ether get pod -l app=ether --no-headers' | wc -l     # must print 0
   ```

3. **Restore `/config`** with the commands in 2.4 (checksum first).
4. **Wipe `/cache`.** `ether-cache` is derived data (transcode, probe, catalogue and
   image caches), not backed up, and rebuilds itself. After a restore of `/config` the
   cache would belong to the newer version while the config belongs to the older one, and
   the 0.3.30 image may mis-read entries the 0.3.33 image wrote. A wipe costs only a cold
   start (first plays and catalogue pages are slower for a while); a stale cache could
   serve wrong data with no error. So wipe it:

   ```sh
   test -n "$CACHE" && ssh winrarhosttrig "sudo -n find '$CACHE' -mindepth 1 -delete"
   ```

5. **Merge the revert PR [operator].** It reverts PR 2 (image pin, env, startup probe; keep
   PR 1's secrets, they are harmless; `git revert` of the PR 2 commit does this) so that
   `apps/ether/deployment.yaml` on ops `main` pins `$OLD` again **with the full old pod
   spec**, including `ETHER_AIOLIB_BACKGROUND=0`, `ETHER_SONARR_QUEUE_SEARCH=0`,
   `ETHER_RADARR_QUEUE_SEARCH=0` and the `ether-arr-sync` envFrom. Do **not** set the image
   by hand: the old 0.3.30 image started with the new env would run its background
   indexing loops (they run unless `ETHER_AIOLIB_BACKGROUND=0`) and undo X2. Check that
   `main` pins `$OLD` (read the file in the Forgejo UI or with the ops-repo skill). Argo is
   still paused and the deployment is still at 0, so nothing starts yet.
6. **Resume both Argo apps** (`ether`, then `estate-root`) and check them: section 2.0.
   The sync applies the old spec from git and the replica count (1) from git, so the old
   pod starts once, with the old env, on the restored `/config`:

   ```sh
   ssh winrarhost1 'sudo -n k3s kubectl -n ether rollout status deploy/ether --timeout=600s'
   ```

   If `ether` stays `OutOfSync` or the pod does not start, the revert is incomplete: fix
   the PR; do not hand-edit the deployment.
7. **Verify:**
   - health 200 (`curl -s -o /dev/null -w '%{http_code}\n' https://ether.int.sprooty.com/ether/api/health`);
   - the running image is `$OLD`
     (`ssh winrarhost1 "sudo -n k3s kubectl -n ether get pod -l app=ether -o jsonpath='{.items[0].spec.containers[0].image}{\"\n\"}'"`)
     and its label is the integration head:
     `estate/ether-align --branch ether-0.3.30-integration` exits 0;
   - Ether's Plex publication is as before: the 5.5 grep on Ether's log shows the old
     customUrls registration only (the restore brought back the setting from before 4.7).
     If plex.tv publication is disturbed, NOTES gotcha 5 is the recovery **[operator]**;
   - note what was lost since the backup (watch progress and any console changes).

The C5 rehearsal showed the old fork image also opens a database that v0.3.33 had already
upgraded (it logs `schema_ahead` and works). That is a fallback only if the restore
itself is the problem: then steps 5 to 7 alone (skipping 3 and 4) get a working instance, but still prefer
the full sequence whenever data was changed after the cutover that you do not want to keep.

Never use a restore to "fix" a half-written database while the pod is running.

---

## Appendix A: ops patch for `indexarr/ops` `apps/ether/` (not opened)

Prepared against ops `main` of 2026-12-11. Do not open it from this file by hand: have
oversight create the branch, split it by file as in section 4.5 (the `externalsecret.yaml`
hunks are PR 1, the `deployment.yaml` hunks are PR 2, plus the `failureThreshold` 60 to 180
change of section 4.6, which this diff does not contain), and open the PRs. Apply with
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
+# without checking Ether's plex.tv registration afterwards.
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

## Appendix B: direct WebDAV test scripts (verbatim from Node B, 2026-12-11)

Read from `/tmp/webdav-test2.sh` and `/tmp/webdav-sizecheck.sh` on `winrarhost`. They
contain no secrets; credentials come from the rclone config files named in them. Save each
on Node B (`chmod +x`). Requirements: `rclone`, `jq`, `bc`, `curl`, `python3`, `shuf`.

### B.1 `webdav-test2.sh` (reads the live remote `ether:` by default)

```bash
#!/usr/bin/env bash
# Direct WebDAV read test against live Ether /webdav/ready (owner app password via rclone remote "ether:").
C=${WD_CONF:-~/.config/rclone/ether-webdav.conf}; R=${WD_REMOTE:-ether:}
pick() { rclone --config $C lsf --dirs-only "$R$1" | shuf -n "$2" --random-source=<(yes 42); }
t() { local s=$(date +%s.%N); "$@" >/dev/null 2>/tmp/wd-err; local rc=$?; printf "%.2fs rc=%s" "$(echo "$(date +%s.%N) - $s" | bc)" $rc; [ $rc -ne 0 ] && printf " err=%s" "$(head -c 120 /tmp/wd-err | tr "\n" " ")"; }
test_file() {
  local f="$1"; local size=$(rclone --config $C size --json "$f" 2>/dev/null | jq -r .bytes)
  [ -z "$size" ] || [ "$size" = 0 ] && { echo "SKIP $f (size=$size)"; return; }
  local mid=$(( (size/3) / 1048576 * 1048576 ))
  printf "%-70.70s %6.1fG | head1M %s | tail1M %s | seek1M %s | seq64M %s\n" "${f#$R}" "$(echo "$size/1073741824" | bc -l)" \
    "$(t rclone --config $C cat --count 1048576 "$f")" \
    "$(t rclone --config $C cat --offset $((size-1048576)) "$f")" \
    "$(t rclone --config $C cat --offset $mid --count 1048576 "$f")" \
    "$(t rclone --config $C cat --offset $((mid+8388608)) --count 67108864 "$f")"
}
echo "== Movies"; pick Movies ${WD_N:-5} | while IFS= read -r d; do f=$(rclone --config $C lsf --files-only "${R}Movies/$d" | head -1); [ -n "$f" ] && test_file "${R}Movies/$d$f"; done
echo "== TV"; pick TV ${WD_N:-5} | while IFS= read -r d; do s=$(rclone --config $C lsf --dirs-only "${R}TV/$d" | head -1); f=$(rclone --config $C lsf --files-only "${R}TV/$d$s" | head -1); [ -n "$f" ] && test_file "${R}TV/$d$s$f"; done
```

Run it as `WD_N=6 ./webdav-test2.sh` for 6 movies and 6 episodes (the default is 5 each).

### B.2 `webdav-sizecheck.sh` (written for ether-clean; adapt for live)

```bash
#!/usr/bin/env bash
# For N random ready files on ether-clean: advertised size (PROPFIND) vs served Content-Range total.
C=~/.config/rclone/ether-clean-webdav.conf; R=ether-clean:; URL=https://ether-clean.int.sprooty.com/webdav/ready
u=$(awk "/^user/{print \$3}" $C); p=$(rclone reveal "$(awk "/^pass/{print \$3}" $C)")
# Credentials go to curl through a 0600 config file, never through argv (visible in ps).
CK=$(mktemp); chmod 600 "$CK"; printf 'user = "%s:%s"\n' "$u" "$p" > "$CK"; unset p; trap 'rm -f "$CK"' EXIT
n=0; ok=0
for kind in Movies TV; do
  rclone --config $C lsf -R --files-only "$R$kind" 2>/dev/null | shuf -n ${N:-6} | while IFS= read -r f; do
    adv=$(rclone --config $C lsjson "$R$kind/$f" 2>/dev/null | jq -r ".[0].Size")
    path=$(python3 -c "import urllib.parse,sys;print(urllib.parse.quote(sys.argv[1]))" "$kind/$f")
    for try in 1 2 3 4 5; do
      cr=$(curl -s -o /dev/null -D - -r 0-0 -K "$CK" "$URL/$path" | tr -d "\r" | awk -F"/" "tolower(\$0)~/^content-range/{print \$2}")
      [ -n "$cr" ] && break; sleep 3
    done
    [ "$cr" = "$adv" ] && r=MATCH || r=MISMATCH
    printf "%-8s adv=%-12s served=%-12s %s\n" "$r" "$adv" "${cr:-none}" "$kind/$f"
  done
done
```

For the live instance, make the copy used in 5.3 (it reads the live rclone config and
reveals the app password in memory only; it prints no credential):

```sh
sed -e 's#ether-clean-webdav\.conf#ether-webdav.conf#' -e 's#R=ether-clean:#R=ether:#' \
    -e 's#ether-clean\.int\.sprooty\.com#ether.int.sprooty.com#' webdav-sizecheck.sh > webdav-sizecheck-live.sh
chmod +x webdav-sizecheck-live.sh
```

Run `N=6 ./webdav-sizecheck-live.sh`: every line must read `MATCH`.
