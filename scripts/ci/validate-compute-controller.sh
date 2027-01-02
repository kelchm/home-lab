#!/usr/bin/env bash
# Validate the Phase 3 ComputeReservation CRD, staged Flux manifests, RBAC
# least-privilege boundaries, staging invariants (suspend: true, --dry-run=true),
# and zero-dependency Go compute-controller tests.

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly CONTROLLER_APP_DIR="${ROOT_DIR}/kubernetes/apps/compute/compute-controller/app"
readonly CONTROLLER_KS="${ROOT_DIR}/kubernetes/apps/compute/compute-controller/ks.yaml"
readonly COMPUTE_KUSTOMIZATION="${ROOT_DIR}/kubernetes/apps/compute/kustomization.yaml"
readonly GO_DIR="${ROOT_DIR}/tools/compute-controller"
readonly K8S_VERSION="${KUBECONFORM_KUBERNETES_VERSION:-1.36.0}"
readonly SCHEMA_DIR="${KUBECONFORM_SCHEMA_DIR:-${TMPDIR:-/tmp}/kubeconform-schemas}"

function run_go() {
    if go version >/dev/null 2>&1; then
        go "$@"
    elif command -v mise >/dev/null 2>&1; then
        mise exec go -- go "$@"
    else
        echo "go toolchain not found on PATH and mise is unavailable." >&2
        return 1
    fi
}

function main() {
    local manifests_only=false
    while (($# > 0)); do
        case "$1" in
            --manifests-only)
                manifests_only=true
                shift
                ;;
            -h|--help)
                echo "Usage: $0 [--manifests-only]" >&2
                return 0
                ;;
            *)
                echo "Unknown argument: $1" >&2
                echo "Usage: $0 [--manifests-only]" >&2
                return 1
                ;;
        esac
    done

    "${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh" "${K8S_VERSION}" "${SCHEMA_DIR}"

    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "${tmpdir:-}"' EXIT

    # Render app manifests via kustomize build.
    kustomize build "${CONTROLLER_APP_DIR}" > "${tmpdir}/rendered.yaml"

    # Extract the ComputeReservation CRD OpenAPI v3 schema for strict fixture validation.
    python3 - "${CONTROLLER_APP_DIR}/crd.yaml" "${tmpdir}/schemas" <<'PY'
import json
import os
import subprocess
import sys

crd_path, schema_dir = sys.argv[1], sys.argv[2]
os.makedirs(schema_dir, exist_ok=True)

docs = [
    json.loads(line)
    for line in subprocess.check_output(
        ["yq", "eval", "-o=json", "-I=0", ".", crd_path], text=True
    ).splitlines()
    if line.strip() and line.strip() != "null"
]

extracted = 0
for doc in docs:
    if doc.get("kind") != "CustomResourceDefinition":
        continue
    group = doc["spec"]["group"]
    kind_lower = doc["spec"]["names"]["kind"].lower()
    for ver in doc["spec"].get("versions", []):
        schema = ver.get("schema", {}).get("openAPIV3Schema")
        if not schema:
            continue
        out_path = os.path.join(schema_dir, f"{group}_{kind_lower}_{ver['name']}.json")
        # Validate structural OpenAPI v3 schema invariants for the CRD itself.
        spec_props = schema.get("properties", {}).get("spec", {})
        cel_rules = spec_props.get("x-kubernetes-validations", [])
        if len(cel_rules) < 8:
            raise SystemExit(f"Expected >= 8 CEL x-kubernetes-validations rules on spec, got {len(cel_rules)}")
        for rule in cel_rules:
            if not rule.get("rule") or not rule.get("message"):
                raise SystemExit(f"Malformed x-kubernetes-validations entry: {rule}")
        with open(out_path, "w", encoding="utf-8") as fh:
            json.dump(schema, fh)
        extracted += 1

if extracted != 1:
    raise SystemExit(f"Expected 1 extracted CRD schema from {crd_path}, got {extracted}")
PY

    # Validate core Kubernetes manifests (RBAC, Deployment, Service) with zero skipped schemas.
    for manifest in rbac.yaml deployment.yaml service.yaml; do
        kubeconform \
            -strict \
            -kubernetes-version "${K8S_VERSION}" \
            -schema-location "${SCHEMA_DIR}" \
            -summary \
            "${CONTROLLER_APP_DIR}/${manifest}"
    done

    # Validate full kustomize bundle (CiliumNetworkPolicy / PodMonitor CRDs may not be in core schemas).
    kubeconform \
        -strict \
        -ignore-missing-schemas \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${SCHEMA_DIR}" \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        -summary \
        "${tmpdir}/rendered.yaml"

    # Validate valid ComputeReservation fixtures strictly against the extracted CRD schema.
    cat > "${tmpdir}/valid-reservations.yaml" <<'EOF'
