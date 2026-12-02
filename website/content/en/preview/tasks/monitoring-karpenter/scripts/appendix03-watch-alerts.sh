# Pending alerts become firing once their `for` duration passes. Rules evaluate every minute.
awscurl --service aps --region "${AWS_DEFAULT_REGION}" "${AMP_ENDPOINT}api/v1/alerts" \
  | jq -r '.data.alerts[] | "\(.state)\t\(.labels.alertname)\t\(.labels.name // .labels.nodepool // "")"'
