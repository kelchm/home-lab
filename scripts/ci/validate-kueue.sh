#!/usr/bin/env bash
# Validate the Kueue v0.21.2 controller release and compute multi-resource queues:
# - Render the pinned Kueue OCI Helm chart with our exact HelmRelease values and
#   assert EVERY non-kueue.x-k8s.io mutating and validating webhook (including
#   mpod.kb.io and vpod.kb.io) carries
#   namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] == "true".
# - Assert Kueue controller configuration invariants (opt-in queue names,
#   metrics on :8080 matching vmagent egress allowlist, OTel service.name,
#   metrics ClusterRoleBinding for vmagent).
# - Extract Kueue v0.21.2 CRD OpenAPI schemas from the rendered chart and
#   validate kubernetes/apps/compute/kueue-queues/app strictly with kubeconform.
# - Assert queue topology, flavor references, cluster-scoped metadata hygiene,
#   and cohort borrowing/lending/Hold safety invariants.

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly KUEUE_DIR="${ROOT_DIR}/kubernetes/apps/kube-system/kueue"
readonly QUEUES_DIR="${ROOT_DIR}/kubernetes/apps/compute/kueue-queues"
readonly COMPUTE_NS="${ROOT_DIR}/kubernetes/apps/compute/namespace.yaml"
readonly CHART_CACHE_DIR="${KUEUE_CHART_CACHE_DIR:-${TMPDIR:-/tmp}/kueue-chart-cache}"

function main() {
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

    # Verify compute namespace carries opt-in kueue.x-k8s.io/managed label.
    yq eval --exit-status '
        select(.kind == "Namespace" and .metadata.name == "compute") |
        .metadata.labels["kueue.x-k8s.io/managed"] == "true"
    ' "${COMPUTE_NS}" > /dev/null

    # Render and strictly validate compute/kueue-queues/app against the extracted
    # Kueue v0.21.2 CRD schemas (zero missing schemas permitted).
    kustomize build "${QUEUES_DIR}/app" > "${tmpdir}/queues.yaml"
    kubeconform \
        -strict \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        -summary \
        "${tmpdir}/queues.yaml"

    # Verify cluster-scoped Kueue resources omit metadata.namespace and LocalQueues target compute.
    if yq eval --exit-status '
        select(.kind == "ResourceFlavor" or .kind == "ClusterQueue" or .kind == "WorkloadPriorityClass") |
        select(.metadata | has("namespace"))
    ' "${tmpdir}/queues.yaml" >/dev/null 2>&1; then
        echo "Cluster-scoped Kueue resource must not set metadata.namespace." >&2
        return 1
    fi

    if yq eval --exit-status '
        select(.kind == "LocalQueue") |
        select(.metadata.namespace != "compute")
    ' "${tmpdir}/queues.yaml" >/dev/null 2>&1; then
        echo "LocalQueue in compute/kueue-queues must set metadata.namespace: compute." >&2
        return 1
    fi

    # Verify every ClusterQueue restricts namespaceSelector to kueue.x-k8s.io/managed=true.
    if yq eval --exit-status '
        select(.kind == "ClusterQueue") |
        select(.spec.namespaceSelector.matchLabels["kueue.x-k8s.io/managed"] != "true")
    ' "${tmpdir}/queues.yaml" >/dev/null 2>&1; then
        echo "Every ClusterQueue must require namespaceSelector.matchLabels[\"kueue.x-k8s.io/managed\"] == \"true\"." >&2
        return 1
    fi

    # Verify spark-exclusive is held and cannot lend/borrow across cohort sparks,
    # and spark-residual cannot borrow from spark-exclusive.
    yq eval --exit-status '
        select(.kind == "ClusterQueue" and .metadata.name == "spark-exclusive") |
        .spec.stopPolicy == "Hold" and
        .spec.cohortName == "sparks" and
        ([.spec.resourceGroups[].flavors[].resources[] | select(.lendingLimit != "0" or .borrowingLimit != "0")] | length) == 0
    ' "${tmpdir}/queues.yaml" > /dev/null

    yq eval --exit-status '
        select(.kind == "ClusterQueue" and .metadata.name == "spark-residual") |
        .spec.cohortName == "sparks" and
        ([.spec.resourceGroups[].flavors[].resources[] | select(.borrowingLimit != "0")] | length) == 0
    ' "${tmpdir}/queues.yaml" > /dev/null

    # Verify all LocalQueue -> ClusterQueue and ClusterQueue -> ResourceFlavor references resolve.
    # shellcheck disable=SC2016
    local missing_cq missing_rf
    missing_cq="$(yq eval-all --no-doc '[.] |
        ([.[] | select(.kind == "ClusterQueue") | .metadata.name]) as $cqs |
        .[] | select(.kind == "LocalQueue") |
        select((.spec.clusterQueue as $cq | $cqs | any_c(. == $cq)) | not) |
        .metadata.name
    ' "${tmpdir}/queues.yaml")"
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
    ' "${tmpdir}/queues.yaml")"
    if [[ -n "${missing_rf}" ]]; then
        echo "ClusterQueue references unknown ResourceFlavor: ${missing_rf}" >&2
        return 1
    fi

    echo "Kueue v${chart_tag} webhook isolation, metrics configuration, and multi-resource queues validated successfully."
}

main "$@"
