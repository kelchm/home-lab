"""Render a trusted recipe. Reading the pinned manifests here does not contact Kubernetes."""

import json
import re
import subprocess
from dataclasses import asdict
from pathlib import Path

from . import CUDA, ID, PREFIX, REQUEST, Error, canonical, timestamp

ROOT = Path(__file__).resolve().parents[3]
WORKER = Path(__file__).resolve().parents[1] / "worker"
POOL = PREFIX + "pool"
SLOT = PREFIX + "slot"
QUEUE = "kueue.x-k8s.io/queue-name"
PRIORITY = "kueue.x-k8s.io/priority-class"
BUILDER = "kubernetes/apps/build/spark-builder/app/statefulset.yaml"
RUNTIME = "sparks/inference/k8s/glm53-native-tp2.yaml"
# Use the same helper on arm64 and amd64. Neither image contains model weights.
PYTHON = "docker.io/library/python:3.13-alpine@sha256:2dafa4c95926379dcc636436837cce19e084c7c42cf65f141e011529febca06e"
HARDWARE_NODE = "k8s-prod-spark-1"
OUTPUT = "/var/mnt/spark-data/compute-pilot"
LOCAL_OUTPUT = "/var/local/compute-test"


def pinned_image(manifest, selector):
    image = subprocess.check_output(["yq", "-r", selector, str(ROOT / manifest)], text=True).strip()
    if not re.fullmatch(r"[^\s]+@sha256:[a-f0-9]{64}", image):
        raise Error(f"expected one digest-pinned image in {manifest}")
    return image


def tensorfold(revision):
    recipe = json.loads((WORKER / "glm53-mia.json").read_text())
    pin = recipe["build"]
    source = recipe["source"]
    url = f"https://raw.githubusercontent.com/kelchm/spark-inference/{source}/recipes/glm53-mia/Dockerfile"
    # Use the published recipe's build stage. No registry push or local Docker import.
    args = {
        "BASE_IMAGE": pin["base_image"], "RUNTIME_IMAGE": pin["runtime_image"],
        "ZIG_VERSION": pin["zig_version"], "ZIG_SHA256": pin["zig_sha256"],
        "ZIG_CPU": pin["zig_cpu"], "SM": pin["sm"], "TOOLS": "1", "ZIG_JOBS": "4",
        "TF_REPO": "https://github.com/kelchm/TensorFold.git", "TF_REF": revision,
    }
    flags = ["--opt", "target=smoke-output"]
    for key, value in args.items():
        flags += ["--opt", f"build-arg:{key}={value}"]
    return {"LAB_DOCKERFILE": url, "LAB_DOCKERFILE_SHA": recipe["dockerfileSHA256"]}, flags


def output_root(req):
    return OUTPUT if req.recipe == CUDA else LOCAL_OUTPUT


def images(hardware):
    builder = pinned_image(BUILDER, '.spec.template.spec.containers[] | select(.name == "buildkit") | .image')
    runtime = pinned_image(RUNTIME, 'select(.kind == "LeaderWorkerSet") | .spec.leaderWorkerTemplate.leaderTemplate.spec.containers[0].image') if hardware else PYTHON
    return builder, runtime


