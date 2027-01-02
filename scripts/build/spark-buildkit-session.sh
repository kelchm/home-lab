#!/usr/bin/env bash
# Launch a scale-to-zero Kueue-queued BuildKit session Job on k8s-prod-spark-1
# in the build-jobs namespace (#2195), wait for admission and readiness,
# port-forward 127.0.0.1:<port> -> pod:1234 for docker buildx, and clean up the
# Job on exit/SIGINT.
#
# Use --dry-run to render the ConfigMap + Job manifest cleanly without touching
# any Kubernetes cluster.

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly ROOT_DIR
readonly TEMPLATE_PATH="${ROOT_DIR}/sparks/build/spark-buildkit-session-template.yaml"

NAMESPACE="build-jobs"
QUEUE_NAME="spark"
LOCAL_PORT="1234"
IDLE_TIMEOUT="900"
ACTIVE_DEADLINE="7200"
WAIT_TIMEOUT="30m"
SESSION_NAME=""
S3_DIRECT="0"
KEEP_JOB="0"
DRY_RUN="0"
EXEC_CMD=()

CLEANUP_JOB_NAME=""
SESSION_OWNER_TOKEN=""
JOB_CREATED="0"
JOB_UID=""
PF_PID=""
PF_LOG=""

function usage() {
    cat <<'EOF'
Usage: spark-buildkit-session.sh [options] [-- command [args...]]

Launch an ephemeral, Kueue-queued rootless BuildKit session Job in build-jobs
(24Gi Burstable memory in the spark queue; requires the #2195 build-jobs
namespace and LocalQueue/spark), wait for Ready, and forward 127.0.0.1:<port>
to buildkitd's loopback TCP listener inside the pod.

Options:
  --name <name>              Job name (default: spark-buildkit-session-<utc>-<pid>)
  --namespace <ns>           Target namespace (default: build-jobs)
  --queue <queue>            Kueue LocalQueue name (default: spark)
  --port <port>              Local TCP port to forward to 1234 (default: 1234)
  --idle-timeout <seconds>   In-pod idle watchdog timeout in seconds (default: 900)
  --active-deadline <secs>   Job activeDeadlineSeconds hard cap (default: 7200)
  --wait-timeout <duration>  Max wait for Kueue admission and Ready (default: 30m)
  --s3-direct                Add storage.home.kelch.io/s3-direct="true" pod label
  --keep-job                 Do not delete the Job on exit (idle watchdog still exits it)
  --dry-run                  Render the ConfigMap + Job YAML to stdout and exit
  -h, --help                 Show this help text

Examples:
  # Inspect the rendered manifest offline:
  scripts/build/spark-buildkit-session.sh --dry-run

  # Start an interactive session and keep it open until Ctrl-C (or idle timeout):
  scripts/build/spark-buildkit-session.sh

  # Point docker buildx at the forwarded loopback endpoint (create once):
  docker buildx create --name spark-ephemeral --driver remote tcp://127.0.0.1:1234
  docker buildx build --builder spark-ephemeral ...

  # One-shot wrapper mode (runs command, then tears down the Job automatically):
  scripts/build/spark-buildkit-session.sh -- docker buildx build --builder spark-ephemeral .
EOF
}

function die() {
    echo "spark-buildkit-session: $*" >&2
    exit 1
}

function validate_dns_label() {
    local field="$1"
    local value="$2"
    if [[ ! "${value}" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]]; then
        die "invalid ${field} '${value}': must be a valid DNS-1123 label (lowercase alphanumeric and hyphens, <= 63 chars)"
    fi
}

function validate_positive_int() {
    local field="$1"
    local value="$2"
    if [[ ! "${value}" =~ ^[1-9][0-9]*$ ]]; then
        die "invalid ${field} '${value}': must be a positive integer"
    fi
}

function parse_duration_seconds() {
    local value="$1"
    if [[ "${value}" =~ ^([1-9][0-9]*)s$ ]]; then
        echo "${BASH_REMATCH[1]}"
    elif [[ "${value}" =~ ^([1-9][0-9]*)m$ ]]; then
        echo "$((BASH_REMATCH[1] * 60))"
    elif [[ "${value}" =~ ^([1-9][0-9]*)h$ ]]; then
        echo "$((BASH_REMATCH[1] * 3600))"
    else
        die "invalid --wait-timeout '${value}': use a positive Kubernetes duration such as 600s, 30m, or 1h"
    fi
}

