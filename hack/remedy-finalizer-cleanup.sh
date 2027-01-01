#!/usr/bin/env bash
#
# SPDX-FileCopyrightText: Contributors to the Gardener project
#
# SPDX-License-Identifier: Apache-2.0

# Optional operator helper. Removes leftover finalizers of the retired remedy-controller from the Services and Nodes of
# a shoot cluster. The Azure extension removes them automatically during the ControlPlane reconciliation; this script is
# only meant for shoots that are not reconciled anymore.
#
# Usage:
#   remedy-finalizer-cleanup.sh --kubeconfig <shoot-kubeconfig> [--apply]
#   remedy-finalizer-cleanup.sh --garden-kubeconfig <garden-kubeconfig> --namespace <project-namespace> --shoot <name> [--apply]
#
# Without --apply, the affected objects are only listed.

set -o errexit
set -o nounset
set -o pipefail

SERVICE_FINALIZER="azure.remedy.gardener.cloud/service"
NODE_FINALIZER="azure.remedy.gardener.cloud/node"

usage() {
  sed -n '7,15p' "$0" | sed 's/^# \{0,1\}//'
  exit 1
}

shoot_kubeconfig=""
garden_kubeconfig=""
project_namespace=""
shoot_name=""
apply=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    --kubeconfig) shoot_kubeconfig="$2"; shift 2 ;;
    --garden-kubeconfig) garden_kubeconfig="$2"; shift 2 ;;
    --namespace) project_namespace="$2"; shift 2 ;;
    --shoot) shoot_name="$2"; shift 2 ;;
    --apply) apply=true; shift ;;
    *) usage ;;
  esac
done

for tool in kubectl jq; do
  if ! command -v "$tool" >/dev/null; then
    echo "$tool is required" >&2
    exit 1
  fi
done

if [[ -z "$shoot_kubeconfig" ]]; then
  if [[ -z "$garden_kubeconfig" || -z "$project_namespace" || -z "$shoot_name" ]]; then
    usage
  fi

  if [[ "$(kubectl --kubeconfig "$garden_kubeconfig" -n "$project_namespace" get shoot "$shoot_name" -o jsonpath='{.status.hibernated}')" == "true" ]]; then
    echo "Shoot $project_namespace/$shoot_name is hibernated, its API server is not reachable. Wake it up first; the Azure extension then removes the finalizers on its own." >&2
    exit 1
  fi

  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' EXIT
  shoot_kubeconfig="$tmp_dir/kubeconfig"
  kubectl --kubeconfig "$garden_kubeconfig" create --raw \
    "/apis/core.gardener.cloud/v1beta1/namespaces/$project_namespace/shoots/$shoot_name/adminkubeconfig" \
    -f <(echo '{"apiVersion":"authentication.gardener.cloud/v1alpha1","kind":"AdminKubeconfigRequest","spec":{"expirationSeconds":600}}') |
    jq -r '.status.kubeconfig' | base64 -d >"$shoot_kubeconfig"
fi

# remove_finalizer <resource> <finalizer>
remove_finalizer() {
  local resource="$1" finalizer="$2"

  kubectl --kubeconfig "$shoot_kubeconfig" get "$resource" --all-namespaces -o json |
    jq -r --arg f "$finalizer" '.items[] | select((.metadata.finalizers // []) | index($f)) |
      [(.metadata.namespace // ""), .metadata.name, ((.metadata.finalizers | index($f)) | tostring)] | join("|")' |
    while IFS="|" read -r namespace name index; do
      local namespace_args=()
      if [[ -n "$namespace" ]]; then
        namespace_args=(--namespace "$namespace")
      fi

      if [[ "$apply" != "true" ]]; then
        echo "Would remove finalizer $finalizer from $resource ${namespace:+$namespace/}$name"
        continue
      fi

      # The test operation ensures that only this finalizer is removed, even if the list changed meanwhile.
      kubectl --kubeconfig "$shoot_kubeconfig" ${namespace_args[@]+"${namespace_args[@]}"} patch "$resource" "$name" --type=json \
        -p "[{\"op\":\"test\",\"path\":\"/metadata/finalizers/$index\",\"value\":\"$finalizer\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/$index\"}]" >/dev/null
      echo "Removed finalizer $finalizer from $resource ${namespace:+$namespace/}$name"
    done
}

remove_finalizer services "$SERVICE_FINALIZER"
remove_finalizer nodes "$NODE_FINALIZER"

if [[ "$apply" != "true" ]]; then
  echo "Dry run. Re-run with --apply to remove the finalizers."
fi
