#!/usr/bin/env bash
# Validate the Kueue v0.21.2 controller release and compute/build-jobs multi-resource queues:
# - Render the pinned Kueue OCI Helm chart with our exact HelmRelease values and
#   assert EVERY non-kueue.x-k8s.io mutating and validating webhook (including
#   mpod.kb.io and vpod.kb.io) carries
#   namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] == "true".
# - Assert Kueue controller configuration invariants (opt-in queue names,
#   metrics on :8080 matching vmagent egress allowlist, OTel service.name,
#   metrics ClusterRoleBinding for vmagent).
# - Extract Kueue v0.21.2 CRD OpenAPI schemas from the rendered chart and
#   validate kubernetes/apps/compute/kueue-queues/app,
#   kubernetes/apps/build-jobs/kueue-queues/app, and job-requests-policy.yaml
#   strictly with kubeconform (against both Kubernetes and Kueue CRD schemas).
# - Assert queue topology, zero "default" LocalQueues (preventing Kueue
#   pod_webhook.go unlabeled pod capture), queued Job requests.memory /
#   requests.cpu / Spark limits.memory enforcement VAP, build-jobs Pod-only
#   LimitRange, parked spark-2 quota, core-general shared x86 N-1 CPU margin,
#   compute profile CPU/memory fit within target ClusterQueue active nominal
#   quotas, build-jobs isolation, flavor references, cluster-scoped metadata
#   hygiene, and cohort safety.

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly KUEUE_DIR="${ROOT_DIR}/kubernetes/apps/kube-system/kueue"
readonly QUEUES_DIR="${ROOT_DIR}/kubernetes/apps/compute/kueue-queues"
readonly BUILD_JOBS_DIR="${ROOT_DIR}/kubernetes/apps/build-jobs"
readonly BUILD_JOBS_QUEUES_DIR="${BUILD_JOBS_DIR}/kueue-queues"
readonly COMPUTE_NS="${ROOT_DIR}/kubernetes/apps/compute/namespace.yaml"
readonly BUILD_JOBS_NS="${BUILD_JOBS_DIR}/namespace.yaml"
readonly BUILD_NS="${ROOT_DIR}/kubernetes/apps/build/namespace.yaml"
readonly PROFILES_DIR="${ROOT_DIR}/sparks/compute-profiles"
readonly K8S_VERSION="${KUBECONFORM_KUBERNETES_VERSION:-1.36.0}"
readonly SCHEMA_DIR="${KUBECONFORM_SCHEMA_DIR:-${TMPDIR:-/tmp}/kubeconform-schemas}"
readonly CHART_CACHE_DIR="${KUEUE_CHART_CACHE_DIR:-${TMPDIR:-/tmp}/kueue-chart-cache}"

function main() {
    "${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh" "${K8S_VERSION}" "${SCHEMA_DIR}"

    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir:-}"' EXIT

    local chart_url chart_tag chart_digest chart_ref chart_dir
    chart_url="$(yq eval '.spec.url' "${KUEUE_DIR}/app/ocirepository.yaml")"
    chart_tag="$(yq eval '.spec.ref.tag' "${KUEUE_DIR}/app/ocirepository.yaml")"
    chart_digest="$(yq eval '.spec.ref.digest' "${KUEUE_DIR}/app/ocirepository.yaml")"
    chart_ref="${chart_url}@${chart_digest}"
    chart_dir="${CHART_CACHE_DIR}/kueue-${chart_tag}-${chart_digest#sha256:}"

    if [[ ! -f "${chart_dir}/kueue/Chart.yaml" ]]; then
        mkdir -p "${chart_dir}"
        helm pull "${chart_ref}" --untar --untardir "${chart_dir}" >/dev/null
    fi

    yq eval '.spec.values' "${KUEUE_DIR}/app/helmrelease.yaml" > "${tmpdir}/values.yaml"
    helm template kueue "${chart_dir}/kueue" \
        --namespace kube-system \
        --values "${tmpdir}/values.yaml" \
        > "${tmpdir}/rendered-kueue.yaml"

    # Verify EVERY mutating and validating webhook either targets Kueue's own
    # kueue.x-k8s.io API group OR carries the strict opt-in namespaceSelector
    # kueue.x-k8s.io/managed: "true" (including mpod.kb.io and vpod.kb.io).
    python3 - "${tmpdir}/rendered-kueue.yaml" "${tmpdir}/schemas" <<'PY'