function generate_owner_token() {
    local rand_hex=""
    if [[ -r /dev/urandom ]] && command -v od >/dev/null 2>&1; then
        rand_hex="$(od -An -N8 -tx1 /dev/urandom | tr -dc '0-9a-f')"
    fi
    if [[ -z "${rand_hex}" ]]; then
        rand_hex="$(printf '%04x%04x' "${RANDOM:-0}" "${RANDOM:-0}")"
    fi
    printf '%s-%s-%s\n' "$(date -u +%Y%m%d%H%M%S)" "$$" "${rand_hex}"
}

function parse_args() {
    while (($# > 0)); do
        case "$1" in
            --name)
                (($# >= 2)) || die "--name requires a value"
                SESSION_NAME="$2"
                shift 2
                ;;
            --namespace)
                (($# >= 2)) || die "--namespace requires a value"
                NAMESPACE="$2"
                shift 2
                ;;
            --queue)
                (($# >= 2)) || die "--queue requires a value"
                QUEUE_NAME="$2"
                shift 2
                ;;
            --port)
                (($# >= 2)) || die "--port requires a value"
                LOCAL_PORT="$2"
                shift 2
                ;;
            --idle-timeout)
                (($# >= 2)) || die "--idle-timeout requires a value"
                IDLE_TIMEOUT="$2"
                shift 2
                ;;
            --active-deadline)
                (($# >= 2)) || die "--active-deadline requires a value"
                ACTIVE_DEADLINE="$2"
                shift 2
                ;;
            --wait-timeout)
                (($# >= 2)) || die "--wait-timeout requires a value"
                WAIT_TIMEOUT="$2"
                shift 2
                ;;
            --s3-direct)
                S3_DIRECT="1"
                shift
                ;;
            --keep-job)
                KEEP_JOB="1"
                shift
                ;;
            --dry-run)
                DRY_RUN="1"
                shift
                ;;
            -h|--help)
                usage
                exit 0
                ;;
            --)
                shift
                EXEC_CMD=("$@")
                break
                ;;
            *)
                die "unknown option: $1 (use --help for usage)"
                ;;
        esac
    done

    if [[ -z "${SESSION_NAME}" ]]; then
        SESSION_NAME="spark-buildkit-session-$(date -u +%Y%m%d%H%M%S)-$$"
    fi
    SESSION_OWNER_TOKEN="$(generate_owner_token)"

    validate_dns_label "--name" "${SESSION_NAME}"
    validate_dns_label "--namespace" "${NAMESPACE}"
    validate_dns_label "--queue" "${QUEUE_NAME}"
    validate_positive_int "--port" "${LOCAL_PORT}"
    validate_positive_int "--idle-timeout" "${IDLE_TIMEOUT}"
    validate_positive_int "--active-deadline" "${ACTIVE_DEADLINE}"

    if ((LOCAL_PORT < 1024 || LOCAL_PORT > 65535)); then
        die "invalid --port '${LOCAL_PORT}': must be between 1024 and 65535"
    fi
    if ((IDLE_TIMEOUT > ACTIVE_DEADLINE)); then
        die "--idle-timeout (${IDLE_TIMEOUT}s) must not exceed --active-deadline (${ACTIVE_DEADLINE}s)"
    fi
    if ((ACTIVE_DEADLINE > 86400)); then
        die "--active-deadline (${ACTIVE_DEADLINE}s) must not exceed 86400s (24h)"
    fi

    # Validate wait-timeout syntax upfront even in --dry-run mode.
    parse_duration_seconds "${WAIT_TIMEOUT}" >/dev/null
}

function render_manifest() {
    [[ -f "${TEMPLATE_PATH}" ]] || die "template not found: ${TEMPLATE_PATH}"
    command -v yq >/dev/null 2>&1 || die "yq is required to render ${TEMPLATE_PATH}"

    SESSION_NAME="${SESSION_NAME}" \
    SESSION_OWNER_TOKEN="${SESSION_OWNER_TOKEN}" \
    NAMESPACE="${NAMESPACE}" \
    QUEUE_NAME="${QUEUE_NAME}" \
    IDLE_TIMEOUT="${IDLE_TIMEOUT}" \
    ACTIVE_DEADLINE="${ACTIVE_DEADLINE}" \
    S3_DIRECT="${S3_DIRECT}" \
    yq eval '
        (. | select(.kind == "ConfigMap") | .metadata.namespace) = strenv(NAMESPACE) |
        (. | select(.kind == "Job") | .metadata.name) = strenv(SESSION_NAME) |
        (. | select(.kind == "Job") | .metadata.namespace) = strenv(NAMESPACE) |
        (. | select(.kind == "Job") | .metadata.labels["kueue.x-k8s.io/queue-name"]) = strenv(QUEUE_NAME) |
        (. | select(.kind == "Job") | .metadata.labels["build.home.kelch.io/session"]) = strenv(SESSION_NAME) |
        (. | select(.kind == "Job") | .metadata.labels["build.home.kelch.io/session-owner"]) = strenv(SESSION_OWNER_TOKEN) |
        (. | select(.kind == "Job") | .spec.activeDeadlineSeconds) = (env(ACTIVE_DEADLINE) | tonumber) |
        (. | select(.kind == "Job") | .spec.template.metadata.labels["build.home.kelch.io/session"]) = strenv(SESSION_NAME) |
        (. | select(.kind == "Job") | .spec.template.spec.containers[] | select(.name == "buildkit") | .env[] | select(.name == "IDLE_TIMEOUT_SECONDS") | .value) = strenv(IDLE_TIMEOUT) |
        (select(.kind == "Job" and env(S3_DIRECT) == 1) | .spec.template.metadata.labels["storage.home.kelch.io/s3-direct"]) = "true"
    ' "${TEMPLATE_PATH}"
}

function render_resource() {
    local kind="$1"
    render_manifest | RESOURCE_KIND="${kind}" yq eval 'select(.kind == strenv(RESOURCE_KIND))' -
}

function cleanup() {
    local exit_code=$?
    trap - EXIT INT TERM

    if [[ -n "${PF_PID}" ]] && kill -0 "${PF_PID}" 2>/dev/null; then
        kill "${PF_PID}" 2>/dev/null || true
        wait "${PF_PID}" 2>/dev/null || true
    fi

    if [[ -n "${PF_LOG}" && -f "${PF_LOG}" ]]; then
        rm -f "${PF_LOG}"
    fi

    if [[ -n "${CLEANUP_JOB_NAME}" && "${KEEP_JOB}" == "0" ]]; then
        local current_owner=""
        if current_owner="$(kubectl -n "${NAMESPACE}" get job "${CLEANUP_JOB_NAME}" \
            -o jsonpath='{.metadata.labels.build\.home\.kelch\.io/session-owner}' 2>/dev/null)"; then
            if [[ -n "${SESSION_OWNER_TOKEN}" && "${current_owner}" == "${SESSION_OWNER_TOKEN}" ]]; then
                echo "spark-buildkit-session: releasing job ${NAMESPACE}/${CLEANUP_JOB_NAME}..." >&2
                if ! kubectl -n "${NAMESPACE}" delete job "${CLEANUP_JOB_NAME}" \
                    --ignore-not-found \
                    --cascade=background \
                    --wait=false >/dev/null; then
                    echo "spark-buildkit-session: warning: failed to delete job ${NAMESPACE}/${CLEANUP_JOB_NAME}; delete it manually with: kubectl -n ${NAMESPACE} delete job ${CLEANUP_JOB_NAME}" >&2
                fi
            else
                echo "spark-buildkit-session: skipping cleanup of job ${NAMESPACE}/${CLEANUP_JOB_NAME}: not owned by this session" >&2
            fi
        elif [[ "${JOB_CREATED}" == "1" ]]; then
            echo "spark-buildkit-session: warning: unable to verify ownership of job ${NAMESPACE}/${CLEANUP_JOB_NAME}; delete it manually if still present: kubectl -n ${NAMESPACE} delete job ${CLEANUP_JOB_NAME}" >&2
        fi
    fi

    exit "${exit_code}"
}

function ensure_local_port_free() {
    local port="$1"
    if (exec 3<>"/dev/tcp/127.0.0.1/${port}" && exec 3>&- 3<&-) 2>/dev/null; then
        die "local port 127.0.0.1:${port} is already bound; stop the existing listener or pass --port <port>"
    fi
}

function wait_for_session_pod() {
    local deadline="$1"
    local reported_queued="0"
    local pod_name=""

    while (($(date +%s) < deadline)); do
        local failed
        failed="$(kubectl -n "${NAMESPACE}" get job "${SESSION_NAME}" -o jsonpath='{.status.failed}' 2>/dev/null || true)"
        if [[ -n "${failed}" && "${failed}" != "0" ]]; then
            die "job ${NAMESPACE}/${SESSION_NAME} failed before a Ready pod appeared; inspect with: kubectl -n ${NAMESPACE} describe job/${SESSION_NAME}"
        fi

        local failed_cond
        failed_cond="$(kubectl -n "${NAMESPACE}" get job "${SESSION_NAME}" \
            -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}' 2>/dev/null || true)"
        if [[ "${failed_cond}" == "True" ]]; then
            local failed_msg
            failed_msg="$(kubectl -n "${NAMESPACE}" get job "${SESSION_NAME}" \
                -o jsonpath='{.status.conditions[?(@.type=="Failed")].message}' 2>/dev/null || true)"
            die "job ${NAMESPACE}/${SESSION_NAME} failed (${failed_msg}); inspect with: kubectl -n ${NAMESPACE} describe job/${SESSION_NAME}"
        fi

        # Fail fast if PSA, ValidatingAdmissionPolicy, LimitRange, or quota
        # rejects Pod creation instead of waiting the full --wait-timeout.
        # Filter by Job UID when known so reusing --name within Kubernetes's
        # 1h event retention window never trips on a stale FailedCreate event.
        local event_selector="involvedObject.kind=Job,involvedObject.name=${SESSION_NAME},reason=FailedCreate"
        if [[ -n "${JOB_UID}" ]]; then
            event_selector="involvedObject.kind=Job,involvedObject.uid=${JOB_UID},reason=FailedCreate"
        fi
        local failed_create
        failed_create="$(kubectl -n "${NAMESPACE}" get events \
            --field-selector "${event_selector}" \
            -o jsonpath='{.items[-1].message}' 2>/dev/null || true)"
        if [[ -n "${failed_create}" ]]; then
            die "pod creation for job ${NAMESPACE}/${SESSION_NAME} was rejected (FailedCreate): ${failed_create}"
        fi

        pod_name="$(kubectl -n "${NAMESPACE}" get pods \
            -l "job-name=${SESSION_NAME}" \
            -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
        if [[ -n "${pod_name}" ]]; then
            echo "${pod_name}"
            return 0
        fi

        local suspended
        suspended="$(kubectl -n "${NAMESPACE}" get job "${SESSION_NAME}" -o jsonpath='{.spec.suspend}' 2>/dev/null || true)"
        if [[ "${suspended}" == "true" && "${reported_queued}" == "0" ]]; then
            echo "spark-buildkit-session: job ${NAMESPACE}/${SESSION_NAME} is queued in LocalQueue/${QUEUE_NAME}; waiting for Spark headroom..." >&2
            reported_queued="1"
        fi
        sleep 2
    done

    die "timed out after ${WAIT_TIMEOUT} waiting for Kueue admission of job ${NAMESPACE}/${SESSION_NAME}"
}

function wait_for_pod_ready() {
    local pod_name="$1"
    local deadline="$2"
    local reported_unschedulable="0"

    while (($(date +%s) < deadline)); do
        local ready_status
        ready_status="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
            -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)"
        if [[ "${ready_status}" == "True" ]]; then
            return 0
        fi

        local phase
        phase="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
            -o jsonpath='{.status.phase}' 2>/dev/null || true)"
        if [[ "${phase}" == "Failed" || "${phase}" == "Succeeded" ]]; then
            local phase_msg
            phase_msg="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
                -o jsonpath='{.status.reason}: {.status.message}' 2>/dev/null || true)"
            die "pod ${NAMESPACE}/${pod_name} entered terminal phase ${phase} before Ready (${phase_msg}); inspect with: kubectl -n ${NAMESPACE} describe pod/${pod_name}"
        fi

        local waiting_statuses
        waiting_statuses="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
            -o jsonpath='{range .status.initContainerStatuses[*]}{.name}{"\t"}{.state.waiting.reason}{"\t"}{.state.waiting.message}{"\n"}{end}{range .status.containerStatuses[*]}{.name}{"\t"}{.state.waiting.reason}{"\t"}{.state.waiting.message}{"\n"}{end}' 2>/dev/null || true)"
        if [[ -n "${waiting_statuses}" ]]; then
            local cname wreason wmsg
            while IFS=$'\t' read -r cname wreason wmsg; do
                case "${wreason}" in
                    ErrImagePull|ImagePullBackOff|CreateContainerConfigError|CreateContainerError|InvalidImageName|CrashLoopBackOff|RunContainerError)
                        die "pod ${NAMESPACE}/${pod_name} container '${cname}' failed (${wreason}): ${wmsg}"
                        ;;
                esac
            done <<< "${waiting_statuses}"
        fi

        local sched_reason
        sched_reason="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
            -o jsonpath='{.status.conditions[?(@.type=="PodScheduled")].reason}' 2>/dev/null || true)"
        if [[ "${sched_reason}" == "Unschedulable" && "${reported_unschedulable}" == "0" ]]; then
            local sched_msg
            sched_msg="$(kubectl -n "${NAMESPACE}" get pod "${pod_name}" \
                -o jsonpath='{.status.conditions[?(@.type=="PodScheduled")].message}' 2>/dev/null || true)"
            echo "spark-buildkit-session: pod ${NAMESPACE}/${pod_name} is Unschedulable: ${sched_msg}" >&2
            reported_unschedulable="1"
        fi

        sleep 2
    done

    die "timed out after ${WAIT_TIMEOUT} waiting for pod ${NAMESPACE}/${pod_name} Ready"
}

