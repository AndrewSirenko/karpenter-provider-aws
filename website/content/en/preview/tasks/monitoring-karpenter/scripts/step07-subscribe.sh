# Replace with your address, then confirm the subscription from the email SNS sends you.
aws sns subscribe --topic-arn "${ALERT_TOPIC_ARN}" --protocol email --notification-endpoint "you@example.com"
