# A short-lived service account token configures the workspace through the Grafana HTTP API.
GRAFANA_SA_ID="$(aws grafana create-workspace-service-account --workspace-id "${GRAFANA_WORKSPACE_ID}" \
  --name karpenter-setup --grafana-role ADMIN --query id --output text)"
GRAFANA_TOKEN="$(aws grafana create-workspace-service-account-token --workspace-id "${GRAFANA_WORKSPACE_ID}" \
  --service-account-id "${GRAFANA_SA_ID}" --name karpenter-setup --seconds-to-live 3600 \
  --query serviceAccountToken.key --output text)"

# Add the workspace as the default data source, signed with the Grafana workspace's IAM role.
curl -fsS -X POST "https://${GRAFANA_ENDPOINT}/api/datasources" \
  -H "Authorization: Bearer ${GRAFANA_TOKEN}" -H "Content-Type: application/json" \
  -d "$(jq -n --arg url "${AMP_ENDPOINT}" --arg region "${AWS_DEFAULT_REGION}" '{
        name: "Amazon Managed Service for Prometheus", type: "prometheus", access: "proxy",
        url: $url, isDefault: true,
        jsonData: {httpMethod: "POST", sigV4Auth: true, sigV4AuthType: "ec2_iam_role", sigV4Region: $region}}')" \
  | jq '{message, uid: .datasource.uid}'

# Check that Grafana can query the workspace.
DATASOURCE_UID="$(curl -fsS "https://${GRAFANA_ENDPOINT}/api/datasources/name/Amazon%20Managed%20Service%20for%20Prometheus" \
  -H "Authorization: Bearer ${GRAFANA_TOKEN}" | jq -r .uid)"
curl -fsS "https://${GRAFANA_ENDPOINT}/api/datasources/uid/${DATASOURCE_UID}/health" \
  -H "Authorization: Bearer ${GRAFANA_TOKEN}" | jq '{status, message}'

# Import the Karpenter dashboards from the Getting Started guide.
for DASHBOARD in karpenter-capacity-dashboard karpenter-performance-dashboard; do
  curl -fsSL "https://raw.githubusercontent.com/aws/karpenter-provider-aws/v${KARPENTER_VERSION}/website/content/en/preview/getting-started/getting-started-with-karpenter/${DASHBOARD}.json" \
    | jq '{dashboard: (. + {id: null}), overwrite: true}' \
    | curl -fsS -X POST "https://${GRAFANA_ENDPOINT}/api/dashboards/db" \
        -H "Authorization: Bearer ${GRAFANA_TOKEN}" -H "Content-Type: application/json" -d @- \
    | jq '{status, url}'
done

# The token is no longer needed.
aws grafana delete-workspace-service-account --workspace-id "${GRAFANA_WORKSPACE_ID}" --service-account-id "${GRAFANA_SA_ID}"
