#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.."

for tool in docker kind kubectl helm python3; do
  command -v "$tool" >/dev/null || { printf 'Missing required tool: %s\n' "$tool" >&2; exit 1; }
done

scratch=$(mktemp -d)
cluster="agw-budget-smoke-$$-$RANDOM"
image="agentgateway-budget:${cluster}"
export KUBECONFIG="$scratch/kubeconfig"
export HELM_CACHE_HOME="$scratch/helm-cache"

cleanup() {
  result=$?
  if [[ "$result" != 0 && -s "$KUBECONFIG" ]]; then
    kubectl --request-timeout=5s -n llm get pods,agentgatewaypolicy >&2 || true
    kubectl --request-timeout=5s -n llm logs deploy/llm-budget --tail=30 >&2 || true
    kubectl --request-timeout=5s -n llm logs deploy/llm --tail=30 >&2 || true
  fi
  for pid in "${gateway_forward:-}" "${budget_forward:-}"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if helm template llm-budget ./chart -f integration/smoke/values.yaml --set replicas=0 > "$scratch/render.log" 2>&1; then
  echo 'Chart accepted an attached budget policy with zero replicas' >&2
  exit 1
fi
grep -F 'an attached budget policy requires at least one budget service replica' "$scratch/render.log"

docker buildx build --load --tag "$image" .
kind create cluster --name "$cluster" --image kindest/node:v1.35.0 --wait 120s
kind load docker-image "$image" --name "$cluster"
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml
helm upgrade --install agentgateway-crds oci://cr.agentgateway.dev/charts/agentgateway-crds --version 1.7.0 \
  --namespace agentgateway-system --create-namespace
helm upgrade --install agentgateway oci://cr.agentgateway.dev/charts/agentgateway --version 1.7.0 \
  --namespace agentgateway-system --wait --timeout 120s

kubectl create namespace llm
kubectl -n llm create configmap fixture --from-file=integration/smoke/server.py
helm upgrade --install llm-budget ./chart -n llm -f integration/smoke/values.yaml --set-string "image=$image"
kubectl -n llm apply -f integration/smoke/gateway.yaml
kubectl -n llm rollout status deploy/fixture --timeout=120s
kubectl -n llm rollout status deploy/llm-budget --timeout=120s
kubectl -n llm wait --for=condition=Programmed gateway/llm --timeout=120s
kubectl -n llm rollout status deploy/llm --timeout=120s
kubectl -n llm apply -f integration/smoke/new-member.yaml

kubectl -n llm port-forward --address 127.0.0.1 deploy/llm :8080 :15020 > "$scratch/gateway.log" 2>&1 &
gateway_forward=$!
kubectl -n llm port-forward --address 127.0.0.1 deploy/llm-budget :9090 > "$scratch/budget.log" 2>&1 &
budget_forward=$!

forwarded_port() {
  local log=$1 remote=$2 port
  for _ in {1..50}; do
    port=$(awk -v remote="$remote" '/^Forwarding from 127[.]0[.]0[.]1:/ && $5 == remote { split($3, parts, ":"); print parts[2]; exit }' "$log")
    if [[ -n "$port" ]]; then
      printf '%s\n' "$port"
      return
    fi
    sleep .2
  done
  cat "$log" >&2
  return 1
}

gateway_port=$(forwarded_port "$scratch/gateway.log" 8080)
gateway_metrics_port=$(forwarded_port "$scratch/gateway.log" 15020)
budget_metrics_port=$(forwarded_port "$scratch/budget.log" 9090)
python3 integration/smoke/check.py "$gateway_port" "$gateway_metrics_port" "$budget_metrics_port"
