aws grafana delete-workspace --workspace-id "${GRAFANA_WORKSPACE_ID}"
aws iam detach-role-policy --role-name "${CLUSTER_NAME}-grafana" --policy-arn "arn:${AWS_PARTITION}:iam::aws:policy/AmazonPrometheusQueryAccess"
aws iam delete-role --role-name "${CLUSTER_NAME}-grafana"
aws amp delete-scraper --scraper-id "${AMP_SCRAPER_ID}"
aws amp delete-workspace --workspace-id "${AMP_WORKSPACE_ID}"
aws sns delete-topic --topic-arn "${ALERT_TOPIC_ARN}"
helm uninstall kube-state-metrics --namespace kube-system
