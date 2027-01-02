#!/usr/bin/env bash
# Offline validation suite for sparks/build/ templates and scripts/build/spark-buildkit-session.sh:
# - Validates every template and --dry-run render with kubeconform -strict against
#   Kubernetes 1.36.0 schemas (zero skipped schemas).
# - Asserts namespace: build-jobs (#2195), --cascade=background (no invalid
#   --propagation-policy flag), non-empty BUILD_CONTEXT_URL on batch BuildKit,
#   and zero pgrep usage across templates and wrapper script.
# - Asserts zero violations against compute's Phase 1 LimitRange (64Mi-112Gi Pod
#   memory, <= 100Gi Pod ephemeral-storage) and admission guardrails (no Guaranteed
#   QoS / no limits.cpu, honest requests/limits, activeDeadlineSeconds,
#   compute-interactive PriorityClass, Kueue queue label, single-writer cache
#   anti-affinity, digest-pinned image parity, and 3-tier buildkitd.toml GC parity).
# - Exercises negative CLI validation paths in spark-buildkit-session.sh offline.

set -o errexit
set -o nounset
set -o pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly ROOT_DIR
readonly BUILD_TEMPLATES_DIR="${ROOT_DIR}/sparks/build"
readonly SESSION_SCRIPT="${ROOT_DIR}/scripts/build/spark-buildkit-session.sh"
readonly LEGACY_STS="${ROOT_DIR}/kubernetes/apps/build/spark-builder/app/statefulset.yaml"
readonly LEGACY_BUILDKITD="${ROOT_DIR}/kubernetes/apps/build/spark-builder/app/buildkitd.toml"
readonly COMPUTE_LIMITRANGE="${ROOT_DIR}/kubernetes/apps/compute/guardrails/app/limitrange.yaml"
readonly K8S_VERSION="${KUBECONFORM_KUBERNETES_VERSION:-1.36.0}"
readonly SCHEMA_DIR="${KUBECONFORM_SCHEMA_DIR:-${TMPDIR:-/tmp}/kubeconform-schemas}"

function expect_fail() {
    local description="$1"
    shift
    if "$@" >/dev/null 2>&1; then
        echo "FAIL: expected failure (${description}), but command succeeded: $*" >&2
        exit 1
    fi
}

function main() {
    "${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh" "${K8S_VERSION}" "${SCHEMA_DIR}"

    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir:-}"' EXIT

    local templates=(
        "${BUILD_TEMPLATES_DIR}/buildkit-job-template.yaml"
        "${BUILD_TEMPLATES_DIR}/spark-buildkit-session-template.yaml"
        "${BUILD_TEMPLATES_DIR}/spark-nix-session-template.yaml"
    )

    # 1. Strict schema validation on all static templates (zero skipped schemas).
    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${templates[@]}"

    # 2. Exercise spark-buildkit-session.sh --dry-run (default and customized)
    #    and validate every rendered resource strictly with kubeconform.
    "${SESSION_SCRIPT}" --dry-run > "${tmpdir}/session-default.yaml"
    "${SESSION_SCRIPT}" \
        --dry-run \
        --name test-bk-session \
        --namespace build-jobs \
        --queue spark \
        --port 1235 \
        --idle-timeout 600 \
        --active-deadline 3600 \
        --s3-direct \
        > "${tmpdir}/session-custom.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${tmpdir}/session-default.yaml" \
        "${tmpdir}/session-custom.yaml"

    # 3. Verify CLI argument guards reject invalid inputs offline.
    expect_fail "zero idle-timeout" "${SESSION_SCRIPT}" --dry-run --idle-timeout 0
    expect_fail "idle-timeout > active-deadline" "${SESSION_SCRIPT}" --dry-run --idle-timeout 4000 --active-deadline 3600
    expect_fail "active-deadline > 24h" "${SESSION_SCRIPT}" --dry-run --active-deadline 90000
    expect_fail "invalid DNS name" "${SESSION_SCRIPT}" --dry-run --name Bad_Name
    expect_fail "privileged port < 1024" "${SESSION_SCRIPT}" --dry-run --port 80
    expect_fail "invalid wait-timeout" "${SESSION_SCRIPT}" --dry-run --wait-timeout forever

    # 4. Convert templates, rendered dry-runs, legacy builder, and compute
    #    LimitRange to JSON via yq so Python stdlib can verify every policy invariant.
    yq eval-all -o=json '[.]' "${BUILD_TEMPLATES_DIR}/buildkit-job-template.yaml" > "${tmpdir}/buildkit-job.json"
    yq eval-all -o=json '[.]' "${BUILD_TEMPLATES_DIR}/spark-buildkit-session-template.yaml" > "${tmpdir}/buildkit-session.json"
    yq eval-all -o=json '[.]' "${BUILD_TEMPLATES_DIR}/spark-nix-session-template.yaml" > "${tmpdir}/nix-session.json"
    yq eval-all -o=json '[.]' "${tmpdir}/session-default.yaml" > "${tmpdir}/rendered-default.json"
    yq eval-all -o=json '[.]' "${tmpdir}/session-custom.yaml" > "${tmpdir}/rendered-custom.json"
    yq eval -o=json '.' "${LEGACY_STS}" > "${tmpdir}/legacy-sts.json"
    yq eval -o=json '.' "${COMPUTE_LIMITRANGE}" > "${tmpdir}/limitrange.json"

    python3 - "${tmpdir}" "${LEGACY_BUILDKITD}" "${SESSION_SCRIPT}" "${BUILD_TEMPLATES_DIR}" <<'PY'
