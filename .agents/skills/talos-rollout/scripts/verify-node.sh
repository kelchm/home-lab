#!/usr/bin/env bash
# Post-reboot gates for one node: Talos API answers at the target version, the
# node is Ready, Multus has republished its CNI conf, an instance-manager is
# Running and Ready with the lhnet1 its network-status names, every
# Longhorn volume is healthy, every node and instance-manager cluster-wide is
# Ready, and every endpoint on the node enforces the Cilium policies selecting it.
#
# Output is summarised. The volume watcher reports counts, trends, and names that
# changed state rather than reprinting every unhealthy volume each poll, and dumps
# full detail on a periodic snapshot and on timeout. Set VERBOSE=1 for raw tables.
set -Eeuo pipefail

usage() {
    echo "usage: $0 <node-name|node-ip>" >&2
    exit 2
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"
cd "$ROOT_DIR"

# shellcheck source=nodes.sh
source "$SCRIPT_DIR/nodes.sh"
bootstrap_mise_env "$ROOT_DIR" all

resolve_cluster_node "$ROOT_DIR" "${1:-}" || usage
node_name="$RESOLVED_NODE_NAME"
node_ip="$RESOLVED_NODE_IP"
node_is_control_plane="$RESOLVED_NODE_CONTROL_PLANE"
# The shared helpers resolve the kubeconfig the same way.
export KUBECONFIG="${KUBECONFIG:-$ROOT_DIR/kubeconfig}"

for bin in jq kubectl talhelper talosctl yq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

readonly timeout_secs="${VERIFY_TIMEOUT_SECS:-1800}"
readonly poll_secs="${VERIFY_POLL_SECS:-15}"
readonly detail_secs="${VERIFY_DETAIL_SECS:-120}"
readonly VERBOSE="${VERBOSE:-}"
readonly deadline=$(( $(date +%s) + timeout_secs ))

# Instance-managers failing the gate, one TSV row each: name, node, reasons.
failing_instance_managers() { "$ROOT_DIR/.agents/skills/talos-rollout/scripts/failing-instance-managers.sh"; }

section() { printf '\n== %s ==\n' "$1"; }
line()    { printf '  %s\n' "$1"; }
detail()  { [[ -n "$VERBOSE" ]] && printf '%s\n' "$1" | sed 's/^/    /'; return 0; }

elapsed_since() { printf '%dm%02ds' $(( ($1) / 60 )) $(( ($1) % 60 )); }

# names present in $2 but not in $1, space separated
new_names() {
    local -a old new
    read -ra old <<<"$1"
    read -ra new <<<"$2"
    local haystack=" ${old[*]} " n
    for n in "${new[@]}"; do
        [[ "$haystack" == *" $n "* ]] || printf '%s ' "$n"
    done
}

lh_setting() {
    kubectl -n longhorn-system get settings.longhorn.io "$1" -o json 2>/dev/null \
        | jq -r '.value // .spec.value // ""' || echo ''
}

# --- Talos API + version ------------------------------------------------------
section "Talos API on $node_name"
until talos_version="$(talosctl -n "$node_ip" version --short 2>/dev/null)"; do
    (( $(date +%s) < deadline )) || { echo "timed out waiting for Talos API on $node_name" >&2; exit 1; }
    line "waiting for Talos API on $node_name..."
    sleep "$poll_secs"
done

expected_image="$("$ROOT_DIR/scripts/talos/node-install-image.sh" "$node_name")"
if [[ "$expected_image" == *@* ]]; then
    expected_name="${expected_image%@*}"
    expected_digest="${expected_image#*@}"
    if [[ "${expected_name##*/}" == *:* ]]; then
        printf 'installer image %s cannot combine both a tag and a digest\n' "$expected_image" >&2
        exit 1
    fi
    if [[ "$expected_name" == "ghcr.io/kindlingai/talos-dgx-kernel/installer" ]]; then
        spark_ver="$(yq '.sparkTalosVersion // ""' "$ROOT_DIR/talos/talenv.yaml")"
        spark_dig="$(yq '.sparkTalosDigest // ""' "$ROOT_DIR/talos/talenv.yaml")"
        if [[ -z "$spark_ver" || -z "$spark_dig" ]]; then
            printf 'digest-pinned Kindling image %s requires sparkTalosVersion and sparkTalosDigest in talos/talenv.yaml\n' "$expected_image" >&2
            exit 1
        fi
        if [[ "$expected_digest" != "$spark_dig" ]]; then
            printf 'installer image digest %s does not match talos/talenv.yaml sparkTalosDigest %s\n' "$expected_digest" "$spark_dig" >&2
            exit 1
        fi
        expected_tag="$spark_ver"
    else
        printf 'unsupported digest-only installer image %s\n' "$expected_image" >&2
        exit 1
    fi
else
    if [[ "${expected_image##*/}" != *:* ]]; then
        printf 'installer image %s is missing a version tag\n' "$expected_image" >&2
        exit 1
    fi
    expected_tag="${expected_image##*:}"
fi
expected_base="${expected_tag%%-*}"
server_version="$(awk '
    /^Server:/ { server=1; next }
    server && /^[[:space:]]*Tag:/ { print $2; exit }
    server && /Talos v/ { print $2; exit }
' <<<"$talos_version")"
line "server version ${server_version:-unknown} (target $expected_tag)"
detail "$talos_version"
version_ok=0
if [[ "$expected_tag" == "$expected_base" ]]; then
    [[ "$server_version" == "$expected_tag" ]] && version_ok=1
elif [[ "$server_version" == "$expected_tag" || "$server_version" == "$expected_base" || "$expected_tag" == "${server_version}-"* ]]; then
    version_ok=1
fi
if (( version_ok == 0 )); then
    printf 'server version %s does not match target %s (from %s)\n' "${server_version:-unknown}" "$expected_tag" "$expected_image" >&2
    printf '%s\n' "$talos_version" | sed 's/^/    /' >&2
    exit 1
fi

section "Kubernetes node readiness"
kubectl wait --for=condition=Ready "node/$node_name" --timeout="${timeout_secs}s"

section "Multus CNI conf"
talosctl -n "$node_ip" read /etc/cni/net.d/00-multus.conf >/dev/null
line 'lhnet1 attachments are only possible once this file is back; present'

# --- instance-manager on this node --------------------------------------------
section "instance-manager on $node_name"
if [[ "$node_is_control_plane" != true ]]; then
    line "$node_name is a non-Longhorn worker; skipping per-node instance-manager wait"
else
    im_reported=0
    while true; do
        instance_json="$(kubectl -n longhorn-system get pods \
            -l longhorn.io/component=instance-manager \
            --field-selector "spec.nodeName=$node_name" -o json)"
        im_total="$(jq '.items | length' <<<"$instance_json")"
        im_failing="$(failing_instance_managers <<<"$instance_json")"
        im_bad="$(grep -c . <<<"${im_failing:-}" || true)"
        if (( im_total > 0 && im_bad == 0 )); then
            break
        fi
        if (( im_reported == 0 )); then
            line "waiting for a Running, Ready instance-manager with lhnet1 (found ${im_total}, ${im_bad} not yet attached)..."
            im_reported=1
        fi
        if ! (( $(date +%s) < deadline )); then
            echo "timed out waiting for a healthy instance-manager attachment on $node_name" >&2
            printf '%s\n' "$im_failing" >&2
            jq -r '.items[] | [.metadata.name, .status.phase, ((.metadata.annotations["k8s.v1.cni.cncf.io/network-status"] // "none"))] | @tsv' <<<"$instance_json" >&2
            exit 1
        fi
        sleep "$poll_secs"
    done
    jq -r '.items[] | "  \(.metadata.name)  Running and Ready on lhnet1"' <<<"$instance_json"
fi

# --- Longhorn volumes ---------------------------------------------------------
section "Longhorn volume recovery"
rebuild_limit="$(lh_setting concurrent-replica-rebuild-per-node-limit)"
replenish_wait="$(lh_setting replica-replenishment-wait-interval)"
line "Longhorn rebuilds at most ${rebuild_limit:-5} replicas per node concurrently and waits ${replenish_wait:-600}s before replenishing a missing replica."
line 'A quiet stretch shorter than that interval is normal. Suspect a stall only when it is exceeded with no active rebuilds.'

watch_start="$(date +%s)"
last_change="$watch_start"
last_detail=0
last_names=''
first_count=-1

while true; do
    now="$(date +%s)"
    volume_json="$(kubectl -n longhorn-system get volumes.longhorn.io -o json)"
    volume_count="$(jq '.items | length' <<<"$volume_json")"
    # In use (any workload in a non-terminal pod state): must be attached and healthy.
    # Idle: must only avoid degraded and faulted. Longhorn keeps workloadsStatus after
    # a pod ends, so the pod state -- not the entry -- marks a live claim.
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
    bad_count="$(grep -c . <<<"${bad_volumes:-}" || true)"
    idle_count="$(jq '[.items[]
      | select((.status.state // "unknown") != "attached"
          and (((.status.kubernetesStatus.workloadsStatus // [])
            | any(.podStatus != "Succeeded" and .podStatus != "Failed")) | not))] | length' <<<"$volume_json")"
    names="$(cut -f1 <<<"${bad_volumes:-}" | sort | tr '\n' ' ' | sed 's/  */ /g;s/^ //;s/ $//')"

    if (( volume_count == 0 )); then
        line 'no Longhorn volumes found yet'
    elif (( bad_count == 0 )); then
        line "all in-use volumes healthy after $(elapsed_since $(( now - watch_start ))) (${volume_count} total, ${idle_count} idle)"
        break
    fi

    (( first_count < 0 )) && first_count="$bad_count"

    if [[ "$names" != "$last_names" ]]; then
        recovered="$(new_names "$names" "$last_names")"
        degraded="$(new_names "$last_names" "$names")"
        [[ -n "$recovered" ]] && line "recovered: ${recovered% }"
        [[ -n "$degraded" ]] && line "newly unhealthy: ${degraded% }"
        line "unhealthy ${bad_count}/${volume_count} (started at ${first_count}, $(elapsed_since $(( now - watch_start ))) elapsed)"
        last_change="$now"
        last_names="$names"
    fi

    if (( now - last_detail >= detail_secs )); then
        engine_json="$(kubectl -n longhorn-system get engines.longhorn.io -o json 2>/dev/null || echo '{"items":[]}')"
        rebuilds="$(jq '[.items[] | (.status.rebuildStatus // {}) | to_entries[]] | length' <<<"$engine_json")"
        max_progress="$(jq '[.items[] | (.status.rebuildStatus // {}) | to_entries[] | (.value.progress // 0)] | max // 0' <<<"$engine_json")"
        line "--- snapshot at $(elapsed_since $(( now - watch_start ))) ---"
        line "unhealthy ${bad_count}/${volume_count}; active replica rebuilds ${rebuilds} (max progress ${max_progress}%); last state change $(elapsed_since $(( now - last_change ))) ago"
        printf '%s\n' "$bad_volumes" | sed 's/^/    /'
        if (( rebuilds == 0 && now - last_change > ${replenish_wait:-600} )); then
            line "no rebuild activity and no state change for longer than the ${replenish_wait:-600}s replenishment interval — investigate before waiting further"
        fi
        last_detail="$now"
    fi

    if ! (( now < deadline )); then
        echo "timed out waiting for Longhorn volumes; ${bad_count} still unhealthy:" >&2
        printf '%s\n' "$bad_volumes" >&2
        exit 1
    fi
    sleep "$poll_secs"
done

# --- cluster-wide gates -------------------------------------------------------
section "cluster-wide"
node_json="$(kubectl get nodes -o json)"
node_total="$(jq '.items | length' <<<"$node_json")"
not_ready="$(jq -r '.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True") | not) | .metadata.name' <<<"$node_json")"
if [[ -n "$not_ready" ]]; then
    printf 'nodes not Ready:\n%s\n' "$not_ready" >&2
    kubectl get nodes -o wide >&2
    exit 1
