"""Bounded VictoriaMetrics reads through the Kubernetes service proxy. No engine probes."""

import itertools
import json
import math
import re
import subprocess
import time
from dataclasses import dataclass
from urllib.parse import urlencode

from . import Error
from .inventory import utc

ENDPOINT = ("/api/v1/namespaces/observability/services/"
            "vmsingle-victoria-metrics-k8s-stack:8428/proxy/api/v1/query")
ROUTES = ("chat_completions", "completions", "messages", "responses")
CLUSTER = 'cluster="k8s-prod"'


def pattern(values):
    """PromQL string containing an exact set of label values."""
    return json.dumps("|".join(sorted({re.escape(v) for v in values})) or "a^")


@dataclass
class Series:
    labels: dict
    points: list
    incomplete: bool = False
    invalid_at: tuple = ()


class Metrics:
    def __init__(self, cluster, *, strict=False):
        self.cluster = cluster
        self.strict = strict

    def read(self, selector, start, end):
        query = selector + f"[{end-start+1}s]"
        url = ENDPOINT + "?" + urlencode({"query": query, "time": end})
        try:
            raw = json.loads(self.cluster.call("get", "--raw", url, timeout=15).stdout)
            if raw["status"] != "success" or raw["data"]["resultType"] != "matrix" or raw.get("isPartial"):
                raise ValueError("incomplete response")
            result = []
            for row in raw["data"]["result"]:
                points = [(float(t), float(v)) for t, v in row["values"]]
                if any(not math.isfinite(t) for t, _ in points):
                    raise ValueError("invalid timestamp")
                valid = [(t, v) for t, v in points if math.isfinite(v)]
                invalid = tuple(t for t, v in points if not math.isfinite(v))
                # Never expose client, IP, path, image or host label sets in output.
                labels = {key: value for key, value in row["metric"].items()
                          if key in ("instance", "node", "namespace", "pod", "container", "model", "route",
                                     "created_by_kind", "phase", "recipe")}
                result.append(Series(labels, valid, not valid or bool(invalid), invalid))
            return result
        except (Error, subprocess.TimeoutExpired, KeyError, TypeError, ValueError) as exc:
            if self.strict:
                raise Error(f"unavailable or incomplete metrics response for {selector.partition('{')[0]}") from exc
            return []


def select(series, **labels):
    return [s for s in series if all(s.labels.get(k) == v for k, v in labels.items())]


def latest(series, now, age, *, count=1, aggregate=sum):
    if not series or (count is not None and len(series) != count):
        return None
    if any(s.incomplete or not s.points or not 0 <= now - s.points[-1][0] <= age for s in series):
        return None
    return aggregate(s.points[-1][1] for s in series)


def rates(series):
    return [(v2-v1)/(t2-t1) for (t1, v1), (t2, v2) in itertools.pairwise(series.points)
            if t2 > t1 and v2 >= v1]


def recent_cpu(series, now):
    if latest(series, now, 75, count=None) is None:
        return None
    used = 0
    for s in series:
        values = rates(s)
        if not values or len(values) != len(s.points)-1:
            return None
        used += sum(values)/len(values)
    return round(used, 4)


def selectors(data):
    nodes = pattern(w["name"] for w in data["workers"])
    host = f'{CLUSTER},job="node-exporter",instance=~{nodes}'
    # A previously served model may have been removed before this inspection.
    engine = f'{CLUSTER},job="spark-inference",instance=~{nodes}'
    return {
        "availableBytes": f'node_memory_MemAvailable_bytes{{{host}}}',
        "scratchBytes": f'node_filesystem_avail_bytes{{{host},mountpoint="/var/mnt/spark-data"}}',
        "gpuBusy": f'nvidia_smi_utilization_gpu_ratio{{{CLUSTER},job="spark-gpu",instance=~{nodes}}}',
        "cpu": f'container_cpu_usage_seconds_total{{{CLUSTER},node=~{nodes},container!="",container!="POD"}}',
        "active": f'tensorfold:http_requests_active{{{engine},route=~{pattern(ROUTES)}}}',
        "parked": f'tensorfold:engine_parked{{{engine}}}',
        "started": f'tensorfold:requests_started_total{{{engine}}}',
        "pods": f'kube_pod_info{{{CLUSTER},job="kube-state-metrics",node=~{nodes}}}',
        "gateway": f'agentgateway_requests_total{{{CLUSTER},job="agentgateway",protocol="llm",method="POST"}}',
        "replicas": f'up{{{CLUSTER},job="agentgateway"}}',
        "ksm": f'up{{{CLUSTER},job="kube-state-metrics"}}',
    }


