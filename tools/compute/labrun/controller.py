"""Reconcile one durable run at a time. Kubernetes holds all state between passes."""

import http.client
import json
import os
import signal
import sys
import threading
import time
from datetime import UTC, datetime
from pathlib import Path

from . import BUILD_FILES, FILES, VERSION, Error, digest, timestamp
from .api import API
from .jobs import PRIORITY, QUEUE
from .stages import child, freeze, name
from .state import condition, owned, receipt
from .workflow import FINISHED, KIND, PARENT, PLAN, STAGE, inputs, verify


def utc(t):
    return datetime.fromtimestamp(t, UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def belongs(job, run, stage):
    meta = job["metadata"]
    labels = meta.get("labels", {})
    return (
        meta["name"] == name(run, stage)
        and labels.get(PARENT) == run["metadata"]["uid"]
        and labels.get(STAGE) == stage
        and labels.get(QUEUE) == "heavy"
        and meta.get("annotations", {}).get(PLAN) == run["status"]["plan"]
        and any(
            r.get("uid") == run["metadata"]["uid"]
            and r.get("kind") == KIND
            and r.get("apiVersion") == VERSION
            and r.get("name") == run["metadata"]["name"]
            for r in meta.get("ownerReferences", [])
        )
    )


def evidence(req, state, job, pods):
    """A successful job must have exactly one matching, authorized publisher."""
    if state.get("jobUID") != job["metadata"]["uid"] or len(pods) != 1:
        raise Error("missing or ambiguous producer")
    (pod,) = pods
    if (
        pod["metadata"]["uid"] != state.get("podUID")
        or pod["spec"].get("nodeName") != state["node"]
        or pod["status"].get("phase") != "Succeeded"
        or not owned(pod, job)
    ):
        raise Error("unexpected attempt or placement")
    build = state["stage"] == "build"
    expected = "publish" if build else "check"
    ends = [
        s["state"].get("terminated", {})
        for s in pod["status"].get("containerStatuses", [])
        if s["name"] == expected and s.get("restartCount") == 0
    ]
    if len(ends) != 1 or ends[0].get("exitCode") != 0:
        raise Error("missing successful publisher exit")
    record = receipt(
        ends[0].get("message"),
        req,
        state["jobUID"],
        state["podUID"],
        expected_files=BUILD_FILES if build else FILES,
    )
    if not build and any(record["files"][k] != state["artifact"]["files"][k] for k in BUILD_FILES):
        raise Error("check used a different build")
    return record, timestamp(ends[0]["finishedAt"])


class Reconcile:
    """Each action is recoverable by re-reading the parent, named child and owner UIDs."""

    def __init__(self, snapshot, run):
        self.snapshot = snapshot
        self.api = snapshot.api
        self.now = snapshot.now
        self.run = run
        self.meta = run["metadata"]
        self.spec = run["spec"]
        self.state = run.get("status", {})
        self.stage = self.state.get("stage", "build")
        self.job = snapshot.jobs.get(name(run, self.stage))
        self.pods = [
            p
            for p in snapshot.pods
            if p["metadata"]["labels"].get(PARENT) == self.meta["uid"]
            and p["metadata"]["labels"].get(STAGE) == self.stage
        ]

    def write(self, phase, reason="", **fields):
        generation = self.meta["generation"]
        value = {
            **self.state,
            "stage": self.stage,
            "phase": phase,
            "reason": reason,
            "observedGeneration": generation,
            **fields,
        }
        value = {k: v for k, v in value.items() if v is not None}
        if value == self.state:
            return
        if phase in FINISHED:
            value.setdefault("completedAt", utc(self.now))
        if any(value.get(k) != self.state.get(k) for k in ("stage", "phase", "reason", "observedGeneration")):
            event = {
                "at": utc(self.now),
                "generation": generation,
                "stage": value["stage"],
                "phase": phase,
                "reason": reason,
                **{k: self.spec[k] for k in ("actor", "priority", "intent")},
            }
            value["history"] = (self.state.get("history", []) + [event])[-32:]
        # Testing resourceVersion makes a stale launch decision lose to a newer operator command.
        self.api.patch("runs", self.run, "/status", value)

    def blocked_by(self):
        for ref in self.spec["dependsOn"]:
            parent = self.snapshot.runs.get(ref["name"])
            if (
                not parent
                or parent["metadata"]["uid"] != ref["uid"]
                or parent["metadata"].get("deletionTimestamp")
            ):
                raise Error("dependency missing or replaced")
            if parent.get("status", {}).get("phase") not in FINISHED:
                return "waiting for " + ref["name"]
            if parent["status"]["phase"] != "succeeded":
                raise Error("dependency did not succeed")
            verify(parent)
        return ""

    def withdraw(self, outcome, reason):
        # Commit the decision before removing a child. A hold can withdraw
        # only a stage for which no launch has been authorized.
        phase = {"canceled": "canceling", "held": "holding"}.get(outcome, "stopping")
        if self.state.get("phase") != phase or self.state.get("stopAs") != outcome:
            return self.write(phase, reason, stopAs=outcome)
        if self.job:
            if (
                not belongs(self.job, self.run, self.stage)
                or self.state.get("jobUID", self.job["metadata"]["uid"]) != self.job["metadata"]["uid"]
            ):
                return self.write("unverified", "unexpected child during withdrawal")
            if not self.job["metadata"].get("deletionTimestamp"):
                self.api.delete(self.job)
            return
        if self.pods:
            return  # Never equate expiry or a DELETE response with observed exit.
        if outcome == "held":
            return self.write("held", reason, jobUID=None, stopAs=None)
        self.write(outcome, reason, stopAs=None)

    def retire(self):
        # Only verified successful stages are retired automatically. Failed
        # attempts remain available for diagnosis and explicit operator cleanup.
        result = verify(self.run)
        for stage, rec in (("build", self.state["artifact"]), ("check", result)):
            if stage == "check" and self.spec["goal"] == "Build":
                continue
            job = self.snapshot.jobs.get(name(self.run, stage))
            if (
                job
                and job["metadata"]["uid"] == rec["job"]
                and belongs(job, self.run, stage)
                and not job["metadata"].get("deletionTimestamp")
                and condition(job, "Complete")
            ):
                self.api.delete(job)

    def reap_late_creates(self):
        # A timed-out POST may have reached the server after cancellation.
        # Keep recorded failed attempts for diagnosis. Never touch a foreign Job.
        retained = {self.state.get("jobUID"), self.state.get("artifact", {}).get("job")}
        for stage in ("build", "check"):
            job = self.snapshot.jobs.get(name(self.run, stage))
            if (
                job
                and self.state.get("plan")
                and belongs(job, self.run, stage)
                and job["metadata"]["uid"] not in retained
                and not job["metadata"].get("deletionTimestamp")
            ):
                self.api.delete(job)

    def finish(self, req):
        try:
            record, end = evidence(req, self.state, self.job, self.pods)
        except Error as exc:
            return self.write("unverified", str(exc))
        if end > timestamp(req.expiresAt):
            return self.write("expired", "completed after cutoff")
        if self.stage == "build" and self.spec["goal"] == "Check":
            # Persist the exact artifact before the consumer can be submitted.
            return self.write("pending", stage="check", artifact=record, jobUID=None, podUID=None)
        artifact = record if self.stage == "build" else self.state["artifact"]
        self.write("succeeded", artifact=artifact, result=record)

    def pending(self, req):
        snap = self.snapshot
        if (
            not snap.worker
            or not condition(snap.worker, "Ready")
            or snap.worker["spec"].get("unschedulable")
            or any(condition(snap.worker, k) for k in ("DiskPressure", "MemoryPressure", "PIDPressure"))
        ):
            return self.write("waiting", "worker unavailable")
        node_uid = snap.worker["metadata"]["uid"]
        if (
            self.state.get("nodeUID", node_uid) != node_uid
            or self.state.get("node", snap.worker_name) != snap.worker_name
        ):
            return self.withdraw("unverified", "worker identity changed")
        if not snap.queue or snap.queue["spec"].get("clusterQueue") != "compute-heavy":
            return self.write("waiting", "heavy queue unavailable")
        if not self.state.get("plan"):
            try:
                blocker = self.blocked_by()
            except Error as exc:
                return self.write("failed", str(exc))
            if blocker:
                return self.write("waiting", blocker)
            # Commit the approved digest first. A lost ConfigMap acknowledgement
            # must never make recovery depend on a newer controller's templates.
            desired = freeze(self.run, snap.pins, snap.worker_name)
            self.write("pending", node=snap.worker_name, nodeUID=node_uid, plan=digest(desired["data"]))
            self.api.create(desired)
            return
        if self.state["phase"] == "held":
            return self.write("pending")
        if not self.job:
            if self.state.get("jobUID") or self.pods:
                return self.withdraw("unverified", "recorded Job disappeared")
            frozen = self.api.get("configmaps", name(self.run, "plan"))
            if frozen is None and self.stage == "build":
                desired = freeze(self.run, snap.pins, snap.worker_name)
                if digest(desired["data"]) != self.state["plan"]:
                    return self.write("waiting", "restore the approved template version or cancel")
                frozen = self.api.create(desired)
            try:
                intended = child(self.run, frozen, self.now)
            except Error as exc:
                return self.write("unverified", str(exc))
            created = self.api.create(intended)
            return self.write("queued", "awaiting admission", jobUID=created["metadata"]["uid"])
        if not self.state.get("jobUID"):
            return self.write("queued", "awaiting admission", jobUID=self.job["metadata"]["uid"])
        workloads = [w for w in snap.workloads if owned(w, self.job)]
        if len(workloads) != 1:
            return self.write("queued", "awaiting one Kueue Workload")
        (wl,) = workloads
        if not wl["spec"].get("active", True):
            return self.withdraw("failed", "Kueue deactivated this stage")
        priority = "compute-" + self.spec["priority"]
        if (
            self.job["spec"].get("suspend")
            and not wl.get("status", {}).get("admission")
            and self.job["metadata"]["labels"].get(PRIORITY) != priority
        ):
            return self.api.patch("jobs", self.job, "/metadata/labels/" + PRIORITY.replace("/", "~1"), priority)
        if self.job["spec"].get("suspend") or not condition(wl, "Admitted"):
            if snap.queue["spec"].get("stopPolicy", "None") != "None":
                return self.write("queued", "queue on hold")
            blocked = condition(wl, "QuotaReserved", "False") or condition(wl, "Admitted", "False")
            return self.write("queued", blocked["reason"] if blocked else "awaiting admission")
        if (
            wl["spec"].get("queueName") != "heavy"
            or (wl["status"].get("admission") or {}).get("clusterQueue") != "compute-heavy"
        ):
            return self.write("queued", "unexpected queue admission")
        if not self.pods or not self.pods[0]["spec"].get("nodeName"):
            return self.write("queued", "admitted, waiting for placement")
        (pod,) = self.pods
        if (
            pod["metadata"].get("deletionTimestamp")
            or pod["spec"]["nodeName"] != self.state["node"]
            or not owned(pod, self.job)
        ):
            return self.withdraw("unverified", "unexpected attempt or placement")
        # The pod list can be newer than the Job list. Never grant an already
        # failed permit while Kubernetes is still recording the Job failure.
        init = pod["status"].get("initContainerStatuses", [])
        if pod["status"].get("phase") in ("Failed", "Succeeded") or any(
            s["name"] == "permit" and "terminated" in s["state"] for s in init
        ):
            return self.write("waiting", "awaiting terminal Job evidence")
        self.write(
            "starting", podUID=pod["metadata"]["uid"], startedAt=self.state.get("startedAt", utc(self.now))
        )

    def step(self):
        phase = self.state.get("phase")
        if phase in FINISHED:
            self.reap_late_creates()
            if phase == "succeeded" and (self.job or name(self.run, "build") in self.snapshot.jobs):
                self.retire()
            return
        if self.meta.get("deletionTimestamp"):
            return
        try:
            req = inputs(self.run)
            end = timestamp(req.expiresAt)
            if not self.state.get("plan"):
                if self.spec["profile"] != self.snapshot.profile:
                    raise Error("profile not served here")
                if self.snapshot.revision and req.revision != self.snapshot.revision:
                    raise Error("revision not approved for this worker")
                if end - timestamp(self.meta["creationTimestamp"]) > 7200:
                    raise Error("cutoff exceeds the two-hour run limit")
        except Error as exc:
            return self.write("failed", str(exc))
        if self.job and (
            not self.state.get("plan")
            or not belongs(self.job, self.run, self.stage)
            or self.state.get("jobUID", self.job["metadata"]["uid"]) != self.job["metadata"]["uid"]
        ):
            return self.write("unverified", "conflicting child identity")
        if self.spec["intent"] == "Cancel":
            return self.withdraw("canceled", "operator request")
        if phase in ("stopping", "holding"):
            return self.withdraw(self.state["stopAs"], self.state["reason"])
        if self.job and condition(self.job, "Complete"):
            return self.finish(req)
        if self.job and condition(self.job, "Failed"):
            if not self.state.get("podUID"):
                if self.now >= end:
                    return self.withdraw("expired", "absolute cutoff reached")
                if any(
                    s["name"] == "permit" and s["state"].get("terminated", {}).get("exitCode") == 75
                    for p in self.pods
                    for s in p["status"].get("initContainerStatuses", [])
                ):
                    return self.withdraw("held", "launch permission timed out before authorization")
            return self.write("failed", condition(self.job, "Failed").get("reason", "JobFailed"))
        if self.job and condition(self.job, "FailureTarget"):
            return self.write("waiting", "awaiting terminal Job failure")
        if self.now >= end:
            return self.withdraw("expired", "absolute cutoff reached")
        if self.spec["intent"] == "Hold" and not self.state.get("podUID"):
            if not self.job and not self.pods and not self.state.get("jobUID"):
                return self.write("held", "operator hold")
            return self.withdraw("held", "operator hold")
        if len(self.pods) > 1 or (self.job and self.job["metadata"].get("deletionTimestamp")):
            return self.withdraw("unverified", "ambiguous or deleting attempt")
        if not self.state.get("podUID"):
            return self.pending(req)
        if not self.job or not self.pods or self.pods[0]["metadata"]["uid"] != self.state["podUID"]:
            return self.withdraw("unverified", "authorized attempt disappeared")
        pod = self.pods[0]
        if not owned(pod, self.job) or pod["spec"].get("nodeName") != self.state["node"]:
            return self.withdraw("unverified", "authorized attempt changed")
        containers = pod["status"].get("initContainerStatuses", []) + pod["status"].get("containerStatuses", [])
        phase = "starting"
        if any(
            s["name"] == self.stage and ("running" in s["state"] or "terminated" in s["state"])
            for s in containers
        ):
            phase = "building" if self.stage == "build" else "testing"
        reason = next(
            (
                s["state"]["waiting"].get("reason", "")
                for s in containers
                if s["state"].get("waiting", {}).get("reason") not in (None, "PodInitializing")
            ),
            "",
        )
        self.write(phase, "hold after stage" if self.spec["intent"] == "Hold" else reason)


class Snapshot:
    def __init__(self, api, config):
        self.api = api
        self.worker_name = config["worker"]
        self.pins = config["images"]
        self.profile = config["profile"]
        self.revision = config.get("revision")
        self.now = int(time.time())
        self.runs = {r["metadata"]["name"]: r for r in api.list("runs")}
        self.jobs = {j["metadata"]["name"]: j for j in api.list("jobs", PARENT)}
        self.idle = not self.jobs and all(
            r.get("status", {}).get("phase") in FINISHED for r in self.runs.values()
        )
        if self.idle:
            return
        self.pods = api.list("pods", PARENT)
        self.worker = api.get("nodes", self.worker_name)
        try:
            self.queue = api.get("queues", "heavy")
            self.workloads = api.list("workloads") if self.queue else []
        except (Error, OSError, http.client.HTTPException):
            self.queue, self.workloads = None, []


def main():
    config = json.loads(os.environ["WORKER_CONFIG"])
    api = API()
    stopped = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stopped.set())
    if config["namespace"] != api.namespace:
        raise SystemExit("wrong namespace")
    print("Reconciling", api.namespace, config["profile"], flush=True)
    while not stopped.is_set():
        try:
            snapshot = Snapshot(api, config)
            if not snapshot.idle:
                for run in snapshot.runs.values():
                    if stopped.is_set():
                        break
                    try:
                        Reconcile(snapshot, run).step()
                    except (Error, OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as exc:
                        # A conflict must cause a fresh read, never a blind retry.
                        print(
                            run["metadata"]["name"],
                            type(exc).__name__,
                            str(exc) if isinstance(exc, Error) else "",
                            file=sys.stderr,
                            flush=True,
                        )
            Path("/tmp/healthy").touch()
        except (Error, OSError, ValueError, http.client.HTTPException) as exc:
            print("Snapshot unavailable", type(exc).__name__, file=sys.stderr, flush=True)
        stopped.wait(2)


if __name__ == "__main__":
    main()
