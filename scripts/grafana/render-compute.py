#!/usr/bin/env python3
"""Render the shared compute dashboard from existing VictoriaMetrics series."""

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
    th,
    words,
)

ROOT = Path(__file__).resolve().parents[2]
OUTPUT = ROOT / "kubernetes/apps/observability/grafana/app/compute-dashboard.json"

WORKERS = ("k8s-prod-spark-1", "k8s-prod-spark-2")
SERVICES = {
    "GLM-5.3-Flash": {
        "intent": "serving",
        "workers": ("k8s-prod-spark-1", "k8s-prod-spark-2"),
    },
    "Muse-Glimmer-1.5": {
        "intent": "wake on demand",
        "workers": ("k8s-prod-spark-2",),
    },
}

NODES = json.dumps("|".join(re.escape(n) for n in WORKERS))
BASE = 'cluster="k8s-prod"'
KSM = BASE + ',job="kube-state-metrics"'
HOST = f"{BASE},instance=~{NODES}"
NODE = f"{BASE},node=~{NODES}"
CPU = f'container_cpu_usage_seconds_total{{{NODE},container!="",container!="POD"}}'
DEVICE = f'kube_pod_container_resource_requests{{{KSM},node=~{NODES},resource="nvidia_com_gpu"}}'
MEM_REQ = f'kube_pod_container_resource_requests{{{KSM},node=~{NODES},resource="memory"}}'
LIVE = f'max by(namespace,pod)(kube_pod_status_phase{{{KSM},phase=~"Running|Pending|Unknown"}} == 1)'
PODS = (
    f"max by(node,namespace,pod,created_by_kind,created_by_name)(kube_pod_info{{{KSM},node=~{NODES}}})"
    f" and on(namespace,pod) ({LIVE})"
)
SLOTS = f"{DEVICE} and on(namespace,pod) ({PODS})"
BOOKED_MEM = f"{MEM_REQ} and on(namespace,pod) ({PODS})"
ENGINES = f'{HOST},job="spark-inference"'
MEMGUARD = f'{HOST},job="spark-memguard"'
KUEUE = f'{BASE},replica_role!="follower"'
POSTS = f'agentgateway_requests_total{{{BASE},job="agentgateway",protocol="llm",method="POST"}}'
GIB = 1024**3
MEMGUARD_THRESHOLDS = th(
    [
        {"value": None, "color": "transparent"},
        {"value": 6 * GIB, "color": "red"},
        {"value": 10 * GIB, "color": "orange"},
    ]
)
BYTES = {"unit": "bytes", "decimals": 1}
CORES = {"unit": "suffix: cores", "decimals": 3}
P = Panels()


def host(expr):
    return f'max by(node)(label_replace({expr}, "node", "$1", "instance", "(.+)"))'


def fresh(expr, seconds):
    return f"({expr} and (time() - timestamp({expr}) <= {seconds}))"


def occupants(expr, group=""):
    return f'sum by(occupant{group})(label_join({expr}, "occupant", "/", "namespace", "pod"))'


P.note(
    "scope",
    "**Observed workload** · GPU slots share physical unified memory. Compare Kubernetes `RAM requested` "
    "against engine `Device RAM` and host `RAM available`; do not add device allocations to used host memory. "
    "A parked model can wake on demand. Missing data is unknown.",
)
P.table(
    "workers",
    "Workers",
    "node",
    "Worker",
    [
        (
            "Kubelet",
            f'max by(node)(kube_node_status_condition{{{KSM},node=~{NODES},condition="Ready",status="true"}})',
            {"mappings": words(_0=("Not ready", "orange"), _1="Ready")},
        ),
        ("Requested slots", f"sum by(node)({SLOTS})", {}),
        ("Exposed slots", f'max by(node)(kube_node_status_allocatable{{{KSM},node=~{NODES},resource="nvidia_com_gpu"}})', {}),
        ("GPU busy", host(fresh(f'nvidia_smi_utilization_gpu_ratio{{{HOST},job="spark-gpu"}}', 15)), {"unit": "percentunit"}),
        ("RAM requested", f"sum by(node)({BOOKED_MEM})", BYTES),
        ("RAM available", host(fresh(f'node_memory_MemAvailable_bytes{{{HOST},job="node-exporter"}}', 75)), BYTES),
        ("Pod CPU", f"sum by(node)(rate({CPU}[2m]))", CORES),
        ("Scratch free", host(fresh(f'node_filesystem_avail_bytes{{{HOST},mountpoint="/var/mnt/spark-data"}}', 75)), BYTES),
    ],
    keywidth=180,
    desc="Requests sum container-level requests on bound live pods; pod-level-only budgets (such as spark-builder's "
    "64 MiB request) are not exported by kube-state-metrics. A blank value can mean no series. Each Spark has one physical GPU.",
)

