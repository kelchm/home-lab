"""Self-contained read-only snapshot. No remote scripts, live refresh or control endpoints."""

import os
from html import escape
from pathlib import Path

from .inventory import GIB

CSS = Path(__file__).with_name("board.css")


def text(value):
    return escape(str(value)) if value is not None else "unknown"


def number(value, unit="", decimals=1):
    return "unknown" if value is None else f"{value:.{decimals}f}{unit}"


def gib(value):
    if value is not None and 0 < value < GIB:
        return number(value / 2**20, " MiB", 0)
    return number(value / GIB if value is not None else None, " GiB")


def cores(value):
    if value is not None and 0 < value < .001:
        return "&lt;0.001"
    return number(value, decimals=3)


def stamp(value):
    return text(value).replace("T", " ").replace("Z", " UTC")


def table(headers, rows):
    head = "".join(f"<th>{text(label)}</th>" for label in headers)
    body = "".join("<tr>" + "".join(f'<td data-label="{text(label)}">{value}</td>'
                                    for label, value in zip(headers, row, strict=True)) + "</tr>" for row in rows)
    return f'<div class="scroll"><table><thead><tr>{head}</tr></thead><tbody>{body}</tbody></table></div>'


def badge(label, tone="plain"):
    return f'<span class="tag {tone}">{text(label)}</span>'


def worker_card(w, services):
    cap, req = w["allocatable"], w["requested"]
    ready = badge("Node ready", "ok") if w["ready"] else badge("Not ready", "warn")
    if w["cordoned"]:
        ready += badge("Cordoned", "warn")
    slots = f'{req["slots"]} / {text(cap["slots"])}'
    busy = number(w["gpuBusy"]*100 if w["gpuBusy"] is not None else None, "%", 0)
    indicators = [("Slots requested", slots), ("GPU busy", busy), ("Pod CPU used", number(w["cpuUsed"], " cores", 2)),
                  ("CPU requested", number(req["cpuMilli"]/1000, " cores", 2)),
                  ("RAM available", gib(w["availableBytes"])), ("RAM requested", gib(req["memoryBytes"]))]
    cells = "".join(f"<div><dt>{label}</dt><dd>{value}</dd></div>" for label, value in indicators)
    available, total = w["availableBytes"], cap["memoryBytes"]
    bar = ""
    if available is not None and total:
        width = max(0, min(100, 100 * available/total))
        bar = (f'<div class="track" title="Available RAM relative to allocatable memory">'
               f'<span style="width:{width:.2f}%"></span></div>')
    facts = [text(w["arch"]), f'{text(w["memoryType"])} memory', f'{text(w["devices"])} physical GPUs']
    if w["devices"] == 1:
        facts[-1] = "1 physical GPU"
    details = [f'{gib(total)} allocatable RAM · {gib(w["scratchBytes"])} free scratch']
    for m in services:
        if w["name"] in m["expected"] and m["startupAvailableBytes"]:
            details.append(f'Startup guard {gib(m["startupAvailableBytes"])} · Wake budget {gib(m["wakeBudgetBytes"])}')
    return (f'<section class="worker"><header><b>{text(w["name"])}</b>{ready}</header>'
            f'<small>{" · ".join(facts)}</small><dl>{cells}</dl>{bar}'
            f'<small>{"<br>".join(details)}</small></section>')


def service_row(m):
    ranks = " · ".join(text(n) for n in m["workers"]) or "none"
    if m["placementMatches"] is False:
        ranks += "<small>Expected " + " · ".join(text(n) for n in m["expected"]) + "</small>"
    state = "Parked" if m["parked"] else "Not parked" if m["parked"] is False else "Unknown"
    # Readiness is the Kubernetes condition. A parked service can still be Ready.
    return [f'<b>{text(m["model"])}</b><small>{text(m["intent"])}</small>', ranks,
            "Ready" if m["podsReady"] else "Not ready", badge(state), number(m["active"], decimals=0)]


def occupant_row(w, p):
    name = f'{text(p["namespace"])}/{text(p["pod"])}'
    label = " · ".join(filter(None, [p["role"], p["controller"], p["run"]]))
    cpu = cores(p["cpuUsed"])
    if "containerCPU" in p:
        cpu += "<small>" + " · ".join(f"{text(k)} {cores(v)}" for k, v in p["containerCPU"].items()) + "</small>"
    limit = gib(p["memoryLimitBytes"]) if p["memoryLimitBytes"] is not None else "uncapped"
    return [f'{name}<small>{text(w["name"])} · {text(label)}</small>',
            f'{text(p["owner"])}<small>{text(p["phase"])} · {p["restarts"]} restarts</small>',
            str(p["slots"]), cpu, f'{gib(p["memoryBytes"])}<small>{limit}</small>']


