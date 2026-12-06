# Install kube-state-metrics so the restart and out-of-memory alerts have data.
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm upgrade --install kube-state-metrics prometheus-community/kube-state-metrics --namespace kube-system --wait

# The collector needs at least two private subnets in different Availability Zones and a security group
# that can reach the Karpenter pods. The cluster security group works for both.
SUBNET_IDS="$(aws ec2 describe-subnets \
  --subnet-ids $(aws eks describe-cluster --name "${CLUSTER_NAME}" --query 'cluster.resourcesVpcConfig.subnetIds' --output text) \
  --query 'Subnets[?MapPublicIpOnLaunch==`false`].SubnetId' --output text | tr '\t' ',')"
CLUSTER_SG="$(aws eks describe-cluster --name "${CLUSTER_NAME}" --query cluster.resourcesVpcConfig.clusterSecurityGroupId --output text)"

curl -fsSL "${DOCS_URL}/scraper-config.yaml" | envsubst > scraper-config.yaml
export AMP_SCRAPER_ID="$(aws amp create-scraper --alias "${CLUSTER_NAME}" \
  --source "eksConfiguration={clusterArn=${CLUSTER_ARN},securityGroupIds=[${CLUSTER_SG}],subnetIds=[${SUBNET_IDS}]}" \
  --scrape-configuration "configurationBlob=$(base64 -w0 scraper-config.yaml)" \
  --destination "ampConfiguration={workspaceArn=${AMP_WORKSPACE_ARN}}" \
  --query scraperId --output text)"
# Creating a collector takes up to 20 minutes.
until [ "$(aws amp describe-scraper --scraper-id "${AMP_SCRAPER_ID}" --query scraper.status.statusCode --output text)" = "ACTIVE" ]; do sleep 30; done
echo "${AMP_SCRAPER_ID}"