intent = " or ".join(
    f'label_set(vector(1), "model", {json.dumps(model)}, "intent", {json.dumps(spec["intent"])}, '
    f'"workers", {json.dumps(", ".join(spec["workers"]))})'
    for model, spec in SERVICES.items()
)
active = f'tensorfold:http_requests_active{{{ENGINES},route=~"chat_completions|completions|messages|responses"}}'
recent = fresh(active, 5)
P.table(
    "serving",
    "Inference",
    "model",
    "Model",
    [
        (
            "Engine",
            f'max by(model)({fresh(f"tensorfold:engine_parked{{{ENGINES}}}", 5)})',
            {"mappings": words(_0="Not parked", _1="Parked")},
        ),
        ("Device RAM", f'max by(model)({fresh(f"tensorfold:device_memory_bytes{{{ENGINES}}}", 15)})', BYTES),
        ("Active calls", f"sum by(model)({recent}) and on(model) (count by(model)({recent}) == 4)", {}),
    ],
    info=(intent, {"intent": "Intended service", "workers": "Expected workers"}),
    keywidth=190,
    desc="The configured layout is shown even if an engine stops reporting. Device RAM is reported per engine process "
    "(rank 0 for TP2 GLM, blank while parked). Activity on a multi-rank model applies to every worker in its placement. "
    "A park signal does not give permission to borrow capacity.",
)
P.table(
    "occupants",
    "Bound pods",
    "occupant",
    "Namespace / pod",
    [
        ("Slots", occupants(SLOTS), {}),
        ("RAM requested", occupants(BOOKED_MEM), BYTES),
        ("CPU", occupants(f"rate({CPU}[2m]) and on(namespace,pod) ({PODS})"), CORES),
        ("Restarts", occupants(f"kube_pod_container_status_restarts_total{{{KSM}}} and on(namespace,pod) ({PODS})"), {}),
    ],
    info=(
        occupants(PODS, ",node,created_by_kind,created_by_name"),
        {"node": "Worker", "created_by_kind": "Controller", "created_by_name": "Controller name"},
    ),
    sort="CPU",
    keywidth=330,
    desc="Includes independent pods without a controller. Container memory requests omit pod-level-only budgets "
    "(such as spark-builder). A blank CPU value means no usable rate.",
)

