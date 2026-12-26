#!/usr/bin/env bash
# Execute native talosctl operations directly against the cluster inventory in
# talos/cluster.yaml, stopping at the first failing node.
#
# With --retry, validate inputs once and rerun the talosctl command sequence
# every RETRY_INTERVAL seconds (default 10) until it succeeds, for bootstrap
# steps that wait on the cluster. Invalid inputs or missing configs fail at once.
set -Eeuo pipefail

usage() {
    cat >&2 <<'EOF'
usage: run-command.sh [--retry] [--talos-dir <dir>] [--out-dir <dir>]
                      <apply|bootstrap|kubeconfig|upgrade-k8s|reset>
                      [--node <name|ip>] [--extra-flags <flags>]... [-- <extra-args>...]
EOF
    exit 2
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly SCRIPT_DIR ROOT_DIR
# shellcheck source=../../.agents/skills/talos-rollout/scripts/nodes.sh
source "${ROOT_DIR}/.agents/skills/talos-rollout/scripts/nodes.sh"

RETRY=""
TALOS_DIR="${ROOT_DIR}/talos"
OUT_DIR=""
SUBCOMMAND=""
FILTER_NODE=""
NODE_FLAG_SET=0
EXTRA_ARGS=()

# Split a shell-quoted flag string into EXTRA_ARGS without eval or subshells.
split_extra_flags() {
    local input="$1"
    local len="${#input}"
    local i=0 ch="" token="" in_token=0 in_single=0 in_double=0

    while (( i < len )); do
        ch="${input:i:1}"
        if (( in_single )); then
            if [[ "${ch}" == "'" ]]; then
                in_single=0
            else
                token+="${ch}"
            fi
        elif (( in_double )); then
            if [[ "${ch}" == '"' ]]; then
                in_double=0
            elif [[ "${ch}" == "\\" ]] && (( i + 1 < len )); then
                i=$(( i + 1 ))
                token+="${input:i:1}"
            else
                token+="${ch}"
            fi
        else
            case "${ch}" in
                [[:space:]])
                    if (( in_token )); then
                        EXTRA_ARGS+=("${token}")
                        token=""
                        in_token=0
                    fi
                    ;;
                "'")
                    in_single=1
                    in_token=1
                    ;;
                '"')
                    in_double=1
                    in_token=1
                    ;;
                "\\")
                    if (( i + 1 >= len )); then
                        echo "dangling escape in --extra-flags" >&2
                        return 1
                    fi
                    i=$(( i + 1 ))
                    token+="${input:i:1}"
                    in_token=1
                    ;;
                *)
                    token+="${ch}"
                    in_token=1
                    ;;
            esac
        fi
        i=$(( i + 1 ))
    done

    if (( in_single || in_double )); then
        echo "unterminated quote in --extra-flags: ${input}" >&2
        return 1
    fi
    if (( in_token )); then
        EXTRA_ARGS+=("${token}")
    fi
}

while (( $# > 0 )); do
    case "$1" in
        --retry)
            RETRY=1
            shift
            ;;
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
        --extra-flags)
            (( $# >= 2 )) || usage
            split_extra_flags "$2"
            shift 2
            ;;
        --extra-flags=*)
            split_extra_flags "${1#*=}"
            shift
            ;;
        --)
            shift
            EXTRA_ARGS+=("$@")
            break
            ;;
        -h|--help)
            usage
            ;;
        apply|bootstrap|kubeconfig|upgrade-k8s|reset)
            if [[ -n "${SUBCOMMAND}" ]]; then
                echo "unexpected second subcommand: $1" >&2
                usage
            fi
            SUBCOMMAND="$1"
            shift
            ;;
        *)
            echo "unknown argument: $1" >&2
            usage
            ;;
    esac
done

[[ -n "${SUBCOMMAND}" ]] || usage
if (( NODE_FLAG_SET )) && [[ -z "${FILTER_NODE//[[:space:]]/}" ]]; then
    echo "--node requires a non-empty node name or IP" >&2
    exit 2
