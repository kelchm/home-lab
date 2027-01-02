"""Check the published December 2026 PAUSE analysis using only aggregate CSVs."""

import csv
from math import ceil, isclose, remainder
from pathlib import Path
from statistics import correlation, linear_regression, median

DATA = Path(__file__).resolve().parent / "data"
HOLD_US = 65_535 * 512 / 1_000  # bit times at 1 Gb/s
CYCLE_MS = 33.5905  # measured reference for phase, independent of each fitted window


def rows(name):
    with (DATA / f"{name}.csv").open(encoding="utf-8", newline="") as f:
        return list(csv.DictReader(f))


def check(label, actual, expected, tolerance=0):
    if not isclose(actual, expected, rel_tol=0, abs_tol=tolerance):
        raise ValueError(f"{label}: got {actual}, expected {expected} ± {tolerance}")


def wire_us(octets, packets):
    # Add FCS, preamble/SFD and nominal inter-frame gap to the host's byte count.
    return (octets + 24 * packets) * 0.008


def phase_errors(stream):
    samples = [r for r in rows("phase") if r["stream"] == stream]
    (fit,) = [r for r in samples if r["segment"] == "fit"]

    def work_ms(r):
        return wire_us(int(r["bytes"]), int(r["packets"])) / 1_000

    # Fit one drift rate per model on the first segment only.
    fixed = float(fit["phase_ms"]) / int(fit["seconds"])
    adjusted = fixed - work_ms(fit) / int(fit["seconds"])
    errors = []
    for r in samples:
        if r["segment"] == "fit":
            continue
        t = int(r["seconds"])
        observed = float(r["phase_ms"])
        predictions = (t * fixed, t * adjusted + work_ms(r))
        errors.append([abs(remainder(observed - p, CYCLE_MS)) for p in predictions])
    return len(errors), *(median(series) for series in zip(*errors, strict=True))


def timing():
    expected = {
        "dns": (141, 1.002, 0.943, 47, 7.66, 0.74),
        "raft": (129, 0.929, 0.935, 37, 8.01, 0.735),
        "scrape": (141, 0.976, 0.9595, 47, 7.65, 0.84),
    }
    print(f"Maximum nominal PAUSE at 1 Gb/s: {HOLD_US / 1000:.5f} ms")
    for stream, (count, slope, corr, blocks, flat, timed) in expected.items():
        periods = [r for r in rows("timing") if r[f"{stream}_ms"]]
        wire = [
            wire_us(float(r["bytes_per_cycle"]), float(r["packets_per_cycle"]))
            for r in periods
        ]
        extra = [
            float(r[f"{stream}_ms"]) * 1000 - HOLD_US - float(r["clock_us"])
            for r in periods
        ]
        m = linear_regression(wire, extra).slope
        rho = correlation(wire, extra)
        n, fixed_error, wire_error = phase_errors(stream)
        check(stream + " windows", len(periods), count)
        check(stream + " slope", m, slope, 0.0006)
        check(stream + " correlation", rho, corr, 0.0006)
        check(stream + " predictions", n, blocks)
        check(stream + " fixed error", fixed_error, flat, 0.005)
        check(stream + " wire error", wire_error, timed, 0.005)
        print(
            f"{stream}: slope {m:.4f}, r {rho:.4f} over {len(periods)} windows. "
            f"Median error in {n} held-out blocks: fixed {fixed_error:.3f}, with traffic {wire_error:.3f} ms"
        )

    for name, phases, hits, eligible in [
        ("affected", {"initial", "rejoined"}, 153, 154),
        ("controls", {"control"}, 0, 44239),
        ("boundary", {"boundary"}, 0, 2),
    ]:
        bins = [r for r in rows("screen") if r["phase"] in phases]
        total = sum(int(r["windows"]) for r in bins)
        flagged = sum(int(r["windows"]) for r in bins if int(r["lower_percent"]) >= 90)
        check(name + " denominator", total, eligible)
        check(name + " numerator", flagged, hits)
        print(f"DNS {name}: {flagged}/{total} at R >= 0.90")


def peers():
    for clock, group, expected in [
        ("raw", "slow", (82, 6, 58)),
        ("clock", "slow", (471, 40, 349)),
        ("clock", "fast", (409, 55, 52)),
    ]:
        votes = [
            r for r in rows("votes") if r["clock"] == clock and r["group"] == group
        ]
        n = sum(int(r["messages"]) for r in votes)
        sent, arrived = (
            sum(int(r["messages"]) * int(r[k]) for r in votes)
            for k in ("send_near", "arrival_near")
        )
        if (n, sent, arrived) != expected:
            raise ValueError(
                f"Unexpected {clock} {group} pre-vote counts: {n}, {sent}, {arrived}"
            )
        print(
            f"Pre-vote {clock} {group}: {sent} sends, {arrived} arrivals near an opening out of {n}"
        )

    for phase, expected in [
        ("before", 0),
        ("initial", 208),
        ("rejoined", 41),
        ("after", 0),
    ]:
        # Per five-target round, allow two slow replies for self and node 3.
        lower = sum(
            int(r["increments"]) * max(0, int(r["slow"]) - 2 * int(r["rounds"]))
            for r in rows("icmp")
            if r["phase"] == phase
        )
        check(phase + " ICMP floor", lower, expected)
        print(f"Slow ICMP replies excluding node 3 and self, {phase}: at least {lower}")


