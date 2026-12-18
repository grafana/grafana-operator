#!/usr/bin/env bash

KIND=${KIND:-kind}
KIND_NODE_VERSION=${KIND_NODE_VERSION:-v1.36.1}
KIND_CLUSTER_NAME=${KIND_CLUSTER_NAME:-kind-grafana}
KUBECONFIG=${KUBECONFIG:-~/.kube/kind-grafana-operator}
set -eu

# Find the script directory
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)

# In CI, skip the host port mappings for 80/443: ingress isn't used there and
# the bind fails if another process on the runner already holds those ports.
if [[ "${CI:-}" == "true" ]]; then
    KIND_CLUSTER_CONFIG=${KIND_CLUSTER_CONFIG:-${SCRIPT_DIR}/resources/cluster-ci.yaml}
else
    KIND_CLUSTER_CONFIG=${KIND_CLUSTER_CONFIG:-${SCRIPT_DIR}/resources/cluster.yaml}
fi

# Check if named kind cluster already exists
if [[ "$($KIND get clusters)" =~ "$KIND_CLUSTER_NAME" ]]; then
    exit 0
fi

# Start kind cluster
echo ""
echo "###############################"
echo "# 1. Start kind cluster       #"
echo "###############################"
${KIND} --kubeconfig "${KUBECONFIG}" create cluster \
    --name "${KIND_CLUSTER_NAME}" \
    --wait 120s \
    --config="${KIND_CLUSTER_CONFIG}" \
    --image="kindest/node:${KIND_NODE_VERSION}"
