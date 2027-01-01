"""Explicit cluster selection and bounded kubectl operations for the operator pilot."""

import json
import subprocess
import time
from pathlib import Path
from urllib.parse import urlparse

from . import CUDA, ID, Error, canonical, identifier, timestamp
from .jobs import PRIORITY, QUEUE, render
from .state import CANCEL, TERMINAL, condition, observe, owned, request_for


class Cluster:
    def __init__(self, kubeconfig, context, hardware=False):
        if not (context and kubeconfig and Path(kubeconfig).is_file()):
            raise Error("explicit --kubeconfig FILE and --context NAME required")
        self.hardware = hardware
        self.context = context
        self.namespace = "build" if hardware else "compute-test"
        self.args = ["kubectl", "--kubeconfig", str(Path(kubeconfig).resolve()), "--context", context,
                     "--namespace", self.namespace]
        if not hardware:
            if not context.startswith("kind-lab-"):
                raise Error("local mode requires an isolated kind-lab-* context")
            server = self.call("config", "view", "--minify", "-o",
                               "jsonpath={.clusters[0].cluster.server}").stdout.strip()
            if urlparse(server).hostname not in ("localhost", "127.0.0.1", "::1"):
                raise Error("local mode requires a loopback API server")

    def call(self, *args, data=None, check=True, timeout=30, stdout=subprocess.PIPE):
        cmd = self.args + [f"--request-timeout={timeout}s", *args]
        r = subprocess.run(cmd, input=canonical(data) if data is not None else None,
                           stdout=stdout, stderr=subprocess.PIPE, timeout=timeout + 5,
                           check=False, text=stdout == subprocess.PIPE)
        if check and r.returncode:
            err = r.stderr if isinstance(r.stderr, str) else r.stderr.decode(errors="replace")
            raise Error(f"kubectl {args[0]} failed: {err.strip()[:480]}")
        return r

    def get(self, *args):
        return json.loads(self.call("get", *args, "-o", "json").stdout)

    def job(self, run_id):
        job = self.get("job", "lab-" + identifier(run_id))
        self.check_target(request_for(job))
        return job

    def check_target(self, req):
        if self.hardware != (req.recipe == CUDA):
            raise Error("recipe does not match the selected target")

    def submit(self, req, queued=False):
        self.check_target(req)
        # Recover a lost acknowledgement even if the recipe or queue has since changed.
        existing = self.call("get", "job", req.name, "--ignore-not-found", "-o", "json").stdout
        if existing:
            return self.match(req, queued, json.loads(existing))
        if queued:
            queue = self.get("localqueues.kueue.x-k8s.io", "heavy")
            self.get("clusterqueues.kueue.x-k8s.io", queue["spec"]["clusterQueue"])
            self.get("workloadpriorityclasses.kueue.x-k8s.io", "compute-" + req.priority)
        manifest = render(req, queued)
        remaining = timestamp(req.expiresAt) - int(time.time())
        if not 30 <= remaining <= 7200:
            raise Error("expiresAt must be 30 seconds to two hours from now")
        spec = manifest["spec"]
        spec["activeDeadlineSeconds"] = min(spec["activeDeadlineSeconds"], remaining)
        r = self.call("create", "-f", "-", "-o", "json", data=manifest, check=False)
        if r.returncode:
            if "AlreadyExists" not in r.stderr:
                raise Error(f"submission failed or not acknowledged; retry the same ID: {r.stderr[:360]}")
            return self.match(req, queued, self.job(req.id))
        return json.loads(r.stdout)

    @staticmethod
    def match(req, queued, job):
        queue = job["metadata"].get("labels", {}).get(QUEUE)
        if request_for(job) != req or queue != ("heavy" if queued else None):
            raise Error(f"{req.id} already names a different request")
        return job

    def workload(self, job):
        if QUEUE not in job["metadata"]["labels"]:
            return None
        workloads = self.get("workloads.kueue.x-k8s.io")["items"]
        matches = [w for w in workloads if owned(w, job)]
        if len(matches) > 1:
            raise Error("more than one workload owns this run")
        return next(iter(matches), None)

    def status(self, job):
        req = request_for(job)
        self.check_target(req)
        pods = self.get("pods", "-l", f"{ID}={req.id}")["items"]
        return self._observe([job], pods)[0]

    def runs(self):
        jobs = self.get("jobs", "-l", ID)["items"]
        pods = self.get("pods", "-l", ID)["items"]
        return sorted(self._observe(jobs, pods), key=lambda item: item["submittedAt"], reverse=True)

    def _observe(self, jobs, pods):
        workloads = []
        unavailable = False
        if any(j["spec"].get("suspend") and QUEUE in j["metadata"]["labels"] for j in jobs):
            try:
                workloads = self.get("workloads.kueue.x-k8s.io")["items"]
            except (Error, subprocess.TimeoutExpired):
                unavailable = True
        result = []
        for job in jobs:
            self.check_target(request_for(job))
            wl = next((w for w in workloads if owned(w, job)), None)
            state = observe(job, pods, wl)
            if state["phase"] == "queued" and wl is None:
                state["reason"] = "queue status unavailable" if unavailable else "awaiting Kueue Workload"
            result.append(state)
        return result

    def patch(self, resource, obj, changes, *, versioned=True):
        meta = obj["metadata"]
        fields = ("uid", "resourceVersion") if versioned else ("uid",)
        ops = [{"op": "test", "path": "/metadata/" + k, "value": meta[k]}
               for k in fields] + changes
        # The operator owns stopPolicy on a Flux-managed LocalQueue. Flux
        # preserves fields added with this manager and omitted from Git.
        manager = ["--field-manager=flux-client-side-apply"] if resource.startswith("localqueues.") else []
        return json.loads(self.call("patch", resource, meta["name"], *manager, "--type=json",
                                    "-p", canonical(ops), "-o", "json").stdout)

    def annotate(self, job, key, value, changes=None, *, versioned=True):
        path = "/metadata/annotations/" + key.replace("/", "~1")
        return self.patch("job", job, [{"op": "add", "path": path, "value": value}] + (changes or []),
                          versioned=versioned)

    def priority(self, job, priority):
        wl = self.workload(job)
        if not (wl and job["spec"].get("suspend") and not job.get("status", {}).get("startTime")
                and wl["spec"].get("active", True) and not wl.get("status", {}).get("admission")
                and not job["metadata"]["annotations"].get(CANCEL)):
            raise Error("only a pending, active Kueue submission can change priority")
        value = "compute-" + priority
        self.get("workloadpriorityclasses.kueue.x-k8s.io", value)
        return self.patch("job", job, [
            {"op": "test", "path": "/spec/suspend", "value": True},
            {"op": "add", "path": "/metadata/labels/" + PRIORITY.replace("/", "~1"), "value": value},
        ])

    def queue(self, action):
        resource = "localqueues.kueue.x-k8s.io"
        obj = self.get(resource, "heavy")
        if obj["spec"].get("clusterQueue") != "compute-heavy":
            raise Error("unexpected ClusterQueue")
        if action != "show":
            policy = "Hold" if action == "hold" else "None"
            for _ in range(4):
                try:
                    obj = self.patch(resource, obj, [{"op": "add", "path": "/spec/stopPolicy", "value": policy}])
                    break
                except Error:
                    # Kueue updates counts concurrently. Only retry across status
                    # changes, never across a competing hold or queue replacement.
                    new = self.get(resource, "heavy")
                    if (new["metadata"]["uid"] != obj["metadata"]["uid"] or new["spec"] != obj["spec"]
                            or new["metadata"]["resourceVersion"] == obj["metadata"]["resourceVersion"]):
                        raise
                    obj = new
            else:
                raise Error("queue changed during update, re-read queue state")
        return {"queue": "heavy", "namespace": self.namespace, "stopPolicy": obj["spec"].get("stopPolicy", "None"),
                "pending": obj.get("status", {}).get("pendingWorkloads", 0),
                "admitted": obj.get("status", {}).get("admittedWorkloads", 0)}

    def cancel(self, job):
        if condition(job, "Complete") or condition(job, "Failed"):
            raise Error("run already finished")
        if QUEUE in job["metadata"]["labels"]:
            wl = self.workload(job)
            if wl is None:
                raise Error("no Kueue Workload yet; retry cancellation")
            if wl["spec"].get("active", True):
                self.patch("workloads.kueue.x-k8s.io", wl,
                           [{"op": "add", "path": "/spec/active", "value": False}], versioned=False)
            # Kueue can immediately rewrite Job status and suspend. This one-way
            # marker must follow that same Job UID through those version changes.
            return self.annotate(job, CANCEL, "true", versioned=False)
        return self.annotate(job, CANCEL, "true", [{"op": "add", "path": "/spec/suspend", "value": True}])

    def wait(self, run_id, seconds):
        until = time.monotonic() + seconds
        while True:
            state = self.status(self.job(run_id))
            if state["phase"] in TERMINAL or state["phase"] == "held":
                return state
            if time.monotonic() >= until:
                raise Error("client wait expired; run unchanged")
            time.sleep(1)