---
apiVersion: compute.home.kelch.io/v1alpha1
kind: ComputeReservation
metadata:
  name: sample-glm-off
  namespace: compute
spec:
  mode: glm-off
  targets:
    - spark-1
    - spark-2
  ttl: "2h"
  drainTimeout: "120s"
  reason: "Full 2-Spark exclusive benchmark"
  holder: "kelchm"
  minAvailableBytes: 103079215104
---
apiVersion: compute.home.kelch.io/v1alpha1
kind: ComputeReservation
metadata:
  name: sample-glimmer-off
  namespace: compute
spec:
  mode: glimmer-off
  targets:
    - spark-2
  ttl: "30m"
  reason: "Free spark-2 memory beside GLM"
---
apiVersion: compute.home.kelch.io/v1alpha1
kind: ComputeReservation
metadata:
  name: sample-quiet
  namespace: compute
spec:
  mode: quiet
  targets:
    - spark-1
  ttl: "15m"
  reason: "Quiet residual queue"
EOF

    kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        -summary \
        "${tmpdir}/valid-reservations.yaml"

    # Negative control: invalid mode and unknown field must be rejected by the CRD schema.
    cat > "${tmpdir}/invalid-reservation.yaml" <<'EOF'
---
apiVersion: compute.home.kelch.io/v1alpha1
kind: ComputeReservation
metadata:
  name: invalid-mode
  namespace: compute
spec:
  mode: invalid-mode
  targets:
    - spark-3
  ttl: "not-a-duration"
  reason: ""
  unexpectedField: true
EOF

    if kubeconform \
        -strict \
        -kubernetes-version "${K8S_VERSION}" \
        -schema-location "${tmpdir}/schemas/{{ .Group }}_{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
        "${tmpdir}/invalid-reservation.yaml" >/dev/null 2>&1; then
        echo "Expected invalid ComputeReservation fixture to fail CRD schema validation." >&2
        return 1
    fi

    # Verify wiring in kubernetes/apps/compute/kustomization.yaml.
    yq eval --exit-status '
        ([.resources[] | select(. == "./compute-controller/ks.yaml")] | length) == 1
    ' "${COMPUTE_KUSTOMIZATION}" > /dev/null

    # Verify Flux Kustomization staging invariants (suspend: true, dependsOn, no targetNamespace overwrite).
    yq eval --exit-status '
        select(.kind == "Kustomization" and .metadata.name == "compute-controller") |
        .spec.suspend == true and
        (.spec | has("targetNamespace") | not) and
        ([.spec.dependsOn[] | select(.name == "compute-guardrails" and .namespace == "compute")] | length) == 1 and
        ([.spec.dependsOn[] | select(.name == "compute-kueue-queues" and .namespace == "compute")] | length) == 1
    ' "${CONTROLLER_KS}" > /dev/null

    # Verify CRD metadata, printer columns, subresources, and CEL validation rules.
    yq eval --exit-status '
        select(.kind == "CustomResourceDefinition" and .metadata.name == "computereservations.compute.home.kelch.io") |
        (.metadata | has("namespace") | not) and
        .spec.group == "compute.home.kelch.io" and
        .spec.scope == "Namespaced" and
        .spec.names.kind == "ComputeReservation" and
        (.spec.names.shortNames | sort | join(",")) == "cres" and
        .spec.versions[0].name == "v1alpha1" and
        (.spec.versions[0].subresources | has("status")) and
        ([.spec.versions[0].additionalPrinterColumns[].name] | join(",")) == "MODE,TARGETS,PHASE,TTL,EXPIRES,AGE" and
        ([.spec.versions[0].additionalPrinterColumns[] | select(.name == "EXPIRES" and .type == "string")] | length) == 1 and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("oldSelf.mode")) | any) and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("oldSelf.targets")) | any) and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("oldSelf.ttl")) | any) and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("glm-off")) | any) and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("glimmer-off")) | any) and
        ([.spec.versions[0].schema.openAPIV3Schema.properties.spec["x-kubernetes-validations"][].rule] | map(contains("glm-shrink")) | any)
    ' "${tmpdir}/rendered.yaml" > /dev/null

    # Verify Deployment staging invariants (--dry-run=true, no --allow-glm-shrink
    # bypass, restricted PSA, x86 core placement, Burstable QoS, PriorityClass).
    yq eval --exit-status '
        select(.kind == "Deployment" and .metadata.name == "compute-controller") |
        .metadata.namespace == "compute" and
        .spec.replicas == 1 and
        .spec.template.metadata.annotations["resource.opentelemetry.io/service.name"] == "compute-controller" and
        .spec.template.spec.priorityClassName == "compute-reservation-control" and
        .spec.template.spec.nodeSelector["lab.kelch.io/pool"] == "core" and
        .spec.template.spec.securityContext.runAsNonRoot == true and
        .spec.template.spec.securityContext.seccompProfile.type == "RuntimeDefault" and
        ([.spec.template.spec.containers[0].args[] | select(. == "--dry-run=true")] | length) == 1 and
        ([.spec.template.spec.containers[0].args[] | select(contains("allow-glm-shrink"))] | length) == 0 and
        ([.spec.template.spec.containers[0].env[] | select(.name == "GOMEMLIMIT" and .value == "384MiB")] | length) == 1 and
        .spec.template.spec.containers[0].securityContext.runAsNonRoot == true and
        .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem == true and
        .spec.template.spec.containers[0].securityContext.allowPrivilegeEscalation == false and
        (.spec.template.spec.containers[0].securityContext.capabilities.drop | join(",")) == "ALL" and
        .spec.template.spec.containers[0].securityContext.seccompProfile.type == "RuntimeDefault" and
        .spec.template.spec.containers[0].resources.requests.cpu == "50m" and
        .spec.template.spec.containers[0].resources.requests.memory == "64Mi" and
        .spec.template.spec.containers[0].resources.limits.memory == "512Mi" and
        (.spec.template.spec.containers[0].resources.limits | has("cpu") | not)
    ' "${tmpdir}/rendered.yaml" > /dev/null

    # Verify least-privilege RBAC: zero secrets access, zero wildcards, exact namespaces,
    # cluster-scoped ClusterRole/Binding/CRD omit metadata.namespace.
    python3 - "${tmpdir}/rendered.yaml" <<'PY'
