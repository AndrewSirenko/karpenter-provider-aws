# shellcheck shell=bash
set -euo pipefail
: "${PROVIDER:=$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)}"
: "${CORE:=$PROVIDER/../karpenter}"
: "${OUT:=$PROVIDER/../cve-out}"
: "${UPSTREAM:=upstream}" "${FORK:=origin}"
mkdir -p "$OUT"

gox() { GOPROXY=direct GOSUMDB=off GOFLAGS=-mod=mod GOTOOLCHAIN=local GIT_CONFIG_GLOBAL=/dev/null "$@"; }
sdk() { local v; v=$(awk '/^go /{print $2}' "${1:-.}/go.mod"); local d=$HOME/sdk/go$v; [[ -x $d/bin/go ]] || { echo "missing $d (go install golang.org/dl/go$v)" >&2; return 1; }; echo "$d/bin"; }
lt() { [[ ${1#v} != "${2#v}" && $(printf '%s\n%s\n' "${1#v}" "${2#v}" | sort -V | head -1) == "${1#v}" ]]; }
modver() { # <repo> <ref> <module|stdlib>
  local f; f=$(git -C "$1" show "$2:go.mod" 2>/dev/null) || return 0
  if [[ $3 == stdlib ]]; then awk '/^go /{print $2}' <<<"$f"; else awk -v m="$3" '$1==m||($1=="require"&&$2==m){print ($1=="require")?$3:$2; exit}' <<<"$f"; fi
}
lines() { # latest minor + LTS lines
  local lts latest
  lts=$(git -C "$PROVIDER" show "$UPSTREAM/main:website/hugo.yaml" | awk '/lts_versions:/{f=1;next} f&&/version:/{print $3} f&&/^  [a-z]/{f=0}')
  latest=$(git -C "$PROVIDER" tag -l 'v*.*.*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1 | cut -d. -f1,2)
  printf '%s\n' "$latest" $lts | awk '!s[$0]++'
}
branch() { [[ $1 == main ]] && echo main || echo "release-$1.x"; }
