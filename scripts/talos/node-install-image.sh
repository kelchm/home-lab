#!/usr/bin/env bash
# Print the rendered UnattendedInstallConfig.installer.image for a single node
# without decrypting SOPS secrets or mutating talos/clusterconfig/.
set -euo pipefail

usage() {
    echo "usage: $0 <node-name|node-ip> [talos-dir]" >&2
    exit 2
}

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=../../.agents/skills/talos-rollout/scripts/nodes.sh
source "${ROOT_DIR}/.agents/skills/talos-rollout/scripts/nodes.sh"
bootstrap_mise_env "${ROOT_DIR}" tools

readonly QUERY="${1:-}"
[[ -n "${QUERY}" ]] || usage
readonly TALOS_DIR="${2:-${ROOT_DIR}/talos}"

for bin in talosctl yq jq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

TALOS_CONFIG_FILE="${TALOS_DIR}/cluster.yaml" resolve_cluster_node "${ROOT_DIR}" "${QUERY}" \
    || { echo "unknown Talos node: ${QUERY}" >&2; exit 1; }
readonly NODE_NAME="${RESOLVED_NODE_NAME}"

CLUSTER_NAME="$(yq --exit-status '.clusterName' "${TALOS_DIR}/cluster.yaml")"
readonly CLUSTER_NAME

umask 077
TMP_DIR="$(mktemp -d)"
readonly TMP_DIR
trap 'rm -rf "${TMP_DIR}"' EXIT

talosctl gen secrets --output-file "${TMP_DIR}/talsecret.yaml" >/dev/null
"${SCRIPT_DIR}/genconfig.sh" \
    --talos-dir "${TALOS_DIR}" \
    --out-dir "${TMP_DIR}/clusterconfig" \
    --secret-file "${TMP_DIR}/talsecret.yaml" \
    --node "${NODE_NAME}"

readonly RENDERED="${TMP_DIR}/clusterconfig/${CLUSTER_NAME}-${NODE_NAME}.yaml"
[[ -r "${RENDERED}" ]] || { echo "missing rendered config for ${NODE_NAME}: ${RENDERED}" >&2; exit 1; }

yq --exit-status 'select(.kind == "UnattendedInstallConfig") | .installer.image' "${RENDERED}"
