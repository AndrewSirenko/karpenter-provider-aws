#!/usr/bin/env bash
# Fails when the chart renders a feature gate that isn't true or false, with the chart's own values or with the
# values of the last released chart, which is what `helm upgrade --reuse-values` renders the new templates with.
set -eu -o pipefail

chart=charts/karpenter
version=$(yq '.version' "${chart}/Chart.yaml")
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT

cp -rL "${chart}" "${tmp}/current"
cp -rL "${chart}" "${tmp}/reuse"
if ! helm show values oci://public.ecr.aws/karpenter/karpenter --version "${version}" >"${tmp}/reuse/values.yaml"; then
  echo "can't fetch the values of released chart ${version}"
  [ "${CI:-}" = true ] && exit 1
  exit 0
fi

failed=0
for case in current reuse; do
  bad=$(helm template karpenter "${tmp}/${case}" --set settings.clusterName=verify |
    yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select(.name == "FEATURE_GATES" or .name == "AWS_FEATURE_GATES") | .value' |
    tr ',' '\n' | grep -Ev '^[A-Za-z0-9]+=(true|false)$' || true)
  if [ -n "${bad}" ]; then
    failed=1
    if [ "${case}" = reuse ]; then
      echo "Feature gates rendered with the values of released chart ${version} (helm upgrade --reuse-values) aren't true or false:"
      echo "Add '| default <gate default>' to the gate in ${chart}/templates/deployment.yaml"
    else
      echo "Feature gates rendered with ${chart}/values.yaml aren't true or false:"
    fi
    echo "${bad}" | sed 's/^/  /'
  fi
done
exit "${failed}"
