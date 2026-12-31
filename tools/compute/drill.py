#!/usr/bin/env python3
"""Run the operator workflow in an isolated kind cluster with a synthetic device."""

import json
import os
import secrets
import subprocess
import tempfile
import time
from contextlib import contextmanager
from datetime import UTC, datetime, timedelta
from pathlib import Path

from labrun import ID, Request, canonical
from labrun.jobs import POOL, PYTHON, SLOT, render
from labrun.kube import Cluster

ROOT = Path(__file__).resolve().parent
# The same kind node version as the original queue rehearsal.
NODE_IMAGE = "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def until(test, reason, timeout=90):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if result := test():
            return result
        time.sleep(0.5)
    raise RuntimeError(reason)


@contextmanager
def isolated(directory):
    endpoint = subprocess.check_output(["docker", "context", "inspect", "--format",
                                        "{{.Endpoints.docker.Host}}"], text=True).strip()
    require(endpoint.startswith("unix://") and not os.environ.get("DOCKER_HOST"),
            "run the drill with local Docker on its default socket")
    name = "lab-" + secrets.token_hex(6)
    path = directory / "kubeconfig"
    config = directory / "kind.json"
    config.write_text(canonical({"kind": "Cluster", "apiVersion": "kind.x-k8s.io/v1alpha4",
                                 "nodes": [{"role": "control-plane"},
                                           {"role": "worker", "labels": {POOL: "fixture"}}]}))
    env = {**os.environ, "KUBECONFIG": str(path), "KIND_EXPERIMENTAL_PROVIDER": "docker"}
    target = ["--name", name, "--kubeconfig", str(path)]
    try:
        subprocess.run(["kind", "create", "cluster", *target, "--config", str(config),
                        "--image", NODE_IMAGE, "--wait", "100s"], env=env, check=True, timeout=300)
        context = "kind-" + name
        cluster = Cluster(path, context)
        cluster.call("create", "namespace", cluster.namespace)
        node = name + "-worker"
        cluster.call("patch", "node", node, "--subresource=status", "--type=merge",
                     "-p", canonical({"status": {"capacity": {SLOT: "1"}}}))
        until(lambda: cluster.get("node", node)["status"]["allocatable"].get(SLOT) == "1",
              "kubelet did not advertise the fixture slot")
        yield cluster, [str(ROOT / "lab"), "--kubeconfig", str(path), "--context", context], node
    finally:
        subprocess.run(["kind", "delete", "cluster", *target], env=env, check=True, timeout=120)