fi
if [[ -z "${TALOS_DIR//[[:space:]]/}" ]]; then
    echo "--talos-dir requires a non-empty directory path" >&2
    exit 2
fi

for bin in talosctl yq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

TALOS_DIR="$(cd "${TALOS_DIR}" && pwd)"
if [[ -z "${OUT_DIR}" ]]; then
    OUT_DIR="${TALOS_DIR}/clusterconfig"
fi
readonly CLUSTER_FILE="${TALOS_DIR}/cluster.yaml"
[[ -r "${CLUSTER_FILE}" ]] || { echo "cannot read cluster manifest: ${CLUSTER_FILE}" >&2; exit 1; }

CLUSTER_NAME="$(yq --exit-status '.clusterName' "${CLUSTER_FILE}")"
TALOSCONFIG_PATH="${TALOSCONFIG:-${OUT_DIR}/talosconfig}"

ALL_HOSTS=()
ALL_IPS=()
ALL_CPS=()
CP_IPS=()
node_rows="$(TALOS_CONFIG_FILE="${CLUSTER_FILE}" list_cluster_nodes "${ROOT_DIR}")" || exit 1
while IFS=$'\t' read -r host ip cp; do
    ALL_HOSTS+=("${host}")
    ALL_IPS+=("${ip}")
    ALL_CPS+=("${cp}")
    [[ "${cp}" == true ]] && CP_IPS+=("${ip}")
done <<<"${node_rows}"

