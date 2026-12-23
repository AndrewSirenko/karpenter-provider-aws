#!/usr/bin/env bash
# release.sh <repo-dir> <line> <ref> [suffix]
# Cut the next patch tag on <line> at <ref>: release notes (security from Fixes: trailers via vuln.go.dev,
# cherry-picks, changes), annotated tag pushed to the fork, then the steps upstream release.yaml would run,
# done locally: ko build (provider), helm package, notes file. suffix defaults to -cvetest.N (fork only).
source "$(dirname "$0")/lib.sh"
repo=$(cd "$1" && pwd); line=$2; ref=$3; name=$(basename "$repo")
prev=$(git -C "$repo" tag -l "$line.*" | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1)
next="$line.$(( ${prev##*.} + 1 ))"
n=$(git -C "$repo" tag -l "$next-cvetest.*" | wc -l); tag="$next${4--cvetest.$((n + 1))}"
up=$(git -C "$repo" remote get-url "$UPSTREAM" | sed -E 's#.*github.com[:/]##; s#\.git$##')
notes="$OUT/$name-$tag-notes.md"
{
  echo "## $tag"; echo
  ids=$(git -C "$repo" log --format=%B "$prev..$ref" | sed -n 's/^Fixes: //p' | tr ', ' '\n\n' | grep -E '^(GO|CVE|GHSA)-' | sort -u)
  if [[ -n $ids ]]; then
    echo "### Security"
    for i in $ids; do
      a=$(curl -fsS "https://vuln.go.dev/ID/$i.json" 2>/dev/null | jq -r '[.aliases[]?]|join(", ")' || true)
      echo "- [$i](https://pkg.go.dev/vuln/$i)${a:+ ($a)}"
    done; echo
  fi
  picks=$(git -C "$repo" log --format='%h%x09%s%x09%b' "$prev..$ref" | awk -F'\t' '/cherry picked from commit/{match($3,/commit [0-9a-f]+/); print "- " $2 " (" $1 ", from " substr($3,RSTART+7,12) ")"}')
  [[ -n $picks ]] && { echo "### Cherry-picks"; echo "$picks"; echo; }
  echo "### Changes"
  git -C "$repo" log --no-merges --format='- %s (%h)' "$prev..$ref"; echo
  echo "**Full changelog**: https://github.com/$up/compare/$prev...$tag"
} >"$notes"
git -C "$repo" tag -f -a "$tag" -F "$notes" "$ref"
trap 'git -C "$repo" tag -d "$tag" >/dev/null 2>&1; rm -rf "$wt"' ERR
art="$OUT/$name-$tag-artifacts.md"; echo "# $tag artifacts (local stand-in for release.yaml)" >"$art"
wt="$OUT/wt/release-$name-$tag"; rm -rf "$wt"   # shared clone, not a worktree: ko follows kodata/HEAD into .git
git clone -q --shared "$repo" "$wt" && git -C "$wt" checkout -q "$tag"
if [[ -d $wt/cmd/controller ]]; then
  img=$(cd "$wt" && PATH=$(sdk "$wt"):$PATH KO_DOCKER_REPO=ko.local gox ko build -B -t "$tag" --platform=linux/amd64 ./cmd/controller)
  echo "- image: $img (upstream: public.ecr.aws/karpenter/controller:${tag#v}, cosign keyless, skipped here: no OIDC)" >>"$art"
  for c in karpenter-crd karpenter; do
    helm package "$wt/charts/$c" --version "${tag#v}" --app-version "${tag#v}" -d "$OUT" >/dev/null
    echo "- chart: $OUT/$c-${tag#v}.tgz sha256 $(sha256sum "$OUT/$c-${tag#v}.tgz" | cut -c1-16)" >>"$art"
  done
  echo "- next upstream step: hack/release/stable-pr.sh opens 'docs: update for patch release $tag'" >>"$art"
else
  echo "- core: Go module tag only; upstream release.yaml adds the GitHub release, OpenVEX and provenance" >>"$art"
fi
rm -rf "$wt"
git -C "$repo" push -q -f "$FORK" "refs/tags/$tag"   # only after artifacts built
fork=$(git -C "$repo" remote get-url "$FORK" | sed -E 's#.*github.com[:/]##; s#\.git$##')
echo "$tag https://github.com/$fork/releases/tag/$tag notes=$notes artifacts=$art"
