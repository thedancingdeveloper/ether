#!/usr/bin/env bash
# Build and push an Ether image from an exact git SHA on deploy/0.3.30.
#
# Usage (run on Node B, winrarhost, from any checkout of the fork):
#   estate/deploy.sh <git-sha>
#
# What it does:
#   1. fetches origin and refuses a SHA that is not reachable from origin/deploy/0.3.30
#      or origin/ether-0.3.30-integration (deploy/0.3.30 is maintained by hand until WI-5199);
#   2. checks that exact SHA out in a clean temporary worktree;
#   3. docker builds it with the version and OCI labels
#        org.opencontainers.image.revision=<full sha>
#        org.opencontainers.image.source=https://github.com/thedancingdeveloper/ether
#   4. pushes repo.indexarr.net/indexarr/ether:<version>-<gitsha12>
#      (DOCKER_CONFIG defaults to /home/sprooty/.docker);
#   5. prints the pushed image reference with its @sha256 digest.
#
# Rolling it out is a separate step and stays a PR to indexarr/ops: set the
# image in apps/ether/deployment.yaml to the printed
#   repo.indexarr.net/indexarr/ether:<version>-<gitsha12>@sha256:<digest>
# and let Argo sync. Then run estate/ether-align to confirm.
#
# Environment:
#   ETHER_VERSION   version prefix for the tag (default 0.3.30)
#   ETHER_REGISTRY  default repo.indexarr.net/indexarr/ether
#   DOCKER_CONFIG   default /home/sprooty/.docker
set -euo pipefail

version=${ETHER_VERSION:-0.3.30}
registry=${ETHER_REGISTRY:-repo.indexarr.net/indexarr/ether}
source_url=https://github.com/thedancingdeveloper/ether
# deploy/0.3.30 is maintained by hand until WI-5199 (graft mirror export) is fixed,
# so the fork's integration branch is accepted too.
allowed_refs="origin/deploy/0.3.30 origin/ether-0.3.30-integration"
export DOCKER_CONFIG=${DOCKER_CONFIG:-/home/sprooty/.docker}

usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }
case ${1:-} in -h|--help|'') usage; [ -n "${1:-}" ] && exit 0; exit 2;; esac

git fetch -q origin deploy/0.3.30 ether-0.3.30-integration || true
sha=$(git rev-parse --verify -q "$1^{commit}") \
  || { echo "deploy.sh: unknown commit: $1" >&2; exit 2; }
ok=
for ref in $allowed_refs; do
  if git rev-parse --verify -q "$ref^{commit}" >/dev/null && git merge-base --is-ancestor "$sha" "$ref"; then
    ok=$ref
    break
  fi
done
if [ -z "$ok" ]; then
  echo "deploy.sh: refusing $sha: not reachable from any of: $allowed_refs" >&2
  exit 1
fi
echo "$sha is reachable from $ok"

short=${sha:0:12}
tag=$version-$short
work=$(mktemp -d)
trap 'git worktree remove --force "$work/src" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
git worktree add -q --detach "$work/src" "$sha"
if [ -d dist/ffmpeg ]; then
  mkdir -p "$work/src/dist"
  cp -a dist/ffmpeg "$work/src/dist/ffmpeg"
fi
"$work/src/scripts/fetch-ffmpeg.sh"

echo "building $registry:$tag from $sha"
docker build \
  --build-arg "VERSION=$version" \
  --build-arg "COMMIT=$short" \
  --label "org.opencontainers.image.revision=$sha" \
  --label "org.opencontainers.image.source=$source_url" \
  --label "org.opencontainers.image.version=$version" \
  -t "$registry:$tag" "$work/src"

docker push "$registry:$tag"
digest=$(docker inspect --format '{{index .RepoDigests 0}}' "$registry:$tag" | sed 's/^.*@//')
case $digest in sha256:*) ;; *) echo "deploy.sh: no digest for $registry:$tag" >&2; exit 1;; esac
echo
echo "pushed: $registry:$tag@$digest"
echo "next:   PR to indexarr/ops apps/ether/deployment.yaml with the line above"
