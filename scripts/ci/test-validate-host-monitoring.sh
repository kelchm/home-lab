#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly TEMP_DIR="$(mktemp -d)"

trap 'rm -rf -- "${TEMP_DIR}"' EXIT

# Self targets only: these tests render Compose without starting containers.
function write_fixture() {
    rm -rf -- "${TEMP_DIR}/proxmox" "${TEMP_DIR}/synology"
    mkdir -p "${TEMP_DIR}/proxmox/monitoring" "${TEMP_DIR}/proxmox/platform/doco-cd"
    cp "${ROOT_DIR}/proxmox/platform/doco-cd/compose.yaml" "${TEMP_DIR}/proxmox/platform/doco-cd/"
    cp "${ROOT_DIR}/proxmox/monitoring/apt-metrics.sh" "${TEMP_DIR}/proxmox/monitoring/"
    cp -R "${ROOT_DIR}/proxmox/monitoring/logs" "${TEMP_DIR}/proxmox/monitoring/"
    mkdir -p "${TEMP_DIR}/synology/monitoring"
    cp -R "${ROOT_DIR}/synology/monitoring/logs" "${TEMP_DIR}/synology/monitoring/"
    printf 'name: doco-cd\nworking_dir: proxmox/platform/doco-cd\n' >"${TEMP_DIR}/proxmox/monitoring/.doco-cd.yml"
}

function expect_failure() {
    local description="$1" expected="$2" output
    if output="$("${ROOT_DIR}/scripts/ci/validate-host-monitoring.sh" "${TEMP_DIR}" 2>&1)"; then
        echo "Expected host validation to fail: ${description}" >&2
        exit 1
    fi
    if [[ "${output}" != *"${expected}"* ]]; then
        echo "Unexpected validation failure for ${description}: ${output}" >&2
        exit 1
    fi
}

write_fixture
"${ROOT_DIR}/scripts/ci/validate-host-monitoring.sh" "${TEMP_DIR}" >/dev/null

for mutation in missing_socket missing_data wrong_source wrong_target read_only; do
    write_fixture
    compose="${TEMP_DIR}/proxmox/platform/doco-cd/compose.yaml"
    case "${mutation}" in
        missing_socket) sed -i.bak '\|/var/run/docker.sock:/var/run/docker.sock|d' "${compose}" ;;
        missing_data) sed -i.bak '\|/var/lib/doco-cd:/data|d' "${compose}" ;;
        wrong_source) sed -i.bak 's|/var/lib/doco-cd:/data|/var/lib/other:/data|' "${compose}" ;;
        wrong_target) sed -i.bak 's|/var/lib/doco-cd:/data|/var/lib/doco-cd:/other|' "${compose}" ;;
        read_only) sed -i.bak 's|/var/lib/doco-cd:/data|/var/lib/doco-cd:/data:ro|' "${compose}" ;;
    esac
    expect_failure "proxmox: ${mutation}" 'required binds, writable state'
done

for mutation in host_network apparmor; do
    write_fixture
    compose="${TEMP_DIR}/proxmox/platform/doco-cd/compose.yaml"
    case "${mutation}" in
        host_network) yq -i '.services["doco-cd"].network_mode = "bridge"' "${compose}" ;;
        apparmor) yq -i '.services["doco-cd"].security_opt = []' "${compose}" ;;
    esac
    expect_failure "PVE security: ${mutation}" 'host networking and apparmor=unconfined'
done

write_fixture
echo '# diverged' >>"${TEMP_DIR}/synology/monitoring/logs/fluent-bit.yaml"
expect_failure 'diverged NAS log configuration' 'synology/monitoring/logs must be identical'

echo 'Host deployer regression tests passed.'
