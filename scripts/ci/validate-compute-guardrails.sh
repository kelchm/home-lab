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

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -summary \
        "${GUARDRAILS_DIR}/validating-admission-policies.yaml"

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

    # Verify narrow build-jobs exemptions in compute-pod-guardrails cover ONLY
    # spark-nix (privileged on container `nix`) and /var/mnt/spark-data/{buildkit,nix}
    # (hostPath), while compute has ZERO privileged or hostPath exemptions.
    yq eval-all -o=json '[.]' "${GUARDRAILS_DIR}/validating-admission-policies.yaml" > "${tmpdir}/vap.json"
    python3 - "${tmpdir}/vap.json" "${ROOT_DIR}/sparks/build" <<'PY'
import json
import pathlib
import re
import subprocess
import sys

vap_docs = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
build_templates_dir = pathlib.Path(sys.argv[2])

pod_vap = next(
    (
        d for d in vap_docs
        if d.get("kind") == "ValidatingAdmissionPolicy"
        and (d.get("metadata") or {}).get("name") == "compute-pod-guardrails"
    ),
    None,
)
assert pod_vap is not None, "missing ValidatingAdmissionPolicy/compute-pod-guardrails"

pod_binding = next(
    (
        d for d in vap_docs
        if d.get("kind") == "ValidatingAdmissionPolicyBinding"
        and (d.get("metadata") or {}).get("name") == "compute-pod-guardrails"
    ),
    None,
)
assert pod_binding is not None, "missing ValidatingAdmissionPolicyBinding/compute-pod-guardrails"
assert sorted(pod_binding["spec"]["validationActions"]) == ["Audit", "Warn"], (
    f"compute-pod-guardrails binding must stay in [Warn, Audit] soak mode, got {pod_binding['spec']['validationActions']}"
)

variables = {
    v["name"]: v["expression"]
    for v in (pod_vap.get("spec") or {}).get("variables") or []
}
assert "isBuildJobsSparkNix" in variables, "missing isBuildJobsSparkNix variable in compute-pod-guardrails"
nix_var = variables["isBuildJobsSparkNix"]
assert 'request.namespace == "build-jobs"' in nix_var, "isBuildJobsSparkNix must require namespace build-jobs"
assert 'object.metadata.labels["app.kubernetes.io/name"] == "spark-nix"' in nix_var, (
    "isBuildJobsSparkNix must require app.kubernetes.io/name == spark-nix"
)
for forbidden in ('"compute"', "isManagedComputeNs", "spark-buildkit"):
    assert forbidden not in nix_var, f"isBuildJobsSparkNix must not reference {forbidden}"

validations = (pod_vap.get("spec") or {}).get("validations") or []

priv_rule = next(
    (v for v in validations if "privileged" in (v.get("message") or "").lower()),
    None,
)
assert priv_rule is not None, "missing rule 5b (privileged containers) in compute-pod-guardrails"
priv_expr = priv_rule["expression"]
assert "variables.isSparkBuilder" in priv_expr
assert '(variables.isBuildJobsSparkNix && c.name == "nix")' in priv_expr, (
    "rule 5b must limit build-jobs privileged exemption strictly to spark-nix container 'nix'"
)
assert priv_expr.count("isBuildJobsSparkNix") == 1, (
    "rule 5b must not exempt initContainers or ephemeralContainers for spark-nix"
)
for forbidden in ('"compute"', "isManagedComputeNs", "spark-buildkit"):
    assert forbidden not in priv_expr, f"rule 5b must not exempt {forbidden}"

hostpath_rule = next(
    (v for v in validations if "hostpath" in (v.get("message") or "").lower()),
    None,
)
assert hostpath_rule is not None, "missing rule 5c (hostPath volumes) in compute-pod-guardrails"
hostpath_expr = hostpath_rule["expression"]
assert 'request.namespace in ["inference", "media"]' in hostpath_expr, (
    "rule 5c namespace-wide hostPath allowlist must remain strictly inference and media"
)
assert 'request.namespace == "build-jobs"' in hostpath_expr, (
    "rule 5c must gate build-jobs hostPath allowlist on namespace build-jobs"
)
assert 'v.hostPath.?path.orValue("") in [' in hostpath_expr, (
    "rule 5c must enforce an exact hostPath.path allowlist in build-jobs"
)
allowed_paths = set(re.findall(r'"(/[^"]*)"', hostpath_expr))
expected_paths = {"/var/mnt/spark-data/buildkit", "/var/mnt/spark-data/nix"}
assert allowed_paths == expected_paths, (
    f"rule 5c build-jobs hostPath allowlist must be strictly {sorted(expected_paths)}, got {sorted(allowed_paths)}"
)
for forbidden in ('"compute"', "isManagedComputeNs"):
    assert forbidden not in hostpath_expr, f"rule 5c must not exempt {forbidden}"

# Cross-check sparks/build/*.yaml templates against the exact VAP allowlist so
# template drift cannot break future Deny promotion.
for tmpl in sorted(build_templates_dir.glob("*.yaml")):
    raw = subprocess.check_output(["yq", "eval-all", "-o=json", "[.]", str(tmpl)], text=True)
    for doc in json.loads(raw):
        if doc.get("kind") != "Job":
            continue
        ns = (doc.get("metadata") or {}).get("namespace")
        assert ns == "build-jobs", f"{tmpl.name}: expected namespace build-jobs, got {ns!r}"
        pod_tmpl = (doc.get("spec") or {}).get("template") or {}
        pod_labels = (pod_tmpl.get("metadata") or {}).get("labels") or {}
        pod_spec = pod_tmpl.get("spec") or {}
        for vol in pod_spec.get("volumes") or []:
            hp = vol.get("hostPath")
            if hp is not None:
                assert hp.get("path") in expected_paths, (
                    f"{tmpl.name}: hostPath {hp.get('path')!r} is outside VAP allowlist {sorted(expected_paths)}"
                )
        for c in pod_spec.get("containers") or []:
            if (c.get("securityContext") or {}).get("privileged") is True:
                assert pod_labels.get("app.kubernetes.io/name") == "spark-nix" and c.get("name") == "nix", (
                    f"{tmpl.name}: privileged container {c.get('name')!r} violates narrow spark-nix exemption"
                )
        for c in pod_spec.get("initContainers") or []:
            assert not (c.get("securityContext") or {}).get("privileged"), (
                f"{tmpl.name}: initContainer {c.get('name')!r} must not be privileged"
            )
PY

    echo "Compute namespace and admission guardrails validated successfully."
}

main "$@"
