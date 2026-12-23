#!/usr/bin/env bash
# prove.sh <core-worktree> <name> [provider-worktree]
# Kind + kwok: run the patched core controller, scale 0 -> 10 -> 0, require NodeClaims to launch, go Ready and
# consolidate away with no controller ERRORs. Then govulncheck -mode binary on the built binaries, and
# provider unit tests if a provider worktree is given. Writes $OUT/<name>-proof.md. KEEP=1 keeps the cluster.
source "$(dirname "$0")/lib.sh"
core=$(cd "$1" && pwd); name=$2; prov=${3:+$(cd "$3" && pwd)}
cl="cve-$name"; export KUBECONFIG="$OUT/kubeconfig-$name"; P="$OUT/$name-proof.md"; log="$OUT/$name-prove.log"
gobin() { (cd "$1" && PATH=$(sdk "$1"):$PATH gox "${@:2}"); }
step() { echo "## $1" >>"$P"; echo '```' >>"$P"; shift; echo "\$ $*" >>"$P"; "$@" 2>&1 | tail -25 | tee -a "$P"; local rc=${PIPESTATUS[0]}; echo '```' >>"$P"; return "$rc"; }
trap '[[ ${KEEP:-} == 1 ]] || kind delete cluster --name "$cl" >/dev/null 2>&1' EXIT
echo "# Proof: $name ($(git -C "$core" log -1 --format='%h %s'))" >"$P"

kind delete cluster --name "$cl" >/dev/null 2>&1 || true
# cgroup v1 hosts (clouddesktop): systemd driver can't nest kubelet slices in docker, use cgroupfs
kind create cluster --name "$cl" --image "${KIND_IMAGE:-kindest/node:v1.34.0}" --wait 180s --config - >"$log" 2>&1 <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
kubeadmConfigPatches:
  - |
    kind: KubeletConfiguration
    failCgroupV1: false
    cgroupDriver: cgroupfs
containerdConfigPatches:
  - |-
    [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]
      SystemdCgroup = false
EOF
kubectl taint nodes "$cl-control-plane" CriticalAddonsOnly:NoSchedule >>"$log"
(cd "$core" && ./hack/install-kwok.sh) >>"$log" 2>&1
img=$(cd "$core" && PATH=$(sdk "$core"):$PATH KO_DOCKER_REPO=kind.local KIND_CLUSTER_NAME=$cl gox ko build sigs.k8s.io/karpenter/kwok 2>>"$log")
kubectl apply -f "$core/kwok/charts/crds" >>"$log"
read -ra opts <<<"$(make -s -C "$core" --eval 'print-helm-opts: ; @echo $(HELM_OPTS)' print-helm-opts)"   # branch's own feature gates
helm upgrade --install karpenter "$core/kwok/charts" -n kube-system --skip-crds --wait --timeout 5m "${opts[@]}" \
  --set controller.image.repository="${img%%[:@]*}" --set controller.image.tag=latest \
  --set controller.resources.requests.cpu=200m --set controller.resources.requests.memory=256Mi \
  --set controller.resources.limits.memory=1Gi --set replicas=1 >>"$log" 2>&1
kubectl apply -f - >>"$log" <<'EOF'
apiVersion: karpenter.kwok.sh/v1alpha1
kind: KWOKNodeClass
metadata: {name: default}
---
apiVersion: karpenter.sh/v1
kind: NodePool
metadata: {name: default}
spec:
  template:
    spec:
      requirements: [{key: kubernetes.io/arch, operator: In, values: [amd64]}]
      nodeClassRef: {group: karpenter.kwok.sh, kind: KWOKNodeClass, name: default}
  disruption: {consolidationPolicy: WhenEmptyOrUnderutilized, consolidateAfter: 0s}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: inflate}
spec:
  replicas: 0
  selector: {matchLabels: {app: inflate}}
  template:
    metadata: {labels: {app: inflate}}
    spec:
      containers: [{name: c, image: registry.k8s.io/pause:3.10, resources: {requests: {cpu: "1"}}}]
EOF
step "Scale up: NodeClaims launch and go Ready" bash -c '
  kubectl scale deploy/inflate --replicas=10 &&
  for i in $(seq 60); do [ -n "$(kubectl get nodeclaims -o name)" ] && break; sleep 2; done &&
  kubectl wait --for=condition=Ready nodeclaims --all --timeout=180s &&
  kubectl wait --for=condition=Available deploy/inflate --timeout=180s &&
  kubectl get nodeclaims -o custom-columns=NAME:.metadata.name,TYPE:.metadata.labels.node\\.kubernetes\\.io/instance-type,READY:.status.conditions[-1].status'
step "Scale down: consolidation removes every NodeClaim" bash -c '
  kubectl scale deploy/inflate --replicas=0 &&
  for i in $(seq 60); do n=$(kubectl get nodeclaims --no-headers 2>/dev/null | wc -l); [ "$n" = 0 ] && break; sleep 5; done;
  echo "nodeclaims left: $n"; [ "$n" = 0 ]'
step "Controller errors (must be 0)" bash -c '
  n=$(kubectl logs -n kube-system deploy/karpenter --tail=-1 | grep -c "\"level\":\"ERROR\"" || true); echo "ERROR lines: $n"; [ "$n" = 0 ]'
gobin "$core" go build -o "$OUT/bin-$name-kwok" ./kwok
step "Core kwok binary: govulncheck -mode binary" bash -c "go version -m '$OUT/bin-$name-kwok' | grep -E 'go1|x/net|otel/trace|swag/yamlutils'; govulncheck -mode binary '$OUT/bin-$name-kwok'"
if [[ -n $prov ]]; then
  km=$(modver "$prov" HEAD k8s.io/client-go | cut -d. -f2)
  : "${KUBEBUILDER_ASSETS:=$(ls -d "$HOME"/.local/share/kubebuilder-envtest/k8s/1."$km".*-linux-amd64 2>/dev/null | sort -V | tail -1)}"
  export KUBEBUILDER_ASSETS
  gobin "$prov" go build -o "$OUT/bin-$name-controller" ./cmd/controller
  step "Provider controller binary: govulncheck -mode binary" bash -c "go version -m '$OUT/bin-$name-controller' | grep -E 'go1|x/net|otel/trace|swag/yamlutils'; govulncheck -mode binary '$OUT/bin-$name-controller'"
  step "Provider unit tests" bash -c "cd '$prov' && PATH=$(sdk "$prov"):\$PATH GOPROXY=direct GOSUMDB=off GOFLAGS=-mod=mod GOTOOLCHAIN=local go test ${TESTS:-./pkg/...} 2>&1 | grep -Ev '^(ok|\?) ' ; exit \${PIPESTATUS[0]}"
fi
echo "PASS $P"
