#!/usr/bin/env bash
# make e2e builds IMAGE first. Never uses the caller's kubeconfig/context.
set -Eeuo pipefail
ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
KIND=${KIND:-kind}
KUBECTL=${KUBECTL:-kubectl}
DOCKER=${DOCKER:-docker}
IMAGE=${IMAGE:-kube-state-logger:e2e}
KIND_CLUSTER_NAME=${KIND_CLUSTER_NAME:-ksl-e2e}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:-kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed}
ARTIFACTS=${ARTIFACTS:-artifacts/e2e}
for tool in "$KIND" "$KUBECTL" "$DOCKER" python3; do
  command -v "$tool" >/dev/null || { echo "Missing dependency: $tool" >&2; exit 1; }
done
[[ "$KIND_CLUSTER_NAME" =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo 'Invalid kind cluster name' >&2; exit 1; }
"$DOCKER" info >/dev/null
"$DOCKER" image inspect "$IMAGE" >/dev/null
# Refuse existing names before installing the cleanup trap.
clusters=$("$KIND" get clusters)
while IFS= read -r cluster; do
  [[ "$cluster" != "$KIND_CLUSTER_NAME" ]] || { echo "Refusing existing cluster: $cluster" >&2; exit 1; }
done <<< "$clusters"
mkdir -p -- "$ARTIFACTS"
ARTIFACTS=$(cd -- "$ARTIFACTS" && pwd)
RUN_ARTIFACTS=$(mktemp -d "$ARTIFACTS/run.XXXXXXXX")
TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/ksl-e2e.XXXXXXXX")
export KUBECONFIG="$TEMP_DIR/kubeconfig"
export KIND KUBECTL IMAGE KIND_CLUSTER_NAME RUN_ARTIFACTS
# This harness inspects and loads images from Docker, not another provider.
export KIND_EXPERIMENTAL_PROVIDER=docker
owned=false
k() { "$KUBECTL" --context "kind-$KIND_CLUSTER_NAME" --request-timeout=15s "$@"; }
cleanup() {
  status=$?
  trap - EXIT INT TERM
  set +e
  if [[ "$owned" == true ]]; then
    "$KIND" export logs --name "$KIND_CLUSTER_NAME" "$RUN_ARTIFACTS/kind" >"$RUN_ARTIFACTS/kind-export.log" 2>&1
    k get nodes,pods -A -o wide >"$RUN_ARTIFACTS/resources.txt" 2>&1
    k -n kube-system get lease kube-state-logger -o yaml >"$RUN_ARTIFACTS/lease.yaml" 2>&1
    k -n kube-system describe deployment kube-state-logger >"$RUN_ARTIFACTS/deployment-describe.txt" 2>&1
    k -n kube-system describe pods -l app=kube-state-logger >"$RUN_ARTIFACTS/pods-describe.txt" 2>&1
    k get events -A -o yaml >"$RUN_ARTIFACTS/events.yaml" 2>&1
    k -n kube-system logs -l app=kube-state-logger --all-containers --prefix --tail=-1 >"$RUN_ARTIFACTS/final-logs.txt" 2>&1
    if [[ ${KEEP_E2E_CLUSTER:-false} == true ]]; then
      cp -- "$KUBECONFIG" "$RUN_ARTIFACTS/kubeconfig"
      echo "Kept cluster $KIND_CLUSTER_NAME; kubeconfig: $RUN_ARTIFACTS/kubeconfig"
    else
      "$KIND" delete cluster --name "$KIND_CLUSTER_NAME" >"$RUN_ARTIFACTS/delete.log" 2>&1
      deletion_status=$?
      if (( deletion_status != 0 )); then
        cp -- "$KUBECONFIG" "$RUN_ARTIFACTS/kubeconfig" 2>/dev/null
        echo "Cluster deletion failed; see $RUN_ARTIFACTS/delete.log" >&2
        status=1
      fi
    fi
  fi
  # mktemp returns an absolute path; validate before deleting that exact directory.
  if [[ "$TEMP_DIR" == /*/ksl-e2e.* && -d "$TEMP_DIR" ]]; then
    rm -rf -- "${TEMP_DIR:?}"
  fi
  echo "e2e artifacts: $RUN_ARTIFACTS"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# Mark ownership before creation so even a partially created cluster is cleaned.
owned=true
"$KIND" create cluster --name "$KIND_CLUSTER_NAME" --image "$KIND_NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 180s >"$RUN_ARTIFACTS/create.log" 2>&1
"$KIND" load docker-image --name "$KIND_CLUSTER_NAME" "$IMAGE" >"$RUN_ARTIFACTS/load.log" 2>&1
k -n kube-system create configmap kube-state-logger --from-file="config.yaml=$ROOT/configs/default.yaml" -o yaml --dry-run=client | k apply -f -
# Render only the test deployment: retain production RBAC/probes/config, lower
# requests to fit two replicas on a single kind node, and disable image pulls.
k create --dry-run=client -f "$ROOT/deploy/kubernetes.yaml" -o json >"$RUN_ARTIFACTS/deployment-source.json"
python3 - "$RUN_ARTIFACTS/deployment-source.json" "$IMAGE" >"$RUN_ARTIFACTS/deployment.json" <<'PY'
import json, sys
# kubectl create prints one JSON document per YAML resource, not a List.
source = open(sys.argv[1]).read().strip()
items = []
while source:
    obj, end = json.JSONDecoder().raw_decode(source)
    items.extend(obj.get('items', [obj]))
    source = source[end:].lstrip()
manifest = {'apiVersion': 'v1', 'kind': 'List', 'items': items}
for item in items:
    if item['kind'] == 'Deployment':
        item['spec']['replicas'] = 2
        container = item['spec']['template']['spec']['containers'][0]
        container['image'] = sys.argv[2]
        container['imagePullPolicy'] = 'Never'
        container['resources'] = {'requests': {'cpu': '50m', 'memory': '64Mi'}, 'limits': {'memory': '512Mi'}}
json.dump(manifest, sys.stdout)
PY
k apply -f "$RUN_ARTIFACTS/deployment.json"
k -n kube-system rollout status deployment/kube-state-logger --timeout=180s
python3 "$ROOT/test/e2e/check.py"