import json
import os
import subprocess
import sys

rendered_path, schema_dir = sys.argv[1], sys.argv[2]
os.makedirs(schema_dir, exist_ok=True)

docs = [
    json.loads(line)
    for line in subprocess.check_output(
        ["yq", "eval", "-o=json", "-I=0", ".", rendered_path], text=True
    ).splitlines()
    if line.strip() and line.strip() != "null"
]

integration_webhooks = []
kueue_own_webhooks = []
crd_count = 0

for doc in docs:
    kind = doc.get("kind")
    if kind in ("MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"):
        for wh in doc.get("webhooks", []):
            name = wh["name"]
            api_groups = sorted({g for rule in wh.get("rules", []) for g in rule.get("apiGroups", [])})
            ns_labels = (wh.get("namespaceSelector") or {}).get("matchLabels") or {}
            if api_groups == ["kueue.x-k8s.io"]:
                kueue_own_webhooks.append(name)
                continue
            if ns_labels.get("kueue.x-k8s.io/managed") != "true":
                raise SystemExit(
                    f"Webhook {kind}/{name} (apiGroups={api_groups}) missing "
                    f'namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] == "true": '
                    f"{wh.get('namespaceSelector')}"
                )
            integration_webhooks.append(name)
    elif kind == "CustomResourceDefinition":
        crd_count += 1
        group = doc["spec"]["group"]
        kind_lower = doc["spec"]["names"]["kind"].lower()
        for ver in doc["spec"].get("versions", []):
            schema = ver.get("schema", {}).get("openAPIV3Schema")
            if not schema:
                continue
            # kubeconform looks up {{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json
            out_path = os.path.join(schema_dir, f"{group}_{kind_lower}_{ver['name']}.json")
            with open(out_path, "w", encoding="utf-8") as fh:
                json.dump(schema, fh)

for required_wh in ("mjob.kb.io", "vjob.kb.io", "mpod.kb.io", "vpod.kb.io"):
    if required_wh not in integration_webhooks:
        raise SystemExit(f"Expected webhook {required_wh} missing from rendered chart")

if len(integration_webhooks) < 30:
    raise SystemExit(f"Unexpectedly few integration webhooks rendered: {len(integration_webhooks)}")

