"""Turn the fixed pilot into a CPU publisher and an independently admitted check."""

import json

from . import BUILD_FILES, CUDA, ID, VERSION, Error, canonical, digest, timestamp
from .jobs import PRIORITY, PYTHON, WORKER, output_root, render
from .state import receipt
from .workflow import KIND, PARENT, PLAN, STAGE, inputs


def name(run, stage):
    return f"run-{run['metadata']['uid']}-{stage}"


def gate(run, req, stage):
    meta = run["metadata"]
    values = {
        "RUN_UID": meta["uid"],
        "STAGE": stage,
        "LAB_END": str(timestamp(req.expiresAt)),
        "RUN_PATH": f"/apis/{VERSION}/namespaces/{meta['namespace']}/labruns/{req.id}",
        "NVIDIA_VISIBLE_DEVICES": "void",
    }
    fields = {
        "POD_UID": "metadata.uid",
        "JOB_UID": "metadata.labels['batch.kubernetes.io/controller-uid']",
        "NODE_NAME": "spec.nodeName",
    }
    return {
        "name": "permit",
        "image": PYTHON,
        "command": ["python3", "-I", "-c", (WORKER / "permit.py").read_text()],
        "env": (
            [{"name": k, "value": v} for k, v in values.items()]
            + [{"name": k, "valueFrom": {"fieldRef": {"fieldPath": v}}} for k, v in fields.items()]
        ),
        "volumeMounts": [{"name": "permit", "mountPath": "/permit", "readOnly": True}],
        "securityContext": {
            "runAsNonRoot": True,
            "runAsUser": 1000,
            "readOnlyRootFilesystem": True,
            "allowPrivilegeEscalation": False,
            "capabilities": {"drop": ["ALL"]},
            "seccompProfile": {"type": "RuntimeDefault"},
        },
        "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"memory": "64Mi"}},
    }


def template(run, pins, node, stage):
    req = inputs(run)
    meta = run["metadata"]
    job = render(req, queued=True, pins=pins)
    parent = {"apiVersion": VERSION, "kind": KIND, "uid": meta["uid"], "name": req.id}
    labels = {PARENT: meta["uid"], STAGE: stage}
    job["metadata"].update(name=name(run, stage), ownerReferences=[parent], namespace=meta["namespace"])
    # Legacy discovery keys on the Job's run label. Keep it only on the pod so
    # the existing anti-affinity fence covers both paths during migration.
    job["metadata"]["labels"].pop(ID)
    job["metadata"]["labels"].update(labels)
    del job["metadata"]["annotations"]
    template = job["spec"]["template"]
    template["metadata"]["labels"].update(labels)
    pod = template["spec"]
    pod["nodeSelector"]["kubernetes.io/hostname"] = node
    pod["serviceAccountName"] = "compute-starter"
    pod["volumes"].append(
        {
            "name": "permit",
            "projected": {
                "sources": [
                    {"serviceAccountToken": {"path": "token", "expirationSeconds": 600}},
                    {"configMap": {"name": "kube-root-ca.crt", "items": [{"key": "ca.crt", "path": "ca.crt"}]}},
                ]
            },
        }
    )
    setup, build = pod["initContainers"]
    (worker,) = pod["containers"]
    pod["initContainers"] = [gate(run, req, stage), setup]
    if stage == "build":
        pod["initContainers"].append(build)
        worker.update(
            name="publish",
            image=PYTHON,
            resources={"requests": {"cpu": "100m", "memory": "64Mi"}, "limits": {"memory": "256Mi"}},
        )
        worker["env"].append({"name": "LAB_STAGE", "value": "publish"})
        pod.pop("runtimeClassName", None)
    else:
        pod["volumes"] = [v for v in pod["volumes"] if v["name"] != "cache"]
        setup["volumeMounts"] = [v for v in setup["volumeMounts"] if v["name"] != "cache"]
        setup["env"].append({"name": "LAB_STAGE", "value": "check"})
        worker["volumeMounts"].append({"name": "input", "mountPath": "/input", "readOnly": True})
        worker["env"].append({"name": "LAB_STAGE", "value": "check"})
    job["spec"]["podReplacementPolicy"] = "Failed"
    return job


def freeze(run, pins, worker):
    """Capture both trusted templates once, including script bytes and resolved image digests."""
    stages = ("build", "check") if run["spec"]["goal"] == "Check" else ("build",)
    plan = {"version": 1, "jobs": {s: template(run, pins, worker, s) for s in stages}}
    return {
        "apiVersion": "v1",
        "kind": "ConfigMap",
        "immutable": True,
        "metadata": {
            "name": name(run, "plan"),
            "namespace": run["metadata"]["namespace"],
            "ownerReferences": plan["jobs"]["build"]["metadata"]["ownerReferences"],
        },
        "data": {"plan": canonical(plan)},
    }


def child(run, frozen, now):
    req = inputs(run)
    state = run["status"]
    stage = state["stage"]
    if (
        not frozen
        or frozen.get("immutable") is not True
        or state["plan"] != digest(frozen.get("data"))
        or frozen["metadata"]["name"] != name(run, "plan")
    ):
        raise Error("missing or changed run plan")
    plan = json.loads(frozen["data"]["plan"])
    if plan["version"] != 1:
        raise Error("unknown run plan version")
    job = plan["jobs"][stage]
    if (
        frozen["metadata"].get("ownerReferences") != job["metadata"]["ownerReferences"]
        or job["metadata"]["ownerReferences"][0]["uid"] != run["metadata"]["uid"]
    ):
        raise Error("plan owner mismatch")
    job["metadata"]["annotations"] = {PLAN: state["plan"]}
    job["metadata"]["labels"][PRIORITY] = "compute-" + run["spec"]["priority"]
    pod = job["spec"]["template"]["spec"]
    if stage == "check":
        artifact = state["artifact"]
        receipt(canonical(artifact), req, artifact["job"], expected_files=BUILD_FILES)
        directory = f"{output_root(req)}/runs/{artifact['job']}/{artifact['attempt']}"
        pod["volumes"].append({"name": "input", "hostPath": {"type": "Directory", "path": directory}})
        pod["containers"][0]["env"].append({"name": "LAB_DIGESTS", "value": canonical(artifact["files"])})
    duration = min(timestamp(req.expiresAt) - now, 5400 if req.recipe == CUDA and stage == "build" else 300)
    if duration <= 0:
        raise Error("expired")
    job["spec"]["activeDeadlineSeconds"] = duration
    pod["activeDeadlineSeconds"] = duration
    return job
