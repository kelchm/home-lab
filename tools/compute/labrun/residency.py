"""Observed changes in MemAvailable around recorded TensorFold park markers."""

import itertools
import json
import time
from bisect import bisect_left, bisect_right
from collections import defaultdict
from statistics import median

from . import VERSION, Error
from .inventory import FLEET, utc
from .telemetry import CLUSTER, Series, covered, select

DAY = 24 * 60 * 60
HALF = 150
SKIP = 30


def span(series, start, end):
    """Bracket with raw samples. A stale marker elsewhere in the day is a separate gap."""
    pts = series.points
    left = max(0, bisect_right(pts, (start, float("inf"))) - 1)
    right = bisect_left(pts, (end,)) + 1
    kept = pts[left:right]
    if not kept:
        return Series(series.labels, [], True)
    stale = any(kept[0][0] <= t <= kept[-1][0] for t in series.invalid_at)
    return Series(series.labels, kept, stale or (series.incomplete and not series.invalid_at))


def distribution(values):
    if not values:
        return {"samples": 0}
    return {"samples": len(values), "minBytes": min(values), "medianBytes": int(median(values)),
            "maxBytes": max(values)}


def measure(state, process, available, at, target):
    """Two 120s windows with 30s either side of the marker unscored."""
    start, end = at - HALF, at + HALF
    segment = span(state, start, end)
    epoch = span(process, start, end)
    ram = span(available, start, end)
    if not (covered(segment, start, end, 1) and covered(epoch, start, end, 1) and covered(ram, start, end, 30)):
        return None, "incomplete local samples"
    if len({v for _, v in epoch.points}) != 1 or epoch.points[0][1] <= 0:
        return None, "engine restarted or start time unknown"
    if any(v != (1-target if t < at else target) for t, v in segment.points):
        return None, "overlapping transitions"
    before = [int(v) for t, v in ram.points if start <= t <= at-SKIP]
    after = [int(v) for t, v in ram.points if at+SKIP <= t <= end]
    if min(len(before), len(after)) < 3 or min(before+after) < 0:
        return None, "insufficient memory samples"
    pre, post = distribution(before), distribution(after)
    delta = post["medianBytes"] - pre["medianBytes"]
    return {"processStartedUnix": epoch.points[0][1], "before": pre, "after": post,
            "deltaBytes": delta, "unexpectedDirection": delta <= 0 if target else delta >= 0}, None


def matched(state, states, epochs, memory, at, target):
    """Never associate a marker with another pod's process or combine overlapping replicas."""
    labels = {k: state.labels.get(k) for k in ("pod", "recipe")}
    if not all(labels.values()):
        return None, "missing recipe or pod identity"
    for other in states:
        if other is not state and any(at-HALF <= t <= at+HALF for t, _ in other.points):
            return None, "overlapping engine series"
    processes = select(epochs, **labels)
    if len(processes) != 1 or len(memory) != 1:
        return None, "missing or ambiguous process or memory series"
    return measure(state, processes[0], memory[0], at, target)


def summarize(events):
    groups = defaultdict(list)
    for event in events:
        groups[event["recipe"], event["pod"], event["processStartedUnix"]].append(event)
    return [{"recipe": recipe, "pod": pod, "processStartedUnix": started,
             **{d: distribution([e["deltaBytes"] for e in group if e["direction"] == d]) for d in ("park", "wake")}}
            for (recipe, pod, started), group in groups.items()]


def report(metrics, model, since, until):
    config = FLEET["services"].get(model, {})
    if len(config.get("workers", [])) != 1 or config.get("intent") != "wake on demand":
        raise Error("requires a declared, single-worker, wake-on-demand model")
    worker, = config["workers"]
    node = f'{CLUSTER},instance={json.dumps(worker)}'
    engine = f'{node},job="spark-inference",model={json.dumps(model)}'
    now = int(time.time())
    if not (2*HALF < until-since <= 7*DAY and until <= now):
        raise Error("use a past interval longer than five minutes and at most seven days")
    events, gaps, rejected = [], [], []
    # Bound each response to a UTC day plus overlap. Score a boundary marker once.
    for day in range(since - since % DAY, until, DAY):
        left, right = max(since, day), min(day+DAY, until)
        start, end = left-HALF-45, min(now, right+HALF+45)
        states = metrics.read(f"tensorfold:engine_parked{{{engine}}}", start, end)
        period = {"from": utc(left), "to": utc(right)}
        if not states:
            gaps.append({**period, "reason": "no matching engine samples"})
            continue
        if len(states) != 1:
            gaps.append({**period, "reason": "multiple engine series"})
        elif (not covered(span(states[0], left, right), left, right, 1)
              or any(v not in (0, 1) for t, v in states[0].points if left <= t <= right)):
            gaps.append({**period, "reason": "park history has gaps or invalid values"})
        transitions = [(s, at, b) for s in states for (_, a), (at, b) in itertools.pairwise(s.points)
                       if (a, b) in ((1, 0), (0, 1)) and left <= at < right]
        if not transitions:
            continue
        epochs = metrics.read(f"tensorfold:process_start_time_seconds{{{engine}}}", start, end)
        memory = metrics.read(f'node_memory_MemAvailable_bytes{{{node},job="node-exporter"}}', start, end)
        for state, at, target in transitions:
            event = {"at": utc(at), "direction": "park" if target else "wake",
                     "pod": state.labels.get("pod"), "recipe": state.labels.get("recipe")}
            if at-HALF < since or at+HALF > until:
                rejected.append({**event, "reason": "interval boundary"})
                continue
            result, gap = matched(state, states, epochs, memory, at, target)
            if gap:
                rejected.append({**event, "reason": gap})
            else:
                events.append({**event, **result})
    events.sort(key=lambda e: e["at"])
    return {"apiVersion": VERSION, "model": model, "worker": worker, "from": utc(since), "to": utc(until),
            "processes": summarize(events), "acceptedCount": len(events), "rejectedCount": len(rejected),
            "events": events, "rejected": rejected, "gaps": gaps,
            "qualification": "observational only", "wakeBudgetBytes": None}