print(
    f"Verified {len(integration_webhooks)} integration webhooks carry "
    f'namespaceSelector.matchLabels["kueue.x-k8s.io/managed"]=="true" '
    f"(plus {len(kueue_own_webhooks)} kueue.x-k8s.io API webhooks) and extracted {crd_count} CRDs."
)
PY

    # Verify manager deployment annotations, priorityClassName, resources, and ServiceMonitor port 8080.
    yq eval --exit-status '
        select(.kind == "Deployment" and .metadata.name == "kueue-controller-manager") |
        .spec.template.metadata.annotations["resource.opentelemetry.io/service.name"] == "kueue-controller-manager" and
        .spec.template.spec.priorityClassName == "system-cluster-critical" and
        .spec.template.spec.nodeSelector["kubernetes.io/arch"] == "amd64" and
        .spec.template.spec.containers[0].resources.requests.cpu == "500m" and
        .spec.template.spec.containers[0].resources.requests.memory == "512Mi" and
        .spec.template.spec.containers[0].resources.limits.memory == "512Mi" and
        (.spec.template.spec.containers[0].resources.limits | has("cpu") | not)
    ' "${tmpdir}/rendered-kueue.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "Service" and .metadata.name == "kueue-controller-manager-metrics-service") |
        .spec.ports[0].port == 8080 and .spec.ports[0].targetPort == 8080
    ' "${tmpdir}/rendered-kueue.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "ServiceMonitor" and .metadata.name == "kueue-controller-manager-metrics-monitor") |
        .spec.endpoints[0].port == "https" and
        .spec.endpoints[0].scheme == "https" and
        .spec.endpoints[0].tlsConfig.insecureSkipVerify == true
    ' "${tmpdir}/rendered-kueue.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "ClusterRole" and .metadata.name == "kueue-metrics-reader") |
        .rules[0].nonResourceURLs[0] == "/metrics"
    ' "${tmpdir}/rendered-kueue.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "ClusterRoleBinding" and .metadata.name == "kueue-metrics-reader-vmagent") |
        .roleRef.name == "kueue-metrics-reader" and
        .subjects[0].name == "vmagent-victoria-metrics-k8s-stack" and
        .subjects[0].namespace == "observability"
    ' "${KUEUE_DIR}/app/metrics-rbac.yaml" > /dev/null

    # Verify controller_manager_config.yaml inside ConfigMap.
    yq eval '
        select(.kind == "ConfigMap" and .metadata.name == "kueue-manager-config") |
        .data["controller_manager_config.yaml"]
    ' "${tmpdir}/rendered-kueue.yaml" > "${tmpdir}/manager-config.yaml"

    yq eval --exit-status '
        .manageJobsWithoutQueueName == false and
        .managedJobsNamespaceSelector.matchLabels["kueue.x-k8s.io/managed"] == "true" and
        .metrics.bindAddress == ":8080" and
        .metrics.enableClusterQueueResources == true and
        (.integrations.frameworks | sort | join(",")) == "batch/job,pod"
    ' "${tmpdir}/manager-config.yaml" > /dev/null

    # Verify compute and build-jobs namespaces carry opt-in labels and expected PSA,
    # while legacy build namespace stays outside Kueue.
    yq eval --exit-status '
        select(.kind == "Namespace" and .metadata.name == "compute") |
        .metadata.labels["kueue.x-k8s.io/managed"] == "true" and
        .metadata.labels["compute.home.kelch.io/managed"] == "true" and
        .metadata.labels["pod-security.kubernetes.io/enforce"] == "baseline"
    ' "${COMPUTE_NS}" > /dev/null

    yq eval --exit-status '
        select(.kind == "Namespace" and .metadata.name == "build-jobs") |
        .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled" and
        .metadata.labels["kueue.x-k8s.io/managed"] == "true" and
        .metadata.labels["compute.home.kelch.io/managed"] == "true" and
        .metadata.labels["pod-security.kubernetes.io/enforce"] == "privileged"
    ' "${BUILD_JOBS_NS}" > /dev/null

    if yq eval --exit-status '
        select(.kind == "Namespace" and .metadata.name == "build") |
        .metadata.labels | has("kueue.x-k8s.io/managed")
    ' "${BUILD_NS}" >/dev/null 2>&1; then
        echo "Legacy build namespace must remain outside Kueue (must not set kueue.x-k8s.io/managed)." >&2
        return 1
    fi

    # Render and strictly validate compute/kueue-queues/app, build-jobs/kueue-queues/app,
    # and job-requests-policy.yaml against both Kubernetes and extracted Kueue v0.21.2
    # CRD schemas (zero missing schemas permitted).
    kustomize build "${QUEUES_DIR}/app" > "${tmpdir}/queues.yaml"
    kustomize build "${BUILD_JOBS_QUEUES_DIR}/app" > "${tmpdir}/build-jobs-queues.yaml"
    kustomize build "${BUILD_JOBS_DIR}" > "${tmpdir}/build-jobs.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        -summary \
        "${tmpdir}/queues.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        -summary \
        "${tmpdir}/build-jobs-queues.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${QUEUES_DIR}/app/job-requests-policy.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${BUILD_JOBS_DIR}/limitrange.yaml"

    kubeconform \
        -strict \
        -ignore-missing-schemas \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${tmpdir}/build-jobs.yaml"

    {
        cat "${tmpdir}/queues.yaml"
        printf '\n---\n'
        cat "${tmpdir}/build-jobs-queues.yaml"
    } > "${tmpdir}/all-queues.yaml"

    # H1: Explicitly forbid any LocalQueue named "default" across the repo.
    # Kueue's pod_webhook.go automatically captures unlabeled pods whenever a
    # LocalQueue named "default" exists, even with manageJobsWithoutQueueName: false.
    if yq eval --exit-status '
        select(.kind == "LocalQueue" and .metadata.name == "default")
    ' "${tmpdir}/all-queues.yaml" >/dev/null 2>&1; then
        echo 'LocalQueue must not be named "default" (Kueue pod_webhook.go auto-captures unlabeled pods).' >&2
        return 1
    fi

    python3 - "${ROOT_DIR}/kubernetes/apps" <<'PY'
