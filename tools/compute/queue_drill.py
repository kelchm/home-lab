#!/usr/bin/env python3
"""Apply the pinned chart in a disposable, local kind cluster and exercise its failure boundary."""

import json
import subprocess
import tempfile
from datetime import UTC, datetime, timedelta
from pathlib import Path

from drill import ROOT, isolated, require, until
from labrun import ID, Request, canonical
from labrun.jobs import PYTHON, SLOT, render
from queue_policy import (
    APPS,
    HOST,
    NAMESPACE,
    checked_chart,
    pull,
    render_chart,
    validate,
    yaml_documents,
)


def install(directory, cluster, node):
    chart, release, policy = checked_chart(directory)
    cert_dir = directory / "cert"
    cert_dir.mkdir()
    cert = pull(cert_dir, APPS / "cert-manager/cert-manager/app/ocirepository.yaml")
    subprocess.run(["helm", "install", "cert-manager", str(cert), "--namespace", "cert-manager",
                    "--create-namespace", "--set", "crds.enabled=true", "--wait", "--timeout", "220s",
                    "--kubeconfig", str(directory / "kubeconfig"), "--kube-context", cluster.context],
                   check=True, timeout=250, stdout=subprocess.DEVNULL)
    values = release["spec"]["values"]
    values["managerConfig"]["structuredOverrides"]["managedJobsNamespaceSelector"]["matchLabels"] = {
        NAMESPACE: cluster.namespace}
    values["controllerManager"].update(nodeSelector={"node-role.kubernetes.io/control-plane": ""},
        tolerations=[{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"}])
    raw = render_chart(chart, release)
    policy = json.loads(canonical(policy).replace('"nvidia.com/gpu"', json.dumps(SLOT)))
    for obj in policy:
        if obj["kind"] == "ResourceFlavor":
            obj["spec"]["nodeLabels"] = {HOST: node}
        if obj["kind"] == "LocalQueue":
            obj["metadata"]["namespace"] = cluster.namespace
        if obj["kind"] == "ClusterQueue":
            obj["spec"]["namespaceSelector"]["matchLabels"] = {NAMESPACE: cluster.namespace}
    validate(yaml_documents(raw), policy, cluster.namespace, node, SLOT)
    cluster.call("create", "namespace", "kueue-system")
    # The release spans multiple namespaces, so don't pass kubectl's namespace override.
    kubectl = cluster.args[:cluster.args.index("--namespace")]
    subprocess.run([*kubectl, "apply", "--server-side", "-f", "-"], input=raw, text=True,
                   stdout=subprocess.DEVNULL, check=True, timeout=120)
    wait_controller(cluster)
    # The Deployment can be Ready before the API server can reach the new
    # webhook. Exercise a real admission request without persisting it.
    flavor = next(item for item in policy if item["kind"] == "ResourceFlavor")
    until(lambda: cluster.call("create", "--dry-run=server", "-f", "-", data=flavor,
                               check=False).returncode == 0, "resource admission not ready", 60)
    cluster.call("apply", "--server-side", "--field-manager=kustomize-controller", "-f", "-",
                 data={"apiVersion": "v1", "kind": "List", "items": policy})
    print("PASS  Pinned chart, both webhook configurations and the scoped queue")
    return next(o for o in policy if o["kind"] == "LocalQueue")


def wait_controller(cluster):
    cluster.call("-n", "kueue-system", "rollout", "status", "deployment/kueue-controller-manager",
                 "--timeout=180s", timeout=190)


def exercise(directory, cluster, cli, local_queue):
    def invoke(*args):
        return json.loads(subprocess.check_output([*cli, *args], text=True, timeout=165))

    def make(name, priority="normal", *, end=None):
        req = json.loads((ROOT / "examples/fixture.json").read_text())
        end = end or datetime.now(UTC) + timedelta(minutes=15)
        if name == "small":
            req.update(project="other-project", owner="other-operator")
        req.update(id=name, priority=priority, expiresAt=end.strftime("%Y-%m-%dT%H:%M:%SZ"))
        path = directory / f"{name}.json"
        path.write_text(canonical(req))
        return path

    def submit(name, priority):
        return invoke("submit", "--queued", make(name, priority))

    def order():
        url = "/apis/visibility.kueue.x-k8s.io/v1beta2/clusterqueues/compute-heavy/pendingworkloads"
        result = cluster.call("get", "--raw", url, check=False)
        if result.returncode:
            return []
        return [i["metadata"]["ownerReferences"][0]["name"] for i in json.loads(result.stdout)["items"]]

    invoke("queue", "hold")
    cluster.call("apply", "--server-side", "--field-manager=kustomize-controller", "-f", "-", data=local_queue)
    require(invoke("queue", "show")["stopPolicy"] == "Hold", "declarative reapply reset the hold")
    require(invoke("inventory")["queue"]["stopPolicy"] == "Hold", "board missed empty queue hold")
    for name, priority in (("large", "normal"), ("small", "background"), ("withdraw", "background")):
        submit(name, priority)
    until(lambda: cluster.workload(cluster.job("withdraw")), "no workload")
    invoke("cancel", "withdraw")
    until(lambda: invoke("status", "withdraw")["phase"] == "canceled", "cancel did not stick")
    invoke("priority", "small", "interactive")

    def priority_updated():
        workload = cluster.workload(cluster.job("small"))
        return workload and workload["spec"].get("priority") == 100

    until(priority_updated, "priority did not change")
    require(not cluster.get("pods", "-l", ID)["items"], "a held queue admitted pods")
    view = invoke("inventory")
    require(view["queue"]["stopPolicy"] == "Hold", "board missed queue hold")
    waiting = next(r for r in view["runs"] if r["id"] == "small")
    require(waiting["phase"] == "queued" and waiting["priority"] == "interactive", "incorrect waiting run")
    invoke("queue", "resume")
    first = invoke("wait", "small", "--seconds", "135")
    second = invoke("wait", "large", "--seconds", "120")
    require(first["completedAt"] <= second["startedAt"], "nonexclusive or inverted priority order")
    require(first["request"]["project"] != second["request"]["project"], "lost project attribution")
    require(invoke("status", "withdraw")["phase"] == "canceled", "canceled run started")
    print("PASS  Hold, cancellation, priority change and single-slot admission")

    # Keep the slot occupied through a controller outage. The Job deadline
    # belongs to Kubernetes, independently of the admission controller.
    active = render(Request.parse(json.loads(make("active").read_text())), queued=True)
    active["spec"]["activeDeadlineSeconds"] = 35
    active["spec"]["template"]["spec"]["terminationGracePeriodSeconds"] = 1
    active["spec"]["template"]["spec"]["initContainers"][1]["command"] = ["sleep", "120"]
    cluster.call("create", "-f", "-", data=active)
    until(lambda: invoke("status", "active")["phase"] == "building", "active job did not start")
    submit("next", "normal")
    until(lambda: order() == ["lab-next"], "pending run missing from visibility API", 18)
    cutoff = datetime.now(UTC) + timedelta(seconds=40)
    invoke("submit", "--queued", make("expires", "interactive", end=cutoff))
    until(lambda: order() == ["lab-expires", "lab-next"], "expiry case not waiting", 18)
    ns = "kueue-system"
    cluster.call("-n", ns, "scale", "deployment/kueue-controller-manager", "--replicas=0")
    until(lambda: not cluster.get("pods", "-n", ns)["items"], "manager pods still running")
    rejected = subprocess.run([*cli, "submit", "--queued", make("offline")], capture_output=True,
                              text=True, timeout=40, check=False)
    require(rejected.returncode and "webhook" in rejected.stderr, "managed create should be refused")
    # An ordinary Job in the same namespace and two model stand-ins outside it
    # must both be able to start, even though Kueue cannot respond.
    cluster.call("create", "job", "ordinary", "--image=" + PYTHON, "--", "true")
    cluster.call("create", "namespace", "inference")
    for model in ("resident", "secondary"):
        cluster.call("-n", "inference", "create", "deployment", model, "--image=" + PYTHON, "--", "sleep", "300")
        cluster.call("-n", "inference", "rollout", "status", "deployment/"+model, "--timeout=60s", timeout=65)
    cluster.call("wait", "--for=condition=complete", "job/ordinary", "--timeout=50s", timeout=60)
    until(lambda: not cluster.get("pods", "-l", f"{ID}=active")["items"], "deadline did not stop payload")
    require(invoke("status", "next")["phase"] == "queued", "follower started while queue was unavailable")
    until(lambda: datetime.now(UTC) > cutoff, "absolute cutoff never passed", 45)
    cluster.call("-n", ns, "scale", "deployment/kueue-controller-manager", "--replicas=2")
    wait_controller(cluster)
    invoke("wait", "next", "--seconds", "110")
    until(lambda: invoke("status", "expires")["phase"] == "failed", "stale run did not release admission")
    pod, = cluster.get("pods", "-l", f"{ID}=expires")["items"]
    statuses = {c["name"]: c["state"] for c in pod["status"]["initContainerStatuses"]}
    require(statuses["prepare"]["terminated"]["exitCode"] != 0 and "waiting" in statuses["build"],
            "expired payload reached the builder")
    require("Window closed" in cluster.call("logs", "job/lab-expires", "-c", "prepare").stdout,
            "stale run failed for the wrong reason")
    print("PASS  Queued expiry across controller outage stopped before build and released the slot")
    require(invoke("status", "active")["reason"] == "DeadlineExceeded", "wrong terminal condition")
    print("PASS  Controller outage, ordinary work, deadline, backlog recovery")


def main():
    with tempfile.TemporaryDirectory(prefix="queue-drill-") as tmp:
        directory = Path(tmp)
        with isolated(directory) as (cluster, cli, node):
            local_queue = install(directory, cluster, node)
            exercise(directory, cluster, cli, local_queue)


if __name__ == "__main__":
    main()