function wait_for_local_port() {
    local port="$1"
    local tries=30
    local i
    for ((i = 0; i < tries; i++)); do
        if ! kill -0 "${PF_PID}" 2>/dev/null; then
            local pf_err=""
            if [[ -n "${PF_LOG}" && -s "${PF_LOG}" ]]; then
                pf_err=": $(tr '\n' ' ' < "${PF_LOG}")"
            fi
            die "kubectl port-forward exited unexpectedly${pf_err}"
        fi
        if (exec 3<>"/dev/tcp/127.0.0.1/${port}" && exec 3>&- 3<&-) 2>/dev/null; then
            sleep 0.2
            if ! kill -0 "${PF_PID}" 2>/dev/null; then
                local pf_err=""
                if [[ -n "${PF_LOG}" && -s "${PF_LOG}" ]]; then
                    pf_err=": $(tr '\n' ' ' < "${PF_LOG}")"
                fi
                die "kubectl port-forward exited after local port 127.0.0.1:${port} responded${pf_err}"
            fi
            return 0
        fi
        sleep 0.25
    done
    die "timed out waiting for local port-forward 127.0.0.1:${port}"
}

function main() {
    parse_args "$@"

    if [[ "${DRY_RUN}" == "1" ]]; then
        render_manifest
        return 0
    fi

    command -v kubectl >/dev/null 2>&1 || die "kubectl is required"

    ensure_local_port_free "${LOCAL_PORT}"

    local wait_secs
    wait_secs="$(parse_duration_seconds "${WAIT_TIMEOUT}")"
    local deadline=$(($(date +%s) + wait_secs))

    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap cleanup EXIT

    echo "spark-buildkit-session: applying shared configmap ${NAMESPACE}/spark-buildkit-config..." >&2
    render_resource ConfigMap | kubectl apply -f - >/dev/null

    # Register cleanup target before kubectl create so Ctrl-C mid-create never
    # leaks an orphaned Job holding 24Gi in Kueue. Cleanup verifies the
    # per-invocation build.home.kelch.io/session-owner label before deleting so
    # a colliding --name can never delete a pre-existing Job.
    CLEANUP_JOB_NAME="${SESSION_NAME}"

    echo "spark-buildkit-session: creating job ${NAMESPACE}/${SESSION_NAME} in queue '${QUEUE_NAME}'..." >&2
    JOB_UID="$(render_resource Job | kubectl create -f - -o jsonpath='{.metadata.uid}')"
    JOB_CREATED="1"

    local pod_name
    pod_name="$(wait_for_session_pod "${deadline}")"
    echo "spark-buildkit-session: admitted as pod ${NAMESPACE}/${pod_name}; waiting for buildkitd Ready..." >&2

    wait_for_pod_ready "${pod_name}" "${deadline}"

    ensure_local_port_free "${LOCAL_PORT}"

    PF_LOG="$(mktemp)"
    kubectl -n "${NAMESPACE}" port-forward \
        --address 127.0.0.1 \
        "pod/${pod_name}" \
        "${LOCAL_PORT}:1234" >"${PF_LOG}" 2>&1 &
    PF_PID=$!

    wait_for_local_port "${LOCAL_PORT}"

    echo "spark-buildkit-session: ready on tcp://127.0.0.1:${LOCAL_PORT} -> ${NAMESPACE}/${pod_name}:1234 (idle timeout: ${IDLE_TIMEOUT}s, deadline: ${ACTIVE_DEADLINE}s)" >&2

    if ((${#EXEC_CMD[@]} > 0)); then
        "${EXEC_CMD[@]}"
        return $?
    fi

    cat >&2 <<EOF
spark-buildkit-session: point docker buildx at tcp://127.0.0.1:${LOCAL_PORT}:
  docker buildx create --name spark-ephemeral --driver remote tcp://127.0.0.1:${LOCAL_PORT}
  docker buildx build --builder spark-ephemeral ...
spark-buildkit-session: press Ctrl-C to end the session and release 24Gi back to Kueue.
EOF

    wait "${PF_PID}"
}

main "$@"
