curl -fsSL "${DOCS_URL}/karpenter-demo-rules.yaml" > karpenter-demo-rules.yaml
aws amp create-rule-groups-namespace --workspace-id "${AMP_WORKSPACE_ID}" \
  --name karpenter-demo --data fileb://karpenter-demo-rules.yaml --query status
