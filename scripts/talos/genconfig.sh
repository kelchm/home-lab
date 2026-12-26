#!/usr/bin/env bash
# Generate Talos machine configs and talosconfig natively with `talosctl` from
# talos/cluster.yaml, talos/talenv.yaml, and ordered native patch files.
set -Eeuo pipefail

usage() {
    cat >&2 <<'EOF'
usage: genconfig.sh [--talos-dir <dir>] [--out-dir <dir>] [--secret-file <path>]
                    [--node <name|ip>] [--with-kubernetes <true|false>]
EOF
    exit 2
}

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

TALOS_DIR="${ROOT_DIR}/talos"
OUT_DIR=""
SECRET_FILE=""
FILTER_NODE=""
WITH_KUBERNETES_OVERRIDE=""

while (( $# > 0 )); do
    case "$1" in
        --talos-dir)
            (( $# >= 2 )) || usage
            TALOS_DIR="$2"
            shift 2
            ;;
        --talos-dir=*)
            TALOS_DIR="${1#*=}"
            shift
            ;;
        --out-dir)
            (( $# >= 2 )) || usage
            OUT_DIR="$2"
            shift 2
            ;;
        --out-dir=*)
            OUT_DIR="${1#*=}"
            shift
            ;;
        --secret-file)
            (( $# >= 2 )) || usage
            SECRET_FILE="$2"
            shift 2
            ;;
        --secret-file=*)
            SECRET_FILE="${1#*=}"
            shift
            ;;
        --node)
            (( $# >= 2 )) || usage
            FILTER_NODE="$2"
            shift 2
            ;;
        --node=*)
            FILTER_NODE="${1#*=}"
            shift
            ;;
        --with-kubernetes)
            (( $# >= 2 )) || usage
            WITH_KUBERNETES_OVERRIDE="$2"
            shift 2
            ;;
        --with-kubernetes=*)
            WITH_KUBERNETES_OVERRIDE="${1#*=}"
            shift
            ;;
        -h|--help)
            usage
            ;;
        *)
            echo "unknown argument: $1" >&2
            usage
            ;;
    esac
done

TALOS_DIR="$(cd "${TALOS_DIR}" && pwd)"
if [[ -z "${OUT_DIR}" ]]; then
    OUT_DIR="${TALOS_DIR}/clusterconfig"
fi

for bin in talosctl yq jq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done
if [[ -z "${SECRET_FILE}" ]]; then
    command -v sops >/dev/null 2>&1 || { echo "missing required tool: sops" >&2; exit 1; }
fi

readonly CLUSTER_FILE="${TALOS_DIR}/cluster.yaml"
readonly TALENV_FILE="${TALOS_DIR}/talenv.yaml"
[[ -r "${CLUSTER_FILE}" ]] || { echo "cannot read cluster manifest: ${CLUSTER_FILE}" >&2; exit 1; }
[[ -r "${TALENV_FILE}" ]] || { echo "cannot read talenv file: ${TALENV_FILE}" >&2; exit 1; }

CLUSTER_NAME="$(yq --exit-status '.clusterName' "${CLUSTER_FILE}")"
ENDPOINT="$(yq '.endpoint // ""' "${CLUSTER_FILE}")"
DEFAULT_INSTALL_IMAGE_RAW="$(yq '.defaultInstallImage // ""' "${CLUSTER_FILE}")"
WITH_KUBERNETES="$(yq 'if has("withKubernetes") then .withKubernetes else true end' "${CLUSTER_FILE}")"
if [[ -n "${WITH_KUBERNETES_OVERRIDE}" ]]; then
    WITH_KUBERNETES="${WITH_KUBERNETES_OVERRIDE}"
fi
case "${WITH_KUBERNETES}" in
    true|false) ;;
    *) echo "invalid withKubernetes value: ${WITH_KUBERNETES} (expected true or false)" >&2; exit 1 ;;
esac

TALOS_VERSION="$(yq --exit-status '.talosVersion' "${TALENV_FILE}")"
KUBERNETES_VERSION="$(yq '.kubernetesVersion // ""' "${TALENV_FILE}")"
SPARK_TALOS_VERSION="$(yq '.sparkTalosVersion // ""' "${TALENV_FILE}")"
SPARK_TALOS_DIGEST="$(yq '.sparkTalosDigest // ""' "${TALENV_FILE}")"

if [[ "${WITH_KUBERNETES}" == true ]]; then
    [[ -n "${ENDPOINT}" ]] || { echo "cluster.yaml: endpoint is required when withKubernetes is true" >&2; exit 1; }
    [[ -n "${KUBERNETES_VERSION}" ]] || { echo "talenv.yaml: kubernetesVersion is required when withKubernetes is true" >&2; exit 1; }