(( ${#ALL_HOSTS[@]} > 0 )) || { echo "no nodes defined in ${CLUSTER_FILE}" >&2; exit 1; }

CP_ENDPOINTS=""
if (( ${#CP_IPS[@]} > 0 )); then
    CP_ENDPOINTS="$(IFS=,; printf '%s' "${CP_IPS[*]}")"
fi

TARGET_HOSTS=()
TARGET_IPS=()
TARGET_CPS=()

if (( NODE_FLAG_SET )); then
    for i in "${!ALL_HOSTS[@]}"; do
        if [[ "${FILTER_NODE}" == "${ALL_HOSTS[$i]}" || "${FILTER_NODE}" == "${ALL_IPS[$i]}" ]]; then
            TARGET_HOSTS+=("${ALL_HOSTS[$i]}")
            TARGET_IPS+=("${ALL_IPS[$i]}")
            TARGET_CPS+=("${ALL_CPS[$i]}")
            break
        fi
    done
    if (( ${#TARGET_HOSTS[@]} == 0 )); then
        echo "unknown Talos node: ${FILTER_NODE}" >&2
        exit 1
    fi
else
    case "${SUBCOMMAND}" in
        apply)
            TARGET_HOSTS=("${ALL_HOSTS[@]}")
            TARGET_IPS=("${ALL_IPS[@]}")
            TARGET_CPS=("${ALL_CPS[@]}")
            ;;
        reset)
            # Reset workers first while control-plane apid endpoints are still up.
            for i in "${!ALL_HOSTS[@]}"; do
                if [[ "${ALL_CPS[$i]}" != true ]]; then
                    TARGET_HOSTS+=("${ALL_HOSTS[$i]}")
                    TARGET_IPS+=("${ALL_IPS[$i]}")
                    TARGET_CPS+=("${ALL_CPS[$i]}")
                fi
            done
            for i in "${!ALL_HOSTS[@]}"; do
                if [[ "${ALL_CPS[$i]}" == true ]]; then
                    TARGET_HOSTS+=("${ALL_HOSTS[$i]}")
                    TARGET_IPS+=("${ALL_IPS[$i]}")
                    TARGET_CPS+=("${ALL_CPS[$i]}")
                fi
            done
            ;;
        bootstrap|kubeconfig|upgrade-k8s)
            if (( ${#CP_IPS[@]} == 0 )); then
                echo "no control-plane nodes defined in ${CLUSTER_FILE}" >&2
                exit 1
            fi
            for i in "${!ALL_HOSTS[@]}"; do
                if [[ "${ALL_CPS[$i]}" == true ]]; then
                    TARGET_HOSTS+=("${ALL_HOSTS[$i]}")
                    TARGET_IPS+=("${ALL_IPS[$i]}")
                    TARGET_CPS+=("${ALL_CPS[$i]}")
                    break
                fi
            done
            ;;
    esac
fi

INSECURE=0
for arg in ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"}; do
    if [[ "${arg}" == "--insecure" || "${arg}" == "--insecure=true" || "${arg}" == "-i" ]]; then
        INSECURE=1
        break
    fi
done

# Fail fast on missing files before running any command or entering --retry.
if [[ "${SUBCOMMAND}" == "apply" ]]; then
    for host in ${TARGET_HOSTS[@]+"${TARGET_HOSTS[@]}"}; do
        cfg="${OUT_DIR}/${CLUSTER_NAME}-${host}.yaml"
        [[ -r "${cfg}" ]] || { echo "missing rendered config for ${host}: ${cfg}" >&2; exit 1; }
    done
fi
if [[ "${SUBCOMMAND}" != "apply" ]] || (( ! INSECURE )); then
    [[ -s "${TALOSCONFIG_PATH}" ]] || { echo "missing or empty talosconfig: ${TALOSCONFIG_PATH}" >&2; exit 1; }
fi

endpoint_for_node() {
    local ip="$1" cp="$2"
    if [[ "${cp}" == true || -z "${CP_ENDPOINTS}" ]]; then
        printf '%s\n' "${ip}"
    else
        printf '%s\n' "${CP_ENDPOINTS}"
    fi
}

run_once() {
    local i host ip cp ep cfg
    case "${SUBCOMMAND}" in
        apply)
            for i in "${!TARGET_HOSTS[@]}"; do
                host="${TARGET_HOSTS[$i]}"
                ip="${TARGET_IPS[$i]}"
                cp="${TARGET_CPS[$i]}"
                cfg="${OUT_DIR}/${CLUSTER_NAME}-${host}.yaml"
                if (( INSECURE )); then
                    talosctl apply-config \
                        --nodes="${ip}" \
                        --endpoints="${ip}" \
                        --file="${cfg}" \
                        ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
                else
                    ep="$(endpoint_for_node "${ip}" "${cp}")" || return $?
                    talosctl apply-config \
                        --talosconfig="${TALOSCONFIG_PATH}" \
                        --nodes="${ip}" \
                        --endpoints="${ep}" \
                        --file="${cfg}" \
                        ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
                fi
            done
            ;;
        bootstrap)
            ip="${TARGET_IPS[0]}"
            talosctl bootstrap \
                --talosconfig="${TALOSCONFIG_PATH}" \
                --nodes="${ip}" \
                --endpoints="${ip}" \
                ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
            ;;
        kubeconfig)
            ip="${TARGET_IPS[0]}"
            talosctl kubeconfig \
                --talosconfig="${TALOSCONFIG_PATH}" \
                --nodes="${ip}" \
                --endpoints="${ip}" \
                ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
            ;;
        upgrade-k8s)
            ip="${TARGET_IPS[0]}"
            talosctl upgrade-k8s \
                --talosconfig="${TALOSCONFIG_PATH}" \
                --nodes="${ip}" \
                --endpoints="${ip}" \
                ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
            ;;
        reset)
            for i in "${!TARGET_HOSTS[@]}"; do
                ip="${TARGET_IPS[$i]}"
                cp="${TARGET_CPS[$i]}"
                ep="$(endpoint_for_node "${ip}" "${cp}")" || return $?
                talosctl reset \
                    --talosconfig="${TALOSCONFIG_PATH}" \
                    --nodes="${ip}" \
                    --endpoints="${ep}" \
                    ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} || return $?
            done
            ;;
    esac
}

if [[ -z "${RETRY}" ]]; then
    run_once
    exit
fi

until run_once; do
    sleep "${RETRY_INTERVAL:-10}"
done
