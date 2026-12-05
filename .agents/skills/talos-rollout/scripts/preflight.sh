#!/usr/bin/env bash
# Collect rollout facts and enforce mechanical invariants. Prints a concise
# summary per check and expands raw detail only for checks that fail. Set
# VERBOSE=1 to always print the raw tables.
#
# This script decides nothing. Database strategy, recovery, and go/no-go stay
# with the operator.
set -Eeuo pipefail

usage() {
    echo "usage: $0 [node-name|node-ip]" >&2
    echo "  the optional candidate makes the access-path and CloudNativePG checks candidate-aware" >&2
    exit 2
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"
cd "$ROOT_DIR"

if command -v mise >/dev/null 2>&1 \
    && { ! command -v yq >/dev/null 2>&1 \
      || [[ -z "${KUBECONFIG:-}" || ! -f "${KUBECONFIG}" ]] \
      || [[ -z "${TALOSCONFIG:-}" || ! -f "${TALOSCONFIG}" ]]; }; then
    eval "$(mise env -s bash)"
fi

# shellcheck source=nodes.sh
source "$SCRIPT_DIR/nodes.sh"

candidate=''
if [[ -n "${1:-}" ]]; then
    resolve_cluster_node "$ROOT_DIR" "$1" || usage
    candidate="$RESOLVED_NODE_NAME"
fi

for bin in jq kubectl mise yq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

# Every Talos query selects the client's version for its own target. A single
# mise override cannot match all nodes while a minor-version rollout is mixed.
kubectl() { command kubectl --kubeconfig "${KUBECONFIG:-$ROOT_DIR/kubeconfig}" "$@"; }
talos_node() {
    local ip="$1"
    shift
    "$ROOT_DIR/.agents/skills/talos-rollout/scripts/with-node-client.sh" "$ip" \
        talosctl --talosconfig "${TALOSCONFIG:-$ROOT_DIR/talos/clusterconfig/talosconfig}" -e "$ip" -n "$ip" "$@"
}

NODES=()
IPS=()
CP_IPS=()
WORKER_IPS=()
while IFS=$'\t' read -r _host _ip _cp; do
    NODES+=("$_host")
    IPS+=("$_ip")
    if [[ "$_cp" == true ]]; then
        CP_IPS+=("$_ip")
    else
        WORKER_IPS+=("$_ip")
    fi
done < <(list_cluster_nodes "$ROOT_DIR")
(( ${#NODES[@]} > 0 && ${#CP_IPS[@]} > 0 )) || { echo 'no control-plane nodes parsed from talos/talconfig.yaml' >&2; exit 1; }
readonly API_ENDPOINT=10.32.30.8
readonly VERBOSE="${VERBOSE:-}"

FAILURES=()
WARNINGS=()

section() { printf '\n== %s ==\n' "$1"; }
line()    { printf '  %s\n' "$1"; }
note()    { printf '  note: %s\n' "$1"; }
detail()  { [[ -n "$VERBOSE" ]] && printf '%s\n' "$1" | sed 's/^/    /'; return 0; }

# warn <headline> — reported like a failure but does not block a rollout.
warn() {
    WARNINGS+=("$1")
    printf '  WARN: %s\n' "$1" >&2
}

# fail <headline> [raw-detail]
fail() {
    FAILURES+=("$1")
    printf '  FAIL: %s\n' "$1" >&2
    if [[ -n "${2:-}" ]]; then
        printf '%s\n' "$2" | sed 's/^/    /' >&2
    fi
}

section "context"
line "kubeconfig:  ${KUBECONFIG:-<unset>}"
line "talosconfig: ${TALOSCONFIG:-<unset>}"
line "candidate:   ${candidate:-<none given>}"

# --- operator access path -----------------------------------------------------
# The destination address does not tell you which link you actually use. Ask the
# host routing table which interface carries each rollout destination. For a
# tunnel, the operator must separately identify the router serving that path.
route_iface() {
    local dest="$1"
    case "$(uname -s)" in
        Darwin) route -n get "$dest" 2>/dev/null | awk '/interface:/ { print $2; exit }' ;;
        Linux)  ip -o route get "$dest" 2>/dev/null | awk '{ for (i = 1; i <= NF; i++) if ($i == "dev") { print $(i + 1); exit } }' ;;
        *)      echo '' ;;
    esac
}

iface_kind() {
    case "$1" in
        '')                            echo 'no route' ;;
        utun*|wt*|tun*|wg*|tailscale*) echo 'tunnel' ;;
        *)                             echo 'direct' ;;
    esac
}