import json
import pathlib
import subprocess
import sys

apps_root = pathlib.Path(sys.argv[1])
for path in sorted(apps_root.rglob("*.yaml")):
    if path.name.endswith(".sops.yaml"):
        continue
    text = path.read_text(encoding="utf-8", errors="ignore")
    if "LocalQueue" not in text:
        continue
    for line in subprocess.check_output(
        ["yq", "eval", "-o=json", "-I=0", ".", str(path)], text=True
    ).splitlines():
        if not line.strip() or line.strip() == "null":
            continue
        doc = json.loads(line)
        if doc.get("kind") == "LocalQueue" and (doc.get("metadata") or {}).get("name") == "default":
            raise SystemExit(
                f'Forbidden LocalQueue named "default" found in {path.relative_to(apps_root.parent.parent)}.'
            )
PY

    # Verify cluster-scoped resources omit metadata.namespace.
    if yq eval --exit-status '
        select(
            .kind == "ResourceFlavor" or
            .kind == "ClusterQueue" or
            .kind == "WorkloadPriorityClass" or
            .kind == "ValidatingAdmissionPolicy" or
            .kind == "ValidatingAdmissionPolicyBinding"
        ) | select(.metadata | has("namespace"))
    ' "${tmpdir}/all-queues.yaml" >/dev/null 2>&1; then
        echo "Cluster-scoped Kueue or admission policy resource must not set metadata.namespace." >&2
        return 1
    fi

    # Verify compute LocalQueues target compute and include core, spark, spark-exclusive.
    if yq eval --exit-status '
        select(.kind == "LocalQueue") |
        select(.metadata.namespace != "compute")
    ' "${tmpdir}/queues.yaml" >/dev/null 2>&1; then
        echo "LocalQueue in compute/kueue-queues must set metadata.namespace: compute." >&2
        return 1
    fi

    yq eval-all --exit-status '
        [.] |
        ([.[] | select(.kind == "LocalQueue") | .metadata.name] | sort | join(",")) == "core,spark,spark-exclusive"
    ' "${tmpdir}/queues.yaml" > /dev/null

    # Verify build-jobs LocalQueue targets build-jobs -> spark-residual and ks.yaml dependencies.
    yq eval-all --exit-status '
        [.] | (
            ([.[] | select(.kind == "LocalQueue")] | length) == 1 and
            ([.[] | select(.kind == "LocalQueue" and .metadata.name == "spark" and .metadata.namespace == "build-jobs" and .spec.clusterQueue == "spark-residual")] | length) == 1
        )
    ' "${tmpdir}/build-jobs-queues.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "Kustomization" and .metadata.name == "build-jobs-kueue-queues") |
        (.spec.suspend // false) == false and
        ([.spec.dependsOn[] | select(.name == "kueue" and .namespace == "kube-system")] | length) == 1 and
        ([.spec.dependsOn[] | select(.name == "compute-kueue-queues" and .namespace == "compute")] | length) == 1
    ' "${BUILD_JOBS_QUEUES_DIR}/ks.yaml" > /dev/null

    # Verify build-jobs Pod-only LimitRange matches compute-safe-defaults
    # (no type: Container and no default/defaultRequest entries).
    if yq eval --exit-status '
        select(.kind == "LimitRange") |
        .spec.limits[] | select(.type == "Container")
    ' "${tmpdir}/build-jobs.yaml" >/dev/null 2>&1; then
        echo "build-jobs LimitRange must not contain any type: Container entry." >&2
        return 1
    fi

    yq eval --exit-status '
        select(.kind == "LimitRange" and .metadata.name == "build-jobs-safe-defaults") |
        .metadata.namespace == "build-jobs" and
        ([.spec.limits[] | select(has("default") or has("defaultRequest"))] | length) == 0 and
        ([.spec.limits[] | select(.type == "Container")] | length) == 0 and
        ([.spec.limits[] | select(.type == "Pod" and .min.memory == "64Mi" and .max.memory == "112Gi" and .max["ephemeral-storage"] == "100Gi")] | length) == 1
    ' "${tmpdir}/build-jobs.yaml" > /dev/null

    # H2 + Round-2: Verify ValidatingAdmissionPolicy + Binding enforce explicit
    # positive requests.memory and requests.cpu across containers and
    # initContainers, plus explicit bounded limits.memory on Spark queues
    # (spark, spark-exclusive) for queued batch/v1 Jobs in
    # kueue.x-k8s.io/managed namespaces with Deny action.
    yq eval --exit-status '
        select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "kueue-job-memory-requests") |
        .spec.failurePolicy == "Fail" and
        (.spec.matchConstraints.resourceRules[0].apiGroups | join(",")) == "batch" and
        (.spec.matchConstraints.resourceRules[0].apiVersions | join(",")) == "v1" and
        (.spec.matchConstraints.resourceRules[0].resources | join(",")) == "jobs" and
        (.spec.validations | length) == 3 and
        ([.spec.variables[] | select(.name == "allContainersHaveMemoryRequest" and (.expression | contains("initContainers")))] | length) == 1 and
        ([.spec.variables[] | select(.name == "hasPodLevelCpuRequest" and (.expression | contains("\"cpu\"")))] | length) == 1 and
        ([.spec.variables[] | select(.name == "allContainersHaveCpuRequest" and (.expression | contains("\"cpu\"")) and (.expression | contains("initContainers")))] | length) == 1 and
        ([.spec.variables[] | select(.name == "isSparkQueue" and (.expression | contains("\"spark\"")) and (.expression | contains("\"spark-exclusive\"")))] | length) == 1 and
        ([.spec.variables[] | select(.name == "podLevelMemoryLimitBounded" and (.expression | contains("limits[\"memory\"]")) and (.expression | contains("compareTo")))] | length) == 1 and
        ([.spec.variables[] | select(.name == "allContainersHaveBoundedSparkMemoryLimit" and (.expression | contains("limits[\"memory\"]")) and (.expression | contains("initContainers")) and (.expression | contains("compareTo")))] | length) == 1
    ' "${tmpdir}/queues.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "kueue-job-memory-requests") |
        .spec.policyName == "kueue-job-memory-requests" and
        (.spec.validationActions | join(",")) == "Deny" and
        .spec.matchResources.namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] == "true" and
        ([.spec.matchResources.objectSelector.matchExpressions[] | select(.key == "kueue.x-k8s.io/queue-name" and .operator == "Exists")] | length) == 1
    ' "${tmpdir}/queues.yaml" > /dev/null

    # Verify every ClusterQueue restricts namespaceSelector to kueue.x-k8s.io/managed=true.
    if yq eval --exit-status '
        select(.kind == "ClusterQueue") |
        select(.spec.namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] != "true")
    ' "${tmpdir}/queues.yaml" >/dev/null 2>&1; then
        echo "Every ClusterQueue must require namespaceSelector.matchLabels[\"kueue.x-k8s.io/managed\"] == \"true\"." >&2
        return 1
    fi

    # M3 + Round-2: Verify core-general caps core-x86 CPU at "1" so combined
    # x86 reservations (1.0 core-general + 0.5 Kueue + 0.075 ARC + 2.50 two
    # x86 ARC Kata runners = 4.075 CPUs) fit inside the 4.41 CPU N-1 drain
    # margin across k8s-prod-1..3.
    yq eval --exit-status '
        select(.kind == "ClusterQueue" and .metadata.name == "core-general") |
        ([.spec.resourceGroups[].flavors[] | select(.name == "core-x86") | .resources[] | select(.name == "cpu" and .nominalQuota == "1")] | length) == 1
    ' "${tmpdir}/queues.yaml" > /dev/null

    # M2: Verify spark-residual keeps spark-1 at 28Gi/1 GPU with borrowingLimit "0"
    # and parks spark-2 at "0" across all covered resources until Phase 3 Glimmer 0<->1.
    yq eval --exit-status '
        select(.kind == "ClusterQueue" and .metadata.name == "spark-residual") |
        .spec.cohortName == "sparks" and
        ([.spec.resourceGroups[].flavors[].resources[] | select(.borrowingLimit != "0")] | length) == 0 and
        ([.spec.resourceGroups[].flavors[] | select(.name == "spark-1") | .resources[] | select(.name == "memory" and .nominalQuota == "28Gi")] | length) == 1 and
        ([.spec.resourceGroups[].flavors[] | select(.name == "spark-1") | .resources[] | select(.name == "nvidia.com/gpu" and .nominalQuota == "1")] | length) == 1 and
        ([.spec.resourceGroups[].flavors[] | select(.name == "spark-2") | .resources[] | select(.nominalQuota != "0")] | length) == 0 and
        ([.spec.resourceGroups[].flavors[] | select(.name == "spark-2") | .resources[]] | length) == 4
    ' "${tmpdir}/queues.yaml" > /dev/null

    # Verify spark-exclusive is held and cannot lend/borrow across cohort sparks.
    yq eval --exit-status '
        select(.kind == "ClusterQueue" and .metadata.name == "spark-exclusive") |
        .spec.stopPolicy == "Hold" and
        .spec.cohortName == "sparks" and
        ([.spec.resourceGroups[].flavors[].resources[] | select(.lendingLimit != "0" or .borrowingLimit != "0")] | length) == 0
    ' "${tmpdir}/queues.yaml" > /dev/null

    # Verify all LocalQueue -> ClusterQueue (compute + build-jobs) and
    # ClusterQueue -> ResourceFlavor references resolve.
    # shellcheck disable=SC2016
    local missing_cq missing_rf
    missing_cq="$(yq eval-all --no-doc '[.] |
        ([.[] | select(.kind == "ClusterQueue") | .metadata.name]) as $cqs |
        .[] | select(.kind == "LocalQueue") |
        select((.spec.clusterQueue as $cq | $cqs | any_c(. == $cq)) | not) |
        .metadata.namespace + "/" + .metadata.name
    ' "${tmpdir}/all-queues.yaml")"
    if [[ -n "${missing_cq}" ]]; then
        echo "LocalQueue references unknown ClusterQueue: ${missing_cq}" >&2
        return 1
    fi

    # shellcheck disable=SC2016
    missing_rf="$(yq eval-all --no-doc '[.] |
        ([.[] | select(.kind == "ResourceFlavor") | .metadata.name]) as $rfs |
        .[] | select(.kind == "ClusterQueue") |
        .spec.resourceGroups[].flavors[].name |
        select((. as $rf | $rfs | any_c(. == $rf)) | not)
    ' "${tmpdir}/all-queues.yaml")"
    if [[ -n "${missing_rf}" ]]; then
        echo "ClusterQueue references unknown ResourceFlavor: ${missing_rf}" >&2
        return 1
    fi

    # Cross-check sparks/compute-profiles/*.yaml Jobs targeting queues "core"
    # or "spark" against the active non-zero nominalQuota of their target
    # ClusterQueue ("core-general" or "spark-residual") so quota/profile drift
    # cannot silently leave reference profiles permanently queued.
    python3 - "${tmpdir}/all-queues.yaml" "${PROFILES_DIR}" <<'PY'
