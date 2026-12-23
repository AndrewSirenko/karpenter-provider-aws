#!/usr/bin/env bash
# bump.sh <repo-dir> <line> <id> <module@fixed|stdlib@1.26.12>... [--pick <sha>]
# Branch cve/<id>/<line> off the upstream line, apply the smallest bump (or cherry-pick a code fix),
# refuse k8s.io / controller-runtime minor changes, build, govulncheck before/after, commit, push to fork,
# write a PR body.
source "$(dirname "$0")/lib.sh"
repo=$(cd "$1" && pwd); line=$2; id=$3; shift 3
name=$(basename "$repo"); br="cve/${id%%,*}/$line"; wt="$OUT/wt/$name-$line"
mods=(); picks=()
while (($#)); do [[ $1 == --pick ]] && { picks+=("$2"); shift 2; continue; }; mods+=("$1"); shift; done
scope=./pkg/...; [[ -d $repo/cmd/controller ]] && scope=./cmd/controller/...
vulns() { (cd "$wt" && PATH=$(sdk "$wt"):$PATH gox govulncheck "$scope" 2>&1 || true) | tee "$1" | grep -c '^Vulnerability #' || true; }
minor() { modver "$1" "$2" "$3" | cut -d. -f1,2; }

if [[ -z ${RESUME:-} ]]; then
  git -C "$repo" worktree remove --force "$wt" 2>/dev/null || true
  git -C "$repo" worktree add -q -B "$br" "$wt" "${BASE:-$UPSTREAM/$(branch "$line")}"
  vulns "$OUT/$name-$line-before.txt" >"$OUT/$name-$line-before.n"
fi
before=$(cat "$OUT/$name-$line-before.n")
for s in ${picks[@]+"${picks[@]}"}; do
  [[ -n $(git -C "$wt" log -1 --format=%h --grep="cherry picked from commit $(git -C "$repo" rev-parse "$s")") ]] && continue
  git -C "$wt" cherry-pick -x "$s" >/dev/null 2>&1 || {
    echo "CONFLICT picking $s in $wt: $(git -C "$wt" diff --name-only --diff-filter=U | paste -sd' ')" >&2
    echo "resolve, git -C $wt cherry-pick --continue, then rerun with RESUME=1" >&2; exit 4; }
done
for m in ${mods[@]+"${mods[@]}"}; do
  mod=${m%@*}; v=${m#*@}
  if [[ $mod == stdlib ]]; then (cd "$wt" && gox go mod edit -go="$v")
  else (cd "$wt" && PATH=$(sdk "$wt"):$PATH gox go get "$mod@v${v#v}"); fi
done
(cd "$wt" && PATH=$(sdk "$wt"):$PATH gox go mod tidy && PATH=$(sdk "$wt"):$PATH gox go build ./... && PATH=$(sdk "$wt"):$PATH gox go vet ./...)
git -C "$wt" add -A
for m in k8s.io/client-go sigs.k8s.io/controller-runtime; do
  b=$(minor "$wt" "HEAD" "$m"); a=$(git -C "$wt" show :go.mod | awk -v m="$m" '$1==m{print $2}' | cut -d. -f1,2)
  [[ $b == "$a" ]] || { echo "REFUSE: $m minor $b -> $a on $line, needs a human" >&2; exit 2; }
done
after=$(vulns "$OUT/$name-$line-after.txt")
if ((${#mods[@]})); then (( after < before || before == 0 )); else (( after <= before )); fi ||
  { echo "REFUSE: govulncheck $before -> $after" >&2; exit 3; }
what=$(for m in ${mods[@]+"${mods[@]}"}; do [[ $m == stdlib@* ]] && echo "go ${m#*@}" || echo "${m%@*}" | awk -F/ '{print ($1=="golang.org")?"x/"$NF:$NF}'; done | paste -sd, - | sed 's/,/, /g')
n=$(tr ',' '\n' <<<"$id" | wc -l); ids=$([[ $n -gt 2 ]] && echo "$n vulns" || echo "${id//,/, }")
git -C "$wt" diff --cached --quiet || git -C "$wt" commit -q -m "fix: bump ${what:-cherry-picks} to address $ids ($line)" -m "Fixes: ${id//,/, }"
git -C "$wt" push -q -f "$FORK" "$br"
fork=$(git -C "$repo" remote get-url "$FORK" | sed -E 's#.*github.com[:/]##; s#\.git$##')
up=$(git -C "$repo" remote get-url "$UPSTREAM" | sed -E 's#.*github.com[:/]##; s#\.git$##')
cat >"$OUT/$name-$line-pr.md" <<EOF
# fix: bump ${what:-cherry-picks} to address $ids ($line)

Compare: https://github.com/$up/compare/$(branch "$line")...${fork%%/*}:${up##*/}:$br

$(for i in ${id//,/ }; do echo "- Fixes https://pkg.go.dev/vuln/$i"; done)
- Bumps: $(printf '%s ' ${mods[@]+"${mods[@]}"})on $(branch "$line").
- govulncheck \`$scope\`: $before reachable before, $after after.
- k8s.io/client-go and controller-runtime minors unchanged.
$(for s in ${picks[@]+"${picks[@]}"}; do echo "- Cherry-pick of $s."; done)

\`\`\`
$(git -C "$wt" show --stat --format='%h %s' HEAD | head -20)
\`\`\`

Opened with an AI coding agent; reviewed by a human before merge.
EOF
echo "$br before=$before after=$after pr=$OUT/$name-$line-pr.md"