def enrich(data, metrics, now):
    queries = selectors(data)
    raw = {key: metrics.read(queries[key], now-120, now) for key in
           ("availableBytes", "scratchBytes", "gpuBusy", "cpu", "active", "parked")}
    for w in data["workers"]:
        name = w["name"]
        for key, age in (("availableBytes", 75), ("scratchBytes", 75), ("gpuBusy", 15)):
            w[key] = latest(select(raw[key], instance=name), now, age)
            if w[key] is None:
                data["gaps"].append(f"{name} · missing or stale {key}")
        cpu = select(raw["cpu"], node=name)
        for p in w["occupants"]:
            group = select(cpu, namespace=p["namespace"], pod=p["pod"])
            if p["runningContainers"] == sorted(s.labels.get("container", "") for s in group):
                p["cpuUsed"] = recent_cpu(group, now)
            if p["role"] == "builder":
                p["containerCPU"] = {c: recent_cpu(select(group, container=c), now) for c in ("nix", "buildkit")}
        if w["occupants"] and all(p["cpuUsed"] is not None for p in w["occupants"]):
            w["cpuUsed"] = round(sum(p["cpuUsed"] for p in w["occupants"]), 3)
        else:
            data["gaps"].append(f"{name} · incomplete occupant CPU samples")
    for service in data["services"]:
        name = service["model"]
        active = [s for s in select(raw["active"], model=name) if s.labels.get("instance") in service["workers"]]
        if sorted(s.labels.get("route", "") for s in active) == sorted(ROUTES):
            service["active"] = latest(active, now, 5, count=len(ROUTES))
        parked = latest([s for s in select(raw["parked"], model=name)
                         if s.labels.get("instance") in service["workers"]], now, 5)
        service["parked"] = bool(parked) if parked in (0, 1) else None
        if service["active"] is None or service["parked"] is None:
            data["gaps"].append(f"{name} · missing or stale service samples")
        if service["placementMatches"] is False:
            data["gaps"].append(f"{name} · observed workers differ from declared placement")


def edges(series, start, end):
    """Bracket the interval with real samples. Do not interpolate through a lost scrape."""
    points = series.points
    left = max((i for i, (t, _) in enumerate(points) if t <= start), default=0)
    right = next((i for i, (t, _) in enumerate(points) if t >= end), len(points)-1)
    return Series(series.labels, points[left:right+1], series.incomplete)


def covered(series, start, end, period):
    points = series.points
    return (not series.incomplete and bool(points) and points[0][0] <= start and points[-1][0] >= end and
            all(0 < b[0]-a[0] <= period*1.5 for a, b in itertools.pairwise(points)))


