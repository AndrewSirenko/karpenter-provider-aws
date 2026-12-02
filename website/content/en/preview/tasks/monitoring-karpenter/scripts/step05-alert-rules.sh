curl -fsSL "${DOCS_URL}/karpenter-alert-rules.yaml" > karpenter-alert-rules.yaml
aws amp create-rule-groups-namespace --workspace-id "${AMP_WORKSPACE_ID}" \
  --name karpenter --data fileb://karpenter-alert-rules.yaml --query status
