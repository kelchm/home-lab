#!/usr/bin/env python3
"""Render shared compute from existing series. No new scrape targets or client identities."""

import argparse
import json
import re
from pathlib import Path

from home.schema import (
    Panels,
    dashboard,
    datasource_variable,
    exprs,
    grid,
    row,
    rows,
    words,
)

ROOT = Path(__file__).resolve().parents[2]
OUTPUT = ROOT / "kubernetes/apps/observability/grafana/app/compute-dashboard.json"
FLEET = json.loads((ROOT / "tools/compute/labrun/fleet.json").read_text())
NODES = json.dumps("|".join(re.escape(n) for n in FLEET["workers"]))
BASE = 'cluster="k8s-prod"'
KSM = BASE + ',job="kube-state-metrics"'
HOST = f'{BASE},instance=~{NODES}'
NODE = f'{BASE},node=~{NODES}'
CPU = f'container_cpu_usage_seconds_total{{{NODE},container!="",container!="POD"}}'
DEVICE = f'kube_pod_container_resource_requests{{{NODE},resource="nvidia_com_gpu"}}'
LIVE = (f'max by(namespace,pod)(kube_pod_status_phase{{{KSM},phase=~"Running|Pending|Unknown"}} == 1)')
PODS = (f'max by(node,namespace,pod,created_by_kind,created_by_name)(kube_pod_info{{{NODE}}})'
        f' and on(namespace,pod) ({LIVE})')
SLOTS = f'{DEVICE} and on(namespace,pod) ({PODS})'
ENGINES = f'{HOST},job="spark-inference"'
POSTS = f'agentgateway_requests_total{{{BASE},job="agentgateway",protocol="llm",method="POST"}}'
JOBS = f'{KSM},namespace="build",job_name=~"lab-.+"'
BYTES = {"unit": "bytes", "decimals": 1}
CORES = {"unit": "suffix: cores", "decimals": 3}
P = Panels()


def host(expr):
    return f'max by(node)(label_replace({expr}, "node", "$1", "instance", "(.+)"))'


def fresh(expr, seconds):
    return f"({expr} and (time() - timestamp({expr}) <= {seconds}))"


def occupants(expr, group=""):
    return f'sum by(occupant{group})(label_join({expr}, "occupant", "/", "namespace", "pod"))'


P.note("scope", "**Observed workload** · GPU slots share physical memory. A parked model can wake. "
       "Missing data is unknown. Use `lab inventory` for owners, queue holds, pod budgets and interval evidence.")
P.table("workers", "Workers", "node", "Worker", [
    ("Kubelet", f'max by(node)(kube_node_status_condition{{{NODE},condition="Ready",status="true"}})',
     {"mappings": words(_0=("Not ready", "orange"), _1="Ready")}),
    ("Requested slots", f"sum by(node)({SLOTS})", {}),
    ("Exposed slots", f'max by(node)(kube_node_status_allocatable{{{NODE},resource="nvidia_com_gpu"}})', {}),
    ("GPU busy", host(fresh(f'nvidia_smi_utilization_gpu_ratio{{{HOST},job="spark-gpu"}}', 15)), {"unit": "percentunit"}),
    ("RAM available", host(fresh(f'node_memory_MemAvailable_bytes{{{HOST},job="node-exporter"}}', 75)), BYTES),
    ("Pod CPU", f"sum by(node)(rate({CPU}[2m]))", CORES),
    ("Scratch free", host(fresh(f'node_filesystem_avail_bytes{{{HOST},mountpoint="/var/mnt/spark-data"}}', 75)), BYTES)],
    keywidth=180, desc="Requests count normal containers on bound live pods. A blank value can mean no series. "
    "The inventory CLI also accounts for init containers and pod-level budgets. Each Spark has one physical GPU.")

intent = " or ".join(f'label_set(vector(1), "model", {json.dumps(model)}, "intent", {json.dumps(spec["intent"])}, '
                     f'"workers", {json.dumps(", ".join(spec["workers"]))})' for model, spec in FLEET["services"].items())
active = f'tensorfold:http_requests_active{{{ENGINES},route=~"chat_completions|completions|messages|responses"}}'
recent = fresh(active, 5)
P.table("serving", "Inference", "model", "Model", [
    ("Engine", f'max by(model)({fresh(f"tensorfold:engine_parked{{{ENGINES}}}", 5)})',
     {"mappings": words(_0="Not parked", _1="Parked")}),
    ("Active calls", f"sum by(model)({recent}) and on(model) (count by(model)({recent}) == 4)", {})],
    info=(intent, {"intent": "Intended service", "workers": "Expected workers"}), keywidth=190,
    desc="The configured layout is shown even if an engine stops reporting. Activity on a multi-rank model applies "
    "to every worker in its placement. Verify the actual pods below. A park signal does not give permission to borrow.")
