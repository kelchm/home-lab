"""Operator client for durable runs. No reconciliation depends on this process."""

import json
import time
from dataclasses import asdict

from . import BUILD_FILES, CUDA, FILES, Error, identifier, timestamp
from .collect import download
from .jobs import HARDWARE_NODE
from .workflow import FINISHED, RESOURCE, inputs, manifest, public_status, verify


class Runs:
    def __init__(self, cluster):
        self.cluster = cluster

    def actor(self):
        raw = self.cluster.call("auth", "whoami", "-o", "json").stdout
        return json.loads(raw)["status"]["userInfo"]["username"]

    def get(self, run_id, *, optional=False):
        result = self.cluster.call("get", RESOURCE, identifier(run_id), "--ignore-not-found", "-o", "json")
        if not result.stdout:
            if optional:
                return None
            raise Error(f"no managed run {run_id}")
        run = json.loads(result.stdout)
        if self.cluster.hardware != (run["spec"]["request"]["recipe"] == CUDA):
            raise Error("recipe does not match the selected target")
        return run

    def list(self):
        return sorted(
            (public_status(r) for r in self.cluster.get(RESOURCE)["items"]),
            key=lambda r: r["submittedAt"],
            reverse=True,
        )

    def submit(self, req, *, goal="Check", after=(), hold=False):
        self.cluster.check_target(req)
        after = sorted(identifier(a) for a in after)
        if len(after) > 8 or req.id in after or len(set(after)) != len(after):
            raise Error("choose up to eight distinct prerequisites other than this run")
        actor = self.actor()

        def match(run):
            spec = run["spec"]
            if (
                spec["request"] != asdict(req)
                or spec["goal"] != goal
                or spec["submittedBy"] != actor
                or sorted(r["name"] for r in spec["dependsOn"]) != after
            ):
                raise Error(f"{req.id} already names a different managed request")
            return public_status(run)

        existing = self.get(req.id, optional=True)
        if existing:
            return match(existing)
        if not 30 <= timestamp(req.expiresAt) - int(time.time()) <= 7200:
            raise Error("expiresAt must be 30 seconds to two hours from now")
        deps = [{"name": a, "uid": self.get(a)["metadata"]["uid"]} for a in after]
        obj = manifest(req, actor, goal=goal, depends=deps, hold=hold)
        result = self.cluster.call("create", "-f", "-", "-o", "json", data=obj, check=False)
        if result.returncode:
            if "AlreadyExists" not in result.stderr:
                raise Error(f"submission failed or unacknowledged, retry the same ID: {result.stderr[:300]}")
            return match(self.get(req.id))
        return match(json.loads(result.stdout))

    def control(self, run_id, key, value):
        actor = self.actor()
        current = self.get(run_id)
        for _ in range(4):
            state = public_status(current)
            if state[key] == value:
                return state
            if state["phase"] in FINISHED or state["intent"] == "Cancel":
                raise Error("run already stopped or terminal")
            if key == "priority" and state["podUID"]:
                raise Error("priority can only change before stage launch")
            try:
                updated = self.cluster.patch(
                    RESOURCE,
                    current,
                    [
                        {"op": "add", "path": "/spec/" + key, "value": value},
                        {"op": "add", "path": "/spec/actor", "value": actor},
                    ],
                )
                return public_status(updated)
            except Error:
                # Retry status-only churn. Never overwrite another operator's command.
                new = self.get(run_id)
                if (
                    new["metadata"]["uid"] != state["uid"]
                    or new["spec"] != current["spec"]
                    or new["metadata"]["resourceVersion"] == current["metadata"]["resourceVersion"]
                ):
                    raise
                current = new
        raise Error("run changed during update, re-read status")

    def wait(self, run_id, seconds):
        deadline = time.monotonic() + seconds
        uid = None
        while True:
            state = public_status(self.get(run_id))
            if uid is not None and uid != state["uid"]:
                raise Error("run replaced while waiting")
            uid = state["uid"]
            if state["phase"] in FINISHED or (state["phase"] == "held" and state["intent"] == "Hold"):
                return state
            if time.monotonic() >= deadline:
                raise Error("client wait expired, run unchanged")
            time.sleep(1)

    def collect(self, run_id, dest):
        run = self.get(run_id)
        receipt = verify(run)
        state = public_status(run)
        expected = (
            HARDWARE_NODE if self.cluster.hardware else self.cluster.context.removeprefix("kind-") + "-worker"
        )
        if (
            state["node"] != expected
            or self.cluster.get("node", expected)["metadata"]["uid"] != state["nodeUID"]
        ):
            raise Error("artifact worker missing or replaced")
        files = BUILD_FILES if state["goal"] == "Build" else FILES
        return download(self.cluster, inputs(run), state, dest, files=files, directory_uid=receipt["job"])

    def command(self, args, req=None):
        if args.action == "submit":
            return self.submit(req, goal=args.goal, after=args.after, hold=args.hold)
        if args.action == "list":
            return self.list()
        if args.action == "status":
            return public_status(self.get(args.id))
        if args.action == "priority":
            return self.control(args.id, "priority", args.priority)
        if args.action == "wait":
            return self.wait(args.id, args.seconds)
        if args.action == "collect":
            return self.collect(args.id, args.out)
        return self.control(
            args.id, "intent", {"hold": "Hold", "resume": "Run", "cancel": "Cancel"}[args.action]
        )
