#!/usr/bin/env bash
# Shared node inventory lookup from talos/talconfig.yaml for talos-rollout scripts.
# Sourced by sibling scripts; requires no yq or cluster access.

# Print TSV rows: hostname<TAB>ipAddress<TAB>controlPlane (true|false)
list_cluster_nodes() {
    local root_dir="${1:?root_dir is required}"
    local config_file="${TALOS_CONFIG_FILE:-$root_dir/talos/talconfig.yaml}"
    [[ -r "$config_file" ]] || { echo "cannot read Talos config: $config_file" >&2; return 1; }

    awk '
        function flush() {
            if (host != "" && ip != "") {
                printf "%s\t%s\t%s\n", host, ip, (cp == "true" ? "true" : "false")
            }
            host = ""; ip = ""; cp = ""
        }
        /^nodes:[[:space:]]*$/ { in_nodes = 1; next }
        in_nodes && /^[^[:space:]#]/ { flush(); in_nodes = 0; next }
        !in_nodes { next }
        /^[[:space:]]*-[[:space:]]+hostname:/ {
            flush()
            val = $0
            sub(/^[[:space:]]*-[[:space:]]+hostname:[[:space:]]*/, "", val)
            sub(/[[:space:]]*(#.*)?$/, "", val)
            gsub(/^["'\'']|["'\'']$/, "", val)
            host = val
            next
        }
        /^[[:space:]]+ipAddress:/ {
            val = $0
            sub(/^[[:space:]]+ipAddress:[[:space:]]*/, "", val)
            sub(/[[:space:]]*(#.*)?$/, "", val)
            gsub(/^["'\'']|["'\'']$/, "", val)
            ip = val
            next
        }
        /^[[:space:]]+controlPlane:/ {
            val = $0
            sub(/^[[:space:]]+controlPlane:[[:space:]]*/, "", val)
            sub(/[[:space:]]*(#.*)?$/, "", val)
            gsub(/^["'\'']|["'\'']$/, "", val)
            cp = val
            next
        }
        END { flush() }
    ' "$config_file"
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