fi

expand_talenv_vars() {
    local value="$1"
    local var_name replacement
    while [[ "${value}" =~ \$\{([A-Za-z0-9_]+)\} ]]; do
        var_name="${BASH_REMATCH[1]}"
        case "${var_name}" in
            talosVersion) replacement="${TALOS_VERSION}" ;;
            kubernetesVersion) replacement="${KUBERNETES_VERSION}" ;;
            sparkTalosVersion) replacement="${SPARK_TALOS_VERSION}" ;;
            sparkTalosDigest) replacement="${SPARK_TALOS_DIGEST}" ;;
            *)
                echo "unknown template variable \${${var_name}} in installImage" >&2
                return 1
                ;;
        esac
        if [[ -z "${replacement}" ]]; then
            echo "talenv.yaml is missing required value for \${${var_name}}" >&2
            return 1
        fi
        value="${value//\$\{${var_name}\}/${replacement}}"
    done
    printf '%s\n' "${value}"
}

resolve_install_image() {
    local raw="$1" expanded last_seg
    [[ -n "${raw}" ]] || { printf '\n'; return 0; }
    expanded="$(expand_talenv_vars "${raw}")"
    if [[ "${expanded}" != *@* ]]; then
        last_seg="${expanded##*/}"
        if [[ "${last_seg}" != *:* ]]; then
            expanded="${expanded}:${TALOS_VERSION}"
        fi
    fi
    printf '%s\n' "${expanded}"
}

