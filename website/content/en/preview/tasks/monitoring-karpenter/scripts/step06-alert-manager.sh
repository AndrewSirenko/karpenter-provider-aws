export ALERT_TOPIC_ARN="$(aws sns create-topic --name "${ALERT_TOPIC_NAME}" --query TopicArn --output text)"

# Keep the default owner access, and let this workspace (and only this workspace) publish to the topic.
aws sns set-topic-attributes --topic-arn "${ALERT_TOPIC_ARN}" --attribute-name Policy --attribute-value "$(cat <<POLICY
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "AccountOwner",
      "Effect": "Allow",
      "Principal": {"AWS": "arn:${AWS_PARTITION}:iam::${AWS_ACCOUNT_ID}:root"},
      "Action": ["sns:GetTopicAttributes", "sns:SetTopicAttributes", "sns:AddPermission", "sns:RemovePermission",
                 "sns:DeleteTopic", "sns:Subscribe", "sns:ListSubscriptionsByTopic", "sns:Publish"],
      "Resource": "${ALERT_TOPIC_ARN}"
    },
    {
      "Sid": "AmazonManagedPrometheusAlertManager",
      "Effect": "Allow",
      "Principal": {"Service": "aps.amazonaws.com"},
      "Action": ["sns:Publish", "sns:GetTopicAttributes"],
      "Resource": "${ALERT_TOPIC_ARN}",
      "Condition": {
        "ArnEquals": {"aws:SourceArn": "${AMP_WORKSPACE_ARN}"},
        "StringEquals": {"AWS:SourceAccount": "${AWS_ACCOUNT_ID}"}
      }
    }
  ]
}
POLICY
)"

curl -fsSL "${DOCS_URL}/alert-manager.yaml" | envsubst > alert-manager.yaml
aws amp create-alert-manager-definition --workspace-id "${AMP_WORKSPACE_ID}" \
  --data fileb://alert-manager.yaml --query status
