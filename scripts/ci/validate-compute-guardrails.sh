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
    # (hostPath), while compute has ZERO privileged or hostPath exemptions, and
    # rule 3b restricts PriorityClass compute-reservation-control in compute
    # strictly to compute-controller (matching both label and serviceAccountName).
    yq eval-all -o=json '[.]' "${GUARDRAILS_DIR}/validating-admission-policies.yaml" > "${tmpdir}/vap.json"
    python3 - "${tmpdir}/vap.json" "${ROOT_DIR}/sparks/build" "${COMPUTE_DIR}/compute-controller/app/deployment.yaml" <<'PY'
import json
import pathlib
import re
import subprocess
import sys

vap_docs = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
build_templates_dir = pathlib.Path(sys.argv[2])
controller_deploy_path = pathlib.Path(sys.argv[3])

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

# Rule 3b: evaluate the actual CEL expression for compute-reservation-control
# against positive and negative pod admission fixtures (plus the real
# compute-controller Deployment pod template).
res_ctrl_rule = next(
    (v for v in validations if "compute-reservation-control" in (v.get("expression") or "")),
    None,
)
assert res_ctrl_rule is not None, "missing rule 3b (compute-reservation-control) in compute-pod-guardrails"
res_ctrl_expr = res_ctrl_rule["expression"]
assert 'request.namespace in ["kube-system", "compute-system"]' in res_ctrl_expr, (
    "rule 3b must keep broad namespace allowlist restricted to kube-system and compute-system"
)
assert 'object.metadata.labels["app.kubernetes.io/name"] == "compute-controller"' in res_ctrl_expr, (
    "rule 3b must require app.kubernetes.io/name == compute-controller in compute"
)
assert 'object.spec.?serviceAccountName.orValue("") == "compute-controller"' in res_ctrl_expr, (
    "rule 3b must require spec.serviceAccountName == compute-controller in compute"
)

_TOKEN_RE = re.compile(
    r'\s*(?:(\|\||&&|==|!=|\.\?|[()\[\],!.])|("(?:[^"\\]|\\.)*")|([A-Za-z_][A-Za-z0-9_]*))'
)


class _Opt:
    def __init__(self, present, value=None):
        self.present = present
        self.value = value


def _tokenize_cel(expr):
    tokens = []
    pos = 0
    while pos < len(expr):
        m = _TOKEN_RE.match(expr, pos)
        if not m:
            raise AssertionError(f"Unexpected CEL token at offset {pos}: {expr[pos:pos+30]!r}")
        if m.group(1):
            tokens.append(("OP", m.group(1)))
        elif m.group(2):
            tokens.append(("STR", json.loads(m.group(2))))
        else:
            ident = m.group(3)
            tokens.append(("OP", "in") if ident == "in" else ("ID", ident))
        pos = m.end()
    tokens.append(("EOF", ""))
    return tokens