from decimal import Decimal
import json
import pathlib
import re
import subprocess
import sys

queues_path = pathlib.Path(sys.argv[1])
profiles_dir = pathlib.Path(sys.argv[2])

BIN_UNITS = {
    "Ki": Decimal(1024),
    "Mi": Decimal(1024) ** 2,
    "Gi": Decimal(1024) ** 3,
    "Ti": Decimal(1024) ** 4,
    "Pi": Decimal(1024) ** 5,
    "Ei": Decimal(1024) ** 6,
}
DEC_UNITS = {
    "": Decimal(1),
    "m": Decimal("0.001"),
    "k": Decimal("1e3"),
    "M": Decimal("1e6"),
    "G": Decimal("1e9"),
    "T": Decimal("1e12"),
    "P": Decimal("1e15"),
    "E": Decimal("1e18"),
}
QTY_RE = re.compile(r"^([0-9]+(?:\.[0-9]+)?)([A-Za-z]*)$")


def parse_qty(raw):
    text = str(raw).strip()
    match = QTY_RE.match(text)
    if not match:
        raise ValueError(f"Unparseable Kubernetes quantity: {raw!r}")
    num = Decimal(match.group(1))
    unit = match.group(2)
    if unit in BIN_UNITS:
        return num * BIN_UNITS[unit]
    if unit in DEC_UNITS:
        return num * DEC_UNITS[unit]
    raise ValueError(f"Unsupported quantity suffix {unit!r} in {raw!r}")


