#!/usr/bin/env bash
set -euo pipefail

release=${1:?Usage: scripts/preflight.sh RELEASE [helm template flags]}
shift
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
config_file="$scratch/config.json"
helm template "$release" "$root/chart" "$@" > "$scratch/manifests.yaml"
yq -r 'select(.kind == "ConfigMap" and .data["config.json"] != null) | .data["config.json"]' "$scratch/manifests.yaml" > "$config_file"

if [[ -s "$config_file" ]]; then
  (cd -- "$root" && go run . -check -config "$config_file")
  printf 'Budget configuration is valid.\n'
  policy=$(yq -r 'select(.kind == "AgentgatewayPolicy" and .spec.traffic.rateLimit.global != null) | .metadata.name' "$scratch/manifests.yaml")
  if [[ -z "$policy" ]]; then
    printf 'No gateway budget policy was rendered. Set gateway.attachPolicy=true or supply your own policy.\n'
  fi
else
  printf 'Chart values are valid. No budget service configuration was rendered.\n'
fi