def render(req, queued=False, *, pins=None):
    gpu = req.recipe == CUDA
    if not queued and req.priority != "normal":
        raise Error("priority requires the queue")
    builder, runtime = pins or images(gpu)
    build_env, flags = tensorfold(req.revision) if gpu else ({}, [])
    path = output_root(req)
    labels = {ID: req.id, PREFIX + "recipe": req.recipe}
    if queued:
        labels.update({QUEUE: "heavy", PRIORITY: "compute-" + req.priority})
    env = {"LAB_REVISION": req.revision, "LAB_RECIPE": req.recipe, "LAB_REQUEST": req.fingerprint,
           "LAB_END": str(timestamp(req.expiresAt))}

    def variables(extra):
        return [
            {"name": "POD_UID", "valueFrom": {"fieldRef": {"fieldPath": "metadata.uid"}}},
            {"name": "JOB_UID", "valueFrom": {
                "fieldRef": {"fieldPath": "metadata.labels['batch.kubernetes.io/controller-uid']"}}},
        ] + [{"name": k, "value": v} for k, v in {**env, **extra}.items()]

    out = {"name": "runs", "mountPath": "/out", "subPathExpr": "$(JOB_UID)/$(POD_UID)"}
    # The recipe never receives Kubernetes credentials. Separate each attempt, including replacements.
    setup = {
        "name": "prepare", "image": builder, "command": ["sh", "-ec", (WORKER / "prepare.sh").read_text()],
        "env": variables({"NVIDIA_VISIBLE_DEVICES": "void"}),
        "securityContext": {"runAsUser": 0, "allowPrivilegeEscalation": False},
        "volumeMounts": [{"name": "runs", "mountPath": "/runs"}, {"name": "cache", "mountPath": "/cache"}],
        "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"memory": "64Mi"}},
    }
    build = {
        "name": "build", "image": builder,
        "command": ["sh", "-ec", (WORKER / "build.sh").read_text(), "lab-build", *flags],
        "env": variables({"NVIDIA_VISIBLE_DEVICES": "void", **build_env}),
        "securityContext": {"runAsUser": 1000, "seccompProfile": {"type": "Unconfined"},
                            "appArmorProfile": {"type": "Unconfined"}},
        "resources": {"requests": {"cpu": "100m", "memory": "64Mi"},
                      "limits": {"cpu": "14" if gpu else "2", "memory": "24Gi" if gpu else "1Gi"}},
        "volumeMounts": [out, {"name": "cache", "mountPath": "/home/user/.local/share/buildkit"}],
    }
    slot = "nvidia.com/gpu" if gpu else SLOT
    test = {
        "name": "check", "image": runtime, "env": variables({}),
        "command": ["python3", "-I", "-c", (WORKER / "check.py").read_text()],
        "securityContext": {"runAsUser": 1000, "allowPrivilegeEscalation": False,
                            "capabilities": {"drop": ["ALL"]}},
        "resources": {"requests": {"cpu": "100m", "memory": "64Mi", slot: "1"},
                      "limits": {"cpu": "2", "memory": "2Gi" if gpu else "256Mi", slot: "1"}},
        "volumeMounts": [out],
    }
    deadline = 5400 if gpu else 180
    pod = {
        "restartPolicy": "Never", "automountServiceAccountToken": False, "enableServiceLinks": False,
        "activeDeadlineSeconds": deadline, "terminationGracePeriodSeconds": 15,
        "initContainers": [setup, build], "containers": [test],
        "volumes": [{"name": name, "hostPath": {"path": f"{path}/{name}", "type": "DirectoryOrCreate"}}
                    for name in ("runs", "cache")],
        "nodeSelector": {POOL: "fixture"},
        "affinity": {"podAntiAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": [{
            "topologyKey": "kubernetes.io/hostname",
            "labelSelector": {"matchExpressions": [{"key": ID, "operator": "Exists"}]},
        }]}},
    }
    if gpu:
        pod.update(runtimeClassName="nvidia",
                   nodeSelector={"kubernetes.io/hostname": HARDWARE_NODE, "kubernetes.io/arch": "arm64"},
                   tolerations=[{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}])
    return {
        "apiVersion": "batch/v1", "kind": "Job",
        "metadata": {"name": req.name, "namespace": "build" if gpu else "compute-test",
                     "labels": labels, "annotations": {REQUEST: canonical(asdict(req))}},
        "spec": {"suspend": queued, "backoffLimit": 0, "activeDeadlineSeconds": deadline,
                 "template": {"metadata": {"labels": {ID: req.id}}, "spec": pod}},
    }