import json
import pathlib
import re
import sys

tmpdir = pathlib.Path(sys.argv[1])
legacy_buildkitd = pathlib.Path(sys.argv[2]).read_text().strip()
session_script_text = pathlib.Path(sys.argv[3]).read_text()
templates_dir = pathlib.Path(sys.argv[4])

# Static regression checks on wrapper script and templates.
assert "--cascade=background" in session_script_text, (
    "spark-buildkit-session.sh must use --cascade=background for kubectl delete"
)
assert "--propagation-policy" not in session_script_text, (
    "spark-buildkit-session.sh must not use invalid --propagation-policy flag"
)
assert "FailedCreate" in session_script_text, (
    "spark-buildkit-session.sh must inspect FailedCreate admission events to fail fast"
)
assert "involvedObject.uid=" in session_script_text, (
    "spark-buildkit-session.sh must scope FailedCreate event lookups by Job UID"
)
assert "render_resource ConfigMap | kubectl apply -f -" in session_script_text, (
    "spark-buildkit-session.sh must apply only the shared ConfigMap with kubectl apply"
)
assert "render_resource Job | kubectl create -f -" in session_script_text, (
    "spark-buildkit-session.sh must create the Job with kubectl create (not kubectl apply)"
)
assert "render_manifest | kubectl apply" not in session_script_text, (
    "spark-buildkit-session.sh must not submit the Job with kubectl apply"
)
assert 'build.home.kelch.io/session-owner' in session_script_text, (
    "spark-buildkit-session.sh must stamp build.home.kelch.io/session-owner on rendered Jobs"
)
assert r'build\.home\.kelch\.io/session-owner' in session_script_text, (
    "spark-buildkit-session.sh cleanup must verify build.home.kelch.io/session-owner before deleting"
)
assert "pgrep" not in session_script_text, (
    "spark-buildkit-session.sh must not depend on pgrep"
)
for tmpl_path in sorted(templates_dir.glob("*.yaml")):
    tmpl_text = tmpl_path.read_text()
    assert "pgrep" not in tmpl_text, f"{tmpl_path.name}: must not use pgrep"

BINARY_UNITS = {
    "Ki": 1024,
    "Mi": 1024 ** 2,
    "Gi": 1024 ** 3,
    "Ti": 1024 ** 4,
}
DECIMAL_UNITS = {
    "": 1,
    "m": 1e-3,
    "k": 1e3,
    "M": 1e6,
    "G": 1e9,
    "T": 1e12,
}


def parse_qty(raw):
    text = str(raw).strip()
    m = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)([A-Za-z]*)", text)
    assert m, f"unparseable quantity: {raw!r}"
    val = float(m.group(1))
    unit = m.group(2)
    if unit in BINARY_UNITS:
        return val * BINARY_UNITS[unit]
    if unit in DECIMAL_UNITS:
        return val * DECIMAL_UNITS[unit]
    raise AssertionError(f"unsupported unit in quantity: {raw!r}")