fi
line "nodes Ready: ${node_total}/${node_total}"

instance_json="$(kubectl -n longhorn-system get pods -l longhorn.io/component=instance-manager -o json)"
instance_count="$(jq '.items | length' <<<"$instance_json")"
bad_instances="$(failing_instance_managers <<<"$instance_json")"
if (( instance_count == 0 )); then
    echo 'no Longhorn instance-manager pods found' >&2
    exit 1
fi
if [[ -n "$bad_instances" ]]; then
    printf 'instance-managers not Ready, missing storage-network/lhnet1, or with a stale network-status:\n%s\n' "$bad_instances" >&2
    exit 1
fi
line "instance-managers Ready with lhnet1: ${instance_count}/${instance_count}"

cordoned="$(jq -r '.items[] | select(.spec.unschedulable == true) | .metadata.name' <<<"$node_json")"
if [[ -n "$cordoned" ]]; then
    printf 'nodes still cordoned: %s\n' "$(tr '\n' ' ' <<<"$cordoned")" >&2
    exit 1
fi

detail "$(kubectl get nodes -o wide)"

# Only this node's agent restarted, so only its endpoints gate (see the script).
section "Cilium policy enforcement on $node_name"
"$ROOT_DIR/.agents/skills/talos-rollout/scripts/policy-enforcement.sh" "$node_name"

printf '\nNODE CHECKS PASSED: %s is Ready on %s, all %s nodes are Ready and uncordoned, all %s instance-managers are Ready with lhnet1, and all %s in-use Longhorn volumes are healthy (%s idle), and its endpoints enforce their Cilium policies.\n' \
    "$node_name" "$server_version" "$node_total" "$instance_count" "$(( volume_count - idle_count ))" "$idle_count"
printf 'Run talosctl health on a healthy control-plane node, then re-check the access path and CloudNativePG placement before selecting the next candidate.\n'