def switch():
    *calibration, event = rows("comparisons")
    x = [int(r["packet_difference"]) for r in calibration]
    y = [int(r["byte_difference"]) for r in calibration]
    length = linear_regression(x, y, proportional=True).slope
    prediction = length * int(event["packet_difference"])
    error = abs(prediction / int(event["byte_difference"]) - 1)
    check("common length", length, 63.9586, 0.0001)
    check("relative prediction error", error, 0.0105, 0.0001)
    print(
        f"Between ports: {length:.2f} B/frame before incident, {error:.2%} prediction error"
    )

    controls = rows("controls")
    check("comparison count", len(controls), 69)
    for port, expected, limits in [
        ("4", 66.48, (63.99, 68.55)),
        ("5", 66.56, (64.40, 67.73)),
    ]:
        data = [r for r in rows("reference") if r["port"] == port]
        hours = [r for r in data if r["period"] == "hour"]
        check("calibration hours", len(hours), 49)
        (event,) = [r for r in data if r["period"] == "incident"]
        # Fit residual bytes = a * packet mismatch - b * extra multicast.
        # Remove the component parallel to packet mismatch before fitting b.
        g = [float(r["unmatched_packets"]) for r in hours]
        m = [float(r["extra_multicast"]) for r in hours]
        residual = [float(r["byte_gap"]) for r in hours]
        slope = linear_regression(g, m, proportional=True).slope
        orth = [x - slope * y for x, y in zip(m, g, strict=True)]
        b = -linear_regression(orth, residual, proportional=True).slope
        gap, packets = float(event["byte_gap"]), float(event["unmatched_packets"])
        size = (gap + b * float(event["extra_multicast"])) / packets
        check("adjusted frame size", size, expected, 0.005)
        max_errors = [
            max(abs(int(r[f"spark{worker}_port{port}_bytes"])) for r in controls)
            for worker in ("1", "2")
        ]
        if not (max_errors[0] > 100_000_000 and max_errors[1] < 1_460_000):
            raise ValueError(
                f"Unexpected reference errors for port {port}: {max_errors}"
            )
        alternatives = [
            (gap - int(r[f"spark2_port{port}_bytes"])) / packets for r in controls
        ]
        check("lower control endpoint", min(alternatives), limits[0], 0.0051)
        check("upper control endpoint", max(alternatives), limits[1], 0.0051)
        print(
            f"Port {port}: {size:.2f} B/frame. Substituting each control drift gives "
            f"{min(alternatives):.2f} to {max(alternatives):.2f} B/frame"
        )


def layout(n, total, threshold):
    # Put the trigger next to last. Allow one more visible frame, or an
    # empty queue / filtered follower in the one-packet observation.
    if n == 1:
        return [total]
    prefix = n - 2
    cap = (
        1514 if threshold == 1514 else max(threshold, ceil((total - 1199 * prefix) / 2))
    )
    trigger = min(cap, total - 60 * prefix - 64)
    last = min(cap, total - 60 * prefix - trigger)
    size, extra = divmod(total - trigger - last, prefix or 1)
    return [size + (i < extra) for i in range(prefix)] + [trigger, last]


def bursts():
    groups = rows("bursts")
    check("burst count", len(groups), 72)
    for threshold, expected in [(1514, 119), (1200, 33)]:
        full = 0
        for row in groups:
            n, total = int(row["packets"]), int(row["bytes"])
            sizes = layout(n, total, threshold)
            check("packet count", len(sizes), n)
            check("byte count", sum(sizes), total)
            if not all(60 <= size <= 1514 for size in sizes):
                raise ValueError("Frame length outside the model")
            first = next(i for i, size in enumerate(sizes) if size >= threshold)
            check("first trigger", first, max(0, n - 2))
            if n > 1 and not 12 < 100 <= 12 + sizes[-1] + 24:
                raise ValueError("Follower does not fit the assumed response delay")
            full += sizes.count(1514)
        check("full-size frames", full, expected)
        print(
            f"Trigger at {threshold} B: {len(groups)} compatible groups, {full} full frames"
        )


if __name__ == "__main__":
    timing()
    peers()
    switch()
    bursts()