class _CELParser:
    def __init__(self, tokens):
        self.tokens = tokens
        self.i = 0

    def peek(self):
        return self.tokens[self.i]

    def eat(self, kind=None, val=None):
        tok = self.tokens[self.i]
        if (kind is not None and tok[0] != kind) or (val is not None and tok[1] != val):
            raise AssertionError(f"Expected ({kind}, {val}), got {tok}")
        self.i += 1
        return tok

    def parse(self):
        node = self.parse_or()
        self.eat("EOF")
        return node

    def parse_or(self):
        left = self.parse_and()
        while self.peek() == ("OP", "||"):
            self.eat("OP", "||")
            left = ("or", left, self.parse_and())
        return left

    def parse_and(self):
        left = self.parse_rel()
        while self.peek() == ("OP", "&&"):
            self.eat("OP", "&&")
            left = ("and", left, self.parse_rel())
        return left

    def parse_rel(self):
        left = self.parse_unary()
        if self.peek()[0] == "OP" and self.peek()[1] in ("==", "!=", "in"):
            op = self.eat("OP")[1]
            return (op, left, self.parse_unary())
        return left

    def parse_unary(self):
        if self.peek() == ("OP", "!"):
            self.eat("OP", "!")
            return ("not", self.parse_unary())
        return self.parse_postfix()

    def parse_postfix(self):
        node = self.parse_primary()
        while True:
            tok = self.peek()
            if tok == ("OP", ".?"):
                self.eat("OP", ".?")
                field = self.eat("ID")[1]
                node = ("opt_attr", node, field)
            elif tok == ("OP", "."):
                self.eat("OP", ".")
                field = self.eat("ID")[1]
                if self.peek() == ("OP", "("):
                    self.eat("OP", "(")
                    args = []
                    if self.peek() != ("OP", ")"):
                        args.append(self.parse_or())
                        while self.peek() == ("OP", ","):
                            self.eat("OP", ",")
                            args.append(self.parse_or())
                    self.eat("OP", ")")
                    node = ("method", node, field, args)
                else:
                    node = ("attr", node, field)
            elif tok == ("OP", "["):
                self.eat("OP", "[")
                key = self.parse_or()
                self.eat("OP", "]")
                node = ("index", node, key)
            else:
                break
        return node

    def parse_primary(self):
        tok = self.peek()
        if tok == ("OP", "("):
            self.eat("OP", "(")
            node = self.parse_or()
            self.eat("OP", ")")
            return node
        if tok == ("OP", "["):
            self.eat("OP", "[")
            items = []
            if self.peek() != ("OP", "]"):
                items.append(self.parse_or())
                while self.peek() == ("OP", ","):
                    self.eat("OP", ",")
                    items.append(self.parse_or())
            self.eat("OP", "]")
            return ("list", items)
        if tok[0] == "STR":
            return ("lit", self.eat("STR")[1])
        if tok == ("ID", "has"):
            self.eat("ID", "has")
            self.eat("OP", "(")
            target = self.parse_postfix()
            self.eat("OP", ")")
            return ("has", target)
        if tok[0] == "ID":
            return ("id", self.eat("ID")[1])
        raise AssertionError(f"Unexpected CEL primary token: {tok}")


def _eval_cel(node, env):
    op = node[0]
    if op == "lit":
        return node[1]
    if op == "id":
        return env[node[1]]
    if op == "list":
        return [_eval_cel(item, env) for item in node[1]]
    if op == "or":
        return bool(_eval_cel(node[1], env) or _eval_cel(node[2], env))
    if op == "and":
        return bool(_eval_cel(node[1], env) and _eval_cel(node[2], env))
    if op == "not":
        return not bool(_eval_cel(node[1], env))
    if op == "==":
        return _eval_cel(node[1], env) == _eval_cel(node[2], env)
    if op == "!=":
        return _eval_cel(node[1], env) != _eval_cel(node[2], env)
    if op == "in":
        return _eval_cel(node[1], env) in _eval_cel(node[2], env)
    if op == "has":
        target = node[1]
        if target[0] != "attr":
            raise AssertionError(f"has() requires attribute selection, got {target}")
        parent = _eval_cel(target[1], env)
        return isinstance(parent, dict) and target[2] in parent and parent[target[2]] is not None
    if op == "attr":
        parent = _eval_cel(node[1], env)
        if not isinstance(parent, dict) or node[2] not in parent or parent[node[2]] is None:
            raise KeyError(f"missing field {node[2]!r}")
        return parent[node[2]]
    if op == "opt_attr":
        parent = _eval_cel(node[1], env)
        if isinstance(parent, dict) and node[2] in parent and parent[node[2]] is not None:
            return _Opt(True, parent[node[2]])
        return _Opt(False)
    if op == "method":
        recv = _eval_cel(node[1], env)
        if node[2] == "orValue":
            assert isinstance(recv, _Opt) and len(node[3]) == 1
            return recv.value if recv.present else _eval_cel(node[3][0], env)
        raise AssertionError(f"Unsupported CEL method: {node[2]}")
    if op == "index":
        container = _eval_cel(node[1], env)
        key = _eval_cel(node[2], env)
        return container[key]
    raise AssertionError(f"Unsupported CEL AST node: {node}")