def load_yaml_docs(path):
    out = subprocess.check_output(
        ["yq", "eval", "-o=json", "-I=0", ".", str(path)], text=True
    )
    return [
        json.loads(line)
        for line in out.splitlines()
        if line.strip() and line.strip() != "null"
    ]


def effective_pod_request(pod_spec, resource):
    pod_req = ((pod_spec.get("resources") or {}).get("requests") or {}).get(resource)
    if pod_req is not None:
        return parse_qty(pod_req)

    reg_sum = Decimal(0)
    for c in pod_spec.get("containers") or []:
        val = ((c.get("resources") or {}).get("requests") or {}).get(resource)
        if val is not None:
            reg_sum += parse_qty(val)

    sidecar_sum = Decimal(0)
    init_peak = Decimal(0)
    for ic in pod_spec.get("initContainers") or []:
        val = ((ic.get("resources") or {}).get("requests") or {}).get(resource)
        qty = parse_qty(val) if val is not None else Decimal(0)
        if ic.get("restartPolicy") == "Always":
            sidecar_sum += qty
            if sidecar_sum > init_peak:
                init_peak = sidecar_sum
        else:
            peak = sidecar_sum + qty
            if peak > init_peak:
                init_peak = peak

    return max(reg_sum + sidecar_sum, init_peak)


