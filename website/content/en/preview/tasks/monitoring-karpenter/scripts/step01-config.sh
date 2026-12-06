# Reuses CLUSTER_NAME, AWS_DEFAULT_REGION, AWS_ACCOUNT_ID, KARPENTER_NAMESPACE and KARPENTER_VERSION
# from the Getting Started guide.
export CLUSTER_ARN="$(aws eks describe-cluster --name "${CLUSTER_NAME}" --query cluster.arn --output text)"
export ALERT_TOPIC_NAME="${CLUSTER_NAME}-karpenter-alerts"
export GRAFANA_AUTH_PROVIDER="AWS_SSO" # AWS IAM Identity Center; use SAML if you sign in to Grafana with a SAML IdP
export DOCS_URL="https://raw.githubusercontent.com/aws/karpenter-provider-aws/v${KARPENTER_VERSION}/website/content/en/preview/tasks/monitoring-karpenter"