limitrange = json.loads((tmpdir / "limitrange.json").read_text())
pod_limits = [item for item in limitrange["spec"]["limits"] if item["type"] == "Pod"]
assert len(pod_limits) == 1, "expected exactly one Pod LimitRange entry in compute"
lr_min_mem = parse_qty(pod_limits[0]["min"]["memory"])
lr_max_mem = parse_qty(pod_limits[0]["max"]["memory"])
lr_max_ephem = parse_qty(pod_limits[0]["max"]["ephemeral-storage"])

legacy_sts = json.loads((tmpdir / "legacy-sts.json").read_text())
legacy_images = {
    c["name"]: c["image"]
    for c in legacy_sts["spec"]["template"]["spec"]["containers"]
}
expected_buildkit_image = legacy_images["buildkit"]
expected_nix_image = legacy_images["nix"]
assert "@sha256:" in expected_buildkit_image, "expected digest-pinned buildkit image"
assert "@sha256:" in expected_nix_image, "expected digest-pinned nix image"


def load_docs(name):
    return json.loads((tmpdir / name).read_text())


def check_pod_guardrails(job, label, expected_ns, expected_cpu, expected_mem, expect_privileged):
    meta = job["metadata"]
    spec = job["spec"]
    pod_meta = spec["template"]["metadata"]
    pod_spec = spec["template"]["spec"]

    assert meta["namespace"] == expected_ns, f"{label}: expected namespace {expected_ns}, got {meta['namespace']}"
    assert meta["labels"]["kueue.x-k8s.io/queue-name"] == "spark", f"{label}: missing Kueue queue label"
    assert spec["backoffLimit"] == 0, f"{label}: expected backoffLimit=0"
    assert spec["activeDeadlineSeconds"] > 0, f"{label}: missing positive activeDeadlineSeconds"
    assert spec["ttlSecondsAfterFinished"] > 0, f"{label}: missing positive ttlSecondsAfterFinished"
    assert pod_spec["restartPolicy"] == "Never", f"{label}: expected restartPolicy=Never"
    assert pod_spec["priorityClassName"] == "compute-interactive", f"{label}: expected priorityClassName=compute-interactive"
    assert pod_spec["automountServiceAccountToken"] is False, f"{label}: automountServiceAccountToken must be false"
    assert pod_spec["enableServiceLinks"] is False, f"{label}: enableServiceLinks must be false"
    assert pod_spec.get("runtimeClassName") != "nvidia", f"{label}: build pod must not request nvidia runtimeClassName"

    # Must not use pod-level limits.cpu or Guaranteed QoS.
    pod_res = pod_spec.get("resources") or {}
    assert "cpu" not in (pod_res.get("limits") or {}), f"{label}: pod-level limits.cpu forbidden (causes Guaranteed QoS)"

    containers = pod_spec.get("containers") or []
    init_containers = pod_spec.get("initContainers") or []
    assert containers, f"{label}: must have at least one container"

    sum_req_mem = 0.0
    sum_lim_mem = 0.0
    sum_lim_ephem = 0.0
    max_init_req_mem = 0.0
    max_init_lim_mem = 0.0
    max_init_lim_ephem = 0.0

    for is_init, group in ((False, containers), (True, init_containers)):
        for c in group:
            cname = c["name"]
            assert "@sha256:" in c["image"], f"{label}/{cname}: image must be digest-pinned"
            res = c.get("resources") or {}
            reqs = res.get("requests") or {}
            lims = res.get("limits") or {}

            # Honest requests/limits >= 64Mi and <= 112Gi per compute-pod-guardrails.
            assert "memory" in reqs, f"{label}/{cname}: missing requests.memory"
            assert "memory" in lims, f"{label}/{cname}: missing limits.memory"
            req_m = parse_qty(reqs["memory"])
            lim_m = parse_qty(lims["memory"])
            assert req_m >= lr_min_mem, f"{label}/{cname}: requests.memory below 64Mi"
            assert lim_m <= lr_max_mem, f"{label}/{cname}: limits.memory above 112Gi"
            assert req_m <= lim_m, f"{label}/{cname}: requests.memory exceeds limits.memory"

            # Never set limits.cpu so QoS stays Burstable (oom_score_adj > GLM +400).
            assert "cpu" not in lims, f"{label}/{cname}: limits.cpu must be omitted (Burstable QoS required)"
            assert "cpu" in reqs and parse_qty(reqs["cpu"]) > 0, f"{label}/{cname}: missing positive requests.cpu"

            # No GPU or InfiniBand bypass.
            assert "nvidia.com/gpu" not in reqs and "nvidia.com/gpu" not in lims, f"{label}/{cname}: unexpected GPU request"
            assert "devic.es/infiniband" not in reqs and "devic.es/infiniband" not in lims, f"{label}/{cname}: unexpected InfiniBand request"
            for env in c.get("env") or []:
                assert env.get("name") != "NVIDIA_VISIBLE_DEVICES", f"{label}/{cname}: NVIDIA_VISIBLE_DEVICES forbidden"

            # Ephemeral storage bounded within compute Pod LimitRange.
            assert "ephemeral-storage" in lims, f"{label}/{cname}: missing limits.ephemeral-storage"
            lim_e = parse_qty(lims["ephemeral-storage"])
            if is_init:
                max_init_req_mem = max(max_init_req_mem, req_m)
                max_init_lim_mem = max(max_init_lim_mem, lim_m)
                max_init_lim_ephem = max(max_init_lim_ephem, lim_e)
            else:
                sum_req_mem += req_m
                sum_lim_mem += lim_m
                sum_lim_ephem += lim_e

            sc = c.get("securityContext") or {}
            is_priv = bool(sc.get("privileged", False))
            if not expect_privileged:
                assert not is_priv, f"{label}/{cname}: privileged container forbidden"

    eff_req_mem = max(sum_req_mem, max_init_req_mem)
    eff_lim_mem = max(sum_lim_mem, max_init_lim_mem)
    eff_lim_ephem = max(sum_lim_ephem, max_init_lim_ephem)
    assert lr_min_mem <= eff_req_mem <= lr_max_mem, f"{label}: effective Pod memory request out of LimitRange bounds"
    assert lr_min_mem <= eff_lim_mem <= lr_max_mem, f"{label}: effective Pod memory limit out of LimitRange bounds"
    assert eff_lim_ephem <= lr_max_ephem, f"{label}: effective Pod ephemeral-storage exceeds LimitRange max"

    main_res = containers[0]["resources"]
    assert parse_qty(main_res["requests"]["cpu"]) == parse_qty(expected_cpu), f"{label}: unexpected main requests.cpu"
    assert parse_qty(main_res["requests"]["memory"]) == parse_qty(expected_mem), f"{label}: unexpected main requests.memory"
    assert parse_qty(main_res["limits"]["memory"]) == parse_qty(expected_mem), f"{label}: unexpected main limits.memory"

    # Anti-affinity must serialize single-writer access against same cache-lock and legacy spark-builder.
    terms = pod_spec["affinity"]["podAntiAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
    lock_label = pod_meta["labels"]["build.home.kelch.io/cache-lock"]
    has_self_lock = any(
        t.get("topologyKey") == "kubernetes.io/hostname"
        and (t.get("labelSelector") or {}).get("matchLabels", {}).get("build.home.kelch.io/cache-lock") == lock_label
        for t in terms
    )
    has_legacy_lock = any(
        t.get("topologyKey") == "kubernetes.io/hostname"
        and (t.get("labelSelector") or {}).get("matchLabels", {}).get("app.kubernetes.io/name") == "spark-builder"
        and "build" in (t.get("namespaces") or [])
        for t in terms
    )
    assert has_self_lock, f"{label}: missing self cache-lock podAntiAffinity"
    assert has_legacy_lock, f"{label}: missing legacy build/spark-builder podAntiAffinity"


def check_buildkit_bundle(docs, label, expected_ns="build-jobs"):
    by_kind = {d["kind"]: d for d in docs}
    assert set(by_kind.keys()) == {"ConfigMap", "Job"}, f"{label}: expected ConfigMap + Job"
    cm = by_kind["ConfigMap"]
    job = by_kind["Job"]

    assert cm["metadata"]["namespace"] == expected_ns, (
        f"{label}: expected ConfigMap namespace {expected_ns}, got {cm['metadata']['namespace']}"
    )
    assert cm["data"]["buildkitd.toml"].strip() == legacy_buildkitd, f"{label}: buildkitd.toml drifted from #2174 3-tier GC policy"
    check_pod_guardrails(job, label, expected_ns, "8", "24Gi", expect_privileged=False)

    pod_spec = job["spec"]["template"]["spec"]
    for c in pod_spec["containers"] + pod_spec.get("initContainers", []):
        assert c["image"] == expected_buildkit_image, f"{label}/{c['name']}: image drifted from spark-builder"
    return job


bk_job = check_buildkit_bundle(load_docs("buildkit-job.json"), "buildkit-job-template")
assert bk_job["spec"]["activeDeadlineSeconds"] == 7200
assert bk_job["spec"]["ttlSecondsAfterFinished"] == 1800
bk_job_container = bk_job["spec"]["template"]["spec"]["containers"][0]
bk_job_env = {e["name"]: e["value"] for e in bk_job_container["env"]}
assert bk_job_env.get("BUILD_CONTEXT_URL", "").strip(), (
    "buildkit-job-template: BUILD_CONTEXT_URL must be non-empty"
)
assert "BUILD_CONTEXT_URL" in " ".join(bk_job_container.get("command") or []), (
    "buildkit-job-template: command must reference BUILD_CONTEXT_URL"
)
assert all(
    v.get("name") != "workspace"
    for v in (bk_job["spec"]["template"]["spec"].get("volumes") or [])
), "buildkit-job-template: must not rely on an empty /workspace emptyDir context"

bk_sess = check_buildkit_bundle(load_docs("buildkit-session.json"), "spark-buildkit-session-template")
assert bk_sess["spec"]["activeDeadlineSeconds"] == 7200
assert bk_sess["spec"]["ttlSecondsAfterFinished"] == 1800
sess_container = bk_sess["spec"]["template"]["spec"]["containers"][0]
sess_env = {e["name"]: e["value"] for e in sess_container["env"]}
assert sess_env["IDLE_TIMEOUT_SECONDS"] == "900", "expected default 900s idle timeout"
assert sess_container.get("readinessProbe"), "expected readinessProbe on interactive BuildKit session"
sess_script = sess_container["command"][-1]
assert "/proc/net/unix" not in sess_script, (
    "spark-buildkit-session-template: must not inspect /proc/net/unix (readiness probe would reset idle timer)"
)
assert "/proc/net/tcp" in sess_script and "/proc/[0-9]*/comm" in sess_script, (
    "spark-buildkit-session-template: idle watchdog must check /proc/net/tcp and /proc/[0-9]*/comm"
)

# Validate rendered --dry-run defaults and custom overrides.
default_job = check_buildkit_bundle(load_docs("rendered-default.json"), "rendered-default", expected_ns="build-jobs")
custom_docs = load_docs("rendered-custom.json")
custom_job = check_buildkit_bundle(custom_docs, "rendered-custom", expected_ns="build-jobs")
assert custom_job["metadata"]["name"] == "test-bk-session"
assert custom_job["spec"]["activeDeadlineSeconds"] == 3600
assert custom_job["spec"]["template"]["metadata"]["labels"]["storage.home.kelch.io/s3-direct"] == "true"
custom_env = {e["name"]: e["value"] for e in custom_job["spec"]["template"]["spec"]["containers"][0]["env"]}
assert custom_env["IDLE_TIMEOUT_SECONDS"] == "600"

owner_label_re = re.compile(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
default_owner = default_job["metadata"]["labels"].get("build.home.kelch.io/session-owner", "")
custom_owner = custom_job["metadata"]["labels"].get("build.home.kelch.io/session-owner", "")
assert owner_label_re.fullmatch(default_owner), f"rendered-default: invalid session-owner label: {default_owner!r}"
assert owner_label_re.fullmatch(custom_owner), f"rendered-custom: invalid session-owner label: {custom_owner!r}"
assert default_owner != custom_owner, "expected distinct per-invocation session-owner tokens"

# Validate separated spark-nix session template.
nix_docs = load_docs("nix-session.json")
nix_by_kind = {d["kind"]: d for d in nix_docs}
assert set(nix_by_kind.keys()) == {"ConfigMap", "Job"}, "nix-session: expected ConfigMap + Job"
nix_cm = nix_by_kind["ConfigMap"]
nix_job = nix_by_kind["Job"]
assert nix_cm["metadata"]["namespace"] == "build-jobs", (
    f"spark-nix-session-template: expected ConfigMap namespace build-jobs, got {nix_cm['metadata']['namespace']}"
)
check_pod_guardrails(nix_job, "spark-nix-session-template", "build-jobs", "2", "4Gi", expect_privileged=True)
assert nix_job["spec"]["activeDeadlineSeconds"] == 7200
assert nix_job["spec"]["ttlSecondsAfterFinished"] == 1800
nix_container = nix_job["spec"]["template"]["spec"]["containers"][0]
assert nix_container["image"] == expected_nix_image, "spark-nix image drifted from spark-builder"
assert nix_container["securityContext"]["privileged"] is True
assert nix_container.get("readinessProbe"), "expected readinessProbe on spark-nix session"
nix_env = {e["name"]: e["value"] for e in nix_container["env"]}
assert nix_env["IDLE_TIMEOUT_SECONDS"] == "900"
nix_start = nix_cm["data"]["nix-session-start.sh"]
assert "/proc/[0-9]*/comm" in nix_start and "/proc/net/tcp" in nix_start, (
    "spark-nix-session-template: idle watchdog must check /proc/[0-9]*/comm and /proc/net/tcp"
)

# Verify spark-residual 28Gi pool arithmetic: 24Gi BuildKit + 4Gi Nix <= 28Gi.
bk_mem = parse_qty(bk_job["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["memory"])
nix_mem = parse_qty(nix_job["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["memory"])
assert bk_mem + nix_mem == parse_qty("28Gi"), "BuildKit (24Gi) + Nix (4Gi) should equal the 28Gi spark-residual pool"

print("All Spark BuildKit and Nix templates and dry-run renders passed schema, guardrail, and pool invariants.")
PY

    # 5. Offline stub-kubectl behavioral tests for colliding --name safety and
    #    UID-scoped FailedCreate handling + owned-Job cleanup.
    local free_port
    free_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')"

    mkdir -p "${tmpdir}/stub-bin"
    cat > "${tmpdir}/stub-bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -o errexit
set -o nounset
set -o pipefail

printf '%s\n' "$*" >> "${STUB_KUBECTL_LOG}"

if [[ "$1" == "apply" ]]; then
    payload="$(cat)"
    if [[ "${payload}" != *"kind: ConfigMap"* ]] || [[ "${payload}" == *"kind: Job"* ]]; then
        echo "stub-kubectl: expected ConfigMap-only payload on apply" >&2
        exit 91
    fi
    exit 0
fi

if [[ "$1" == "create" ]]; then
    payload="$(cat)"
    if [[ "${payload}" != *"kind: Job"* ]] || [[ "${payload}" == *"kind: ConfigMap"* ]]; then
        echo "stub-kubectl: expected Job-only payload on create" >&2
        exit 92
    fi
    if [[ "${payload}" != *"build.home.kelch.io/session-owner:"* ]]; then
        echo "stub-kubectl: missing session-owner label on created Job" >&2
        exit 93
    fi
    if [[ "${STUB_KUBECTL_MODE}" == "collision-other-owner" || "${STUB_KUBECTL_MODE}" == "collision-no-owner" ]]; then
        echo 'Error from server (AlreadyExists): jobs.batch "existing-job" already exists' >&2
        exit 1
    fi
    printf '%s\n' "${payload}" | yq eval '.metadata.labels["build.home.kelch.io/session-owner"]' - > "${STUB_KUBECTL_OWNER_FILE}"
    printf '%s' "${STUB_KUBECTL_JOB_UID}"
    exit 0
fi

if [[ "$*" == *"get job "* && "$*" == *"session-owner"* ]]; then
    case "${STUB_KUBECTL_MODE}" in
        collision-other-owner)
            printf 'other-session-owner-token'
            exit 0
            ;;
        collision-no-owner)
            printf ''
            exit 0
            ;;
        owned-failed-create)
            cat "${STUB_KUBECTL_OWNER_FILE}"
            exit 0
            ;;
    esac
fi

if [[ "$*" == *"get events"* ]]; then
    if [[ "${STUB_KUBECTL_MODE}" == "owned-failed-create" ]]; then
        if [[ "$*" == *"involvedObject.uid=${STUB_KUBECTL_JOB_UID}"* ]]; then
            printf 'pods "owned-job-" is forbidden: exceeded quota'
        fi
    fi
    exit 0
fi

if [[ "$*" == *"delete job "* ]]; then
    exit 0
fi

exit 0
STUB
    chmod +x "${tmpdir}/stub-bin/kubectl"

    # 5a. Colliding --name against a pre-existing Job owned by another session:
    #     must exit non-zero and must NEVER call kubectl delete job.
    local mode
    for mode in collision-other-owner collision-no-owner; do
        local log_file="${tmpdir}/kubectl-${mode}.log"
        : > "${log_file}"
        if PATH="${tmpdir}/stub-bin:${PATH}" \
            STUB_KUBECTL_MODE="${mode}" \
            STUB_KUBECTL_LOG="${log_file}" \
            STUB_KUBECTL_OWNER_FILE="${tmpdir}/owner-${mode}" \
            STUB_KUBECTL_JOB_UID="unused-uid" \
            "${SESSION_SCRIPT}" --name existing-job --port "${free_port}" >/dev/null 2>&1; then
            echo "FAIL: expected non-zero exit on colliding --name (${mode})" >&2
            exit 1
        fi
        if grep -q "delete job" "${log_file}"; then
            echo "FAIL: colliding --name (${mode}) unexpectedly called kubectl delete job:" >&2
            cat "${log_file}" >&2
            exit 1
        fi
        if ! grep -q "^apply -f -" "${log_file}" || ! grep -q "^create -f -" "${log_file}"; then
            echo "FAIL: expected ConfigMap apply + Job create calls (${mode}):" >&2
            cat "${log_file}" >&2
            exit 1
        fi
        if ! grep -q "get job existing-job" "${log_file}"; then
            echo "FAIL: expected session-owner lookup in cleanup (${mode}):" >&2
            cat "${log_file}" >&2
            exit 1
        fi
    done

    # 5b. Owned Job that fails with FailedCreate:
    #     must query FailedCreate events by involvedObject.uid=<JOB_UID> and
    #     must delete the owned Job once session-owner matches.
    local owned_log="${tmpdir}/kubectl-owned.log"
    local owned_uid="11111111-2222-3333-4444-555555555555"
    : > "${owned_log}"
    if PATH="${tmpdir}/stub-bin:${PATH}" \
        STUB_KUBECTL_MODE="owned-failed-create" \
        STUB_KUBECTL_LOG="${owned_log}" \
        STUB_KUBECTL_OWNER_FILE="${tmpdir}/owner-owned" \
        STUB_KUBECTL_JOB_UID="${owned_uid}" \
        "${SESSION_SCRIPT}" --name owned-job --port "${free_port}" >/dev/null 2>&1; then
        echo "FAIL: expected non-zero exit on UID-matched FailedCreate event" >&2
        exit 1
    fi
    if ! grep -q "involvedObject.uid=${owned_uid}" "${owned_log}"; then
        echo "FAIL: expected FailedCreate lookup to filter by involvedObject.uid=${owned_uid}:" >&2
        cat "${owned_log}" >&2
        exit 1
    fi
    if ! grep -q "delete job owned-job --ignore-not-found --cascade=background --wait=false" "${owned_log}"; then
        echo "FAIL: expected owned Job cleanup to delete owned-job after session-owner verification:" >&2
        cat "${owned_log}" >&2
        exit 1
    fi

    echo "All stub-kubectl ownership, collision-protection, and UID-scoped event tests passed."
}

main "$@"