queue_docs = load_yaml_docs(queues_path)
local_queues = {}
cluster_queue_active_flavors = {}

for doc in queue_docs:
    kind = doc.get("kind")
    meta = doc.get("metadata") or {}
    spec = doc.get("spec") or {}
    if kind == "LocalQueue":
        local_queues[(meta.get("namespace"), meta.get("name"))] = spec.get("clusterQueue")
    elif kind == "ClusterQueue":
        cq_name = meta.get("name")
        if spec.get("stopPolicy") == "Hold":
            cluster_queue_active_flavors[cq_name] = []
            continue
        active = []
        for rg in spec.get("resourceGroups") or []:
            for fl in rg.get("flavors") or []:
                res_map = {}
                for r in fl.get("resources") or []:
                    if "name" in r and "nominalQuota" in r:
                        res_map[r["name"]] = (
                            r["nominalQuota"],
                            parse_qty(r["nominalQuota"]),
                        )
                if (
                    "cpu" in res_map
                    and "memory" in res_map
                    and res_map["cpu"][1] > 0
                    and res_map["memory"][1] > 0
                ):
                    active.append((fl["name"], res_map["cpu"], res_map["memory"]))
        cluster_queue_active_flavors[cq_name] = active

expected_queue_targets = {
    "core": "core-general",
    "spark": "spark-residual",
}

