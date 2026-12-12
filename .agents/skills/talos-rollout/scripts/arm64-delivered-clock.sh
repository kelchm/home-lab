#!/usr/bin/env bash
# Verify an arm64 Talos node delivers CPU frequency beyond its CPPC floor.
#
# Mainline cppc_cpufreq without the ACPI CPPC Enable register patch leaves GB10
# cores pinned near 1.38 GHz under load while scaling_cur_freq still reports
# 3.9 GHz (requested, not delivered). Checks scaling_driver == cppc_cpufreq and
# reads AMU cpuinfo_avg_freq on the highest-max-frequency policies; whenever the
# initial reading is below threshold (typically an idle node under schedutil, or
# a node stuck at its unpatched CPPC floor), runs a brief unprivileged
# restricted-PSA CPU spin reusing the node's cached cni-ready-untaint image
# (zero new external pulls).
#
# Non-arm64 nodes exit 0 immediately.
set -Eeuo pipefail

usage() {
    echo "usage: $0 <node-name|node-ip>" >&2
    exit 2
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"

# shellcheck source=nodes.sh
source "$SCRIPT_DIR/nodes.sh"
bootstrap_mise_env "$ROOT_DIR" all

resolve_cluster_node "$ROOT_DIR" "${1:-}" || usage
readonly NODE_NAME="$RESOLVED_NODE_NAME"
readonly NODE_IP="$RESOLVED_NODE_IP"
export KUBECONFIG="${KUBECONFIG:-$ROOT_DIR/kubeconfig}"
export TALOSCONFIG="${TALOSCONFIG:-$ROOT_DIR/talos/clusterconfig/talosconfig}"

for bin in jq kubectl talosctl yq; do
    command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool: $bin" >&2; exit 1; }
done

readonly PROBE_NS="${CLOCK_PROBE_NAMESPACE:-default}"
readonly MIN_PCT="${CLOCK_MIN_PCT:-65}"
readonly SAMPLE_COUNT="${CLOCK_SAMPLES:-8}"
readonly SAMPLE_INTERVAL="${CLOCK_SAMPLE_INTERVAL_SECS:-1}"
readonly POD_WAIT_SECS="${CLOCK_POD_WAIT_SECS:-45}"
readonly SPIN_SECS="${CLOCK_SPIN_SECS:-20}"
readonly ACTIVE_DEADLINE_SECS="${CLOCK_ACTIVE_DEADLINE_SECS:-45}"
readonly READ_TIMEOUT_SECS="${CLOCK_READ_TIMEOUT_SECS:-10}"
readonly CPUFREQ_ROOT='/sys/devices/system/cpu/cpufreq'

node_arch="$(kubectl get node "$NODE_NAME" -o jsonpath='{.status.nodeInfo.architecture}')"
if [[ "$node_arch" != arm64 ]]; then
    printf '  %s is %s; skipping arm64 delivered-clock gate\n' "$NODE_NAME" "${node_arch:-unknown}"
    exit 0
fi

command -v python3 >/dev/null 2>&1 || { echo "missing required tool: python3" >&2; exit 1; }

is_uint() {
    [[ "$1" =~ ^[0-9]+$ ]]
}

is_pos_int() {
    [[ "$1" =~ ^[1-9][0-9]*$ ]]
}

if ! is_pos_int "$READ_TIMEOUT_SECS"; then
    echo "invalid CLOCK_READ_TIMEOUT_SECS (must be positive integer): $READ_TIMEOUT_SECS" >&2
    exit 1
fi

# Bound each talosctl RPC: on GB10 arm64 AMU, `talosctl read` against
# cpuinfo_avg_freq intermittently hangs indefinitely (both idle and under load)
# while retries return immediately. Using python3 avoids GNU/BSD timeout drift
# and kills timed-out children cleanly without leaving orphan processes.
run_with_timeout() {
    local secs="$1"
    shift
    python3 -c '
import os, signal, subprocess, sys

timeout = float(sys.argv[1])
proc = subprocess.Popen(sys.argv[2:], stdout=subprocess.PIPE, start_new_session=True)

def kill_group():
    try:
        os.killpg(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass

def on_signal(signum, _frame):
    kill_group()
    proc.wait()
    sys.exit(128 + signum)

for sig in (signal.SIGTERM, signal.SIGINT):
    signal.signal(sig, on_signal)

try:
    stdout, _ = proc.communicate(timeout=timeout)
except subprocess.TimeoutExpired:
    kill_group()
    proc.communicate()
    sys.exit(124)

sys.stdout.buffer.write(stdout)
sys.stdout.buffer.flush()
sys.exit(proc.returncode)
' "$secs" "$@"
}

read_sysfs() {
    local raw val
    raw="$(run_with_timeout "$READ_TIMEOUT_SECS" talosctl -n "$NODE_IP" read "$1" 2>/dev/null)" || return 1
    val="$(printf '%s' "$raw" | tr -d '[:space:]')"
    [[ -n "$val" ]] || return 1
    printf '%s\n' "$val"
}

read_sysfs_line() {
    local raw val
    raw="$(run_with_timeout "$READ_TIMEOUT_SECS" talosctl -n "$NODE_IP" read "$1" 2>/dev/null)" || return 1
    val="$(printf '%s' "$raw" | tr '\r\n' '  ' | xargs)"
    [[ -n "$val" ]] || return 1
    printf '%s\n' "$val"
}

# List cpufreq policy directories sorted numerically by policy index.
ls_out="$(run_with_timeout "$READ_TIMEOUT_SECS" talosctl -n "$NODE_IP" ls "$CPUFREQ_ROOT" 2>/dev/null || true)"
declare -a policies=()
while IFS= read -r p; do
    [[ -n "$p" ]] && policies+=("$p")
done < <(printf '%s\n' "$ls_out" \
    | awk '{ if ($NF ~ /^policy[0-9]+$/) print $NF }' \
    | sort -u -t y -k2,2n)

if (( ${#policies[@]} == 0 )); then
    echo "no cpufreq policies found under ${CPUFREQ_ROOT} on ${NODE_NAME}" >&2
    exit 1
fi

driver="$(read_sysfs "${CPUFREQ_ROOT}/${policies[0]}/scaling_driver" || true)"
if [[ "$driver" != cppc_cpufreq ]]; then
    printf 'expected scaling_driver=cppc_cpufreq on %s (%s), got %s\n' \
        "$NODE_NAME" "${policies[0]}" "${driver:-unreadable}" >&2
    exit 1
fi

max_freq=0
declare -a policy_max=()
for i in "${!policies[@]}"; do
    p="${policies[$i]}"
    mf="$(read_sysfs "${CPUFREQ_ROOT}/${p}/cpuinfo_max_freq" || true)"
    if ! is_uint "$mf" || (( mf == 0 )); then
        printf 'unreadable cpuinfo_max_freq for %s on %s: %s\n' "$p" "$NODE_NAME" "${mf:-empty}" >&2
        exit 1
    fi
    policy_max[i]="$mf"
    if (( mf > max_freq )); then
        max_freq="$mf"
    fi
done

declare -a fast_policies=()
declare -a slow_policies=()
for i in "${!policies[@]}"; do
    if (( policy_max[i] == max_freq )); then
        fast_policies+=("${policies[$i]}")
    else
        slow_policies+=("${policies[$i]}")
    fi
done

if [[ -n "${CLOCK_MIN_KHZ:-}" ]]; then
    is_pos_int "$CLOCK_MIN_KHZ" || { echo "invalid CLOCK_MIN_KHZ (must be positive integer): $CLOCK_MIN_KHZ" >&2; exit 1; }
    min_khz="$CLOCK_MIN_KHZ"
else
    if ! is_pos_int "$MIN_PCT" || (( MIN_PCT > 100 )); then
        echo "invalid CLOCK_MIN_PCT (must be 1..100): $MIN_PCT" >&2
        exit 1
    fi
    min_khz=$(( max_freq * MIN_PCT / 100 ))
fi

best_fast_avg_khz() {
    local best=0 best_policy='none' p v
    for p in "${fast_policies[@]}"; do
        # On GB10 arm64 AMU, cpuinfo_avg_freq exists only on the highest-tier
        # policies (NotFound on the 2.8 GHz policies), can return EAGAIN on
        # deeply idle CPUs, and intermittently hangs talosctl read both idle
        # and under load. Treat empty/failed/timed-out reads as unavailable
        # samples, and stop as soon as any fast policy clears min_khz.
        v="$(read_sysfs "${CPUFREQ_ROOT}/${p}/cpuinfo_avg_freq" || true)"
        [[ -n "$v" ]] || continue
        if ! is_uint "$v"; then
            printf 'invalid cpuinfo_avg_freq for %s on %s: %s\n' "$p" "$NODE_NAME" "$v" >&2
            return 1
        fi
        if (( v > best )); then
            best="$v"
            best_policy="$p"
        fi
        if (( best >= min_khz )); then
            break
        fi
    done
    printf '%s %s\n' "$best" "$best_policy"
}

best_pair="$(best_fast_avg_khz)"
read -r observed_khz observed_policy <<<"$best_pair"
if (( observed_khz >= min_khz )); then
    printf '  %s: cppc_cpufreq active; delivered %s kHz on %s (min %s kHz, max %s kHz; no probe load needed)\n' \
        "$NODE_NAME" "$observed_khz" "$observed_policy" "$min_khz" "$max_freq"
    exit 0
fi

# Resolve a cached arm64 shell image already running on this node so rollouts
# never pull an unpinned external image.
probe_image="${CLOCK_PROBE_IMAGE:-}"
if [[ -z "$probe_image" ]]; then
    probe_image="$(kubectl -n kube-system get pods \
        -l app.kubernetes.io/name=cni-ready-untaint \
        --field-selector "spec.nodeName=${NODE_NAME}" \
        -o json \
        | jq -r '[.items[] | select(.status.phase == "Running") | .spec.containers[0].image] | first // ""')"
fi
if [[ -z "$probe_image" ]]; then
    printf 'could not find a Running cni-ready-untaint pod on %s to reuse its image (set CLOCK_PROBE_IMAGE to override)\n' "$NODE_NAME" >&2
    exit 1
fi

# Count slower online CPUs from affected_cpus so shared-policy SoCs spawn
# enough fallback workers when taskset is absent (unset in Alpine BusyBox),
# ensuring at least one highest-tier core is saturated regardless of placement.
slow_cpu_count=0
for p in ${slow_policies[@]+"${slow_policies[@]}"}; do
    cpus_str="$(read_sysfs_line "${CPUFREQ_ROOT}/${p}/affected_cpus" || true)"
    if [[ -z "$cpus_str" ]]; then
        printf 'unreadable affected_cpus for %s on %s\n' "$p" "$NODE_NAME" >&2
        exit 1
    fi
    read -ra p_cpus <<<"$cpus_str"
    slow_cpu_count=$(( slow_cpu_count + ${#p_cpus[@]} ))
done

fast_cpus_str="$(read_sysfs_line "${CPUFREQ_ROOT}/${fast_policies[0]}/affected_cpus" || true)"
if [[ -z "$fast_cpus_str" ]]; then
    printf 'unreadable affected_cpus for %s on %s\n' "${fast_policies[0]}" "$NODE_NAME" >&2
    exit 1
fi
read -ra first_fast_cpus <<<"$fast_cpus_str"
target_cpu="${first_fast_cpus[0]}"
is_uint "$target_cpu" || { printf 'invalid target CPU from %s/affected_cpus: %s\n' "${fast_policies[0]}" "$fast_cpus_str" >&2; exit 1; }

if (( slow_cpu_count > 0 )); then
    spin_workers=$(( slow_cpu_count + 1 ))
else
    spin_workers=2
fi

safe_node="${NODE_NAME//[^a-z0-9-]/-}"
safe_node="${safe_node:0:32}"
safe_node="${safe_node%-}"
probe_pod="arm64-clock-check-${safe_node}-$$"
probe_created=0
# shellcheck disable=SC2329 # Invoked via trap EXIT below.
cleanup() {
    if (( probe_created == 1 )); then
        kubectl -n "$PROBE_NS" delete pod "$probe_pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

printf '  %s: initial delivered %s kHz on %s (< %s kHz); spinning brief load probe %s/%s...\n' \
    "$NODE_NAME" "$observed_khz" "$observed_policy" "$min_khz" "$PROBE_NS" "$probe_pod"

# shellcheck disable=SC2016 # Variables expand inside the probe container shell.
probe_script='set -eu
target_cpu="$1"
spin_workers="$2"
spin_secs="$3"
pids=""
if command -v taskset >/dev/null 2>&1; then
    taskset -c "$target_cpu" sh -c "while :; do :; done" &
    pids="$!"
else
    i=0
    while [ "$i" -lt "$spin_workers" ]; do
        sh -c "while :; do :; done" &
        pids="$pids $!"
        i=$((i + 1))
    done
fi
trap "kill $pids 2>/dev/null || true" EXIT TERM INT
sleep "$spin_secs"'

jq -nc \
    --arg name "$probe_pod" \
    --arg ns "$PROBE_NS" \
    --arg node "$NODE_NAME" \
    --arg image "$probe_image" \
    --arg script "$probe_script" \
    --arg target_cpu "$target_cpu" \
    --arg spin_workers "$spin_workers" \
    --arg spin_secs "$SPIN_SECS" \
    --argjson deadline "$ACTIVE_DEADLINE_SECS" \
    '{
      apiVersion: "v1",
      kind: "Pod",
      metadata: {
        name: $name,
        namespace: $ns,
        labels: {"app.kubernetes.io/name": "arm64-clock-check"}
      },
      spec: {
        restartPolicy: "Never",
        activeDeadlineSeconds: $deadline,
        automountServiceAccountToken: false,
        nodeSelector: {"kubernetes.io/hostname": $node},
        tolerations: [{operator: "Exists"}],
        securityContext: {
          runAsNonRoot: true,
          runAsUser: 65534,
          runAsGroup: 65534,
          seccompProfile: {type: "RuntimeDefault"}
        },
        containers: [{
          name: "spin",
          image: $image,
          imagePullPolicy: "IfNotPresent",
          command: ["/bin/sh", "-c", $script, "--", $target_cpu, $spin_workers, $spin_secs],
          resources: {
            requests: {memory: "16Mi"},
            limits: {memory: "32Mi"}
          },
          securityContext: {
            allowPrivilegeEscalation: false,
            readOnlyRootFilesystem: true,
            capabilities: {drop: ["ALL"]}
          }
        }]
      }
    }' | kubectl create -f - >/dev/null
probe_created=1

if ! kubectl -n "$PROBE_NS" wait --for=jsonpath='{.status.phase}'=Running "pod/${probe_pod}" --timeout="${POD_WAIT_SECS}s" >/dev/null; then
    echo "arm64 clock probe pod ${PROBE_NS}/${probe_pod} did not reach Running on ${NODE_NAME}" >&2
    exit 1
fi

peak_khz="$observed_khz"
peak_policy="$observed_policy"
for (( sample = 1; sample <= SAMPLE_COUNT; sample++ )); do
    sleep "$SAMPLE_INTERVAL"
    best_pair="$(best_fast_avg_khz)"
    read -r cur_khz cur_policy <<<"$best_pair"
    if (( cur_khz > peak_khz )); then
        peak_khz="$cur_khz"
        peak_policy="$cur_policy"
    fi
    if (( peak_khz >= min_khz )); then
        printf '  %s: cppc_cpufreq active; delivered %s kHz on %s under load (min %s kHz, max %s kHz)\n' \
            "$NODE_NAME" "$peak_khz" "$peak_policy" "$min_khz" "$max_freq"
        exit 0
    fi
done

if [[ "$peak_policy" == none ]]; then
    printf 'FAIL: %s reported no readable cpuinfo_avg_freq sample across %s under load\n' \
        "$NODE_NAME" "${fast_policies[*]}" >&2
    exit 1
fi
requested_khz="$(read_sysfs "${CPUFREQ_ROOT}/${peak_policy}/scaling_cur_freq" || echo 'unknown')"
printf 'FAIL: %s delivered clock under load peaked at %s kHz on %s (min %s kHz, %s%% of %s kHz max; scaling_cur_freq=%s kHz — check ACPI CPPC Enable patch)\n' \
    "$NODE_NAME" "$peak_khz" "$peak_policy" "$min_khz" "$MIN_PCT" "$max_freq" "$requested_khz" >&2
exit 1