section "operator access path"
via_tunnel=0
for dest in "$API_ENDPOINT" "${IPS[@]}"; do
    iface="$(route_iface "$dest")"
    kind="$(iface_kind "$iface")"
    [[ "$kind" == 'tunnel' ]] && via_tunnel=1
    label='talos'
    [[ "$dest" == "$API_ENDPOINT" ]] && label='kube-API'
    line "$(printf '%-9s %-13s %-10s %s' "$label" "$dest" "${iface:-none}" "$kind")"
    [[ "$kind" == 'no route' ]] && fail "no route to $dest from this workstation"
done

if (( via_tunnel )); then
    note 'a rollout destination routes over a tunnel interface; confirm the router serving it lives outside this cluster'
fi

# --- Talos + etcd -------------------------------------------------------------
# Adjacent-minor rule: Talos supports upgrades between adjacent minors only, so
# any pair of client pin, desired target, and a node's live version more than
# one minor apart is unsupported. Warnings name the combination; they do not
# block a rollout on their own. The pin drives manual/apply-node commands;
# preflight's own queries use a matching client independently for each node.
minor_index() {
    local tag="${1#v}"
    local major="${tag%%.*}"
    local rest="${tag#*.}"
    local minor="${rest%%.*}"
    echo $(( major * 1000 + minor ))
}

valid_semver() { [[ "$1" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+ ]]; }

# skew_pair <label-a> <ver-a> <label-b> <ver-b>
skew_pair() {
    valid_semver "$2" && valid_semver "$4" || return 0
    local skew=$(( $(minor_index "$2") - $(minor_index "$4") ))
    if (( skew > 1 || skew < -1 )); then
        warn "$1 ($2) and $3 ($4) are more than one minor apart — unsupported combination"
    fi
}

section "Talos versions"
client_version="$(awk -F'"' '$2 == "aqua:siderolabs/talos" { print "v" $4; exit }' "$ROOT_DIR/.mise.toml" 2>/dev/null || true)"
desired_version="$(awk '/^talosVersion:/ { print $2; exit }' "$ROOT_DIR/talos/talenv.yaml" 2>/dev/null || true)"
comparison_complete=1
valid_semver "$client_version" && valid_semver "$desired_version" || comparison_complete=0

line "$(printf '%-11s %-13s %s' 'client pin' '.mise.toml' "${client_version:-unparsed}")"
line "$(printf '%-11s %-13s %s' 'desired' 'talenv.yaml' "${desired_version:-unparsed}")"

live_versions=()
for index in "${!NODES[@]}"; do
    live_versions+=("")
    if version_out="$(talos_node "${IPS[$index]}" version --short 2>&1)"; then
        server="$(awk '/^Server:/ { s = 1; next } s && /Tag:/ { print $2; exit }' <<<"$version_out")"
        live_versions["$index"]="$server"
        valid_semver "$server" || comparison_complete=0
        line "$(printf '%-11s %-13s %s' "${NODES[$index]}" "${IPS[$index]}" "${server:-unparsed}")"
        detail "$version_out"
    else
        comparison_complete=0
        fail "talosctl version failed for ${NODES[$index]} (${IPS[$index]})" "$version_out"
    fi
done

# Nodes on mixed versions is normal mid-rollout and only a note; strip custom
# build suffixes (e.g. -dgx...) so a worker on the same base Talos release does
# not look permanently skewed. The unsupported case is any pair of the three
# more than one minor apart.
base_live_versions=()
for v in "${live_versions[@]}"; do
    [[ -n "$v" ]] && base_live_versions+=("${v%%-*}")
done
if [[ -n "$(printf '%s\n' "${base_live_versions[@]}" | grep . | sort -u | tail -n +2)" ]]; then
    note "nodes report different Talos versions ($(printf '%s\n' "${live_versions[@]}" | grep . | sort -u | paste -sd' ' -)) — expected during a version rollout"
elif [[ -n "${base_live_versions[0]:-}" && -n "$desired_version" && "${base_live_versions[0]}" != "$desired_version" ]]; then
    note "nodes are not on the desired version — expected during a version rollout"
fi

skew_pair "talosctl client pin" "$client_version" "talenv target" "$desired_version"
for index in "${!NODES[@]}"; do
    [[ -n "${live_versions[$index]:-}" ]] || continue
    skew_pair "talosctl client pin" "$client_version" "${NODES[$index]} live" "${live_versions[$index]}"
    skew_pair "talenv target" "$desired_version" "${NODES[$index]} live" "${live_versions[$index]}"
