# Karpenter metrics are arriving.
awscurl --service aps --region "${AWS_DEFAULT_REGION}" \
  "${AMP_ENDPOINT}api/v1/query?query=karpenter_build_info" | jq -r '.data.result[] | "\(.metric.pod) \(.metric.version)"'

# The alert rules are loaded.
awscurl --service aps --region "${AWS_DEFAULT_REGION}" \
  "${AMP_ENDPOINT}api/v1/rules" | jq -r '.data.groups[] | "\(.name): \(.rules | length) rules"'
