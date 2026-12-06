# The workspace role lets Grafana query Amazon Managed Service for Prometheus in this account.
aws iam create-role --role-name "${CLUSTER_NAME}-grafana" --assume-role-policy-document "$(cat <<POLICY
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"Service": "grafana.amazonaws.com"},
      "Action": "sts:AssumeRole",
      "Condition": {"StringEquals": {"aws:SourceAccount": "${AWS_ACCOUNT_ID}"}}
    }
  ]
}
POLICY
)" --query Role.Arn --output text
aws iam attach-role-policy --role-name "${CLUSTER_NAME}-grafana" \
  --policy-arn "arn:${AWS_PARTITION}:iam::aws:policy/AmazonPrometheusQueryAccess"

export GRAFANA_WORKSPACE_ID="$(aws grafana create-workspace --workspace-name "${CLUSTER_NAME}" \
  --account-access-type CURRENT_ACCOUNT --permission-type CUSTOMER_MANAGED \
  --workspace-role-arn "arn:${AWS_PARTITION}:iam::${AWS_ACCOUNT_ID}:role/${CLUSTER_NAME}-grafana" \
  --authentication-providers "${GRAFANA_AUTH_PROVIDER}" --workspace-data-sources PROMETHEUS \
  --query workspace.id --output text)"
[ -n "${GRAFANA_WORKSPACE_ID}" ] || { echo "workspace was not created"; return 1 2>/dev/null || exit 1; }
until [ "$(aws grafana describe-workspace --workspace-id "${GRAFANA_WORKSPACE_ID}" --query workspace.status --output text)" = "ACTIVE" ]; do sleep 30; done
export GRAFANA_ENDPOINT="$(aws grafana describe-workspace --workspace-id "${GRAFANA_WORKSPACE_ID}" --query workspace.endpoint --output text)"
echo "https://${GRAFANA_ENDPOINT}"
