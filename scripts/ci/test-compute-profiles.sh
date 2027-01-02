#!/usr/bin/env bash
# Validate reference arbitrary-workload profiles under sparks/compute-profiles/:
# - Confirm the four baseline profile manifests exist and render cleanly.
# - Validate every manifest with kubeconform -strict against Kubernetes 1.36.0
#   schemas (zero skipped schemas).
# - Assert structural compliance with Phase 1 compute guardrails
#   (kubernetes/apps/compute/guardrails/app/validating-admission-policies.yaml,
#   limitrange.yaml, and kubernetes/apps/compute/resourcequota.yaml) plus
#   Kubernetes v1.36 restricted Pod Security Admission rules:
#   * batch/v1 Job in namespace compute with kueue.x-k8s.io/queue-name set (never reserved 'default')
#   * digest-pinned OCI images on every container, initContainer, and image volume
#   * Burstable QoS (no limits.cpu anywhere; never Guaranteed oom_score_adj -997)
#   * honest requests.memory >= 64Mi and finite limits.memory <= 112Gi
#   * LimitRange Pod bounds (64Mi..112Gi memory, <= 100Gi ephemeral-storage)
#   * activeDeadlineSeconds > 0 and ttlSecondsAfterFinished > 0
#   * restricted PSA securityContext and allowed volume types
#   * Generic Ephemeral Volumes using StorageClass spark-nvme-scratch within 1Ti quota
#   * static structural checks mirroring compute-pod-guardrails and compute-job-guardrails rules
#     (not full server-side CEL evaluation)

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly PROFILES_DIR="${ROOT_DIR}/sparks/compute-profiles"
readonly GUARDRAILS_VAP="${ROOT_DIR}/kubernetes/apps/compute/guardrails/app/validating-admission-policies.yaml"
readonly GUARDRAILS_LR="${ROOT_DIR}/kubernetes/apps/compute/guardrails/app/limitrange.yaml"
readonly COMPUTE_QUOTA="${ROOT_DIR}/kubernetes/apps/compute/resourcequota.yaml"
readonly K8S_VERSION="${KUBECONFORM_KUBERNETES_VERSION:-1.36.0}"
readonly SCHEMA_DIR="${KUBECONFORM_SCHEMA_DIR:-${TMPDIR:-/tmp}/kubeconform-schemas}"

readonly EXPECTED_PROFILES=(
    "ritornel-atlas-compile.yaml"
    "ritornel-atlas-eval.yaml"
    "gpu-experiment-single-spark.yaml"
    "general-batch-multiarch.yaml"
)

