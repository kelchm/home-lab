#!/usr/bin/env bash
# Print the rendered .machine.install.image for a single node without decrypting
# SOPS secrets or mutating talos/clusterconfig/.
set -euo pipefail

usage() {
    echo "usage: $0 <node-name|node-ip> [talos-dir]" >&2
    exit 2
}

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
if command -v mise >/dev/null 2>&1 \
    && { ! command -v yq >/dev/null 2>&1 || ! command -v talhelper >/dev/null 2>&1; }; then
    eval "$(cd "${ROOT_DIR}" && mise env -s bash)"
fi

# shellcheck source=../../.agents/skills/talos-rollout/scripts/nodes.sh
source "${ROOT_DIR}/.agents/skills/talos-rollout/scripts/nodes.sh"

readonly QUERY="${1:-}"
[[ -n "${QUERY}" ]] || usage
readonly TALOS_DIR="${2:-${ROOT_DIR}/talos}"

for bin in talhelper yq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

TALOS_CONFIG_FILE="${TALOS_DIR}/talconfig.yaml" resolve_cluster_node "${ROOT_DIR}" "${QUERY}" \
    || { echo "unknown Talos node: ${QUERY}" >&2; exit 1; }
readonly NODE_NAME="${RESOLVED_NODE_NAME}"

CLUSTER_NAME="$(yq --exit-status '.clusterName' "${TALOS_DIR}/talconfig.yaml")"
readonly CLUSTER_NAME

umask 077
TMP_DIR="$(mktemp -d)"
readonly TMP_DIR
trap 'rm -rf "${TMP_DIR}"' EXIT

(
    cd "${TALOS_DIR}"
    talhelper gensecret > "${TMP_DIR}/talsecret.yaml"
    talhelper genconfig \
        --config-file talconfig.yaml \
        --env-file talenv.yaml \
        --secret-file "${TMP_DIR}/talsecret.yaml" \
        --out-dir "${TMP_DIR}/clusterconfig" \
        --offline-mode \
        --no-gitignore >/dev/null
)

readonly RENDERED="${TMP_DIR}/clusterconfig/${CLUSTER_NAME}-${NODE_NAME}.yaml"
[[ -r "${RENDERED}" ]] || { echo "missing rendered config for ${NODE_NAME}: ${RENDERED}" >&2; exit 1; }

yq --exit-status 'select(has("machine")) | .machine.install.image' "${RENDERED}"
