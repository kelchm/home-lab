#!/usr/bin/env bash
# Launch a scale-to-zero Kueue-queued BuildKit session Job on k8s-prod-spark-1,
# wait for admission and readiness, port-forward 127.0.0.1:<port> -> pod:1234
# for docker buildx, and clean up the Job on exit/SIGINT.
#
# Use --dry-run to render the ConfigMap + Job manifest cleanly without touching
# any Kubernetes cluster.

set -o errexit
set -o nounset
set -o pipefail

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly TEMPLATE_PATH="${ROOT_DIR}/sparks/build/spark-buildkit-session-template.yaml"

NAMESPACE="compute"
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

JOB_CREATED="0"
PF_PID=""

function usage() {
    cat <<'EOF'
Usage: spark-buildkit-session.sh [options] [-- command [args...]]

Launch an ephemeral, Kueue-queued rootless BuildKit session Job in compute
(24Gi Burstable memory in the spark queue), wait for Ready, and forward
127.0.0.1:<port> to buildkitd's loopback TCP listener inside the pod.

Options:
  --name <name>              Job name (default: spark-buildkit-session-<utc>-<pid>)
  --namespace <ns>           Target namespace (default: compute)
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
        (. | select(.kind == "Job") | .spec.activeDeadlineSeconds) = (env(ACTIVE_DEADLINE) | tonumber) |
        (. | select(.kind == "Job") | .spec.template.metadata.labels["build.home.kelch.io/session"]) = strenv(SESSION_NAME) |
        (. | select(.kind == "Job") | .spec.template.spec.containers[] | select(.name == "buildkit") | .env[] | select(.name == "IDLE_TIMEOUT_SECONDS") | .value) = strenv(IDLE_TIMEOUT) |
        (select(.kind == "Job" and env(S3_DIRECT) == 1) | .spec.template.metadata.labels["storage.home.kelch.io/s3-direct"]) = "true"
    ' "${TEMPLATE_PATH}"
}

function cleanup() {
    local exit_code=$?
    trap - EXIT INT TERM

    if [[ -n "${PF_PID}" ]] && kill -0 "${PF_PID}" 2>/dev/null; then
        kill "${PF_PID}" 2>/dev/null || true
        wait "${PF_PID}" 2>/dev/null || true
    fi

    if [[ "${JOB_CREATED}" == "1" && "${KEEP_JOB}" == "0" ]]; then
        echo "spark-buildkit-session: releasing job ${NAMESPACE}/${SESSION_NAME}..." >&2
        kubectl -n "${NAMESPACE}" delete job "${SESSION_NAME}" \
            --ignore-not-found \
            --propagation-policy=Background \
            --wait=false >/dev/null 2>&1 || true
    fi

    exit "${exit_code}"
}

function wait_for_session_pod() {
    local timeout_secs="$1"
    local deadline=$(($(date +%s) + timeout_secs))
    local reported_queued="0"
    local pod_name=""

    while (($(date +%s) < deadline)); do
        local failed
        failed="$(kubectl -n "${NAMESPACE}" get job "${SESSION_NAME}" -o jsonpath='{.status.failed}' 2>/dev/null || true)"
        if [[ -n "${failed}" && "${failed}" != "0" ]]; then
            die "job ${NAMESPACE}/${SESSION_NAME} failed before a Ready pod appeared; inspect with: kubectl -n ${NAMESPACE} describe job/${SESSION_NAME}"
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

function wait_for_local_port() {
    local port="$1"
    local tries=30
    local i
    for ((i = 0; i < tries; i++)); do
        if ! kill -0 "${PF_PID}" 2>/dev/null; then
            die "kubectl port-forward exited unexpectedly"
        fi
        if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
            exec 3>&-
            exec 3<&-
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

    local wait_secs
    wait_secs="$(parse_duration_seconds "${WAIT_TIMEOUT}")"

    trap cleanup EXIT INT TERM

    echo "spark-buildkit-session: submitting job ${NAMESPACE}/${SESSION_NAME} to queue '${QUEUE_NAME}'..." >&2
    render_manifest | kubectl apply -f - >/dev/null
    JOB_CREATED="1"

    local pod_name
    pod_name="$(wait_for_session_pod "${wait_secs}")"
    echo "spark-buildkit-session: admitted as pod ${NAMESPACE}/${pod_name}; waiting for buildkitd Ready..." >&2

    kubectl -n "${NAMESPACE}" wait \
        --for=condition=Ready \
        "pod/${pod_name}" \
        --timeout="${WAIT_TIMEOUT}" >/dev/null

    kubectl -n "${NAMESPACE}" port-forward \
        --address 127.0.0.1 \
        "pod/${pod_name}" \
        "${LOCAL_PORT}:1234" >/dev/null 2>&1 &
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
