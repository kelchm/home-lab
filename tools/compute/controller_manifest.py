#!/usr/bin/env python3
"""Render a reviewable controller bundle outside Flux. Never contact Kubernetes."""

import argparse
import json
import re
from pathlib import Path

from labrun import digest
from labrun.jobs import HARDWARE_NODE, PYTHON, images

ROOT = Path(__file__).resolve().parent
APP = "compute-controller"
STARTER = "compute-starter"
GROUP = "compute.home.kelch.io"


def rule(group, resources, verbs):
    return {"apiGroups": [group], "resources": resources.split(), "verbs": verbs.split()}


def bundle(*, fixture_worker=None, hardware_revision=None):
    if bool(fixture_worker) == bool(hardware_revision):
        raise ValueError("choose one target")
    if fixture_worker and not re.fullmatch(r"lab-[0-9a-f]{12}-worker", fixture_worker):
        raise ValueError("expected the worker from a disposable lab kind cluster")
    if hardware_revision and not re.fullmatch(r"[a-f0-9]{40}", hardware_revision):
        raise ValueError("pin a reviewed, published engine commit")
    worker = fixture_worker or HARDWARE_NODE
    ns = "compute-test" if fixture_worker else "build"
    config = {
        "namespace": ns,
        "worker": worker,
        "images": images(not fixture_worker),
        "profile": "fixture-v1" if fixture_worker else "spark1-v1",
        "revision": hardware_revision,
    }
    objects = []

    def resource(kind, name, **values):
        version = "v1" if kind in ("ConfigMap", "ServiceAccount") else "rbac.authorization.k8s.io/v1"
        meta = {"name": name}
        if not kind.startswith("Cluster"):
            meta["namespace"] = ns
        objects.append({"apiVersion": version, "kind": kind, "metadata": meta, **values})

    def bind(account, role, *, cluster=False):
        prefix = "Cluster" if cluster else ""
        resource(
            prefix + "RoleBinding",
            role,
            roleRef={"apiGroup": "rbac.authorization.k8s.io", "kind": prefix + "Role", "name": role},
            subjects=[{"kind": "ServiceAccount", "name": account, "namespace": ns}],
        )

    resource("ServiceAccount", APP)
    resource("ServiceAccount", STARTER, automountServiceAccountToken=False)
    resource(
        "Role",
        APP,
        rules=[
            rule(GROUP, "labruns", "list"),
            rule(GROUP, "labruns/status", "patch"),
            rule("batch", "jobs", "list create patch delete"),
            rule("", "pods", "list"),
            rule("", "configmaps", "get create"),
            rule("kueue.x-k8s.io", "workloads", "list"),
            {**rule("kueue.x-k8s.io", "localqueues", "get"), "resourceNames": ["heavy"]},
        ],
    )
    bind(APP, APP)
    resource("Role", STARTER, rules=[rule(GROUP, "labruns", "get")])
    bind(STARTER, STARTER)
    node_role = f"{APP}-{ns}-worker"
    resource("ClusterRole", node_role, rules=[{**rule("", "nodes", "get"), "resourceNames": [worker]}])
    bind(APP, node_role, cluster=True)
    # Human roles have no bindings by default. None can set status, create
    # arbitrary Jobs, read pod logs, execute in a pod or delete a run.
    for role, verbs in (
        ("viewer", "get list watch"),
        ("submitter", "get list watch create"),
        ("operator", "get list watch create patch"),
    ):
        resource("Role", "compute-" + role, rules=[rule(GROUP, "labruns", verbs)])

    files = {
        "labrun": ["__init__.py", "controller.py", "api.py", "workflow.py", "jobs.py", "stages.py", "state.py"],
        "worker": ["prepare.sh", "build.sh", "check.py", "permit.py", "glm53-mia.json"],
    }
    sources = {file: (ROOT / folder / file).read_text() for folder, names in files.items() for file in names}
    source = APP + "-" + digest(sources)[:16]
    resource("ConfigMap", source, immutable=True, data=sources)
    selector = {"app.kubernetes.io/name": APP}
    scripts = [{"key": file, "path": f"{folder}/{file}"} for folder, names in files.items() for file in names]
    probe = {
        "exec": {
            "command": [
                "python3",
                "-I",
                "-c",
                "import os,time,sys;sys.exit(time.time()-os.stat('/tmp/healthy').st_mtime>60)",
            ]
        },
        "periodSeconds": 10,
    }
    pod = {
        "serviceAccountName": APP,
        "enableServiceLinks": False,
        "terminationGracePeriodSeconds": 10,
        "securityContext": {
            "runAsNonRoot": True,
            "runAsUser": 65532,
            "seccompProfile": {"type": "RuntimeDefault"},
        },
        "volumes": [
            {"name": "code", "configMap": {"name": source, "items": scripts}},
            {"name": "tmp", "emptyDir": {"sizeLimit": "8Mi"}},
        ],
        "containers": [
            {
                "name": "controller",
                "image": PYTHON,
                "command": [
                    "python3",
                    "-I",
                    "-B",
                    "-u",
                    "-c",
                    "import sys;sys.path.insert(0,'/opt/compute');from labrun.controller import main;main()",
                ],
                "env": [{"name": "WORKER_CONFIG", "value": json.dumps(config)}],
                "securityContext": {
                    "allowPrivilegeEscalation": False,
                    "readOnlyRootFilesystem": True,
                    "capabilities": {"drop": ["ALL"]},
                },
                "volumeMounts": [
                    {"name": "code", "mountPath": "/opt/compute", "readOnly": True},
                    {"name": "tmp", "mountPath": "/tmp"},
                ],
                "resources": {"requests": {"cpu": "50m", "memory": "64Mi"}, "limits": {"memory": "256Mi"}},
                "readinessProbe": probe,
                "livenessProbe": {**probe, "initialDelaySeconds": 30, "failureThreshold": 6},
            }
        ],
    }
    if fixture_worker:
        pod["nodeSelector"] = {"node-role.kubernetes.io/control-plane": ""}
        pod["tolerations"] = [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"}]
    else:
        pod["nodeSelector"] = {"kubernetes.io/arch": "amd64"}
    objects.append(
        {
            "apiVersion": "apps/v1",
            "kind": "Deployment",
            "metadata": {"name": APP, "namespace": ns},
            "spec": {
                "replicas": 1 if fixture_worker else 0,
                "strategy": {"type": "Recreate"},
                "selector": {"matchLabels": selector},
                "template": {"metadata": {"labels": selector}, "spec": pod},
            },
        }
    )
    return {"apiVersion": "v1", "kind": "List", "items": objects}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--fixture-worker")
    target.add_argument("--hardware-revision", help="review only, emits zero replicas")
    print(json.dumps(bundle(**vars(parser.parse_args())), indent=2))
