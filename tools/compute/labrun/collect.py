"""Copy a fixed set of files from a read-only mount and publish a verified bundle."""

import hashlib
import json
import subprocess
import sys
import tempfile
from pathlib import Path

from . import CUDA, FILES, RESULT, Error, canonical
from .jobs import HARDWARE_NODE, POOL, PYTHON, output_root
from .state import receipt, request_for

FIND = """
from pathlib import Path
import json
paths = list(Path('/out').glob('*/receipt.json'))
if len(paths) != 1:
    raise SystemExit("expected one completed attempt on disk")
path = paths[0]
if path.parent.is_symlink() or path.is_symlink() or not path.is_file() or path.stat().st_size > 4096:
    raise SystemExit("invalid receipt file")
rec = json.loads(path.read_bytes())
if rec['attempt'] != path.parent.name:
    raise SystemExit("receipt refers to a different attempt")
print(json.dumps(rec))
"""

# Only the selected run is mounted. Never extract a tar archive supplied by a build.
SEND = """
import os, shutil, stat, sys
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
with os.fdopen(fd, "rb") as stream:
    info = os.fstat(stream.fileno())
    if not stat.S_ISREG(info.st_mode) or info.st_size > 2**31:
        sys.exit("invalid artifact")
    shutil.copyfileobj(stream, sys.stdout.buffer)
"""


def reader(req, state):
    worker = state["node"] or (HARDWARE_NODE if req.recipe == CUDA else None)
    pod = {
        "automountServiceAccountToken": False, "restartPolicy": "Never",
        "activeDeadlineSeconds": 600, "terminationGracePeriodSeconds": 1,
        "nodeSelector": {"kubernetes.io/hostname": worker} if worker else {POOL: "fixture"},
        "securityContext": {"runAsNonRoot": True, "runAsUser": 1000,
                            "seccompProfile": {"type": "RuntimeDefault"}},
        "containers": [{"name": "reader", "image": PYTHON, "command": ["sleep", "590"],
                        "resources": {"requests": {"cpu": "10m", "memory": "32Mi"},
                                      "limits": {"memory": "96Mi", "cpu": "1"}},
                        "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                            "capabilities": {"drop": ["ALL"]}},
                        "volumeMounts": [{"name": "out", "readOnly": True, "mountPath": "/out"}]}],
        "volumes": [{"name": "out", "hostPath": {"type": "Directory",
                     "path": f"{output_root(req)}/runs/{state['uid']}"}}],
    }
    if req.recipe == CUDA:
        pod["tolerations"] = [{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}]
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"generateName": "lab-read-"}, "spec": pod}


def fetch(cluster, job, dest):
    req = request_for(job)
    state = cluster.status(job)
    if state["phase"] != "succeeded" and not state.get("recoverable"):
        raise Error(f"no verified result for {req.id} ({state['phase']})")
    return download(cluster, req, state, dest, files=FILES, directory_uid=state["uid"], job=job)


def download(cluster, req, state, dest, *, files, directory_uid, job=None):
    """Directories are keyed by the producing Job, even when the run outlives that Job."""
    dest = Path(dest).absolute()
    if dest.exists() or dest.is_symlink():
        raise Error("choose a new output directory")
    rec = state["result"]
    with tempfile.TemporaryDirectory(dir=dest.parent) as temp:
        root = Path(temp)
        pod = reader(req, {**state, "uid": directory_uid})
        created = json.loads(cluster.call("create", "-f", "-", "-o", "json", data=pod).stdout)
        name = created["metadata"]["name"]
        try:
            cluster.call("wait", "--for=condition=Ready", f"pod/{name}", "--timeout=90s", timeout=100)
            if not rec:
                # Only a completed Job with no surviving pod or archived receipt can use this path.
                response = cluster.call("exec", name, "--", "python3", "-I", "-c", FIND)
                rec = receipt(response.stdout, req, state["uid"])
                state.pop("recoverable")
                state.update(node=cluster.get("pod", name)["spec"]["nodeName"], result=rec,
                             phase="succeeded", reason="")
            for file in files:
                with (root / file).open("x+b") as buf:
                    cluster.call("exec", name, "--", "python3", "-I", "-c", SEND, f"/out/{rec['attempt']}/{file}",
                                 stdout=buf, timeout=240)
                    buf.seek(0)
                    if hashlib.file_digest(buf, "sha256").hexdigest() != rec["files"][file]:
                        raise Error(f"checksum mismatch for {file}")
        finally:
            try:
                cluster.call("delete", "pod", name, "--ignore-not-found", "--wait=false")
            except (Error, OSError, subprocess.TimeoutExpired) as exc:
                # Don't mask verification failures or discard verified output.
                print(f"lab: reader {name} cleanup failed, check its deadline: {exc}", file=sys.stderr)
        if f"tf_commit={req.revision}" not in (root / "BUILD-INFO").read_text().splitlines():
            raise Error("downloaded build revision mismatch")
        (root / "result.json").write_text(json.dumps(state, indent=2) + "\n")
        # Seal the small receipt on the completed Job before the Pod can be retired.
        if job is not None and RESULT not in job["metadata"]["annotations"]:
            cluster.annotate(job, RESULT, canonical({"node": state["node"], "receipt": rec}))
        root.rename(dest)
    return state