P.table("occupants", "Bound pods", "occupant", "Namespace / pod", [
    ("Slots", occupants(SLOTS), {}),
    ("CPU", occupants(f"rate({CPU}[2m]) and on(namespace,pod) ({PODS})"), CORES),
    ("Restarts", occupants(f'kube_pod_container_status_restarts_total{{{KSM}}} and on(namespace,pod) ({PODS})'), {})],
    info=(occupants(PODS, ",node,created_by_kind,created_by_name"),
          {"node": "Worker", "created_by_kind": "Controller", "created_by_name": "Controller name"}),
    sort="CPU", keywidth=330, desc="Includes independent pods without a controller. An immediate Kubernetes controller "
    "does not identify the person who submitted the work. A blank CPU value means no usable rate.")
P.table("runs", "Retained pilot Jobs", "job_name", "Job", [
    ("Age", f'time() - max by(job_name)(kube_job_created{{{JOBS}}})', {"unit": "s"}),
    *((state.title()+" pods", f'max by(job_name)(kube_job_status_{state}{{{JOBS}}})', {})
      for state in ("active", "succeeded", "failed"))],
    keywidth=260, desc="Pod counts for Jobs with the pilot prefix. A success count alone cannot verify artifacts. "
    "Use lab inventory for the managed run identity, phase, queue and expiry.")

for key, title, legend, expr, unit, description in (
    ("memory", "Shared memory available", "{{instance}}", f'node_memory_MemAvailable_bytes{{{HOST},job="node-exporter"}}',
     "bytes", "Host and GPU share RAM. Do not add device allocations to used host memory."),
    ("builder", "Builder and background CPU", "{{node}} · {{pod}} · {{container}}",
     f'sum by(node,pod,container)(rate(container_cpu_usage_seconds_total{{{NODE},namespace=~"build|media",container!="",container!="POD"}}[2m]))',
     "suffix: cores", "A long-lived builder can start work without creating another pod. Low CPU does not prove idle."),
    ("gateway", "Gateway POSTs per second", "{{pod}}",
     f'sum by(pod)(rate({POSTS}[$__rate_interval]))', "reqps", "Includes retries and refusals. No POST series can mean no traffic yet or missing evidence."),
    ("scrapes", "Scrape health", "{{job}} · {{pod}}",
     f'min by(job,pod)(up{{{BASE},job=~"agentgateway|spark-inference|spark-gpu|kube-state-metrics"}})',
     "short", "One means a successful scrape. A gap is missing evidence. Look for both gateway replicas.")):
    P.trend(key, title, [(legend, expr)], unit, desc=description, interval="30s",
            style={"lineInterpolation": "stepAfter", "fillOpacity": 5, "spanNulls": False})
    P.elements[key]["spec"]["vizConfig"]["spec"]["fieldConfig"].update(
        defaults={**P.elements[key]["spec"]["vizConfig"]["spec"]["fieldConfig"]["defaults"],
                  "color": {"mode": "palette-classic"}}, overrides=[])

layout = rows(row(grid(2, ("scope", 24))), row(grid(5, ("workers", 24))), row(grid(5, ("serving", 24))),
              row(grid(10, ("occupants", 24))), row(grid(5, ("runs", 24))),
              row(grid(8, ("memory", 12), ("builder", 12))), row(grid(8, ("gateway", 12), ("scrapes", 12))))
for i, panel in enumerate(P.elements.values(), 1):
    panel["spec"]["id"] = i
links = [{"title": name, "type": "link", "url": "/d/"+uid, "keepTime": True,
          "icon": "dashboard", "targetBlank": False, "asDropdown": False, "includeVars": False, "tags": [], "tooltip": ""}
         for name, uid in (("GPU and host health", "sparks-health"), ("Inference serving", "spark-tensorfold-performance"))]
board = dashboard("compute-workers", "Sparks / Shared compute", "Worker occupancy, model intent, Jobs and activity.",
                  ["sparks", "compute"], [datasource_variable()], P.elements, layout, links, start="now-1h")
rendered = json.dumps(board, ensure_ascii=False, separators=(",", ":")) + "\n"
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--check", action="store_true")
args = parser.parse_args()
assert max(len(expr) for _, expr in exprs(board)) < 16000
if args.check:
    assert OUTPUT.read_text() == rendered, "Regenerate with python3 scripts/grafana/render-compute.py"
else:
    OUTPUT.write_text(rendered)
