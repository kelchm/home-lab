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

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly SCRIPT_DIR ROOT_DIR

TALOS_DIR="${ROOT_DIR}/talos"
OUT_DIR=""
SECRET_FILE=""
SECRET_FILE_SET=0
FILTER_NODE=""
NODE_FLAG_SET=0
WITH_KUBERNETES_OVERRIDE=""
WITH_KUBERNETES_SET=0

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
            SECRET_FILE_SET=1
            shift 2
            ;;
        --secret-file=*)
            SECRET_FILE="${1#*=}"
            SECRET_FILE_SET=1
            shift
            ;;
        --node)
            (( $# >= 2 )) || usage
            FILTER_NODE="$2"
            NODE_FLAG_SET=1
            shift 2
            ;;
        --node=*)
            FILTER_NODE="${1#*=}"
            NODE_FLAG_SET=1
            shift
            ;;
        --with-kubernetes)
            (( $# >= 2 )) || usage
            WITH_KUBERNETES_OVERRIDE="$2"
            WITH_KUBERNETES_SET=1
            shift 2
            ;;
        --with-kubernetes=*)
            WITH_KUBERNETES_OVERRIDE="${1#*=}"
            WITH_KUBERNETES_SET=1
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

if (( SECRET_FILE_SET )) && [[ -z "${SECRET_FILE//[[:space:]]/}" ]]; then
    echo "--secret-file requires a non-empty file path" >&2
    exit 2
fi
if (( NODE_FLAG_SET )) && [[ -z "${FILTER_NODE//[[:space:]]/}" ]]; then
    echo "--node requires a non-empty node name or IP" >&2
    exit 2
fi
if (( WITH_KUBERNETES_SET )) && [[ -z "${WITH_KUBERNETES_OVERRIDE//[[:space:]]/}" ]]; then
    echo "--with-kubernetes requires true or false" >&2
    exit 2
fi
if [[ -z "${TALOS_DIR//[[:space:]]/}" ]]; then
    echo "--talos-dir requires a non-empty directory path" >&2
    exit 2
fi

TALOS_DIR="$(cd "${TALOS_DIR}" && pwd)"
if [[ -z "${OUT_DIR}" ]]; then
    OUT_DIR="${TALOS_DIR}/clusterconfig"
fi

for bin in talosctl yq jq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done
if (( ! SECRET_FILE_SET )); then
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
if (( WITH_KUBERNETES_SET )); then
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
    local rest="$1"
    local out="" match="" prefix="" var_name="" replacement=""
    while [[ "${rest}" =~ \$\{([A-Za-z0-9_]+)\} ]]; do
        match="${BASH_REMATCH[0]}"
        var_name="${BASH_REMATCH[1]}"
        prefix="${rest%%"${match}"*}"
        rest="${rest#*"${match}"}"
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
        if [[ "${replacement}" == *"\${"* ]]; then
            echo "talenv.yaml value for \${${var_name}} cannot contain template expressions" >&2
            return 1
        fi
        out+="${prefix}${replacement}"
    done
    out+="${rest}"
    if [[ "${out}" == *"\${"* ]]; then
        echo "unexpanded template expression in installImage: ${out}" >&2
        return 1
    fi
    printf '%s\n' "${out}"
}

