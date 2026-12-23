#!/usr/bin/env bash
# plan.sh <CVE-|GO-|GHSA- id>...  ->  TSV: id repo line module branch-version fixed action(bump|release)
# Resolves ids through vuln.go.dev and checks go.mod on main + every supported line in core and provider.
source "$(dirname "$0")/lib.sh"
idx=$(curl -fsS https://vuln.go.dev/index/vulns.json)
for want in "$@"; do
  go_id=$(jq -r --arg a "$want" '.[]|select(.id==$a or (.aliases|index($a)))|.id' <<<"$idx" | head -1)
  [[ -n $go_id ]] || { echo "no Go vuln DB entry for $want" >&2; continue; }
  jq -r '.affected[]|.package.name as $m|.ranges[].events[]|select(.fixed)|"\($m)\t\(.fixed)"' \
    <(curl -fsS "https://vuln.go.dev/ID/$go_id.json") | sort -u |
  while IFS=$'\t' read -r mod fixed; do
    for repo in "$PROVIDER" "$CORE"; do
      for line in main $(lines); do
        cur=$(modver "$repo" "$UPSTREAM/$(branch "$line")" "$mod")
        [[ -n $cur ]] || continue
        # stdlib: only the fix on the same Go minor applies
        [[ $mod == stdlib && $(cut -d. -f1,2 <<<"${cur#v}") != $(cut -d. -f1,2 <<<"$fixed") ]] && continue
        if lt "$cur" "$fixed"; then act=bump
        elif [[ $line != main ]] && tag=$(git -C "$repo" tag -l "$line.*" | grep -E '^v[0-9.]+$' | sort -V | tail -1) &&
             t=$(modver "$repo" "$tag" "$mod") && [[ -n $t ]] && lt "$t" "$fixed"; then act="release($tag has $t)"
        else continue; fi
        printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$go_id" "$(basename "$repo")" "$line" "$mod" "$cur" "$fixed" "$act"
      done
    done
  done
done
