#!/usr/bin/env bash
# Run a guarded Talos upgrade for one node using the installer image from its
# rendered machine config (including per-node patches like Kindling Spark builds).
set -euo pipefail

usage() {
    echo "usage: $0 <node-name|node-ip>" >&2
    exit 2
}

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
cd "${ROOT_DIR}"

# shellcheck source=../../.agents/skills/talos-rollout/scripts/nodes.sh
source "${ROOT_DIR}/.agents/skills/talos-rollout/scripts/nodes.sh"
bootstrap_mise_env "${ROOT_DIR}" all

readonly QUERY="${1:-}"
[[ -n "${QUERY}" ]] || usage

resolve_cluster_node "${ROOT_DIR}" "${QUERY}" || { echo "unknown Talos node: ${QUERY}" >&2; exit 1; }
readonly NODE_IP="${RESOLVED_NODE_IP}"
readonly NODE_IS_CONTROL_PLANE="${RESOLVED_NODE_CONTROL_PLANE}"

if [[ "${NODE_IS_CONTROL_PLANE}" == true ]]; then
    ENDPOINTS="${NODE_IP}"
else
    # talosctl upgrade fetches kubeconfig for client-side drain/uncordon from
    # --endpoints (cmd/talosctl/cmd/talos/drain.go), which rejects workers with
    # "kubeconfig is only available on control plane nodes". Route worker
    # upgrades through control-plane endpoints so apid proxies --nodes cleanly.
    ENDPOINTS="$(control_plane_endpoints "${ROOT_DIR}")"
fi
readonly ENDPOINTS

# Refuse the upgrade unless the cluster can lose this node.
"${ROOT_DIR}/.agents/skills/talos-rollout/scripts/preflight.sh" "${NODE_IP}"

IMAGE="$("${SCRIPT_DIR}/node-install-image.sh" "${NODE_IP}")"
[[ -n "${IMAGE}" ]] || { echo "resolved empty installer image for ${NODE_IP}" >&2; exit 1; }
if [[ "${IMAGE}" == *@* ]]; then
    IMAGE_NAME="${IMAGE%@*}"
    if [[ "${IMAGE_NAME##*/}" == *:* ]]; then
        echo "refusing combined tag+digest installer image (${IMAGE}): Talos v1.14 strips the tag when storing in containerd and fails upgrade lookup; use digest-only repo@sha256:... or repo:tag" >&2
        exit 1
    fi
fi
readonly IMAGE
readonly TALOSCONFIG_PATH="${TALOSCONFIG:-${ROOT_DIR}/talos/clusterconfig/talosconfig}"

# The default reboot mode uses kexec and has hung these nodes during the
# shutdown handoff. powercycle bypasses kexec and must remain explicit.
exec "${ROOT_DIR}/.agents/skills/talos-rollout/scripts/with-node-client.sh" "${NODE_IP}" \
    talosctl upgrade \
    --talosconfig="${TALOSCONFIG_PATH}" \
    --nodes="${NODE_IP}" \
    --endpoints="${ENDPOINTS}" \
    --image="${IMAGE}" \
    --drain-timeout=15m \
    --timeout=20m \
    --reboot-mode=powercycle