def inspect_window(data, metrics, start, end):
    """Test for observed interference. A clean sample interval cannot authorize a reservation."""
    now = int(time.time())
    if not (60 <= end-start <= 7200 and end <= now):
        raise Error("use a past interval between one minute and two hours")
    issues, gaps, peaks = set(), set(), {}
    queries = selectors(data)

    def read(expr):
        rows = metrics.read(expr, start-60, min(now, end+60))
        if any(s.incomplete for s in rows):
            gaps.add(expr.partition("{")[0] + " incomplete samples")
        return [edges(s, start, end) for s in rows if s.points and s.points[-1][0] >= start-30
                and s.points[0][0] <= end+30]

    def check(title, rows, period=30, expected=None):
        if not rows or (expected is not None and len(rows) != expected):
            gaps.add(title)
        if any(not covered(s, start, end, period) for s in rows):
            gaps.add(title)
        return [v for s in rows for _, v in s.points]

    def counter(title, rows, period=30):
        check(title, rows, period)
        for s in rows:
            if any(b[1] < a[1] for a, b in itertools.pairwise(s.points)):
                gaps.add(title + " counter reset")
            if any(rate > 0 for rate in rates(s)):
                issues.add(title)

    def targets(key, title, expected):
        rows = read(queries[key])
        if any(v != 1 for v in check(title, rows, expected=expected)):
            gaps.add(title)
        return rows

    replicas = targets("replicas", "gateway replicas", 2)
    targets("ksm", "Kubernetes inventory", 1)
    gateway = read(queries["gateway"])
    counter("gateway POST activity", gateway)
    if len({s.labels.get("pod") for s in replicas}) != 2 or (
            {s.labels.get("pod") for s in replicas} != {s.labels.get("pod") for s in gateway}):
        gaps.add("incomplete gateway POST counters across replicas")

    parked, active, started = (read(queries[k]) for k in ("parked", "active", "started"))
    pods = read(queries["pods"])
    services = {m["model"]: m for m in data["services"]}
    observed = {s.labels.get("model", "") for s in parked + active + started}
    for name in observed | services.keys():
        if name not in services or services[name]["placementMatches"] is not True:
            gaps.add(f"{name} placement unverified")
        for w in data["workers"]:
            for p in w["occupants"]:
                if p["model"] == name:
                    check(f'{name} rank on {w["name"]}', select(pods, node=w["name"], namespace=p["namespace"],
                                                               pod=p["pod"]), expected=1)
        states = check(f"{name} park state", select(parked, model=name), 1, 1)
        origins = {s.labels.get("instance") for s in parked + active + started if s.labels.get("model") == name}
        if len(origins) != 1 or not origins.issubset(services.get(name, {}).get("workers", [])):
            gaps.add(f"{name} engine origin")
        if len(set(states)) > 1:
            issues.add(f"{name} park transition")
        if not states or not set(states) <= {0, 1}:
            gaps.add(f"{name} park state")
        if set(states) != {1} or select(started, model=name):
            counter(f"{name} generation starts", select(started, model=name), 1)
        for route in ROUTES:
            values = check(f"{name} {route}", select(active, model=name, route=route), 1, 1)
            if any(v < 0 for v in values):
                gaps.add(f"{name} invalid request count")
            if any(v > 0 for v in values):
                issues.add(f"{name} in-flight requests")

    cpu = read(queries["cpu"])
    gpu = read(queries["gpuBusy"])
    names = pattern(s.labels["pod"] for s in pods)
    scope = f'{CLUSTER},job="kube-state-metrics",pod=~{names}'
    restarts = read(f'kube_pod_container_status_restarts_total{{{scope}}}')
    phases = read(f'kube_pod_status_phase{{{scope},phase=~"Running|Succeeded|Failed"}}')
    for w in data["workers"]:
        name = w["name"]
        busy = check(f"{name} GPU utilization", select(gpu, instance=name), 5, 1)
        if busy and max(busy) > .05:
            issues.add(f"{name} GPU above 5%")
        group = select(pods, node=name)
        check(f"{name} pod inventory", group)
        for p in group:
            labels = {k: p.labels[k] for k in ("namespace", "pod")}
            label = labels["namespace"] + "/" + labels["pod"]
            if p.labels.get("created_by_kind") == "Job":
                if any(v == 1 for v in check(label+" phase", select(phases, phase="Running", **labels), expected=1)):
                    issues.add(label+" running Job")
                elif any(s.labels.get("phase") in ("Succeeded", "Failed") and covered(s, start, end, 30)
                         and all(v == 1 for t, v in s.points) for s in select(phases, **labels)):
                    continue
            counts = select(restarts, **labels)
            counter(label+" restart", counts)
            usage = select(cpu, node=name, **labels)
            check(label+" CPU", usage)
            containers = {s.labels.get("container") for s in counts}
            if None in containers or containers != {s.labels.get("container") for s in usage}:
                gaps.add(label+" incomplete container coverage")
            current = next((p for p in w["occupants"] if all(p[k] == v for k, v in labels.items())), None)
            if current and not set(current["runningContainers"]).issubset(containers):
                gaps.add(label+" current containers missing from history")
            # Sum per-container peaks conservatively, even when they did not coincide.
            peak = sum(max(rates(s), default=0) for s in usage)
            peaks[label] = round(peak, 3) if usage else None
            if any(len(rates(s)) != len(s.points)-1 for s in usage):
                gaps.add(label+" CPU counter reset")
            if peak > .25:
                issues.add(label+" CPU above 0.25 cores")
        occupants = {(p.labels["namespace"], p.labels["pod"]) for p in group}
        if {(s.labels.get("namespace"), s.labels.get("pod")) for s in select(cpu, node=name)} - occupants:
            gaps.add(name+" CPU samples without pod metadata")
    return {"from": utc(start), "to": utc(end),
            "verdict": "disturbed" if issues else "inconclusive" if gaps else "clean",
            "activity": sorted(issues), "gaps": sorted(gaps), "peakCores": peaks}
