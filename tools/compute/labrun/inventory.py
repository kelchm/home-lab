"""Read-only worker and run inventory. Persist only an explicit projection of API fields."""

import json
import re
import subprocess
import time
from datetime import UTC, datetime
from decimal import ROUND_CEILING, Decimal
from pathlib import Path

from . import PREFIX, VERSION, Error
from .jobs import POOL, SLOT
from .state import condition
from .workflow import PARENT, public_status

GPU = "nvidia.com/gpu"
GIB = 1024**3
FLEET = json.loads(Path(__file__).with_name("fleet.json").read_text())
SCALE = {"": 1, "n": Decimal("1e-9"), "u": Decimal("1e-6"), "m": Decimal("1e-3"), "k": 1000}
for i, letter in enumerate("KMGTPE", 1):
    SCALE[letter] = 1000**i
    SCALE[letter+"i"] = 1024**i


def utc(seconds):
    return datetime.fromtimestamp(seconds, UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def amount(resources, key):
    """Quantities in whole bytes, millicores or extended-resource units."""
    raw = str(resources.get(key, 0))
    parts = re.fullmatch(r"([0-9]+(?:\.[0-9]*)?|\.[0-9]+)([a-zA-Z]*|[eE][+-]?[0-9]+)", raw)
    if not parts:
        raise Error(f"invalid {key} quantity")
    number, suffix = parts.groups()
    if suffix in SCALE:
        value = Decimal(number) * SCALE[suffix]
    elif re.fullmatch(r"[eE][+-]?[0-9]+", suffix):
        value = Decimal(raw)
    else:
        raise Error(f"invalid {key} suffix")
    return int((value * (1000 if key == "cpu" else 1)).to_integral_value(rounding=ROUND_CEILING))


def resources(spec, key, field="requests"):
    """Peak scheduled demand, including restartable init containers and pod-level budgets."""
    overhead = amount(spec.get("overhead", {}), key)
    pod = spec.get("resources", {}).get(field, {})
    if key in pod:
        return amount(pod, key) + overhead

    def read(container):
        caps = container.get("resources", {})
        values = caps.get(field, {})
        if field == "limits" and key not in values:
            return None
        return amount(values if key in values else caps.get("limits", {}), key)

    sidecars = peak = 0
    for init in spec.get("initContainers", []):
        size = read(init)
        if size is None:
            return None
        peak = max(peak, sidecars + size)
        if init.get("restartPolicy") == "Always":
            sidecars += size
    app = [read(c) for c in spec["containers"]]
    return None if None in app else max(peak, sidecars + sum(app)) + overhead


def blocker(reason):
    return reason if re.fullmatch(r"[\w .;:-]{0,90}", reason) else "see run status"


def public_run(run):
    # Exclude free-form request text and all artifacts. Status reasons are controlled by the pilot.
    req = run["request"]
    fields = ("uid", "node", "phase", "queue", "priority", "submittedAt", "startedAt", "completedAt")
    out = {key: run.get(key) for key in fields}
    out.update({key: req[key] for key in ("id", "project", "owner", "recipe", "expiresAt")})
    if "intent" in run:
        out.update({k: run[k] for k in ("jobUID", "stage", "goal", "intent", "profile", "generation", "observedGeneration")})
        fields = ("at", "stage", "phase", "generation", "priority", "intent")
        out["history"] = [{**{k: h.get(k) for k in fields}, "blocker": blocker(h.get("reason", ""))}
                          for h in run.get("history", [])]
    out["blocker"] = blocker(run.get("reason", ""))
    return out


def resident(pod, by_uid, slot):
    meta, spec, status = pod["metadata"], pod["spec"], pod["status"]
    labels = meta.get("labels", {})
    owner = next((r for r in meta.get("ownerReferences", []) if r.get("controller")), {})
    is_job = owner.get("kind") == "Job"
    run = by_uid.get(owner.get("uid")) if by_uid and is_job else None
    model = labels.get("inference.model") if meta["namespace"] == "inference" else None
    if run:
        role = "run"
    elif is_job and (by_uid is None or PARENT in labels):
        role = "unknown"
    elif model:
        role = "inference"
    elif meta["namespace"] == "build" and labels.get("app.kubernetes.io/name") == "spark-builder":
        role = "builder"
    elif owner.get("kind") == "DaemonSet" and meta["namespace"] in ("kube-system", "observability"):
        role = "system"
    else:
        role = "unmanaged"
    return {
        "pod": meta["name"], "namespace": meta["namespace"], "role": role,
        "controller": f'{owner["kind"]}/{owner["name"]}' if owner else None,
        "owner": run["owner"] if run else None, "run": run["id"] if run else None,
        "model": model, "startedAt": status.get("startTime"),
        "phase": "Terminating" if meta.get("deletionTimestamp") else status.get("phase", "Unknown"),
        "ready": bool(condition(pod, "Ready")) and not meta.get("deletionTimestamp"),
        "runningContainers": sorted(c["name"] for key in ("containerStatuses", "initContainerStatuses")
                                    for c in status.get(key, []) if "running" in c.get("state", {})),
        "restarts": sum(c.get("restartCount", 0) for key in ("containerStatuses", "initContainerStatuses")
                        for c in status.get(key, [])),
        "cpuMilli": resources(spec, "cpu"), "memoryBytes": resources(spec, "memory"),
        "memoryLimitBytes": resources(spec, "memory", "limits"), "slots": resources(spec, slot),
        "cpuUsed": None,
    }


def worker(node, pods, runs, profile, hardware):
    meta, status = node["metadata"], node["status"]
    name, labels = meta["name"], meta["labels"]
    alloc = status["allocatable"]
    slot = GPU if hardware else SLOT
    by_uid = {r.get("jobUID", r["uid"]): r for r in runs if r.get("jobUID", r["uid"])} if runs is not None else None
    residents = [resident(p, by_uid, slot) for p in pods if p["spec"].get("nodeName") == name
                 and p["status"].get("phase") not in ("Succeeded", "Failed")]
    residents.sort(key=lambda p: (p["role"] == "system", -p["slots"], p["namespace"], p["pod"]))
    domain = labels.get(PREFIX+"memory", profile.get("memory", "unknown"))
    return {
        "name": name, "arch": labels.get("kubernetes.io/arch"), "pool": labels.get(POOL),
        "ready": bool(condition(node, "Ready")), "cordoned": node["spec"].get("unschedulable", False),
        "memoryType": domain if domain in ("unified", "separate") else "unknown",
        "devices": profile.get("devices"), "slotResource": slot,
        "allocatable": {"cpuMilli": amount(alloc, "cpu"), "memoryBytes": amount(alloc, "memory"),
                        "slots": amount(alloc, slot) if slot in alloc else None,
                        "fabric": amount(alloc, "devic.es/infiniband")},
        "requested": {key: sum(r[key] for r in residents) for key in ("cpuMilli", "memoryBytes", "slots")},
        "availableBytes": None, "scratchBytes": None, "gpuBusy": None, "cpuUsed": None,
        "occupants": residents,
    }


def topology(nodes, pods, runs, fleet, hardware=True):
    if fleet.get("apiVersion") != VERSION:
        raise Error("unknown inventory profile version")
    workers = [worker(node, pods, runs, fleet["workers"].get(node["metadata"]["name"], {}), hardware)
               for node in nodes]
    workers.sort(key=lambda w: w["name"])
    observed = {p["model"] for w in workers for p in w["occupants"] if p["model"]}
    services = []
    for name in sorted(observed | fleet["services"].keys()):
        policy = fleet["services"].get(name, {})
        ranks = [(w["name"], p) for w in workers for p in w["occupants"] if p["model"] == name]
        actual = sorted(n for n, p in ranks)
        expected = sorted(policy.get("workers", []))
        services.append({
            "model": name, "intent": policy.get("intent", "unknown"), "expected": expected, "workers": actual,
            "podsReady": bool(ranks) and (not expected or actual == expected) and all(p["ready"] for n, p in ranks),
            "placementMatches": actual == expected if expected else None,
            "startupAvailableBytes": policy.get("startupAvailableGiB", 0)*GIB or None,
            "wakeBudgetBytes": None, "parked": None, "active": None,
        })
    gaps = [w["name"] + " · slot capacity unknown" for w in workers if w["allocatable"]["slots"] is None]
    return {"apiVersion": VERSION, "workers": workers, "services": services, "runs": runs or [], "gaps": gaps}


def inventory(cluster, since=None, until=None, *, managed=False):
    from .telemetry import Metrics, enrich, inspect_window
    started = int(time.time())
    if since is not None and not (60 <= until-since <= 7200 and until <= started):
        raise Error("use a past interval between one minute and two hours")
    selectors = ("nvidia.com/gpu.present=true", POOL) if cluster.hardware else (POOL,)
    nodes = {}
    for selector in selectors:
        for obj in cluster.get("nodes", "-l", selector)["items"]:
            nodes[obj["metadata"]["name"]] = obj
    if not nodes:
        raise Error("no compute workers discovered")
    pods = []
    for name in nodes:
        pods += cluster.get("pods", "--all-namespaces", "--field-selector", f"spec.nodeName={name}")["items"]
    try:
        runs = [public_run(r) for r in cluster.runs()]
    except (Error, subprocess.TimeoutExpired):
        runs = None
    jobs_available = runs is not None
    try:
        path = f"/apis/{VERSION}/namespaces/{cluster.namespace}/labruns"
        response = cluster.call("get", "--raw", path, check=False)
        if response.returncode:
            if managed or "NotFound" not in response.stderr:
                raise Error("run API unavailable")
        else:
            parents = json.loads(response.stdout)["items"]
            runs = (runs or []) + [public_run(public_status(r)) for r in parents]
            runs.sort(key=lambda r: r["submittedAt"], reverse=True)
        controller_gap = False
    except (Error, subprocess.TimeoutExpired, ValueError, KeyError):
        controller_gap = True
    fleet = FLEET if cluster.hardware else {"apiVersion": VERSION, "workers": {}, "services": {}}
    data = topology(nodes.values(), pods, runs, fleet, cluster.hardware)
    data.update(observedAt=utc(started), runsAvailable=jobs_available and not controller_gap, queue=None)
    if not jobs_available:
        data["gaps"].append("Pilot Job status unavailable")
    if controller_gap:
        data["gaps"].append("Run controller status unavailable")
    try:
        data["queue"] = cluster.queue("show")
    except (Error, subprocess.TimeoutExpired):
        data["gaps"].append("Heavy queue absent or unreadable")
    if cluster.hardware:
        metrics = Metrics(cluster)
        enrich(data, metrics, started)
        if since is not None:
            data["window"] = inspect_window(data, metrics, since, until)
    else:
        data["gaps"].append("No metrics in the local fixture")
    return data
