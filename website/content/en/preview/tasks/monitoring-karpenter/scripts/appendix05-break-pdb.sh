# A NodePool with a 2 minute terminationGracePeriod, one pod on it, and a PDB that never allows an eviction.
cat <<EOF | kubectl apply -f -
apiVersion: karpenter.sh/v1
kind: NodePool
metadata:
  name: tgp-demo
spec:
  template:
    spec:
      terminationGracePeriod: 2m # after this, Karpenter deletes remaining pods regardless of PDBs
      requirements:
        - key: karpenter.sh/capacity-type
          operator: In
          values: ["on-demand"]
        - key: karpenter.k8s.aws/instance-category
          operator: In
          values: ["c", "m", "r"]
      nodeClassRef:
        group: karpenter.k8s.aws
        kind: EC2NodeClass
        name: default
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: protected
spec:
  replicas: 1
  selector:
    matchLabels: { app: protected }
  template:
    metadata:
      labels: { app: protected }
    spec:
      nodeSelector:
        karpenter.sh/nodepool: tgp-demo
      containers:
        - name: pause
          image: public.ecr.aws/eks-distro/kubernetes/pause:3.10
          resources:
            requests: { cpu: 100m }
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: protected
spec:
  maxUnavailable: 0 # blocks every eviction
  selector:
    matchLabels: { app: protected }
EOF
kubectl wait --for=condition=Available deployment/protected --timeout=10m

# Disrupt the node. Karpenter tries to drain it, the PDB refuses, and the grace period runs out.
kubectl delete nodeclaim -l karpenter.sh/nodepool=tgp-demo --wait=false
