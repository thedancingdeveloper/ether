#!/usr/bin/env bash
# Build and push an Ether image from an exact git SHA on a deployable branch.
#
# Usage (run on Node B, winrarhost, from any checkout of the fork):
#   estate/deploy.sh [--branch <name>] <git-sha>
#   estate/deploy.sh --help
#
# Options:
#   --branch <name>  the fork branch the SHA must be on (default
#                    ether-0.3.33-clean, or $ETHER_BRANCH). Use
#                    --branch ether-0.3.30-integration to roll back to the
#                    legacy line (origin/deploy/0.3.30 is accepted for it too).
#
# What it does:
#   1. fetches origin and refuses a SHA that is not reachable from
#      origin/<branch>;
#   2. checks that exact SHA out in a clean temporary worktree;
#   3. docker builds it with the version and OCI labels
#        org.opencontainers.image.revision=<full sha>
#        org.opencontainers.image.source=https://github.com/thedancingdeveloper/ether
#   4. pushes repo.indexarr.net/indexarr/ether:<version>-<gitsha12>
#      (DOCKER_CONFIG defaults to /home/sprooty/.docker);
#   5. prints the pushed image reference with its @sha256 digest.
#
# <version> comes from the branch name (ether-0.3.33-clean -> 0.3.33) unless
# ETHER_VERSION is set.
#
# Rolling it out is a separate step and stays a PR to indexarr/ops: set the
# image in apps/ether/deployment.yaml to the printed
#   repo.indexarr.net/indexarr/ether:<version>-<gitsha12>@sha256:<digest>
# and let Argo sync. Then run estate/ether-align --branch <name> to confirm.
#
# Environment:
#   ETHER_BRANCH    default branch (default ether-0.3.33-clean)
#   ETHER_VERSION   version prefix for the tag (default: from the branch name)
#   ETHER_REGISTRY  default repo.indexarr.net/indexarr/ether
#   DOCKER_CONFIG   default /home/sprooty/.docker
set -euo pipefail

branch=${ETHER_BRANCH:-ether-0.3.33-clean}
registry=${ETHER_REGISTRY:-repo.indexarr.net/indexarr/ether}
source_url=https://github.com/thedancingdeveloper/ether
export DOCKER_CONFIG=${DOCKER_CONFIG:-/home/sprooty/.docker}

usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }
sha_arg=
while [ $# -gt 0 ]; do
  case $1 in
    -h|--help) usage; exit 0;;
    --branch)
      [ $# -ge 2 ] || { echo "deploy.sh: --branch needs a value" >&2; exit 2; }
      branch=$2; shift 2;;
    --branch=*) branch=${1#--branch=}; shift;;
    -*) echo "deploy.sh: unknown option: $1" >&2; usage >&2; exit 2;;
    *)
      [ -z "$sha_arg" ] || { echo "deploy.sh: give one SHA only" >&2; exit 2; }
      sha_arg=$1; shift;;
  esac
done
[ -n "$sha_arg" ] || { usage >&2; exit 2; }

if [ -n "${ETHER_VERSION:-}" ]; then
  version=$ETHER_VERSION
elif [[ $branch =~ ^ether-([0-9]+\.[0-9]+\.[0-9]+)- ]]; then
  version=${BASH_REMATCH[1]}
else
  echo "deploy.sh: cannot derive a version from branch '$branch'; set ETHER_VERSION" >&2
  exit 2
fi

allowed_refs="origin/$branch"
fetch_refs=$branch
# The legacy line was also deployed from the hand-kept deploy/0.3.30 branch.
if [ "$branch" = ether-0.3.30-integration ]; then
  allowed_refs="origin/deploy/0.3.30 $allowed_refs"
  fetch_refs="deploy/0.3.30 $fetch_refs"
fi

# shellcheck disable=SC2086
git fetch -q origin $fetch_refs || true
sha=$(git rev-parse --verify -q "$sha_arg^{commit}") \
  || { echo "deploy.sh: unknown commit: $sha_arg" >&2; exit 2; }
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