import json
import subprocess
import sys

rendered_path = sys.argv[1]
docs = [
    json.loads(line)
    for line in subprocess.check_output(
        ["yq", "eval", "-o=json", "-I=0", ".", rendered_path], text=True
    ).splitlines()
    if line.strip() and line.strip() != "null"
]

role_namespaces = []
kueue_resource_names = []
for doc in docs:
    kind = doc.get("kind")
    meta = doc.get("metadata") or {}
    if kind in ("ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition"):
        if "namespace" in meta:
            raise SystemExit(f"Cluster-scoped {kind}/{meta.get('name')} must not set metadata.namespace")
    if kind in ("Role", "ClusterRole"):
        if kind == "Role":
            role_namespaces.append(meta.get("namespace"))
        for rule in doc.get("rules") or []:
            for field in ("apiGroups", "resources", "verbs"):
                for val in rule.get(field) or []:
                    if val == "*":
                        raise SystemExit(f"{kind}/{meta.get('name')} must not use wildcard '*' in {field}")
            if "secrets" in (rule.get("resources") or []):
                raise SystemExit(f"{kind}/{meta.get('name')} must not grant secrets access")
        if kind == "Role" and meta.get("name") == "compute-controller-inference":
            for rule in doc.get("rules") or []:
                resources = rule.get("resources") or []
                verbs = set(rule.get("verbs") or [])
                if "deployments" in resources or "leaderworkersets" in resources:
                    if verbs != {"get"}:
                        raise SystemExit(
                            f"Role/{meta.get('name')} must only grant 'get' on parent deployments/leaderworkersets, got {sorted(verbs)}"
                        )
                if "deployments/scale" in resources:
                    if rule.get("resourceNames") != ["glimmer15-mia"]:
                        raise SystemExit(f"Unexpected deployments/scale resourceNames: {rule.get('resourceNames')}")
                if "leaderworkersets/scale" in resources:
                    if rule.get("resourceNames") != ["glm53-native-tp2"]:
                        raise SystemExit(f"Unexpected leaderworkersets/scale resourceNames: {rule.get('resourceNames')}")
        if kind == "ClusterRole" and meta.get("name") == "compute-controller-kueue":
            for rule in doc.get("rules") or []:
                kueue_resource_names.extend(rule.get("resourceNames") or [])

if sorted(role_namespaces) != ["build-jobs", "compute", "inference", "kube-system"]:
    raise SystemExit(f"Unexpected Role namespaces: {sorted(role_namespaces)}")
if sorted(kueue_resource_names) != ["spark-exclusive", "spark-residual"]:
    raise SystemExit(f"Unexpected ClusterQueue resourceNames: {sorted(kueue_resource_names)}")
PY

    # Verify zero external dependencies in tools/compute-controller/go.mod.
    if grep -Eq '^[[:space:]]*require([[:space:]]|\()' "${GO_DIR}/go.mod"; then
        echo "tools/compute-controller/go.mod must have zero external dependencies." >&2
        return 1
    fi

    if [[ "${manifests_only}" == "true" ]]; then
        echo "ComputeReservation CRD, staged Flux manifests, and RBAC boundaries validated successfully."
        return 0
    fi

    # Run Go vet and race-enabled unit test suite.
    (
        cd "${GO_DIR}"
        run_go vet ./...
        run_go test -count=1 -race ./...
    )

    echo "ComputeReservation CRD, staged Flux manifests, RBAC boundaries, and compute-controller Go tests validated successfully."
}

main "$@"