validate_repo_path() {
    local repo="$1"
    if [[ -z "${repo}" || "${repo}" == /* || "${repo}" == */ || "${repo}" == *//* || "${repo}" == :* ]]; then
        return 1
    fi
    [[ "${repo##*/}" != :* ]]
}

resolve_install_image() {
    local raw="$1"
    local expanded="" last_seg="" repo_part="" digest_part="" tag_part=""
    [[ -n "${raw}" ]] || { printf '\n'; return 0; }
    expanded="$(expand_talenv_vars "${raw}")" || return 1
    if [[ -z "${expanded}" || "${expanded}" =~ [[:space:]] ]]; then
        echo "invalid installer image: ${raw}" >&2
        return 1
    fi
    if [[ "${expanded}" == *@* ]]; then
        repo_part="${expanded%@*}"
        digest_part="${expanded#*@}"
        if ! validate_repo_path "${repo_part}" || [[ -z "${digest_part}" ]]; then
            echo "malformed digest installer image: ${expanded}" >&2
            return 1
        fi
    else
        last_seg="${expanded##*/}"
        if [[ "${last_seg}" == *:* ]]; then
            repo_part="${expanded%:*}"
            tag_part="${expanded##*:}"
            if ! validate_repo_path "${repo_part}" || [[ -z "${tag_part}" ]]; then
                echo "malformed tagged installer image: ${expanded}" >&2
                return 1
            fi
        else
            if ! validate_repo_path "${expanded}"; then
                echo "malformed installer image repository: ${expanded}" >&2
                return 1
            fi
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

# Validate that a YAML field is absent/null or a sequence of non-empty strings,
# and print one item per line. Propagates yq errors cleanly.
read_yaml_string_list() {
    local expr="$1" label="$2"
    local ok=""
    ok="$(yq -r "((${expr}) == null) or (((${expr}) | tag) == \"!!seq\" and ((${expr}) | all_c(tag == \"!!str\" and length > 0)))" "${CLUSTER_FILE}")" || return 1
    if [[ "${ok}" != "true" ]]; then
        echo "cluster.yaml: ${label} must be a YAML sequence of non-empty strings" >&2
        return 1
    fi
    yq -r "((${expr}) // [])[]" "${CLUSTER_FILE}"
}

write_private_file() {
    local src="$1" dest="$2"
    if [[ -e "${dest}" ]]; then
        chmod 0600 "${dest}"
    else
        (umask 077 && : > "${dest}")
        chmod 0600 "${dest}"
    fi
    cat "${src}" > "${dest}"
}

DEFAULT_INSTALL_IMAGE="$(resolve_install_image "${DEFAULT_INSTALL_IMAGE_RAW}")" || exit 1

ADDITIONAL_SANS=()
raw_sans="$(read_yaml_string_list '.additionalSANs' 'additionalSANs')" || exit 1
if [[ -n "${raw_sans}" ]]; then
    while IFS= read -r san; do
        [[ -n "${san}" ]] && ADDITIONAL_SANS+=("${san}")
    done <<<"${raw_sans}"
fi

GLOBAL_PATCHES=()
raw_global_patches="$(read_yaml_string_list '.patches' 'patches')" || exit 1
if [[ -n "${raw_global_patches}" ]]; then
    while IFS= read -r p; do
        [[ -n "${p}" ]] && GLOBAL_PATCHES+=("$(resolve_patch_path "${p}")")
    done <<<"${raw_global_patches}"
fi

CP_PATCHES=()
raw_cp_patches="$(read_yaml_string_list '.controlPlane.patches' 'controlPlane.patches')" || exit 1
if [[ -n "${raw_cp_patches}" ]]; then
    while IFS= read -r p; do
        [[ -n "${p}" ]] && CP_PATCHES+=("$(resolve_patch_path "${p}")")
    done <<<"${raw_cp_patches}"
fi

WORKER_PATCHES=()
raw_worker_patches="$(read_yaml_string_list '.worker.patches' 'worker.patches')" || exit 1
if [[ -n "${raw_worker_patches}" ]]; then
    while IFS= read -r p; do
        [[ -n "${p}" ]] && WORKER_PATCHES+=("$(resolve_patch_path "${p}")")
    done <<<"${raw_worker_patches}"
fi

nodes_is_seq="$(yq -r '(.nodes | tag) == "!!seq" and (.nodes | all_c(tag == "!!map"))' "${CLUSTER_FILE}")" || exit 1
[[ "${nodes_is_seq}" == "true" ]] || { echo "cluster.yaml: nodes must be a YAML sequence of mappings" >&2; exit 1; }
NODE_COUNT="$(yq --exit-status '.nodes | length' "${CLUSTER_FILE}")"
(( NODE_COUNT > 0 )) || { echo "cluster.yaml defines no nodes" >&2; exit 1; }

bad_node_keys="$(yq -r '
    .nodes[]
    | keys[]
    | select(. != "hostname" and . != "ipAddress" and . != "controlPlane" and . != "installImage" and . != "patches")
' "${CLUSTER_FILE}")" || exit 1
if [[ -n "${bad_node_keys}" ]]; then
    echo "cluster.yaml: unknown key(s) on node entry: $(tr '\n' ' ' <<<"${bad_node_keys}")" >&2
    exit 1
fi

cp_bool_ok="$(yq -r '.nodes | all_c(.controlPlane == null or (.controlPlane | tag) == "!!bool")' "${CLUSTER_FILE}")" || exit 1
if [[ "${cp_bool_ok}" != "true" ]]; then
    echo "cluster.yaml: nodes[].controlPlane must be a YAML boolean (true or false)" >&2
    exit 1
fi

umask 077
TMP_DIR="$(mktemp -d)"
readonly TMP_DIR
trap 'rm -rf "${TMP_DIR}"' EXIT

if (( SECRET_FILE_SET )); then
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

ALL_IPS=()
CP_IPS=()
STAGED_HOSTS=()
SEEN_HOSTS=" "
SEEN_IPS=" "
MATCHED_NODES=0
mkdir -p "${TMP_DIR}/staged"

for (( idx = 0; idx < NODE_COUNT; idx++ )); do
    node_host="$(IDX="${idx}" yq -r '.nodes[env(IDX)].hostname // ""' "${CLUSTER_FILE}")"
    node_ip="$(IDX="${idx}" yq -r '.nodes[env(IDX)].ipAddress // ""' "${CLUSTER_FILE}")"
    node_cp="$(IDX="${idx}" yq -r 'if (.nodes[env(IDX)].controlPlane // false) then "true" else "false" end' "${CLUSTER_FILE}")"
    node_install_raw="$(IDX="${idx}" yq -r '.nodes[env(IDX)].installImage // ""' "${CLUSTER_FILE}")"

    if [[ -z "${node_host}" || -z "${node_ip}" || "${node_host}" =~ [[:space:]] || "${node_ip}" =~ [[:space:]] ]]; then
        echo "cluster.yaml: nodes[${idx}] has missing or invalid hostname/ipAddress" >&2
        exit 1
    fi
    if [[ "${SEEN_HOSTS}" == *" ${node_host} "* ]]; then
        echo "cluster.yaml: duplicate node hostname: ${node_host}" >&2
        exit 1
    fi
    SEEN_HOSTS+="${node_host} "
    if [[ "${SEEN_IPS}" == *" ${node_ip} "* ]]; then
        echo "cluster.yaml: duplicate node ipAddress: ${node_ip}" >&2
        exit 1
    fi
    SEEN_IPS+="${node_ip} "

    ALL_IPS+=("${node_ip}")
    [[ "${node_cp}" == true ]] && CP_IPS+=("${node_ip}")

    if (( NODE_FLAG_SET )) && [[ "${FILTER_NODE}" != "${node_host}" && "${FILTER_NODE}" != "${node_ip}" ]]; then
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
        node_install_image="$(resolve_install_image "${node_install_raw}")" || exit 1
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

    raw_node_patches="$(IDX="${idx}" read_yaml_string_list '.nodes[env(IDX)].patches' "nodes[${idx}].patches (${node_host})")" || exit 1
    if [[ -n "${raw_node_patches}" ]]; then
        while IFS= read -r p; do
            [[ -n "${p}" ]] && node_patches+=("$(resolve_patch_path "${p}")")
        done <<<"${raw_node_patches}"
    fi

    for patch_file in ${node_patches[@]+"${node_patches[@]}"}; do
        [[ -r "${patch_file}" ]] || { echo "missing patch file for ${node_host}: ${patch_file}" >&2; exit 1; }
        patch_args+=(--patch "@${patch_file}")
    done

    staged="${TMP_DIR}/staged/${CLUSTER_NAME}-${node_host}.yaml"
    if (( ${#patch_args[@]} > 0 )); then
        talosctl machineconfig patch "${base_config}" "${patch_args[@]}" --output "${staged}"
    else
        cp "${base_config}" "${staged}"
    fi

    if [[ "${WITH_KUBERNETES}" == true && "${node_cp}" == true ]]; then
        "${SCRIPT_DIR}/preserve-encryption.sh" "${staged}"
    fi

    if ! val_out="$(talosctl validate --config "${staged}" --mode metal 2>&1)"; then
        echo "rendered config failed validation for ${node_host}:" >&2
        printf '%s\n' "${val_out}" >&2
        exit 1
    fi

    if [[ "${WITH_KUBERNETES}" == true ]] || (( ${#node_patches[@]} > 0 )); then
        rendered_host="$(yq -r 'select(.kind == "HostnameConfig") | .hostname // ""' "${staged}")" || exit 1
        if [[ "${rendered_host}" != "${node_host}" ]]; then
            echo "rendered HostnameConfig.hostname (${rendered_host:-<unset>}) does not match cluster.yaml hostname (${node_host})" >&2
            exit 1
        fi
        rendered_ips="$(yq -r 'select(.kind == "LinkConfig" or .kind == "VLANConfig") | (.addresses // [])[].address // ""' "${staged}")" || exit 1
        ip_matched=0
        if [[ -n "${rendered_ips}" ]]; then
            while IFS= read -r cidr; do
                [[ -n "${cidr}" ]] || continue
                if [[ "${cidr%%/*}" == "${node_ip}" ]]; then
                    ip_matched=1
                    break
                fi
            done <<<"${rendered_ips}"
        fi
        if (( ! ip_matched )); then
            echo "rendered LinkConfig/VLANConfig addresses for ${node_host} do not contain cluster.yaml ipAddress (${node_ip})" >&2
            exit 1
        fi
    fi

    STAGED_HOSTS+=("${node_host}")
done

if (( NODE_FLAG_SET )) && (( MATCHED_NODES == 0 )); then
    echo "unknown Talos node in ${CLUSTER_FILE}: ${FILTER_NODE}" >&2
    exit 1
fi

if (( ${#CP_IPS[@]} > 0 )); then
    talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config endpoint "${CP_IPS[@]}" >/dev/null
else
    talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config endpoint "${ALL_IPS[@]}" >/dev/null
fi
talosctl --talosconfig "${TMP_DIR}/base/talosconfig" config node "${ALL_IPS[@]}" >/dev/null

mkdir -p "${OUT_DIR}"
for node_host in ${STAGED_HOSTS[@]+"${STAGED_HOSTS[@]}"}; do
    write_private_file "${TMP_DIR}/staged/${CLUSTER_NAME}-${node_host}.yaml" "${OUT_DIR}/${CLUSTER_NAME}-${node_host}.yaml"
done
write_private_file "${TMP_DIR}/base/talosconfig" "${OUT_DIR}/talosconfig"