resolve_patch_path() {
    local path="$1"
    if [[ "${path}" == /* ]]; then
        printf '%s\n' "${path}"
    else
        printf '%s/%s\n' "${TALOS_DIR}" "${path#./}"
    fi
}

DEFAULT_INSTALL_IMAGE="$(resolve_install_image "${DEFAULT_INSTALL_IMAGE_RAW}")"

ADDITIONAL_SANS=()
while IFS= read -r san; do
    [[ -n "${san}" ]] && ADDITIONAL_SANS+=("${san}")
done < <(yq -r '(.additionalSANs // [])[]' "${CLUSTER_FILE}")

GLOBAL_PATCHES=()
while IFS= read -r p; do
    [[ -n "${p}" ]] && GLOBAL_PATCHES+=("$(resolve_patch_path "${p}")")
done < <(yq -r '(.patches // [])[]' "${CLUSTER_FILE}")

CP_PATCHES=()
while IFS= read -r p; do
    [[ -n "${p}" ]] && CP_PATCHES+=("$(resolve_patch_path "${p}")")
done < <(yq -r '(.controlPlane.patches // [])[]' "${CLUSTER_FILE}")

WORKER_PATCHES=()
while IFS= read -r p; do
    [[ -n "${p}" ]] && WORKER_PATCHES+=("$(resolve_patch_path "${p}")")
done < <(yq -r '(.worker.patches // [])[]' "${CLUSTER_FILE}")

NODE_COUNT="$(yq --exit-status '.nodes | length' "${CLUSTER_FILE}")"
(( NODE_COUNT > 0 )) || { echo "cluster.yaml defines no nodes" >&2; exit 1; }

umask 077
TMP_DIR="$(mktemp -d)"
readonly TMP_DIR
trap 'rm -rf "${TMP_DIR}"' EXIT

if [[ -n "${SECRET_FILE}" ]]; then
    [[ -r "${SECRET_FILE}" ]] || { echo "cannot read secret file: ${SECRET_FILE}" >&2; exit 1; }
    RESOLVED_SECRET_FILE="${SECRET_FILE}"
else
    SOPS_SECRET_FILE="${TALOS_DIR}/talsecret.sops.yaml"
    [[ -r "${SOPS_SECRET_FILE}" ]] || { echo "cannot read encrypted secrets: ${SOPS_SECRET_FILE}" >&2; exit 1; }
    RESOLVED_SECRET_FILE="${TMP_DIR}/talsecret.yaml"
    sops -d "${SOPS_SECRET_FILE}" > "${RESOLVED_SECRET_FILE}"
fi

gen_args=(gen config "${CLUSTER_NAME}")
if [[ "${WITH_KUBERNETES}" == true ]]; then
    gen_args+=("${ENDPOINT}" --kubernetes-version "${KUBERNETES_VERSION}")
else
    gen_args+=(--with-kubernetes=false)
fi
gen_args+=(
    --with-secrets "${RESOLVED_SECRET_FILE}"
    --talos-version "${TALOS_VERSION}"
    --with-docs=false
    --with-examples=false
    --force
    --output "${TMP_DIR}/base"
)
if (( ${#ADDITIONAL_SANS[@]} > 0 )); then
    sans_csv="$(IFS=,; printf '%s' "${ADDITIONAL_SANS[*]}")"
    gen_args+=(--additional-sans "${sans_csv}")
fi
if [[ -n "${DEFAULT_INSTALL_IMAGE}" ]]; then
    gen_args+=(--install-image "${DEFAULT_INSTALL_IMAGE}")
fi

if ! gen_out="$(talosctl "${gen_args[@]}" 2>&1)"; then
    printf '%s\n' "${gen_out}" >&2
    exit 1
fi

mkdir -p "${OUT_DIR}"

ALL_IPS=()
CP_IPS=()
MATCHED_NODES=0

for (( idx = 0; idx < NODE_COUNT; idx++ )); do
    node_host="$(IDX="${idx}" yq -r '.nodes[env(IDX)].hostname // ""' "${CLUSTER_FILE}")"
    node_ip="$(IDX="${idx}" yq -r '.nodes[env(IDX)].ipAddress // ""' "${CLUSTER_FILE}")"
    node_cp="$(IDX="${idx}" yq -r 'if (.nodes[env(IDX)].controlPlane // false) then "true" else "false" end' "${CLUSTER_FILE}")"
    node_install_raw="$(IDX="${idx}" yq -r '.nodes[env(IDX)].installImage // ""' "${CLUSTER_FILE}")"

    if [[ -z "${node_host}" || -z "${node_ip}" ]]; then
        echo "cluster.yaml: nodes[${idx}] is missing hostname or ipAddress" >&2
        exit 1
    fi

    ALL_IPS+=("${node_ip}")
    [[ "${node_cp}" == true ]] && CP_IPS+=("${node_ip}")

    if [[ -n "${FILTER_NODE}" && "${FILTER_NODE}" != "${node_host}" && "${FILTER_NODE}" != "${node_ip}" ]]; then
        continue
    fi
    MATCHED_NODES=$(( MATCHED_NODES + 1 ))

    if [[ "${node_cp}" == true ]]; then
        base_config="${TMP_DIR}/base/controlplane.yaml"
    else
        base_config="${TMP_DIR}/base/worker.yaml"
    fi

    patch_args=()
    if [[ -n "${node_install_raw}" ]]; then
        node_install_image="$(resolve_install_image "${node_install_raw}")"
        install_patch="${TMP_DIR}/install-image-${idx}.yaml"
        cat > "${install_patch}" <<EOF
apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: ${node_install_image}
EOF
        patch_args+=(--patch "@${install_patch}")
    fi

    node_patches=()
    if (( ${#GLOBAL_PATCHES[@]} > 0 )); then
        node_patches+=("${GLOBAL_PATCHES[@]}")
    fi
    if [[ "${node_cp}" == true ]]; then
        if (( ${#CP_PATCHES[@]} > 0 )); then
            node_patches+=("${CP_PATCHES[@]}")
        fi
    else
        if (( ${#WORKER_PATCHES[@]} > 0 )); then
            node_patches+=("${WORKER_PATCHES[@]}")
        fi
    fi
    while IFS= read -r p; do
        [[ -n "${p}" ]] && node_patches+=("$(resolve_patch_path "${p}")")
    done < <(IDX="${idx}" yq -r '(.nodes[env(IDX)].patches // [])[]' "${CLUSTER_FILE}")

    for patch_file in "${node_patches[@]}"; do
        [[ -r "${patch_file}" ]] || { echo "missing patch file for ${node_host}: ${patch_file}" >&2; exit 1; }
        patch_args+=(--patch "@${patch_file}")
    done

    rendered="${TMP_DIR}/rendered-${node_host}.yaml"
    if (( ${#patch_args[@]} > 0 )); then
        talosctl machineconfig patch "${base_config}" "${patch_args[@]}" --output "${rendered}"
    else
        cp "${base_config}" "${rendered}"
    fi

    if [[ "${WITH_KUBERNETES}" == true && "${node_cp}" == true ]]; then
        "${SCRIPT_DIR}/preserve-encryption.sh" "${rendered}"
    fi

    dest="${OUT_DIR}/${CLUSTER_NAME}-${node_host}.yaml"
    cat "${rendered}" > "${dest}"
done

if [[ -n "${FILTER_NODE}" ]] && (( MATCHED_NODES == 0 )); then
    echo "unknown Talos node in ${CLUSTER_FILE}: ${FILTER_NODE}" >&2
    exit 1
fi

if (( ${#CP_IPS[@]} > 0 )); then
    talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config endpoint "${CP_IPS[@]}" >/dev/null
else
    talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config endpoint "${ALL_IPS[@]}" >/dev/null
fi
talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config node "${ALL_IPS[@]}" >/dev/null
cat "${TMP_DIR}/base/talosconfig" > "${OUT_DIR}/talosconfig"
