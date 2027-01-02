#!/usr/bin/env bash
# Validate the compute namespace and its Kubernetes v1.36 admission guardrails:
# - Render kubernetes/apps/compute and kubernetes/apps/compute/guardrails/app
#   with kustomize build.
# - Validate every rendered resource with kubeconform -strict against Kubernetes
#   1.36.0 schemas (with zero skipped schemas inside guardrails/app).
# - Assert safety invariants: Pod-only LimitRange bounds with zero type:
#   Container entries and no default/defaultRequest (preventing K8s
#   SetDefaults_LimitRangeItem 100Gi auto-defaulting, LimitRanger reinvocation,
#   and pod-level spec.resources conflicts), spark-nvme-scratch storage
#   ResourceQuota, opt-in MAP binding scope, [Warn, Audit] soak mode,
#   UPDATE/resize/ephemeral VAP matchConstraints, system namespace exclusions,
#   matching policyName references, and cluster-scoped metadata hygiene.

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly COMPUTE_DIR="${ROOT_DIR}/kubernetes/apps/compute"
readonly GUARDRAILS_DIR="${COMPUTE_DIR}/guardrails/app"
readonly K8S_VERSION="${KUBECONFORM_KUBERNETES_VERSION:-1.36.0}"
readonly SCHEMA_DIR="${KUBECONFORM_SCHEMA_DIR:-${TMPDIR:-/tmp}/kubeconform-schemas}"