def run_row(run):
    details = "Single Job"
    if "intent" in run:
        details = {"build": "Build", "check": "Device check"}.get(run["stage"], "Waiting for controller")
        if run["observedGeneration"] != run["generation"]:
            details = {"Hold": "Hold requested", "Cancel": "Cancel requested"}.get(run["intent"], "Awaiting controller")
    phase = run["phase"]
    tone = "ok" if phase == "succeeded" else "warn" if phase in ("unverified", "expired", "failed") else "plain"
    cells = (f'<b>{text(run["id"])}</b><small>{text(run["project"])} · {text(run["priority"])}</small>',
             text(run["owner"]), badge(phase, tone) + f'<small>{details}</small><small>{text(run["blocker"])}</small>',
             text(run["node"]) if run["node"] else "Unassigned", stamp(run["expiresAt"]))
    summary = "".join(f"<span>{v}</span>" for v in cells)
    timeline = "".join(
        f'<li><time>{stamp(h["at"])}</time><span>{text(h["stage"])} · <b>{text(h["phase"])}</b> '
        f'· {text(h["priority"])}<small>{text(h["blocker"])}</small></span></li>'
        for h in run.get("history", []))
    return (f'<details class="run"><summary>{summary}</summary><small>UID · {text(run["uid"])}</small>'
            f'<small>Submitted · {stamp(run["submittedAt"])}</small>'
            + (f'<ol>{timeline}</ol>' if timeline else "") + "</details>")


def evidence(window):
    verdict = window["verdict"]
    tag = badge(verdict.capitalize(), "ok" if verdict == "clean" else "warn")
    signals = "".join(f"<li>{text(reason)}</li>" for reason in window["activity"])
    gaps = " · ".join(text(reason) for reason in window["gaps"])
    return (f'<section class="window"><header><b>Interference check</b>{tag}</header>'
            f'<small>{stamp(window["from"])} to {stamp(window["to"])}</small>'
            + (f"<ul>{signals}</ul>" if signals else "")
            + (f'<p><b>Missing evidence</b> · {gaps}</p>' if gaps else "")
            + '<small>Sampled history only. Short activity between scrapes can be missed.</small></section>')


def render(data):
    services = data["services"]
    workers = data["workers"]
    cards = "".join(worker_card(w, services) for w in workers)
    pages = [f'<header><b>Compute inventory</b><small>Snapshot · {stamp(data["observedAt"])}</small></header>',
             f'<div class="grid">{cards}</div>']
    if data["gaps"]:
        pages.append('<p class="gap"><b>Observation gaps</b> · ' + " · ".join(map(text, data["gaps"])) + "</p>")
    if services:
        pages += ["<h2>Inference</h2>", table(("Model / intent", "Workers", "Pods", "Engine", "Active"),
                                               (service_row(m) for m in services))]
    if "window" in data:
        pages.append(evidence(data["window"]))
    pages.append("<h2>Managed runs</h2>")
    if q := data.get("queue"):
        policy = "Open" if q["stopPolicy"] == "None" else text(q["stopPolicy"])
        pages.append(f'<p>Queue {text(q["queue"])} · {policy} · '
                     f'{text(q["pending"])} pending · {text(q["admitted"])} admitted</p>')
    if data["runs"]:
        pages.append('<div class="runhead"><span>Run / project</span><span>Owner</span><span>Phase / blocker</span>'
                     '<span>Worker</span><span>Expires</span></div>')
        pages.extend(run_row(r) for r in data["runs"])
    else:
        pages.append("<p>No retained runs.</p>" if data["runsAvailable"] else "<p>Run status unavailable.</p>")
    pages.append("<h2>Occupants</h2>")
    columns = ("Pod / worker", "Owner / state", "Slots", "CPU cores", "RAM request / limit")
    main, system = [], []
    for w in workers:
        for p in w["occupants"]:
            (system if p["role"] == "system" else main).append(occupant_row(w, p))
    pages.append(table(columns, main) if main else "<p>No application pods observed.</p>")
    if system:
        pages.append(f"<details><summary>System DaemonSets ({len(system)} pods)</summary>{table(columns, system)}</details>")
    pages.append("<footer>Slot requests do not partition GPU memory. Physical headroom can change on wake. "
                 "This snapshot does not authorize a workload.</footer>")
    return ('<!doctype html><html lang="en"><head><meta charset="utf-8">'
            '<meta name="viewport" content="width=device-width, initial-scale=1">'
            '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; style-src \'unsafe-inline\'">'
            '<title>Compute inventory</title><style>' + CSS.read_text() +
            '</style></head><body><main>' + "".join(pages) + '</main></body></html>\n')


def save(data, path):
    page = render(data)
    with open(path, "x", encoding="utf-8", opener=lambda p, flags: os.open(p, flags, 0o600)) as stream:
        stream.write(page)