res_ctrl_ast = _CELParser(_tokenize_cel(res_ctrl_expr)).parse()


def _check_rule_3b(namespace, pod_obj, expected, desc):
    actual = _eval_cel(res_ctrl_ast, {"request": {"namespace": namespace}, "object": pod_obj})
    assert actual is expected, f"rule 3b {desc}: got {actual!r}, expected {expected!r}"


# Cross-check the actual compute-controller Deployment pod template against rule 3b.
deploy_docs = json.loads(
    subprocess.check_output(["yq", "eval-all", "-o=json", "[.]", str(controller_deploy_path)], text=True)
)
controller_deploy = next(
    (d for d in deploy_docs if d.get("kind") == "Deployment" and (d.get("metadata") or {}).get("name") == "compute-controller"),
    None,
)
assert controller_deploy is not None, f"missing Deployment/compute-controller in {controller_deploy_path}"
controller_ns = (controller_deploy.get("metadata") or {}).get("namespace")
controller_pod_tmpl = (controller_deploy.get("spec") or {}).get("template") or {}
assert controller_ns == "compute", f"expected compute-controller in namespace compute, got {controller_ns!r}"
_check_rule_3b(controller_ns, controller_pod_tmpl, True, "live compute-controller Deployment pod template")

# Additional positive controls.
_check_rule_3b(
    "kube-system",
    {"metadata": {"labels": {"app.kubernetes.io/name": "spark-memguard"}}, "spec": {"priorityClassName": "compute-reservation-control"}},
    True,
    "kube-system pod with compute-reservation-control",
)
_check_rule_3b(
    "compute-system",
    {"metadata": {}, "spec": {"priorityClassName": "compute-reservation-control"}},
    True,
    "compute-system pod with compute-reservation-control",
)
_check_rule_3b(
    "compute",
    {"metadata": {"labels": {"app.kubernetes.io/name": "user-job"}}, "spec": {"priorityClassName": "compute-interactive", "serviceAccountName": "default"}},
    True,
    "unrelated compute pod with non-control priorityClassName",
)

# Negative controls: arbitrary pods in compute (or other namespaces) claiming compute-reservation-control.
_check_rule_3b(
    "compute",
    {"metadata": {"labels": {"app.kubernetes.io/name": "user-job"}}, "spec": {"priorityClassName": "compute-reservation-control", "serviceAccountName": "default"}},
    False,
    "unrelated compute pod claiming compute-reservation-control",
)
_check_rule_3b(
    "compute",
    {"metadata": {}, "spec": {"priorityClassName": "compute-reservation-control"}},
    False,
    "unlabeled compute pod claiming compute-reservation-control",
)
_check_rule_3b(
    "compute",
    {"metadata": {"labels": {"app.kubernetes.io/name": "compute-controller"}}, "spec": {"priorityClassName": "compute-reservation-control", "serviceAccountName": "default"}},
    False,
    "compute pod spoofing compute-controller label with wrong serviceAccountName",
)
_check_rule_3b(
    "compute",
    {"metadata": {"labels": {"app.kubernetes.io/name": "compute-controller"}}, "spec": {"priorityClassName": "compute-reservation-control"}},
    False,
    "compute pod spoofing compute-controller label without serviceAccountName",
)
_check_rule_3b(
    "compute",
    {"metadata": {"labels": {"app.kubernetes.io/name": "user-job"}}, "spec": {"priorityClassName": "compute-reservation-control", "serviceAccountName": "compute-controller"}},
    False,
    "compute pod with compute-controller SA but wrong app label",
)
_check_rule_3b(
    "build-jobs",
    {"metadata": {"labels": {"app.kubernetes.io/name": "compute-controller"}}, "spec": {"priorityClassName": "compute-reservation-control", "serviceAccountName": "compute-controller"}},
    False,
    "build-jobs pod spoofing compute-controller label and SA",
)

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
