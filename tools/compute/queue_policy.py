#!/usr/bin/env python3
"""Check the actual Helm webhook scope and queue invariants without a Kubernetes client."""

import json
import re
import subprocess
import tempfile
from pathlib import Path

from labrun.jobs import HARDWARE_NODE, QUEUE

ROOT = Path(__file__).resolve().parent
APPS = ROOT.parents[1] / "kubernetes/apps"
CONTROLLER = APPS / "kube-system/kueue/app"
POLICY = APPS / "build/compute-queue/app/queue.yaml"
HOST = "kubernetes.io/hostname"
NAMESPACE = "kubernetes.io/metadata.name"


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def yaml_documents(text):
    raw = subprocess.check_output(["yq", "-N", "-o=json", "-I=0", ".", "-"],
                                  input=text, text=True)
    return [obj for line in raw.splitlines() if (obj := json.loads(line))]


def manifest(path):
    doc, = yaml_documents(path.read_text())
    return doc


def pull(directory, source_path=CONTROLLER / "ocirepository.yaml"):
    source = manifest(source_path)["spec"]
    ref = source["ref"]
    require(re.fullmatch("sha256:[a-f0-9]{64}", ref["digest"]), "missing immutable chart reference")
    # Helm OCI pulls accept a digest. A moved tag cannot change what the drill installs.
    subprocess.run(["helm", "pull", "--kubeconfig", "/dev/null", f"{source['url']}@{ref['digest']}",
                    "--destination", str(directory)], check=True, timeout=120)
    chart, = directory.glob("*.tgz")
    meta, = yaml_documents(subprocess.check_output(
        ["helm", "show", "chart", "--kubeconfig", "/dev/null", str(chart)], text=True))
    require(meta["name"] == source["url"].split("/")[-1] and meta["version"] == ref["tag"],
            "OCI tag/digest mismatch")
    return chart


def render_chart(chart, release):
    spec = release["spec"]
    raw = subprocess.check_output(
        ["helm", "template", "--kubeconfig", "/dev/null", spec["releaseName"], str(chart),
         "--namespace", spec["targetNamespace"], "--values", "-"],
        input=json.dumps(spec["values"]), text=True, timeout=60)
    # Apply the HelmRelease's actual post-render patch instead of checking a
    # different set of CRDs from the ones that Flux will manage.
    renderer, = spec["postRenderers"]
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp)
        (path / "chart.yaml").write_text(raw)
        (path / "kustomization.yaml").write_text(json.dumps({
            "apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization",
            "resources": ["chart.yaml"], **renderer["kustomize"]}))
        rendered = subprocess.check_output(["kustomize", "build", tmp], text=True, timeout=60)
    crds = [d for d in yaml_documents(rendered) if d["kind"] == "CustomResourceDefinition"]
    require(crds and all(c["metadata"]["annotations"].get("helm.sh/resource-policy") == "keep"
                         for c in crds), "Helm could delete Kueue state on uninstall")
    return rendered


def validate(objects, queues, namespace="build", node=HARDWARE_NODE, device="nvidia.com/gpu"):
    ns = {"matchLabels": {NAMESPACE: namespace}}
    expected = {"matchLabels": {QUEUE: "heavy"}}
    jobs = set()
    for obj in objects:
        if obj["kind"] not in ("MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"):
            continue
        for hook in obj["webhooks"]:
            rules = hook["rules"]
            if all(rule["apiGroups"] == ["kueue.x-k8s.io"] for rule in rules):
                continue
            name = hook["name"]
            require(hook.get("namespaceSelector") == ns, f"{name} reaches outside {namespace}")
            if all(r["apiGroups"] == [""] and r["resources"] == ["pods"] for r in rules):
                require(hook.get("failurePolicy") == "Ignore", f"{name} could block ordinary pods")
                continue
            require(hook.get("objectSelector") == expected, f"{name} can intercept unlabelled applications")
            if name in ("mjob.kb.io", "vjob.kb.io"):
                require(hook.get("failurePolicy") == "Fail", "managed submissions must fail closed")
                require(all(r["apiGroups"] == ["batch"] and r["resources"] == ["jobs"] for r in rules)
                        and any("CREATE" in r["operations"] and "v1" in r["apiVersions"] for r in rules),
                        "unexpected Job integration")
                jobs.add(name)
    require(jobs == {"mjob.kb.io", "vjob.kb.io"}, "missing admission webhooks")
    config, = [m for m in objects if m["kind"] == "ConfigMap" and m["metadata"]["name"] == "kueue-manager-config"]
    manager, = yaml_documents(config["data"]["controller_manager_config.yaml"])
    require(manager["managedJobsNamespaceSelector"] == ns, "manager and webhooks disagree")
    require(manager["integrations"]["frameworks"] == ["batch/job"], "unexpected job integration")
    require(manager["manageJobsWithoutQueueName"] is False, "unlabelled Jobs must remain independent")
    ready = manager["waitForPodsReady"]
    require(ready["timeout"] == "95m" and ready["requeuingStrategy"]["backoffLimitCount"] == 0,
            "review the cold build timeout and automatic requeue policy")
    cq, = [o["spec"] for o in queues if o["kind"] == "ClusterQueue"]
    require(cq["namespaceSelector"] == ns and cq["queueingStrategy"] == "StrictFIFO"
            and not cq.get("cohortName") and not cq.get("cohort")
            and cq["preemption"] == {"withinClusterQueue": "Never"}, "queue scope or order changed")
    group, = cq["resourceGroups"]
    flavor, = group["flavors"]
    quota = {r["name"]: r["nominalQuota"] for r in flavor["resources"]}
    require(quota["pods"] == "1" and quota[device] == "1", "only one heavy pod may run")
    worker, = [o for o in queues if o["kind"] == "ResourceFlavor"]
    require(worker["spec"]["nodeLabels"] == {HOST: node}, "unexpected worker pool")
    local, = [o for o in queues if o["kind"] == "LocalQueue"]
    require(local["metadata"] == {"name": "heavy", "namespace": namespace}
            and local["spec"]["clusterQueue"] == "compute-heavy", "wrong local queue")
    require("stopPolicy" not in local["spec"], "Flux must not own the runtime hold")
    priorities = {o["metadata"]["name"]: o["value"] for o in queues if o["kind"] == "WorkloadPriorityClass"}
    require(priorities["compute-interactive"] > priorities["compute-normal"] > priorities["compute-background"],
            "unexpected priority order")


def checked_chart(directory):
    release = manifest(CONTROLLER / "helmrelease.yaml")
    chart = pull(directory)
    policy = yaml_documents(POLICY.read_text())
    objects = yaml_documents(render_chart(chart, release))
    validate(objects, policy)
    return chart, release, policy


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        checked_chart(Path(tmp))
    print("Kueue application webhooks confined to build, opt-in Jobs, one heavy slot")
