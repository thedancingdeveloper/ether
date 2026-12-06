# Agent and contributor guide for this fork

This repository is **thedancingdeveloper/ether**, a fork of
[braedonsaunders/ether](https://github.com/braedonsaunders/ether). It runs a
live instance on the estate's k3s cluster and sends its changes upstream as
small pull requests. This file is fork-only. It never goes into an upstream PR.
For building and testing, see [`CONTRIBUTING.md`](CONTRIBUTING.md).

The rules below exist so that three things always match:

- what runs on k3s;
- what is in this fork's git;
- what has been offered upstream.

## Branches

| Branch | What it is |
|---|---|
| `main` | Tracks upstream `main`, fast-forward only. Never commit to it. |
| `ether-0.3.30-integration` | **The deployed line.** Upstream release 0.3.30 plus our carried changes. Every image is built from a commit on this branch. |
| `pr/NN-<topic>` | One upstream pull request each, cut from **upstream `main`**, never from the integration branch. |
| `wi-<n>-<slug>` | A worker's change for this fork, cut from `ether-0.3.30-integration`. |
| `estate-notes` | Operating notes and tools: `estate/NOTES.md`, `estate/CARRY.md`, `estate/deploy.sh`, `estate/ether-align`. |

When upstream ships a new release, a new `ether-0.3.N-integration` branch
replaces the old one (see "Upstream releases" below), and this table is
updated.

## How a change lands (git, not graft)

Ether does **not** land through graft. This is an operator exception to the
workspace graft-only rule, dated 2026-12-06. The reason: graft batches
re-exported old history and never matched a git commit.

1. Branch `wi-<n>-<slug>` from `ether-0.3.30-integration`. Keep it to one
   area.
2. Commit with `thedancingdeveloper` as author (GitHub noreply address).
   Subjects are plain sentence case, as upstream uses. No `Signed-off-by`.
3. Run the checks for the packages you touched: `gofmt -l`, `go vet`,
   `GOMAXPROCS=2 go test -p 2 ./internal/<pkg>/...`, and the web checks if
   `web/` changed. `CONTRIBUTING.md` has the commands.
4. Push your branch. **Workers open no PR.** Oversight opens the PR into
   `ether-0.3.30-integration`, gets a review, and merges with rebase, so each
   commit keeps its own SHA.
5. Add a row for each commit to `estate/CARRY.md` on `estate-notes`. If the
   change could go upstream, say so in that row.

## How a change is deployed

- Deploy only a commit that is **on `ether-0.3.30-integration`**: run
  `estate/deploy.sh <sha>` on Node B. It builds from a clean checkout of that
  SHA. It tags the image `0.3.30-<sha12>` and labels it with the full SHA
  (`org.opencontainers.image.revision`).
- The image pin changes only by PR to `indexarr/ops`,
  `apps/ether/deployment.yaml`. Argo syncs it.
- **Never** build an image from a working tree, a graft line, or an
  unmerged branch. If you need to try something live first, merge it, then
  deploy the merge SHA.
- After a deploy, run `estate/ether-align`. It must report the deployed SHA
  as on the integration branch, with nothing missing from the ledger.

## Sending work upstream

- One topic per PR, on a `pr/NN-<topic>` branch cut from upstream `main`.
  Use the next free number: check `git ls-remote origin 'refs/heads/pr/*'`
  and the open PRs on braedonsaunders/ether.
- Rebuild the change on upstream's code; don't cherry-pick integration
  commits blindly. If it depends on another open PR of ours, say so in the
  body and wait for that PR to merge before opening it.
- **Upstream PRs must read as ordinary contributions.** No mention of graft,
  Vogt, batches, work items, hostnames, IPs or the estate, in commits, code,
  comments or the PR body.
- PR body sections: Problem, Change, Checks, AI assistance. See upstream
  #1135 for an example. Always disclose AI assistance.
- Open upstream PRs only when the operator asks. Never sign a CLA. Record
  the PR number in `estate/CARRY.md`.
- If the maintainer says they will implement something themselves (for
  example #1187), don't open a PR. Mark the row "drop on next upstream
  release".

## Upstream releases

1. Cut `ether-0.3.N-integration` from the new upstream release tag.
2. Re-apply only the `estate/CARRY.md` rows whose upstream state is still
   open or not offered. Drop rows that upstream has merged or replaced.
3. Deploy from the new branch. Update the branch table above, `estate/NOTES.md`
   and the Vogt project's base branch.

## Live instance

The live Ether instance is read-only for workers: no config changes,
restarts or Plex actions. Use the `ether-stream-debug` skill for
logs and traces (Loki, Tempo, Prometheus). Never print secrets.