done

# A stopped etcd member stays registered, so ask Talos for health, not membership.
section "Talos health"
health_args=(--control-plane-nodes "$(IFS=,; echo "${CP_IPS[*]}")" --wait-timeout 1m)
if (( ${#WORKER_IPS[@]} > 0 )); then
    health_args+=(--worker-nodes "$(IFS=,; echo "${WORKER_IPS[*]}")")
fi
if health_out="$(talos_node "${CP_IPS[0]}" health "${health_args[@]}" 2>&1)"; then
    line 'talosctl health: OK (etcd, control plane, kubelets)'
    detail "$health_out"
else
    fail 'talosctl health failed' "$health_out"
fi
# health reads a cached etcd status; this makes every member answer now.
for ip in "${CP_IPS[@]}"; do
    if ! members_out="$(talos_node "$ip" etcd members 2>&1)"; then
        fail "etcd member query failed on $ip" "$members_out"
    fi
done

# --- Kubernetes nodes ---------------------------------------------------------
section "Kubernetes nodes"
node_json="$(kubectl get nodes -o json)"
node_total="$(jq '.items | length' <<<"$node_json")"
not_ready="$(jq -r '.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True") | not) | .metadata.name' <<<"$node_json")"
cordoned="$(jq -r '.items[] | select(.spec.unschedulable == true) | .metadata.name' <<<"$node_json")"
line "Ready: $(( node_total - $(grep -c . <<<"${not_ready:-}" || true) ))/${node_total}"
detail "$(kubectl get nodes -o wide)"
if [[ -n "$not_ready" ]]; then
    fail 'nodes not Ready' "$(kubectl get nodes -o wide)"
fi
if [[ -n "$cordoned" ]]; then
    fail "nodes are cordoned: $(tr '\n' ' ' <<<"$cordoned")" 'a leftover cordon means an earlier drain never completed; uncordon deliberately and re-run preflight'
fi

section "Multus safeguards"
ds_json="$(kubectl -n kube-system get ds kube-multus-ds whereabouts cni-ready-untaint -o json)"
line "$(jq -r '.items[] | "\(.metadata.name): \(.status.numberReady // 0)/\(.status.desiredNumberScheduled // 0) ready"' <<<"$ds_json" | paste -sd'; ' -)"
unready_ds="$(jq -r '.items[] | select((.status.numberReady // 0) != (.status.desiredNumberScheduled // 0)) | .metadata.name' <<<"$ds_json")"
if [[ -n "$unready_ds" ]]; then
    fail "unready networking DaemonSets: $(tr '\n' ' ' <<<"$unready_ds")" "$(kubectl -n kube-system get ds kube-multus-ds whereabouts cni-ready-untaint)"
fi

# --- Longhorn -----------------------------------------------------------------
lh_setting() {
    kubectl -n longhorn-system get settings.longhorn.io "$1" -o json 2>/dev/null \
        | jq -r '.value // .spec.value // "unknown"' || echo 'unknown'
}

section "Longhorn volumes"
volume_json="$(kubectl -n longhorn-system get volumes.longhorn.io -o json)"
volume_count="$(jq '.items | length' <<<"$volume_json")"
# A volume is in use when any workload Longhorn records for it sits in a non-terminal
# pod state. Longhorn keeps workloadsStatus after the pod ends, so the pod state -- not
# the presence of the entry -- separates a live claim from a leftover.
#
# In use: must be attached and healthy. Idle: must only avoid degraded and faulted.
bad_volumes="$(jq -r '
  .items[]
  | (.status.state // "unknown") as $state
  | (.status.robustness // "unknown") as $rob
  | ((.status.kubernetesStatus.workloadsStatus // [])
      | any(.podStatus != "Succeeded" and .podStatus != "Failed")) as $inuse
  | select($rob == "degraded" or $rob == "faulted"
      or ($state == "attached" and $rob != "healthy")
      or ($state != "attached" and $inuse))
  | [.metadata.name, $state, $rob, (.status.kubernetesStatus.pvcName // "-")] | @tsv
' <<<"$volume_json")"
idle_volumes="$(jq -r '
  .items[]
  | select((.status.state // "unknown") != "attached"
      and (((.status.kubernetesStatus.workloadsStatus // [])
        | any(.podStatus != "Succeeded" and .podStatus != "Failed")) | not))
  | [.metadata.name, "\(.status.kubernetesStatus.namespace // "-")/\(.status.kubernetesStatus.pvcName // "-")"] | @tsv
' <<<"$volume_json")"
bad_count="$(grep -c . <<<"${bad_volumes:-}" || true)"
idle_count="$(grep -c . <<<"${idle_volumes:-}" || true)"
line "healthy: $(( volume_count - bad_count ))/${volume_count}"
if (( idle_count > 0 )); then
    line "idle (detached, no live workload): ${idle_count}"
    printf '%s\n' "$idle_volumes" | sed 's/\t/  /g;s/^/    /'
fi
line "rebuild limit: $(lh_setting concurrent-replica-rebuild-per-node-limit) per node; replenishment wait: $(lh_setting replica-replenishment-wait-interval)s"
detail "$(kubectl -n longhorn-system get volumes.longhorn.io -o custom-columns='NAME:.metadata.name,STATE:.status.state,ROBUSTNESS:.status.robustness,NODE:.status.currentNodeID')"
if (( volume_count == 0 )); then
    fail 'no Longhorn volumes found'
fi
if [[ -n "$bad_volumes" ]]; then
    fail "${bad_count} Longhorn volume(s) not healthy" "$bad_volumes"
fi

section "Longhorn instance-managers"
instance_json="$(kubectl -n longhorn-system get pods -l longhorn.io/component=instance-manager -o json)"
instance_count="$(jq '.items | length' <<<"$instance_json")"
bad_instances="$("$ROOT_DIR/.agents/skills/talos-rollout/scripts/failing-instance-managers.sh" <<<"$instance_json")"
bad_instance_count="$(grep -c . <<<"${bad_instances:-}" || true)"
line "Running, Ready, and attached to lhnet1: $(( instance_count - bad_instance_count ))/${instance_count}"
detail "$(jq -r '.items[] | [.metadata.name, .spec.nodeName, (.status.phase // "unknown"), ((.status.containerStatuses // []) | all(.ready == true))] | @tsv' <<<"$instance_json")"
if (( instance_count == 0 )); then
    fail 'no Longhorn instance-manager pods found'
fi
if [[ -n "$bad_instances" ]]; then
    fail "${bad_instance_count} instance-manager(s) not Ready, missing storage-network/lhnet1, or with a stale network-status" "$bad_instances"
fi

# --- Cilium policy enforcement -------------------------------------------------
# verify-node.sh compares the cluster after the roll with this count, so a pod
# drained onto a stale identity is told apart from the known #1348 set.
if [[ -n "$candidate" ]]; then
    section "Cilium policy enforcement"
    if policy_out="$("$ROOT_DIR/.agents/skills/talos-rollout/scripts/policy-enforcement.sh" --record "$candidate" 2>&1)"; then
        line "$(tail -n 1 <<<"$policy_out")"
        detail "$policy_out"
    else
        fail "could not record Cilium policy enforcement before rolling $candidate" "$policy_out"
    fi
fi

# --- CloudNativePG ------------------------------------------------------------
# Facts only. Whether a primary is moved, and how, is the operator's call.
section "CloudNativePG"
operator_image="$(kubectl -n cnpg-system get deploy -l app.kubernetes.io/name=cloudnative-pg \
    -o jsonpath='{.items[0].spec.template.spec.containers[0].image}' 2>/dev/null || echo 'unknown')"
line "operator image: ${operator_image}"
line "match the kubectl-cnpg client to that tag before any promotion"
cnpg_json="$(kubectl get clusters.postgresql.cnpg.io -A -o json)"
cnpg_count="$(jq '.items | length' <<<"$cnpg_json")"
if (( cnpg_count == 0 )); then
    line 'no CloudNativePG clusters found'
else
    while IFS=$'\t' read -r ns name instances ready primary phase; do
        [[ -z "$name" ]] && continue
        primary_node='unscheduled'
        if [[ "$primary" != 'none' ]]; then
            primary_node="$(kubectl -n "$ns" get pod "$primary" -o jsonpath='{.spec.nodeName}')"
        fi
        marker=''
        [[ -n "$candidate" && "$primary_node" == "$candidate" ]] && marker='  <-- primary on candidate'
        [[ -n "$marker" && "$instances" == '1' ]] && marker='  <-- SINGLETON primary on candidate'
        line "$(printf '%-14s %-16s instances=%s ready=%s primary=%s on %s (%s)%s' \
            "$ns" "$name" "$instances" "$ready" "$primary" "$primary_node" "$phase" "$marker")"
    done < <(jq -r '.items[] | [
        .metadata.namespace, .metadata.name,
        (.spec.instances | tostring), ((.status.readyInstances // 0) | tostring),
        (.status.currentPrimary // "none"), (.status.phase // "unknown")
    ] | @tsv' <<<"$cnpg_json")
    if [[ -n "$candidate" ]]; then
        note 'a singleton primary on the candidate needs an explicit availability decision — see references/cnpg-failover.md'
    fi
fi

# --- Flux ---------------------------------------------------------------------
# Flux reverts live patches. A suspension left over from an earlier rollout is
# a stop condition; a suspension you created on purpose must be recorded.
section "Flux Kustomizations"
suspended="$(kubectl get kustomizations.kustomize.toolkit.fluxcd.io -A -o json \
    | jq -r '.items[] | select(.spec.suspend == true) | "\(.metadata.namespace)/\(.metadata.name)"')"
if [[ -z "$suspended" ]]; then
    line 'none suspended'
else
    printf '%s\n' "$suspended" | sed 's/^/  suspended: /'
    note 'confirm each suspension is intentional and recorded; restore before the rollout is called complete'
fi

# --- disruption budgets + candidate workloads ---------------------------------
section "PodDisruptionBudgets blocking eviction"
pdb_json="$(kubectl get pdb -A -o json)"
blocking="$(jq -r '.items[] | select((.status.disruptionsAllowed // 0) == 0) | "\(.metadata.namespace)/\(.metadata.name)  allowed=0  healthy=\(.status.currentHealthy // 0)/\(.status.desiredHealthy // 0)"' <<<"$pdb_json")"
if [[ -z "$blocking" ]]; then
    line 'none at zero allowed disruptions'
else
    printf '%s\n' "$blocking" | sed 's/^/  /'
    note 'resolve each blocker deliberately; never reach for --force or --disable-eviction'
fi
detail "$(kubectl get pdb -A)"

if [[ -n "$candidate" ]]; then
    section "candidate workloads on $candidate"
    pods_json="$(kubectl get pods -A --field-selector "spec.nodeName=$candidate" -o json)"
    total_pods="$(jq '.items | length' <<<"$pods_json")"
    movable="$(jq -r '.items[] | select((.metadata.ownerReferences // []) | any(.kind == "DaemonSet") | not) | "\(.metadata.namespace)/\(.metadata.name)  \((.metadata.ownerReferences // [{}])[0].kind // "bare")"' <<<"$pods_json")"
    line "pods: ${total_pods} total, $(grep -c . <<<"${movable:-}" || true) not DaemonSet-owned"
    [[ -n "$movable" ]] && printf '%s\n' "$movable" | sed 's/^/  /'
    note 'do not run a server-side drain dry-run: its simulated cordon is not persisted, so Longhorn cannot react and the instance-manager PDB reports a false failure'
fi

# --- verdict ------------------------------------------------------------------
printf '\n'
if (( ! comparison_complete )); then
    printf 'Version comparison incomplete: one or more versions could not be parsed; review the rows above before go/no-go.\n' >&2
fi
if (( ${#FAILURES[@]} > 0 )); then
    printf 'PREFLIGHT FAILED (%d check(s)):\n' "${#FAILURES[@]}" >&2
    printf '  - %s\n' "${FAILURES[@]}" >&2
    (( ${#WARNINGS[@]} > 0 )) && {
        printf 'PREFLIGHT WARNINGS (%d, do not by themselves block a rollout):\n' "${#WARNINGS[@]}" >&2
        printf '  - %s\n' "${WARNINGS[@]}" >&2
    }
    exit 1
fi

if (( ${#WARNINGS[@]} > 0 )); then
    printf 'PREFLIGHT WARNINGS (%d, do not by themselves block a rollout):\n' "${#WARNINGS[@]}" >&2
    printf '  - %s\n' "${WARNINGS[@]}" >&2
fi

printf 'PREFLIGHT CHECKS PASSED: talosctl health is OK, all %s nodes are Ready and uncordoned, networking safeguards are Ready, %s of %s Longhorn volumes are in use and healthy (%s idle), and %s instance-managers are Ready with lhnet1.\n' \
    "$node_total" "$(( volume_count - idle_count ))" "$volume_count" "$idle_count" "$instance_count"
if (( ${#WARNINGS[@]} > 0 )); then
    printf 'Version skew warnings are listed above; settle them before go/no-go.\n'
elif (( comparison_complete )); then
    printf 'Version pins agree: no unsupported skew between talosctl client, talenv target, and the live nodes.\n'
fi
printf 'Still owed before go/no-go: an etcd snapshot verified at its path, and an explicit decision for any CloudNativePG primary on the candidate.\n'
