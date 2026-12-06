# The managed collector reaches your cluster through its private endpoint, so turn private access on.
# Public access stays as it was.
if [ "$(aws eks describe-cluster --name "${CLUSTER_NAME}" --query cluster.resourcesVpcConfig.endpointPrivateAccess)" != "true" ]; then
  UPDATE_ID="$(aws eks update-cluster-config --name "${CLUSTER_NAME}" \
    --resources-vpc-config endpointPrivateAccess=true --query update.id --output text)"
  until [ "$(aws eks describe-update --name "${CLUSTER_NAME}" --update-id "${UPDATE_ID}" --query update.status --output text)" = "Successful" ]; do sleep 30; done
fi

# The collector gets its own EKS access entry automatically when the cluster accepts access entries.
if [ "$(aws eks describe-cluster --name "${CLUSTER_NAME}" --query cluster.accessConfig.authenticationMode --output text)" = "CONFIG_MAP" ]; then
  UPDATE_ID="$(aws eks update-cluster-config --name "${CLUSTER_NAME}" \
    --access-config authenticationMode=API_AND_CONFIG_MAP --query update.id --output text)"
  until [ "$(aws eks describe-update --name "${CLUSTER_NAME}" --update-id "${UPDATE_ID}" --query update.status --output text)" = "Successful" ]; do sleep 30; done
fi
aws eks describe-cluster --name "${CLUSTER_NAME}" \
  --query '{privateEndpoint: cluster.resourcesVpcConfig.endpointPrivateAccess, authenticationMode: cluster.accessConfig.authenticationMode}'
