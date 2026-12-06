#!/usr/bin/env bash
# Shared node inventory lookup from talos/talconfig.yaml for talos-rollout scripts.
# Sourced by sibling scripts; requires yq and no cluster access.

# Load mise-managed tools/defaults without overwriting explicit KUBECONFIG or
# TALOSCONFIG paths that already point to existing files.
# Mode: "all" (default: yq + talhelper + both creds), "kube" (yq + KUBECONFIG),
# or "tools" (yq + talhelper only).
bootstrap_mise_env() {
    local root_dir="${1:?root_dir is required}"
    local mode="${2:-all}"
    local saved_kubeconfig='' saved_talosconfig='' need_mise=0

    [[ -n "${KUBECONFIG:-}" && -f "${KUBECONFIG}" ]] && saved_kubeconfig="$KUBECONFIG"
    [[ -n "${TALOSCONFIG:-}" && -f "${TALOSCONFIG}" ]] && saved_talosconfig="$TALOSCONFIG"

    command -v yq >/dev/null 2>&1 || need_mise=1
    case "$mode" in
        all)
            command -v talhelper >/dev/null 2>&1 || need_mise=1
            [[ -n "$saved_kubeconfig" ]] || need_mise=1
            [[ -n "$saved_talosconfig" ]] || need_mise=1
            ;;
        kube)
            [[ -n "$saved_kubeconfig" ]] || need_mise=1
            ;;
        tools)
            command -v talhelper >/dev/null 2>&1 || need_mise=1
            ;;
    esac

    if (( need_mise )) && command -v mise >/dev/null 2>&1; then
        eval "$(cd "$root_dir" && mise env -s bash)"
    fi

    [[ -n "$saved_kubeconfig" ]] && export KUBECONFIG="$saved_kubeconfig"
    [[ -n "$saved_talosconfig" ]] && export TALOSCONFIG="$saved_talosconfig"
    return 0
}

# Print TSV rows: hostname<TAB>ipAddress<TAB>controlPlane (true|false)
list_cluster_nodes() {
    local root_dir="${1:?root_dir is required}"
    local config_file="${TALOS_CONFIG_FILE:-$root_dir/talos/talconfig.yaml}"
    [[ -r "$config_file" ]] || { echo "cannot read Talos config: $config_file" >&2; return 1; }
    command -v yq >/dev/null 2>&1 || { echo "missing required tool: yq" >&2; return 1; }

    local rows
    rows="$(yq -r '
        (.nodes // [])[]
        | [
            (.hostname // ""),
            (.ipAddress // ""),
            (if (.controlPlane // false) then "true" else "false" end)
          ]
        | @tsv
    ' "$config_file")" || return 1

    [[ -n "$rows" ]] || { echo "no nodes defined in Talos config: $config_file" >&2; return 1; }

    local host ip cp
    while IFS=$'\t' read -r host ip cp; do
        if [[ -z "$host" || -z "$ip" ]]; then
            echo "incomplete node entry in Talos config: $config_file" >&2
            return 1
        fi
    done <<<"$rows"

    printf '%s\n' "$rows"
}

# Resolve a hostname or IP against talos/talconfig.yaml.
# Sets RESOLVED_NODE_NAME, RESOLVED_NODE_IP, and RESOLVED_NODE_CONTROL_PLANE.
resolve_cluster_node() {
    local root_dir="${1:?root_dir is required}"
    local query="${2:-}"
    local host ip cp

    RESOLVED_NODE_NAME=''
    RESOLVED_NODE_IP=''
    RESOLVED_NODE_CONTROL_PLANE=''
    [[ -n "$query" ]] || return 1

    while IFS=$'\t' read -r host ip cp; do
        if [[ "$query" == "$host" || "$query" == "$ip" ]]; then
            # shellcheck disable=SC2034 # Read by callers that source nodes.sh.
            RESOLVED_NODE_NAME="$host"
            # shellcheck disable=SC2034 # Read by callers that source nodes.sh.
            RESOLVED_NODE_IP="$ip"
            # shellcheck disable=SC2034 # Read by callers that source nodes.sh.
            RESOLVED_NODE_CONTROL_PLANE="$cp"
            return 0
        fi
    done < <(list_cluster_nodes "$root_dir")

    return 1
}

# Print comma-separated IPs of all control-plane nodes declared in talos/talconfig.yaml.
control_plane_endpoints() {
    local root_dir="${1:?root_dir is required}"
    local rows host ip cp
    local -a cps=()

    rows="$(list_cluster_nodes "$root_dir")" || return 1
    while IFS=$'\t' read -r host ip cp; do
        [[ "$cp" == true ]] && cps+=("$ip")
    done <<<"$rows"

    if (( ${#cps[@]} == 0 )); then
        echo 'no control-plane nodes defined in Talos config' >&2
        return 1
    fi

    local IFS=','
    printf '%s\n' "${cps[*]}"
}
