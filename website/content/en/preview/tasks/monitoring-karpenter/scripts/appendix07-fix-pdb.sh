kubectl delete pdb protected
kubectl delete deployment protected
kubectl delete nodepool tgp-demo
aws amp delete-rule-groups-namespace --workspace-id "${AMP_WORKSPACE_ID}" --name karpenter-demo