if not profiles_dir.is_dir():
    raise SystemExit(f"Compute profiles directory missing: {profiles_dir}")

profile_files = sorted(profiles_dir.glob("*.yaml"))
if not profile_files:
    raise SystemExit(f"No YAML compute profile manifests found under {profiles_dir}")

errors = []
checked_counts = {"core": 0, "spark": 0}

for profile_path in profile_files:
    for doc in load_yaml_docs(profile_path):
        if doc.get("apiVersion") != "batch/v1" or doc.get("kind") != "Job":
            continue
        meta = doc.get("metadata") or {}
        labels = meta.get("labels") or {}
        queue_name = labels.get("kueue.x-k8s.io/queue-name")
        if queue_name not in expected_queue_targets:
            continue

        checked_counts[queue_name] += 1
        job_name = meta.get("name", "<unnamed>")
        ns = meta.get("namespace") or "default"
        expected_cq = expected_queue_targets[queue_name]
        actual_cq = local_queues.get((ns, queue_name))
        if actual_cq != expected_cq:
            errors.append(
                f"{profile_path.name} ({job_name}): LocalQueue {ns}/{queue_name} maps to "
                f"{actual_cq!r}, expected ClusterQueue {expected_cq!r}"
            )
            continue

        active_flavors = cluster_queue_active_flavors.get(actual_cq) or []
        if not active_flavors:
            errors.append(
                f"{profile_path.name} ({job_name}): target ClusterQueue {actual_cq!r} has "
                "no active flavor with non-zero cpu and memory nominalQuota"
            )
            continue

        job_spec = doc.get("spec") or {}
        parallelism = job_spec.get("parallelism")
        if parallelism is None:
            parallelism = 1
        pod_spec = (job_spec.get("template") or {}).get("spec") or {}

        cpu_req = effective_pod_request(pod_spec, "cpu") * Decimal(parallelism)
        mem_req = effective_pod_request(pod_spec, "memory") * Decimal(parallelism)

        if cpu_req <= 0 or mem_req <= 0:
            errors.append(
                f"{profile_path.name} ({job_name}): effective requests must be positive "
                f"(cpu={cpu_req}, memory={mem_req})"
            )
            continue

        fits = any(
            cpu_req <= cpu_q[1] and mem_req <= mem_q[1]
            for _, cpu_q, mem_q in active_flavors
        )
        if not fits:
            quotas_desc = ", ".join(
                f"{fname}(cpu={cpu_q[0]}, memory={mem_q[0]})"
                for fname, cpu_q, mem_q in active_flavors
            )
            errors.append(
                f"{profile_path.name} ({job_name}): effective requests "
                f"(cpu={cpu_req}, memory={int(mem_req)}B, parallelism={parallelism}) "
                f"exceed active nominalQuota of ClusterQueue {actual_cq!r} [{quotas_desc}]"
            )
            continue

for q, count in checked_counts.items():
    if count == 0:
        errors.append(
            f"Expected at least one compute profile Job targeting queue {q!r} under {profiles_dir}"
        )

if errors:
    for err in errors:
        print(f"FAIL: {err}", file=sys.stderr)
    sys.exit(1)

print(
    f"Verified {sum(checked_counts.values())} compute profile Jobs "
    f"(core={checked_counts['core']}, spark={checked_counts['spark']}) fit within active "
    "ClusterQueue nominalQuota (core-general, spark-residual)."
)
PY

    echo "Kueue v${chart_tag} webhook isolation, metrics configuration, job memory request policy, and multi-resource queues validated successfully."
}

main "$@"