for key, title, series, unit, description, extra_style, extra_defaults in (
    (
        "memory",
        "Shared memory available",
        [("{{instance}}", f'node_memory_MemAvailable_bytes{{{HOST},job="node-exporter"}}')],
        "bytes",
        "Host and GPU share unified RAM. Do not add device allocations to used host memory.",
        {},
        {},
    ),
    (
        "builder",
        "Builder and background CPU",
        [
            (
                "{{node}} · {{pod}} · {{container}}",
                f'sum by(node,pod,container)(rate(container_cpu_usage_seconds_total{{{NODE},namespace=~"build|media",container!="",container!="POD"}}[2m]))',
            )
        ],
        "suffix: cores",
        "A long-lived builder can start work without creating another pod. Low CPU does not prove idle.",
        {},
        {},
    ),
    (
        "gateway",
        "Gateway POSTs per second",
        [("{{pod}}", f"sum by(pod)(rate({POSTS}[$__rate_interval]))")],
        "reqps",
        "Includes retries and refusals. No POST series can mean no traffic yet or missing evidence.",
        {},
        {},
    ),
    (
        "scrapes",
        "Scrape health",
        [
            (
                "{{job}} · {{pod}}",
                f'min by(job,pod)(up{{{BASE},job=~"agentgateway|spark-inference|spark-gpu|kube-state-metrics"}})',
            ),
            (
                "{{job}} · {{instance}}",
                f'min by(job,instance)(up{{{HOST},job=~"node-exporter|kubelet"}})',
            ),
        ],
        "short",
        "One means a successful scrape. Covers inference, GPU, gateway, kube-state-metrics, and each Spark's node-exporter and kubelet.",
        {},
        {},
    ),
    (
        "memguard_memory",
        "MemGuard effective available & parked pages",
        [
            ("{{instance}} · effective available", f"spark_memguard_effective_available_bytes{{{MEMGUARD}}}"),
            ("{{instance}} · MemAvailable", f"spark_memguard_mem_available_bytes{{{MEMGUARD}}}"),
            ("{{instance}} · parked pages", f"spark_memguard_parked_bytes{{{MEMGUARD}}}"),
        ],
        "bytes",
        "Effective unified memory available (MemAvailable plus per-CPU parked pages), kernel MemAvailable, and parked pages from spark-memguard. Dashed thresholds mark Tier 1 soft (10 GiB) and Tier 2 hard (6 GiB) shedding. Empty while spark-memguard is suspended.",
        {"thresholdsStyle": {"mode": "dashed"}},
        {"thresholds": MEMGUARD_THRESHOLDS},
    ),
    (
        "memguard_shed",
        "MemGuard shed decisions (24h)",
        [
            (
                "{{instance}} · {{mode}} · {{tier}} · {{priority_class}}",
                f"sum by(instance,mode,tier,priority_class)(increase(spark_memguard_shed_total{{{MEMGUARD}}}[24h]))",
            )
        ],
        "short",
        "Rolling 24h shedding decisions by mode (dry_run WOULD_SHED during soak, or enforce), tier (soft/hard), and PriorityClass. Empty while spark-memguard is suspended or no shedding decisions have occurred.",
        {"axisSoftMax": 1},
        {"decimals": 0},
    ),
    (
        "kueue_queues",
        "Kueue queue depth & admitted workloads",
        [
            ("{{cluster_queue}} · pending ({{status}})", f"sum by(cluster_queue,status)(kueue_pending_workloads{{{KUEUE}}})"),
            ("{{cluster_queue}} · admitted", f"sum by(cluster_queue)(kueue_admitted_active_workloads{{{KUEUE}}})"),
        ],
        "short",
        "Pending (active and inadmissible) and admitted active workloads per ClusterQueue from Kueue v0.21.2. Empty while Kueue is suspended or no queues exist.",
        {"axisSoftMax": 1},
        {"decimals": 0},
    ),
):
    P.trend(
        key,
        title,
        series,
        unit,
        desc=description,
        interval="30s",
        style={"lineInterpolation": "stepAfter", "fillOpacity": 5, "spanNulls": False, **extra_style},
    )
    P.elements[key]["spec"]["vizConfig"]["spec"]["fieldConfig"].update(
        defaults={
            **P.elements[key]["spec"]["vizConfig"]["spec"]["fieldConfig"]["defaults"],
            "color": {"mode": "palette-classic"},
            **extra_defaults,
        },
        overrides=[],
    )

layout = rows(
    row(grid(2, ("scope", 24))),
    row(grid(5, ("workers", 24))),
    row(grid(5, ("serving", 24))),
    row(grid(10, ("occupants", 24))),
    row(grid(8, ("memory", 12), ("builder", 12))),
    row(grid(8, ("gateway", 12), ("scrapes", 12))),
    row(
        grid(8, ("memguard_memory", 8), ("memguard_shed", 8), ("kueue_queues", 8)),
        "Queue & Memory Guard",
    ),
)
for i, panel in enumerate(P.elements.values(), 1):
    panel["spec"]["id"] = i
links = [
    {
        "title": name,
        "type": "link",
        "url": "/d/" + uid,
        "keepTime": True,
        "icon": "dashboard",
        "targetBlank": False,
        "asDropdown": False,
        "includeVars": False,
        "tags": [],
        "tooltip": "",
    }
    for name, uid in (("GPU and host health", "sparks-health"), ("Inference serving", "spark-tensorfold-performance"))
]
board = dashboard(
    "compute-workers",
    "Sparks / Shared compute",
    "Worker occupancy, booked vs. device memory, model intent, and background activity.",
    ["sparks", "compute"],
    [datasource_variable()],
    P.elements,
    layout,
    links,
    start="now-1h",
)
rendered = json.dumps(board, ensure_ascii=False, separators=(",", ":")) + "\n"
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--check", action="store_true")
args = parser.parse_args()
assert max(len(expr) for _, expr in exprs(board)) < 16000
if args.check:
    assert OUTPUT.read_text() == rendered, "Regenerate with python3 scripts/grafana/render-compute.py"
else:
    OUTPUT.write_text(rendered)