function main() {
    "${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh" "${K8S_VERSION}" "${SCHEMA_DIR}"

    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir:-}"' EXIT

    kustomize build "${COMPUTE_DIR}" > "${tmpdir}/compute.yaml"
    kustomize build "${GUARDRAILS_DIR}" > "${tmpdir}/guardrails.yaml"

    kubeconform \
        -strict \
        -ignore-missing-schemas \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${tmpdir}/compute.yaml"

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${tmpdir}/guardrails.yaml"

    # Verify namespace PSA and opt-in managed label.
    yq eval --exit-status '
        select(.kind == "Namespace" and .metadata.name == "compute") |
        .metadata.labels["compute.home.kelch.io/managed"] == "true" and
        .metadata.labels["pod-security.kubernetes.io/enforce"] == "baseline" and
        .metadata.labels["pod-security.kubernetes.io/warn"] == "restricted" and
        .metadata.labels["pod-security.kubernetes.io/audit"] == "restricted"
    ' "${tmpdir}/compute.yaml" > /dev/null

    # Verify spark-nvme-scratch storage ResourceQuota caps aggregate scratch PVCs.
    yq eval --exit-status '
        select(.kind == "ResourceQuota" and .metadata.name == "spark-scratch-storage") |
        .metadata.namespace == "compute" and
        .spec.hard["spark-nvme-scratch.storageclass.storage.k8s.io/requests.storage"] == "1Ti"
    ' "${tmpdir}/compute.yaml" > /dev/null

    # Verify LimitRange has NO type: Container entry (Kubernetes
    # SetDefaults_LimitRangeItem copies Container max into default and
    # defaultRequest when unset) and sets Pod min/max memory plus Pod max
    # ephemeral-storage with no default or defaultRequest entries.
    if yq eval --exit-status '
        select(.kind == "LimitRange") |
        .spec.limits[] | select(.type == "Container")
    ' "${tmpdir}/guardrails.yaml" >/dev/null 2>&1; then
        echo "LimitRange must not contain any type: Container entry (Kubernetes SetDefaults_LimitRangeItem auto-populates default/defaultRequest from max)." >&2
        return 1
    fi

    yq eval --exit-status '
        select(.kind == "LimitRange" and .metadata.name == "compute-safe-defaults") |
        .metadata.namespace == "compute" and
        ([.spec.limits[] | select(has("default") or has("defaultRequest"))] | length) == 0 and
        ([.spec.limits[] | select(.type == "Container")] | length) == 0 and
        ([.spec.limits[] | select(.type == "Pod" and .min.memory == "64Mi" and .max.memory == "112Gi" and .max["ephemeral-storage"] == "100Gi")] | length) == 1
    ' "${tmpdir}/guardrails.yaml" > /dev/null

    # Verify all cluster-scoped admission resources omit metadata.namespace.
    if yq eval --exit-status '
        select(
            .kind == "MutatingAdmissionPolicy" or
            .kind == "MutatingAdmissionPolicyBinding" or
            .kind == "ValidatingAdmissionPolicy" or
            .kind == "ValidatingAdmissionPolicyBinding"
        ) | select(has("metadata") and (.metadata | has("namespace")))
    ' "${tmpdir}/guardrails.yaml" >/dev/null 2>&1; then
        echo "Cluster-scoped admission policy or binding must not set metadata.namespace." >&2
        return 1
    fi

    # Verify every MutatingAdmissionPolicyBinding is strictly opt-in to managed
    # compute namespaces.
    local bad_map_bindings
    bad_map_bindings="$(yq eval --no-doc '
        select(.kind == "MutatingAdmissionPolicyBinding") |
        select(.spec.matchResources.namespaceSelector.matchLabels["compute.home.kelch.io/managed"] != "true") |
        .metadata.name
    ' "${tmpdir}/guardrails.yaml")"
    if [[ -n "${bad_map_bindings}" ]]; then
        echo "MutatingAdmissionPolicyBinding not restricted to managed compute namespaces: ${bad_map_bindings}" >&2
        return 1
    fi

    # Verify compute-resource-defaults exists and compute-job-defaults does not mutate backoffLimit.
    yq eval --exit-status '
        select(.kind == "MutatingAdmissionPolicy" and .metadata.name == "compute-resource-defaults") |
        (.spec.mutations | length) > 0
    ' "${tmpdir}/guardrails.yaml" > /dev/null

    if yq eval --exit-status '
        select(.kind == "MutatingAdmissionPolicy" and .metadata.name == "compute-job-defaults") |
        .spec.mutations[].applyConfiguration.expression | select(contains("backoffLimit"))
    ' "${tmpdir}/guardrails.yaml" >/dev/null 2>&1; then
        echo "compute-job-defaults must not mutate backoffLimit." >&2
        return 1
    fi

    # Verify every ValidatingAdmissionPolicyBinding stays in [Warn, Audit] soak mode.
    local bad_vap_actions
    bad_vap_actions="$(yq eval --no-doc '
        select(.kind == "ValidatingAdmissionPolicyBinding") |
        select((.spec.validationActions | sort | join(",")) != "Audit,Warn") |
        .metadata.name
    ' "${tmpdir}/guardrails.yaml")"
    if [[ -n "${bad_vap_actions}" ]]; then
        echo "ValidatingAdmissionPolicyBinding is not in [Warn, Audit] soak mode: ${bad_vap_actions}" >&2
        return 1
    fi

    # Verify compute-pod-guardrails covers CREATE and UPDATE on pods, pods/resize, and pods/ephemeralcontainers.
    yq eval --exit-status '
        select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "compute-pod-guardrails") |
        (.spec.matchConstraints.resourceRules[0].operations | sort | join(",")) == "CREATE,UPDATE" and
        (.spec.matchConstraints.resourceRules[0].resources | sort | join(",")) == "pods,pods/ephemeralcontainers,pods/resize"
    ' "${tmpdir}/guardrails.yaml" > /dev/null

    # Verify compute-pod-guardrails binding excludes the six system namespaces.
    yq eval --exit-status '
        select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "compute-pod-guardrails") |
        .spec.matchResources.namespaceSelector.matchExpressions[0].key == "kubernetes.io/metadata.name" and
        .spec.matchResources.namespaceSelector.matchExpressions[0].operator == "NotIn" and
        (.spec.matchResources.namespaceSelector.matchExpressions[0].values | sort | join(",")) ==
            "cert-manager,cnpg-system,flux-system,kube-system,longhorn-system,observability"
    ' "${tmpdir}/guardrails.yaml" > /dev/null

    # Verify every binding points to a policy defined in the same bundle.
    # $policies and $p below are yq variables, not shell variables.
    # shellcheck disable=SC2016
    local missing_refs
    missing_refs="$(yq eval-all --no-doc '[.] |
        ([.[] | select(.kind == "MutatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicy") | .metadata.name]) as $policies |
        .[] | select(.kind == "MutatingAdmissionPolicyBinding" or .kind == "ValidatingAdmissionPolicyBinding") |
        select((.spec.policyName as $p | $policies | any_c(. == $p)) | not) |
        .metadata.name
    ' "${tmpdir}/guardrails.yaml")"
    if [[ -n "${missing_refs}" ]]; then
        echo "Admission policy binding references unknown policy: ${missing_refs}" >&2
        return 1
    fi

    echo "Compute namespace and admission guardrails validated successfully."
}

main "$@"