function main() {
    local profile_name
    for profile_name in "${EXPECTED_PROFILES[@]}"; do
        if [[ ! -f "${PROFILES_DIR}/${profile_name}" ]]; then
            echo "Missing expected compute profile: ${PROFILES_DIR}/${profile_name}" >&2
            return 1
        fi
    done

    local profiles=()
    while IFS= read -r -d '' file; do
        profiles+=("${file}")
    done < <(find "${PROFILES_DIR}" -maxdepth 1 -type f -name '*.yaml' -print0 | sort -z)

    if (( ${#profiles[@]} == 0 )); then
        echo "No YAML manifests found under ${PROFILES_DIR}." >&2
        return 1
    fi

    "${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh" "${K8S_VERSION}" "${SCHEMA_DIR}"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${profiles[@]}"

    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir:-}"' EXIT

    yq eval-all --output-format=json '[.]' "${profiles[@]}" > "${tmpdir}/profiles.json"
    yq eval-all --output-format=json '[.]' "${GUARDRAILS_VAP}" > "${tmpdir}/vap.json"
    yq eval-all --output-format=json '[.]' "${GUARDRAILS_LR}" > "${tmpdir}/limitrange.json"
    yq eval-all --output-format=json '[.]' "${COMPUTE_QUOTA}" > "${tmpdir}/quota.json"

    python3 - "${tmpdir}/profiles.json" "${tmpdir}/vap.json" "${tmpdir}/limitrange.json" "${tmpdir}/quota.json" "${K8S_VERSION}" <<'PY'
import json
import re
import sys

profiles_path, vap_path, lr_path, quota_path, k8s_version = sys.argv[1:6]

with open(profiles_path, encoding="utf-8") as fh:
    profiles = json.load(fh)
with open(vap_path, encoding="utf-8") as fh:
    vap_docs = json.load(fh)
with open(lr_path, encoding="utf-8") as fh:
    lr_docs = json.load(fh)
with open(quota_path, encoding="utf-8") as fh:
    quota_docs = json.load(fh)

BIN_UNITS = {
    "Ki": 1024,
    "Mi": 1024 ** 2,
    "Gi": 1024 ** 3,
    "Ti": 1024 ** 4,
    "Pi": 1024 ** 5,
    "Ei": 1024 ** 6,
}
DEC_UNITS = {
    "": 1,
    "m": 1e-3,
    "k": 1e3,
    "M": 1e6,
    "G": 1e9,
    "T": 1e12,
    "P": 1e15,
    "E": 1e18,
}
QTY_RE = re.compile(r"^([0-9]+(?:\.[0-9]+)?)([A-Za-z]*)$")
DIGEST_RE = re.compile(r"@sha256:[0-9a-f]{64}$")

RESTRICTED_VOLUME_KEYS = {
    "configMap",
    "csi",
    "downwardAPI",
    "emptyDir",
    "ephemeral",
    "image",
    "persistentVolumeClaim",
    "projected",
    "secret",
}
RESTRICTED_PRIORITIES = {
    "inference-primary",
    "inference-secondary",
    "compute-reservation-control",
    "system-node-critical",
    "system-cluster-critical",
}
ALLOWED_PRIORITIES = {
    "compute-interactive",
    "compute-batch",
    "workload-default",
}


def parse_qty(raw):
    text = str(raw).strip()
    match = QTY_RE.match(text)
    if not match:
        raise ValueError(f"Unparseable Kubernetes quantity: {raw!r}")
    num = float(match.group(1))
    unit = match.group(2)
    if unit in BIN_UNITS:
        return num * BIN_UNITS[unit]
    if unit in DEC_UNITS:
        return num * DEC_UNITS[unit]
    raise ValueError(f"Unsupported quantity suffix {unit!r} in {raw!r}")


# Cross-check live guardrail policy thresholds so profile assertions stay in sync.
vap_names = {
    d["metadata"]["name"]
    for d in vap_docs
    if d.get("kind") == "ValidatingAdmissionPolicy"
}
for required_vap in ("compute-pod-guardrails", "compute-job-guardrails"):
    if required_vap not in vap_names:
        sys.exit(f"Expected ValidatingAdmissionPolicy {required_vap!r} in {vap_path}")

pod_lr = next(
    (
        item
        for doc in lr_docs
        if doc.get("kind") == "LimitRange"
        for item in doc.get("spec", {}).get("limits", [])
        if item.get("type") == "Pod"
    ),
    None,
)
if pod_lr is None:
    sys.exit("Expected type: Pod entry in compute LimitRange")

MIN_MEM_BYTES = parse_qty(pod_lr["min"]["memory"])
MAX_MEM_BYTES = parse_qty(pod_lr["max"]["memory"])
MAX_EPHEM_BYTES = parse_qty(pod_lr["max"]["ephemeral-storage"])

scratch_quota_raw = next(
    (
        doc["spec"]["hard"].get("spark-nvme-scratch.storageclass.storage.k8s.io/requests.storage")
        for doc in quota_docs
        if doc.get("kind") == "ResourceQuota"
        and doc.get("metadata", {}).get("name") == "spark-scratch-storage"
    ),
    None,
)
if not scratch_quota_raw:
    sys.exit("Expected spark-nvme-scratch storage quota in compute/resourcequota.yaml")
SCRATCH_QUOTA_BYTES = parse_qty(scratch_quota_raw)


def targets_spark(pod_spec):
    if str(pod_spec.get("nodeName", "")).startswith("k8s-prod-spark-"):
        return True
    if pod_spec.get("runtimeClassName") == "nvidia":
        return True
    ns = pod_spec.get("nodeSelector") or {}
    if ns.get("kubernetes.io/arch") == "arm64":
        return True
    if str(ns.get("kubernetes.io/hostname", "")).startswith("k8s-prod-spark-"):
        return True
    if ns.get("nvidia.com/gpu.present") == "true":
        return True
    if "dgx-spark-gb10" in ns.values():
        return True
    na = ((pod_spec.get("affinity") or {}).get("nodeAffinity") or {}).get(
        "requiredDuringSchedulingIgnoredDuringExecution"
    ) or {}
    for term in na.get("nodeSelectorTerms") or []:
        for expr in term.get("matchExpressions") or []:
            vals = expr.get("values") or []
            if expr.get("operator") == "In" and (
                (expr.get("key") == "kubernetes.io/arch" and "arm64" in vals)
                or (expr.get("key") == "nvidia.com/gpu.present" and "true" in vals)
                or ("dgx-spark-gb10" in vals)
            ):
                return True
    for tol in pod_spec.get("tolerations") or []:
        eff = tol.get("effect", "")
        op = tol.get("operator", "Equal")
        key = tol.get("key", "")
        val = tol.get("value", "")
        if eff in ("", "NoSchedule"):
            if op == "Exists" and key in ("", "nvidia.com/gpu"):
                return True
            if op == "Equal" and key == "nvidia.com/gpu" and val == "":
                return True
    for c in (pod_spec.get("containers") or []) + (pod_spec.get("initContainers") or []):
        res = c.get("resources") or {}
        if "nvidia.com/gpu" in (res.get("limits") or {}) or "nvidia.com/gpu" in (res.get("requests") or {}):
            return True
    return False


def is_guaranteed_qos(pod_spec):
    pod_res = pod_spec.get("resources")
    if pod_res is not None:
        req = pod_res.get("requests") or {}
        lim = pod_res.get("limits") or {}
        return (
            "cpu" in req
            and "cpu" in lim
            and "memory" in req
            and "memory" in lim
            and parse_qty(lim["cpu"]) > 0
            and parse_qty(lim["memory"]) > 0
            and parse_qty(req["cpu"]) == parse_qty(lim["cpu"])
            and parse_qty(req["memory"]) == parse_qty(lim["memory"])
        )
    all_c = (pod_spec.get("containers") or []) + (pod_spec.get("initContainers") or [])
    if not all_c:
        return False
    for c in all_c:
        res = c.get("resources") or {}
        req = res.get("requests") or {}
        lim = res.get("limits") or {}
        if not (
            "cpu" in req
            and "cpu" in lim
            and "memory" in req
            and "memory" in lim
            and parse_qty(lim["cpu"]) > 0
            and parse_qty(lim["memory"]) > 0
            and parse_qty(req["cpu"]) == parse_qty(lim["cpu"])
            and parse_qty(req["memory"]) == parse_qty(lim["memory"])
        ):
            return False
    return True


def requests_gpu(pod_spec):
    for c in (pod_spec.get("containers") or []) + (pod_spec.get("initContainers") or []):
        lim = (c.get("resources") or {}).get("limits") or {}
        if "nvidia.com/gpu" in lim and parse_qty(lim["nvidia.com/gpu"]) >= 1:
            return True
    return False


def uses_nvidia_visible_devices(pod_spec):
    for c in (pod_spec.get("containers") or []) + (pod_spec.get("initContainers") or []):
        for env in c.get("env") or []:
            if env.get("name") == "NVIDIA_VISIBLE_DEVICES":
                if "valueFrom" in env:
                    return True
                val = str(env.get("value", "")).lower()
                if val not in ("", "void", "none"):
                    return True
    return False


errors = []
seen_names = set()
total_gev_bytes = 0

for doc in profiles:
    meta = doc.get("metadata") or {}
    name = meta.get("name", "<unnamed>")
    seen_names.add(name)

    def fail(msg, _name=name):
        errors.append(f"{_name}: {msg}")

    # 1. Core Job structure and namespace.
    if doc.get("apiVersion") != "batch/v1" or doc.get("kind") != "Job":
        fail(f"must be batch/v1 Job (got {doc.get('apiVersion')}/{doc.get('kind')})")
        continue
    if meta.get("namespace") != "compute":
        fail(f"metadata.namespace must be 'compute' (got {meta.get('namespace')!r})")

    job_labels = meta.get("labels") or {}
    queue_name = job_labels.get("kueue.x-k8s.io/queue-name", "")
    if not queue_name:
        fail("metadata.labels['kueue.x-k8s.io/queue-name'] must be set")
    elif queue_name == "default":
        fail("metadata.labels['kueue.x-k8s.io/queue-name'] must not use the reserved 'default' queue name")

    spec = doc.get("spec") or {}
    deadline = spec.get("activeDeadlineSeconds")
    if not isinstance(deadline, int) or deadline <= 0:
        fail("spec.activeDeadlineSeconds must be a positive integer (VAP rule 5e)")

    ttl = spec.get("ttlSecondsAfterFinished")
    if not isinstance(ttl, int) or ttl <= 0:
        fail("spec.ttlSecondsAfterFinished must be a positive integer")

    tmpl = spec.get("template") or {}
    pod_labels = (tmpl.get("metadata") or {}).get("labels") or {}
    pod_spec = tmpl.get("spec") or {}

    if pod_spec.get("restartPolicy") not in ("Never", "OnFailure"):
        fail(f"pod restartPolicy must be Never or OnFailure (got {pod_spec.get('restartPolicy')!r})")

    if pod_spec.get("automountServiceAccountToken") is not False:
        fail("automountServiceAccountToken should be false for compute batch workloads")

    # 2. PriorityClass rules (VAP 3a/3b/3c).
    prio = pod_spec.get("priorityClassName", "")
    if prio in RESTRICTED_PRIORITIES:
        fail(f"priorityClassName {prio!r} is restricted (VAP rules 3a/3b/3c)")
    if prio not in ALLOWED_PRIORITIES:
        fail(f"priorityClassName {prio!r} must be one of {sorted(ALLOWED_PRIORITIES)}")

    # 3. Security / restricted PSA checks + VAP rules 5b/5c/5d.
    for host_field in ("hostNetwork", "hostPID", "hostIPC"):
        if pod_spec.get(host_field):
            fail(f"{host_field} must not be enabled (restricted PSA)")

    pod_sc = pod_spec.get("securityContext") or {}
    if pod_sc.get("runAsNonRoot") is not True:
        fail("pod securityContext.runAsNonRoot must be true (restricted PSA)")
    if pod_sc.get("runAsUser") == 0:
        fail("pod securityContext.runAsUser must not be 0 (restricted PSA)")
    seccomp_type = (pod_sc.get("seccompProfile") or {}).get("type")
    if seccomp_type not in ("RuntimeDefault", "Localhost"):
        fail(f"pod seccompProfile.type must be RuntimeDefault or Localhost (got {seccomp_type!r})")

    containers = pod_spec.get("containers") or []
    init_containers = pod_spec.get("initContainers") or []
    if not containers:
        fail("spec.template.spec.containers must not be empty")

    # 4. Container & initContainer checks (digest pin, resources, QoS, PSA, GPU, IB).
    if "limits" in (pod_spec.get("resources") or {}) and "cpu" in pod_spec["resources"]["limits"]:
        fail("pod-level spec.resources.limits.cpu must be omitted (keep Burstable QoS)")

    if is_guaranteed_qos(pod_spec):
        fail("Pod evaluates to Guaranteed QoS (VAP rule 2 forbids oom_score_adj -997)")

    c_mem_req_sum = 0.0
    c_mem_lim_sum = 0.0
    c_ephem_lim_sum = 0.0
    init_mem_req_max = 0.0
    init_mem_lim_max = 0.0
    init_ephem_lim_max = 0.0

    for group_name, group in (("container", containers), ("initContainer", init_containers)):
        for c in group:
            cname = c.get("name", "<unnamed>")
            image = c.get("image", "")
            if not DIGEST_RE.search(image):
                fail(f"{group_name} {cname!r} image must be digest-pinned (@sha256:...): {image!r}")

            csc = c.get("securityContext") or {}
            if csc.get("privileged") is True:
                fail(f"{group_name} {cname!r} must not be privileged (VAP rule 5b / restricted PSA)")
            if csc.get("allowPrivilegeEscalation") is not False:
                fail(f"{group_name} {cname!r} must set allowPrivilegeEscalation: false (restricted PSA)")
            if csc.get("readOnlyRootFilesystem") is not True:
                fail(f"{group_name} {cname!r} must set readOnlyRootFilesystem: true")
            if csc.get("runAsUser") == 0:
                fail(f"{group_name} {cname!r} must not set runAsUser: 0 (restricted PSA)")
            caps = csc.get("capabilities") or {}
            if "ALL" not in (caps.get("drop") or []):
                fail(f"{group_name} {cname!r} must drop ALL capabilities (restricted PSA)")
            if caps.get("add"):
                fail(f"{group_name} {cname!r} must not add Linux capabilities (restricted PSA)")

            for port in c.get("ports") or []:
                if port.get("hostPort"):
                    fail(f"{group_name} {cname!r} must not set hostPort (restricted PSA)")

            res = c.get("resources") or {}
            req = res.get("requests") or {}
            lim = res.get("limits") or {}

            if "cpu" in lim:
                fail(f"{group_name} {cname!r} must omit limits.cpu to stay Burstable")
            if "cpu" not in req or parse_qty(req["cpu"]) <= 0:
                fail(f"{group_name} {cname!r} must declare positive requests.cpu")

            if "memory" not in req:
                fail(f"{group_name} {cname!r} must declare requests.memory (VAP rule 1a)")
            if "memory" not in lim:
                fail(f"{group_name} {cname!r} must declare finite limits.memory (VAP rule 1b)")
            if "memory" in req and "memory" in lim:
                m_req = parse_qty(req["memory"])
                m_lim = parse_qty(lim["memory"])
                if m_req < MIN_MEM_BYTES:
                    fail(f"{group_name} {cname!r} requests.memory < {pod_lr['min']['memory']} (VAP rule 1a)")
                if m_lim > MAX_MEM_BYTES:
                    fail(f"{group_name} {cname!r} limits.memory > {pod_lr['max']['memory']} (VAP rule 1b)")
                if m_req > m_lim:
                    fail(f"{group_name} {cname!r} requests.memory exceeds limits.memory")
                if group_name == "container":
                    c_mem_req_sum += m_req
                    c_mem_lim_sum += m_lim
                else:
                    init_mem_req_max = max(init_mem_req_max, m_req)
                    init_mem_lim_max = max(init_mem_lim_max, m_lim)

            if "ephemeral-storage" in lim:
                e_lim = parse_qty(lim["ephemeral-storage"])
                if group_name == "container":
                    c_ephem_lim_sum += e_lim
                else:
                    init_ephem_lim_max = max(init_ephem_lim_max, e_lim)

            if "devic.es/infiniband" in req or "devic.es/infiniband" in lim:
                fail(f"{group_name} {cname!r} must not request devic.es/infiniband (VAP rule 5d)")

    pod_mem_req = max(c_mem_req_sum, init_mem_req_max)
    pod_mem_lim = max(c_mem_lim_sum, init_mem_lim_max)
    pod_ephem_lim = max(c_ephem_lim_sum, init_ephem_lim_max)
    if pod_mem_req < MIN_MEM_BYTES:
        fail(f"effective pod requests.memory < {pod_lr['min']['memory']} (LimitRange)")
    if pod_mem_lim > MAX_MEM_BYTES:
        fail(f"effective pod limits.memory > {pod_lr['max']['memory']} (LimitRange)")
    if pod_ephem_lim > MAX_EPHEM_BYTES:
        fail(f"effective pod limits.ephemeral-storage > {pod_lr['max']['ephemeral-storage']} (LimitRange)")

    # 5. GPU / runtimeClassName alignment (VAP rule 4).
    has_gpu = requests_gpu(pod_spec)
    uses_nvidia_rt = pod_spec.get("runtimeClassName") == "nvidia"
    if (uses_nvidia_rt or uses_nvidia_visible_devices(pod_spec)) and not has_gpu:
        fail("runtimeClassName: nvidia or NVIDIA_VISIBLE_DEVICES requires nvidia.com/gpu >= 1 (VAP rule 4)")
    if has_gpu and not uses_nvidia_rt:
        fail("requesting nvidia.com/gpu requires runtimeClassName: nvidia")

    # 6. Volumes: restricted PSA volume types, no hostPath (VAP rule 5c), GEV StorageClass.
    has_gev = False
    for vol in pod_spec.get("volumes") or []:
        vname = vol.get("name", "<unnamed>")
        source_keys = [k for k in vol.keys() if k != "name"]
        if len(source_keys) != 1:
            fail(f"volume {vname!r} must specify exactly one volume source (got {source_keys})")
            continue
        vtype = source_keys[0]
        if vtype == "hostPath":
            fail(f"volume {vname!r} uses hostPath (forbidden by VAP rule 5c and restricted PSA)")
        if vtype not in RESTRICTED_VOLUME_KEYS:
            fail(f"volume {vname!r} type {vtype!r} is not allowed under restricted PSA")
        if vtype == "image":
            ref = (vol["image"] or {}).get("reference", "")
            if not DIGEST_RE.search(ref):
                fail(f"image volume {vname!r} reference must be digest-pinned (@sha256:...): {ref!r}")
        if vtype == "ephemeral":
            has_gev = True
            vct_spec = ((vol["ephemeral"] or {}).get("volumeClaimTemplate") or {}).get("spec") or {}
            sc = vct_spec.get("storageClassName")
            if sc != "spark-nvme-scratch":
                fail(f"ephemeral volume {vname!r} must use storageClassName 'spark-nvme-scratch' (got {sc!r})")
            if vct_spec.get("accessModes") != ["ReadWriteOnce"]:
                fail(f"ephemeral volume {vname!r} must use accessModes ['ReadWriteOnce']")
            storage_req = ((vct_spec.get("resources") or {}).get("requests") or {}).get("storage")
            if not storage_req or parse_qty(storage_req) <= 0:
                fail(f"ephemeral volume {vname!r} must declare positive resources.requests.storage")
            else:
                total_gev_bytes += parse_qty(storage_req)

    # 7. Pool / Kueue / scheduling / Hangar S3-direct consistency per workload target.
    uses_hangar_direct = any(
        "hangar-direct.home.kelch.io" in str(env.get("value", ""))
        for c in containers + init_containers
        for env in (c.get("env") or [])
    )
    if uses_hangar_direct and pod_labels.get("storage.home.kelch.io/s3-direct") != "true":
        fail("profiles using hangar-direct.home.kelch.io must set pod label storage.home.kelch.io/s3-direct: 'true'")

    pool = pod_labels.get("compute.home.kelch.io/pool", "")
    is_spark = targets_spark(pod_spec)
    if pool == "spark":
        if not is_spark:
            fail("pool=spark profile must target DGX Sparks (tolerations/nodeSelector)")
        if queue_name != "spark":
            fail(f"pool=spark profile must use kueue.x-k8s.io/queue-name: spark (got {queue_name!r})")
        if not has_gev:
            fail("pool=spark reference profile should declare a spark-nvme-scratch Generic Ephemeral Volume")
    elif pool == "core":
        if is_spark:
            fail("pool=core profile must not tolerate nvidia.com/gpu or select Spark nodes")
        if queue_name != "core":
            fail(f"pool=core profile must use kueue.x-k8s.io/queue-name: core (got {queue_name!r})")
        if has_gev:
            fail("pool=core profile must not claim spark-nvme-scratch (Spark-only StorageClass)")
    else:
        fail(f"pod label compute.home.kelch.io/pool must be 'spark' or 'core' (got {pool!r})")

if total_gev_bytes > SCRATCH_QUOTA_BYTES:
    errors.append(
        f"Aggregate spark-nvme-scratch GEV requests across reference profiles ({total_gev_bytes} B) "
        f"exceed compute ResourceQuota ({scratch_quota_raw})."
    )

expected_names = {
    "ritornel-atlas-compile",
    "ritornel-atlas-eval",
    "gpu-experiment-single-spark",
    "general-batch-multiarch",
}
missing = sorted(expected_names - seen_names)
if missing:
    errors.append(f"Missing expected Job names: {missing}")

if errors:
    for err in errors:
        print(f"FAIL: {err}", file=sys.stderr)
    sys.exit(1)

print(
    f"Validated {len(profiles)} compute workload profiles with strict Kubernetes {k8s_version} "
    "schema checks and static structural guardrail checks (Phase 1 admission invariants, "
    "LimitRange, ResourceQuota, Kueue queue alignment, and restricted PSA; not full server-side CEL evaluation)."
)
PY
}

main "$@"
