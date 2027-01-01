#!/usr/bin/env python3
"""Rehearse the in-cluster controller on an isolated kind worker. No hardware target."""

import json
import subprocess
import tempfile
from datetime import UTC, datetime, timedelta
from pathlib import Path

from controller_manifest import APP, bundle
from drill import ROOT, isolated, require, until
from labrun import ID, canonical, digest
from labrun.jobs import LOCAL_OUTPUT, PRIORITY, PYTHON, SLOT
from labrun.stages import name
from labrun.workflow import PARENT, RESOURCE
from queue_drill import install


def ready(cluster):
    cluster.call("rollout", "status", "deployment/" + APP, "--timeout=100s", timeout=105)


def deploy(cluster, node):
    require(not cluster.hardware and node == cluster.context.removeprefix("kind-") + "-worker", "fixture only")
    cluster.call("apply", "-f", str(ROOT / "controller/definition.yaml"))
    cluster.call("wait", "crd/" + RESOURCE, "--for=condition=Established", "--timeout=30s", timeout=35)
    cluster.call("apply", "-f", "-", data=bundle(fixture_worker=node))
    ready(cluster)


class Drill:
    def __init__(self, directory, cluster, cli, node):
        self.c, self.node = cluster, node
        require(
            not cluster.hardware and node == cluster.context.removeprefix("kind-") + "-worker", "fixture only"
        )
        self.directory, self.cli = directory, [*cli, "--managed"]

    def invoke(self, *args, fails=None):
        r = subprocess.run([*self.cli, *args], text=True, capture_output=True, check=False, timeout=180)
        if fails:
            require(r.returncode != 0 and fails in r.stderr, f"expected {fails}, got {r.stderr}")
            return None
        require(r.returncode == 0, r.stderr)
        return json.loads(r.stdout)

    def request(self, key, *, seconds=1200, revision="a"):
        req = json.loads((ROOT / "examples/fixture.json").read_text())
        end = datetime.now(UTC) + timedelta(seconds=seconds)
        req.update(id=key, expiresAt=end.strftime("%Y-%m-%dT%H:%M:%SZ"), revision=revision * 40)
        path = self.directory / f"{key}-{revision}.json"
        path.write_text(canonical(req))
        return path

    def parent(self, key):
        return self.c.get(RESOURCE, key)

    def state(self, key):
        return self.parent(key).get("status", {})

    def phase(self, key, phase, *, stage=None, timeout=90):
        def reached():
            state = self.state(key)
            return state.get("phase") == phase and (not stage or state.get("stage") == stage)

        until(reached, f"expected {key} in {stage or 'any stage'}/{phase}", timeout)

    def pods(self, key):
        return self.c.get("pods", "-l", f"{ID}={key}")["items"]

    def jobs(self, key):
        uid = self.parent(key)["metadata"]["uid"]
        return self.c.get("jobs", "-l", f"{PARENT}={uid}")["items"]

    def stop(self):
        self.c.call("scale", "deployment/" + APP, "--replicas=0")
        until(
            lambda: not self.c.get("pods", "-l", f"app.kubernetes.io/name={APP}")["items"],
            "controller did not exit",
            45,
        )

    def start(self):
        self.c.call("scale", "deployment/" + APP, "--replicas=1")
        ready(self.c)

    def permissions(self):
        for role in ("viewer", "submitter", "operator"):
            user = "compute-" + role
            self.c.call("create", "rolebinding", "test-" + role, "--role=" + user, "--user=" + user)
            until(
                lambda user=user: (
                    self.c.call("--as=" + user, "auth", "can-i", "get", "labruns", check=False).returncode == 0
                ),
                "role binding did not propagate",
                20,
            )
            for verb, resource, allowed in (
                ("get", "labruns", True),
                ("create", "labruns", role != "viewer"),
                ("patch", "labruns", role == "operator"),
                ("delete", "labruns", False),
                ("create", "jobs", False),
                ("create", "pods", False),
            ):
                result = self.c.call("--as=" + user, "auth", "can-i", verb, resource, check=False)
                require(result.stdout.strip() == ("yes" if allowed else "no"), (role, verb, resource))
        obj = self.invoke("render", self.request("actors"), "--actor", "compute-submitter", "--hold")
        impersonator = "--as=compute-submitter"
        # Wait for both admission policy and binding to be observed by the API server.
        wrong = self.invoke("render", self.request("actors"), "--actor", "wrong", "--hold")
        until(
            lambda: (
                "authenticated Kubernetes username"
                in self.c.call(
                    impersonator, "create", "--dry-run=server", "-f", "-", data=wrong, check=False
                ).stderr
            ),
            "actor check missing",
            30,
        )
        obj["spec"]["request"]["reason"] = "nonprinting\u200bcharacter"
        bad = self.c.call(impersonator, "create", "--dry-run=server", "-f", "-", data=obj, check=False)
        require(bad.returncode and "request.reason" in bad.stderr, "nonprinting text passed validation")
        obj["spec"]["request"]["reason"] = "Check API roles"
        self.c.call(impersonator, "create", "-f", "-", data=obj)
        for changes in ({"request": {"revision": "f" * 40}}, {"intent": "Cancel", "submittedBy": "another"}):
            bad = self.c.call(
                "--as=compute-operator",
                "patch",
                RESOURCE,
                "actors",
                "--type=merge",
                "-p",
                canonical({"spec": {"actor": "compute-operator", **changes}}),
                check=False,
            )
            require(bad.returncode and "new ID" in bad.stderr, "immutable request edit accepted")
        denied = self.c.call(
            "--as=compute-operator",
            "patch",
            RESOURCE,
            "actors",
            "--type=merge",
            "--subresource=status",
            "-p",
            '{"status":{"phase":"succeeded"}}',
            check=False,
        )
        require(denied.returncode and "forbidden" in denied.stderr.lower(), "operator could forge status")
        self.c.call(
            "--as=compute-operator",
            "patch",
            RESOURCE,
            "actors",
            "--type=merge",
            "-p",
            '{"spec":{"priority":"interactive","actor":"compute-operator"}}',
        )
        self.phase("actors", "held")
        who = self.invoke("status", "actors")
        require(who["submittedBy"] == "compute-submitter" and who["actor"] == "compute-operator", "actor lost")
        self.invoke("cancel", "actors")
        self.phase("actors", "canceled")
        print("PASS  Actor attribution, immutable inputs, role boundaries and cancel on hold")

    def controls(self):
        self.invoke("queue", "hold")
        path = self.request("chain")
        one = self.invoke("submit", path, "--build-only")
        require(one["uid"] == self.invoke("submit", path, "--build-only")["uid"], "lost acknowledgement")
        self.invoke("submit", self.request("chain", revision="b"), "--build-only", fails="different")
        self.invoke("submit", path, fails="different")
        self.invoke("submit", self.request("blocked"), "--after", "chain", "--build-only")
        self.phase("blocked", "waiting")
        require(not self.jobs("blocked"), "dependency admitted early")
        self.phase("chain", "queued")
        self.invoke("priority", "chain", "interactive")
        key = name(self.parent("chain"), "build")
        until(
            lambda: self.c.get("job", key)["metadata"]["labels"][PRIORITY] == "compute-interactive",
            "priority did not reach Kueue",
        )
        self.invoke("hold", "chain")
        self.phase("chain", "held")
        require(not self.jobs("chain"), "held run still queued")
        self.invoke("resume", "chain")
        self.phase("chain", "queued")
        self.invoke("queue", "resume")
        result = self.invoke("wait", "chain", "--seconds", "140")
        dependent = self.invoke("wait", "blocked", "--seconds", "140")
        require(result["completedAt"] <= dependent["startedAt"], "dependency ordering lost")
        until(lambda: not self.jobs("chain"), "successful Job retained")
        build = self.invoke("collect", "chain", "--out", self.directory / "chain-out")
        require(result == build and "smoke.log" not in result["result"]["files"], "unexpected check stage")
        print("PASS  Lost response, conflicting input, holds, priority, dependency and build-only collection")

    def occupy(self):
        self.c.call(
            "create",
            "-f",
            "-",
            data={
                "apiVersion": "v1",
                "kind": "Pod",
                "metadata": {"name": "device-owner"},
                "spec": {
                    "nodeSelector": {"kubernetes.io/hostname": self.node},
                    "automountServiceAccountToken": False,
                    "restartPolicy": "Never",
                    "terminationGracePeriodSeconds": 1,
                    "containers": [
                        {
                            "name": "fixture",
                            "image": PYTHON,
                            "command": ["sleep", "600"],
                            "resources": {"limits": {SLOT: "1"}},
                        }
                    ],
                },
            },
        )
        self.c.call("wait", "--for=condition=Ready", "pod/device-owner", "--timeout=85s", timeout=90)

    def release(self):
        self.c.call("delete", "pod", "device-owner", "--wait=true")

    def split(self):
        self.occupy()
        path = self.request("handoff", revision="c")
        run = self.invoke("submit", path)
        self.phase("handoff", "queued", stage="check", timeout=140)
        state = self.state("handoff")
        require(state.get("artifact") and not state.get("podUID"), "check ran before slot release")
        (producer,) = self.pods("handoff")
        require(
            all(
                SLOT not in canonical(x["resources"])
                for key in ("initContainers", "containers")
                for x in producer["spec"][key]
            ),
            "build reserved device",
        )
        require(producer["metadata"]["uid"] == state["artifact"]["attempt"], "artifact not bound to producer")
        self.c.call("delete", "pod", producer["metadata"]["name"])
        self.stop()
        self.release()
        until(
            lambda: any(
                p["status"].get("initContainerStatuses")
                and "running" in p["status"]["initContainerStatuses"][0]["state"]
                for p in self.pods("handoff")
            ),
            "gate never started",
        )
        require(not self.state("handoff").get("podUID"), "unauthorized launch during controller outage")
        self.start()
        result = self.invoke("wait", "handoff", "--seconds", "100")
        require(
            result["artifact"] == state["artifact"] and result["uid"] == run["uid"], "lost producer identity"
        )
        require(result["result"]["job"] != result["artifact"]["job"], "combined Job")
        until(lambda: not self.jobs("handoff"), "children not retired")
        self.stop()
        copy = self.invoke("collect", "handoff", "--out", self.directory / "collected")
        require(copy == result == self.invoke("submit", path), "replay after cleanup created new work")
        self.start()
        require(not self.jobs("handoff"), "terminal run replayed after restart")
        print(
            "PASS  CPU-only build with occupied device, lost pod, restart at gate and verified collection after GC"
        )

    def interruption(self):
        # Kill the reconciler as soon as the build has a grant. The already
        # authorized producer must be able to publish without another API call.
        path = self.request("interrupted", revision="d")
        submitted = self.invoke("submit", path)
        until(lambda: self.state("interrupted").get("podUID"), "no producer grant", 80)
        self.stop()
        parent = self.parent("interrupted")
        producer = name(parent, "build")
        self.c.call("wait", "job/" + producer, "--for=condition=Complete", "--timeout=120s", timeout=130)
        require(not self.state("interrupted").get("artifact"), "publication race not exercised")
        require(len(self.jobs("interrupted")) == 1, "launched without the controller")
        self.invoke("hold", "interrupted")
        self.start()
        self.phase("interrupted", "held", stage="check")
        state = self.state("interrupted")
        require(state["artifact"]["attempt"] == parent["status"]["podUID"], "different publisher adopted")
        self.invoke("cancel", "interrupted")
        self.phase("interrupted", "canceled")
        require(not self.state("interrupted").get("result"), "canceled run published success")
        require(self.invoke("submit", path)["uid"] == submitted["uid"], "canceled run replaced")
        require(
            not self.c.call("get", "job", name(parent, "check"), "--ignore-not-found", "-o", "name").stdout,
            "check ran after cancellation",
        )
        print(
            "PASS  Controller loss between publication and recording, hold at handoff and irreversible cancellation"
        )

    def tamper(self):
        self.occupy()
        self.invoke("submit", self.request("altered", revision="e"))
        self.phase("altered", "queued", stage="check", timeout=120)
        producer = self.state("altered")["artifact"]
        path = f"{LOCAL_OUTPUT}/runs/{producer['job']}/{producer['attempt']}"
        # Replace both the synthetic binary and the local checksums in our kind node.
        subprocess.run(
            [
                "docker",
                "exec",
                self.node,
                "sh",
                "-ec",
                (
                    'cd "$1"; echo "# changed" >>tf-cuda-test; '
                    "sha256sum tf-cuda-test BUILD-INFO build.log >SHA256SUMS; sha256sum -c SHA256SUMS"
                ),
                "damage",
                path,
            ],
            check=True,
            timeout=10,
        )
        self.release()
        self.phase("altered", "failed", timeout=90)
        (pod,) = [p for p in self.pods("altered") if p["status"]["phase"] == "Failed"]
        log = self.c.call("logs", pod["metadata"]["name"], "-c", "check").stdout
        require(
            "published artifact mismatch" in log,
            "tampered binary reached execution or failed for another reason",
        )
        self.invoke("collect", "altered", "--out", self.directory / "bad", fails="no completed result")
        require(not (self.directory / "bad").exists(), "published compromised output")
        print("PASS  Substituted binary and checksums refused using independent receipt")

    def outage(self):
        self.invoke("queue", "hold")
        for key in ("timeout", "follower"):
            self.invoke("submit", self.request(key), "--build-only")
            self.phase(key, "queued")
        self.stop()
        self.invoke("queue", "resume")
        until(lambda: self.pods("timeout"), "no waiting attempt", 40)
        until(lambda: self.pods("timeout")[0]["status"]["phase"] == "Failed", "permit did not time out", 170)
        (pod,) = self.pods("timeout")
        init = pod["status"]["initContainerStatuses"]
        require(
            init[0]["state"]["terminated"]["exitCode"] == 75 and "waiting" in init[1]["state"],
            "unpermitted work ran",
        )
        require(not self.state("timeout").get("podUID"), "unexpected grant during outage")
        until(lambda: self.pods("follower"), "follower did not enter gate", 40)
        self.start()
        recovered = self.invoke("wait", "timeout", "--seconds", "155")
        self.invoke("wait", "follower", "--seconds", "120")
        require(recovered["podUID"] != pod["metadata"]["uid"], "did not replace a never-authorized pod")
        print("PASS  Long outage, ungranted attempt timeout and follower recovery")

    def expiry(self):
        self.invoke("queue", "hold")
        self.invoke("submit", self.request("deadline", seconds=38))
        self.phase("deadline", "queued")
        self.invoke("submit", self.request("orphan"), "--after", "deadline")
        self.phase("orphan", "waiting")
        self.stop()
        # No reconciler is present to remove stale work. The init gate still
        # checks the absolute cutoff before any setup or payload can execute.
        deadline = self.parent("deadline")["spec"]["request"]["expiresAt"]
        until(lambda: datetime.now(UTC) > datetime.fromisoformat(deadline), "cutoff not reached", 45)
        self.invoke("queue", "resume")
        until(
            lambda: any(p["status"]["phase"] == "Failed" for p in self.pods("deadline")),
            "stale pod did not stop",
        )
        (pod,) = self.pods("deadline")
        init = pod["status"]["initContainerStatuses"]
        require(
            init[0]["state"]["terminated"]["exitCode"] == 75 and "waiting" in init[1]["state"],
            "expired workload started",
        )
        self.start()
        self.phase("deadline", "expired")
        self.phase("orphan", "failed")
        require(not self.jobs("orphan"), "failed dependency produced a Job")
        print("PASS  Expiry while suspended, no stale execution and failed prerequisite")

    def upgrade(self):
        # Old plans must supply the next stage even if an upgrade changes
        # the worker scripts while the first stage is still running.
        self.invoke("queue", "hold")
        for key in ("active-upgrade", "queued-upgrade"):
            self.invoke("submit", self.request(key, revision="f"))
            self.phase(key, "queued")
        plans = {key: self.state(key)["plan"] for key in ("active-upgrade", "queued-upgrade")}
        self.invoke("queue", "resume")
        until(lambda: self.state("active-upgrade").get("podUID"), "active stage not authorized")
        self.stop()
        self.invoke("priority", "active-upgrade", "background", fails="before stage launch")
        # Force delivery of the queued stage from the saved plan, not just
        # adoption of a Job that already happens to have its original image.
        self.invoke("hold", "queued-upgrade")
        objects = bundle(fixture_worker=self.node)
        (source,) = [ob for ob in objects["items"] if ob["kind"] == "ConfigMap"]
        marker = "upgraded-worker"
        source["data"]["check.py"] = source["data"]["check.py"].replace(
            '        hashes["smoke.log"] = checksum("smoke.log")',
            '        with open("smoke.log", "a") as log:\n'
            f'            print("{marker}", file=log)\n'
            '        hashes["smoke.log"] = checksum("smoke.log")',
        )
        source["metadata"]["name"] = APP + "-" + digest(source["data"])[:16]
        deployment = objects["items"][-1]
        deployment["spec"]["template"]["spec"]["volumes"][0]["configMap"]["name"] = source["metadata"]["name"]
        self.c.call("apply", "-f", "-", data=objects)
        ready(self.c)
        self.phase("queued-upgrade", "held")
        self.invoke("resume", "queued-upgrade")
        self.invoke("submit", self.request("new-release", revision="f"))
        for key in (*plans, "new-release"):
            result = self.invoke("wait", key, "--seconds", "155")
            if key in plans:
                require(result["plan"] == plans[key], "changed an existing plan")
            folder = self.directory / (key + "-out")
            self.invoke("collect", key, "--out", folder)
            require(
                (marker in (folder / "smoke.log").read_text()) == (key == "new-release"),
                "release changed the wrong execution",
            )
        board = self.invoke("inventory", "--html", self.directory / "runs.html")
        rows = {r["id"]: r for r in board["runs"]}
        require(
            all(
                rows[key]["phase"] == "succeeded" and rows[key]["uid"] == self.invoke("status", key)["uid"]
                for key in (*plans, "new-release")
            ),
            "board disagrees after upgrade",
        )
        require("new-release" in (self.directory / "runs.html").read_text(), "HTML projection lost managed run")
        print(
            "PASS  Upgrade preserves old plans for queued and active runs, new release executes only new work"
        )

    def cleanup(self):
        # Metadata-only garbage collector updates must work under the actor policy.
        plan = name(self.parent("chain"), "plan")
        require(self.c.get("configmap", plan)["immutable"], "missing immutable plan")
        self.c.call("delete", RESOURCE, "chain", "--cascade=foreground", "--timeout=45s", timeout=55)
        until(
            lambda: not self.c.call("get", "configmap", plan, "--ignore-not-found", "-o", "name").stdout,
            "plan survived its owner",
        )
        print("PASS  Foreground deletion by an operator")


def main():
    with tempfile.TemporaryDirectory(prefix="run-drill-") as tmp:
        folder = Path(tmp)
        with isolated(folder) as (cluster, cli, node):
            install(folder, cluster, node)
            deploy(cluster, node)
            test = Drill(folder, cluster, cli, node)
            test.permissions()
            test.controls()
            test.split()
            test.interruption()
            test.tamper()
            test.expiry()
            test.outage()
            test.upgrade()
            test.cleanup()


if __name__ == "__main__":
    main()