def exercise(directory, cluster, cli, node):
    def run(*args, fails=None):
        op = subprocess.run([*cli, *args], text=True, capture_output=True, check=False, timeout=160)
        if fails:
            require(op.returncode and fails in op.stderr, f"expected {fails}, got {op.stderr}")
            return
        require(op.returncode == 0, op.stderr or op.stdout)
        return json.loads(op.stdout)

    def request(name, rev):
        data = json.loads((ROOT / "examples/fixture.json").read_text())
        end = datetime.now(UTC) + timedelta(minutes=20)
        data.update(id=name, revision=rev*40, expiresAt=end.strftime("%Y-%m-%dT%H:%M:%SZ"))
        file = directory / (name + ".json")
        file.write_text(canonical(data))
        return file

    first = request("first", "a")
    uid = run("submit", first)["uid"]
    require(run("submit", first)["uid"] == uid, "repeat submission produced another run")
    run("submit", request("first", "b"), fails="different request")
    # Each command exits. There is no process left from submission to advance the Job.
    result = run("wait", "first", "--seconds", "140")
    require(result["result"]["job"] == uid, "wrong result")
    cluster.call("delete", "pod", "-l", f"{ID}=first", "--wait=true")
    require(run("status", "first")["phase"] == "unverified", "lost pod counted as proof")
    restored = run("collect", "first", "--out", directory / "original")
    require(restored == result == run("status", "first"), "archived evidence diverged")
    print("PASS  Lost acknowledgement, disconnected submission and pod removal before collection")

    run("submit", request("changed", "b"))
    changed = run("wait", "changed", "--seconds", "120")
    require(result["result"]["files"]["tf-cuda-test"] != changed["result"]["files"]["tf-cuda-test"],
            "changed input used the same binary")
    run("submit", request("repeat", "b"))
    repeat = run("wait", "repeat", "--seconds", "120")
    require(changed["result"]["files"]["tf-cuda-test"] == repeat["result"]["files"]["tf-cuda-test"],
            "identical input yielded different artifacts")
    log = cluster.call("logs", "job/lab-repeat", "-c", "build").stdout
    require("CACHED" in log, "no warm cache hit")
    print("PASS  New revision and warm repeat")

    # Faults are injected into this private kind node only. There is no production test switch.
    rec = result["result"]
    payload = f"/var/local/compute-test/runs/{uid}/{rec['attempt']}/tf-cuda-test"
    subprocess.run(["docker", "exec", node, "sh", "-ec", 'echo damaged >> "$1"', "damage", payload],
                   check=True, timeout=15)
    dest = directory / "damaged"
    run("collect", "first", "--out", dest, fails="checksum mismatch")
    require(not dest.exists(), "published a corrupt result")
    print("PASS  Corrupt artifact refused before local publication")

    def inject(name, cmd):
        job = render(Request.parse(json.loads(request(name, "c").read_text())))
        job["spec"]["template"]["spec"]["initContainers"][1]["command"] = ["sh", "-ec", cmd]
        cluster.call("create", "-f", "-", data=job)

    inject("failure", "exit 14")
    until(lambda: run("status", "failure")["phase"] == "failed", "build failure not observed")
    pod = cluster.get("pods", "-l", f"{ID}=failure")["items"][0]
    require("waiting" in pod["status"]["containerStatuses"][0]["state"], "check ran after failed build")
    inject("cancel", "sleep 90")
    until(lambda: run("status", "cancel")["phase"] == "building", "slow build not observed")
    # A second client must see the Job and an unrelated pod with no run labels.
    cluster.call("create", "-f", "-", data={
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": "independent"},
        "spec": {"nodeName": node, "automountServiceAccountToken": False, "restartPolicy": "Never",
                 "containers": [{"name": "fixture", "image": PYTHON, "command": ["sleep", "90"]}]}})
    page = directory / "board.html"
    view = run("inventory", "--html", page)
    active = next(r for r in view["runs"] if r["id"] == "cancel")
    residents = view["workers"][0]["occupants"]
    require(active["phase"] == "building" and active["node"] == node, "inventory lost active phase or worker")
    require(any(p["run"] == "cancel" and p["owner"] == active["owner"] for p in residents), "owner not joined")
    require(any(p["pod"] == "independent" and not p["owner"] for p in residents), "unlabelled pod lost")
    require("independent" in page.read_text() and active["owner"] in page.read_text(), "board disagrees with CLI")
    print("PASS  Second-client board, managed run and independent occupant")
    run("cancel", "cancel")
    until(lambda: run("status", "cancel")["phase"] == "canceled", "cancel did not settle")
    require(run("submit", directory / "cancel.json")["phase"] == "canceled", "cancel replayed")
    print("PASS  Failed prerequisite and cancellation")

    # Simulate admission near the cutoff. A child keeping a logging pipe open
    # must not hold the worker until the relative Kubernetes deadline.
    job = render(Request.parse(json.loads(request("late", "d").read_text())))
    cmd = job["spec"]["template"]["spec"]["initContainers"][1]["command"]
    cmd[2] = """cat >/tmp/buildctl-daemonless.sh <<'EOF'
#!/bin/sh
sleep 30
echo overdue
EOF
chmod +x /tmp/buildctl-daemonless.sh
export PATH=/tmp:$PATH LAB_END=$(($(date +%s)+2))
""" + cmd[2]
    cluster.call("create", "-f", "-", data=job)
    until(lambda: run("status", "late")["phase"] == "failed", "build ran beyond its cutoff")
    pod = cluster.get("pods", "-l", f"{ID}=late")["items"][0]
    term = pod["status"]["initContainerStatuses"][1]["state"]["terminated"]
    duration = datetime.fromisoformat(term["finishedAt"]) - datetime.fromisoformat(term["startedAt"])
    require(term["exitCode"] in (137, 143) and duration.total_seconds() < 10, f"late timeout {term}")
    print("PASS  Build cutoff with a long-lived child process")


def main():
    with tempfile.TemporaryDirectory(prefix="compute-") as d:
        directory = Path(d)
        with isolated(directory) as (cluster, cli, node):
            exercise(directory, cluster, cli, node)


if __name__ == "__main__":
    main()
