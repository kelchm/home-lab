"""Translate Kubernetes observations to the public run interface. No API calls."""

import json
import re
import uuid
from dataclasses import asdict

from . import CUDA, FILES, ID, PREFIX, REQUEST, RESULT, SHA, VERSION, Error, Request
from .jobs import HARDWARE_NODE, PRIORITY, QUEUE

CANCEL = PREFIX + "canceled"
TERMINAL = {"succeeded", "failed", "canceled", "unverified"}


def request_for(job):
    meta = job["metadata"]
    try:
        req = Request.parse(json.loads(meta["annotations"][REQUEST]))
    except (KeyError, ValueError, TypeError) as exc:
        raise Error("missing or invalid run request") from exc
    if meta["name"] != req.name or meta.get("labels", {}).get(ID) != req.id:
        raise Error("Job identity does not match the run request")
    return req


def owned(obj, job):
    return any(ref.get("controller") and ref.get("kind") == "Job"
               and ref["uid"] == job["metadata"]["uid"]
               for ref in obj["metadata"].get("ownerReferences", []))


def condition(obj, name, status="True"):
    return next((c for c in obj.get("status", {}).get("conditions", [])
                 if c["type"] == name and c["status"] == status), None)


def receipt(raw, req, job_uid, attempt=None, *, expected_files=FILES):
    """Validate the exact file allowlist before using a receipt to locate host files."""
    try:
        rec = json.loads(raw)
        uid = rec["attempt"]
        files = rec["files"]
        valid = (isinstance(files, dict) and set(rec) == {"job", "attempt", "request", "files"}
                 and rec["job"] == job_uid and str(uuid.UUID(job_uid)) == job_uid
                 and str(uuid.UUID(uid)) == uid and (attempt is None or attempt == uid)
                 and rec["request"] == req.fingerprint
                 and set(files) == set(expected_files) and all(SHA.fullmatch(files[f]) for f in expected_files))
    except (ValueError, KeyError, TypeError, AttributeError):
        valid = False
    if not valid:
        raise Error("invalid, incomplete or mismatched receipt")
    return rec


def completed(job, req, pods):
    job_uid = job["metadata"]["uid"]
    archived = job["metadata"]["annotations"].get(RESULT)
    if archived is not None:
        try:
            record = json.loads(archived)
            node = record["node"]
            if not re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,252}", node):
                raise Error("invalid worker name")
            if req.recipe == CUDA and node != HARDWARE_NODE:
                raise Error("unexpected hardware worker")
            return node, receipt(json.dumps(record["receipt"]), req, job_uid)
        except (ValueError, TypeError, KeyError) as exc:
            raise Error("invalid archived result") from exc
    good = [p for p in pods if p["status"].get("phase") == "Succeeded"]
    if len(good) != 1:
        raise Error("expected exactly one successful attempt")
    pod = good[0]
    checks = [c["state"].get("terminated", {}) for c in pod["status"].get("containerStatuses", [])
              if c["name"] == "check"]
    if len(checks) != 1 or checks[0].get("exitCode") != 0:
        raise Error("missing successful check container")
    return pod["spec"]["nodeName"], receipt(checks[0].get("message"), req, job_uid, pod["metadata"]["uid"])


def observe(job, pods, workload=None):
    """An absent pod, lost status or partial termination message never proves success."""
    req = request_for(job)
    meta, status = job["metadata"], job.get("status", {})
    pods = [p for p in pods if owned(p, job)]
    live = [p for p in pods if p["status"].get("phase") not in ("Succeeded", "Failed")]
    pod = max(pods, key=lambda p: p["metadata"]["creationTimestamp"], default={})
    bound = pod.get("spec", {}).get("nodeName")
    if req.recipe == CUDA and bound and bound != HARDWARE_NODE:
        raise Error("unexpected worker for the hardware recipe")
    out = {
        "apiVersion": VERSION, "request": asdict(req), "uid": meta["uid"],
        "submittedAt": meta["creationTimestamp"], "startedAt": status.get("startTime"),
        "completedAt": status.get("completionTime"), "node": bound,
        "priority": meta["labels"].get(PRIORITY, req.priority).removeprefix("compute-"),
        "queue": meta["labels"].get(QUEUE), "phase": "pending", "reason": "",
        "result": None,
    }
    if condition(job, "Failed"):
        out.update(phase="failed", reason=condition(job, "Failed").get("reason", "JobFailed"))
    elif condition(job, "Complete"):
        if not pods and RESULT not in meta["annotations"]:
            out.update(phase="unverified", reason="pod gone; collect to verify the retained result",
                       recoverable=True)
            return out
        try:
            node, rec = completed(job, req, pods)
            out.update(node=node, result=rec, phase="succeeded")
        except Error as exc:
            out.update(phase="unverified", reason=str(exc))
    elif meta.get("deletionTimestamp"):
        out.update(phase="canceling", reason="Job deletion in progress")
    elif meta["annotations"].get(CANCEL):
        settled = job["spec"].get("suspend") and condition(job, "Suspended") and not live
        out.update(phase="canceled" if settled else "canceling", reason="operator request")
    elif condition(job, "FailureTarget"):
        out.update(phase="stopping", reason=condition(job, "FailureTarget").get("reason", ""))
    elif job["spec"].get("suspend"):
        out.update(phase="queued" if out["queue"] else "held")
        if workload and owned(workload, job):
            block = condition(workload, "QuotaReserved", "False") or condition(workload, "Admitted", "False")
            if not workload["spec"].get("active", True):
                out.update(phase="held", reason="Kueue workload deactivated")
            elif block:
                out["reason"] = block.get("reason", "waiting for admission")
    elif live:
        status = live[-1]["status"]
        for c in status.get("initContainerStatuses", []) + status.get("containerStatuses", []):
            if "running" in c["state"]:
                out["phase"] = {"prepare": "preparing", "build": "building", "check": "testing"}.get(
                    c["name"], "running")
                break
            if "waiting" in c["state"]:
                out["reason"] = c["state"]["waiting"].get("reason", "")
                break
        if condition(live[-1], "PodScheduled", "False"):
            out["reason"] = "unschedulable"
    elif pods:
        out.update(phase="finishing")
    return out
