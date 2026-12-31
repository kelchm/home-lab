"""Synthetic park/wake evidence with known discontinuities. No live metrics or engine."""

import sys
import unittest
from pathlib import Path
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from labrun import Error
from labrun.inventory import GIB
from labrun.residency import DAY, measure, report
from labrun.telemetry import Metrics, Series

MODEL = "Muse-Glimmer-1.5"


class History:
    def __init__(self, wake=300, park=700):
        self.wake = wake
        self.park = park
        self.restart = None
        self.missing = set()
        self.queries = []
        self.duplicates = False
        self.stale = {}
        self.process_labels = {}

    def read(self, expr, first, last):
        self.queries.append(expr)
        resolution = 30 if expr.startswith("node_memory") else 1
        values = []
        for i in range(first, last, resolution):
            t = i+.3
            if i in self.missing:
                continue
            asleep = t < self.wake or t >= self.park
            if expr.startswith("node_memory"):
                value = (40 if asleep else 13)*GIB
            elif expr.startswith("tensorfold:process_start"):
                value = 1 if self.restart is None or t < self.restart else self.restart
            else:
                value = int(asleep)
            values.append((t, value))
        labels = {"recipe": "synthetic", "pod": "fixture"}
        if expr.startswith("tensorfold:process_start"):
            labels.update(self.process_labels)
        invalid = self.stale.get(expr.partition("{")[0], ())
        rows = [Series(labels, values, bool(invalid), invalid)]
        return rows * 2 if self.duplicates else rows


class ResidencyTests(unittest.TestCase):
    def test_matched_direction_and_no_qualification(self):
        client = History()
        out = report(client, MODEL, 0, 1000)
        self.assertEqual([(r["direction"], r["deltaBytes"]) for r in out["events"]],
                         [("wake", -27*GIB), ("park", 27*GIB)])
        self.assertEqual(out["gaps"], [])
        self.assertIsNone(out["wakeBudgetBytes"])
        self.assertEqual(out["processes"][0]["park"]["medianBytes"], 27*GIB)
        self.assertEqual(len(client.queries), 3)
        self.assertTrue(all('instance="k8s-prod-spark-2"' in q for q in client.queries))

    def test_discontinuous_epoch_and_close_transitions(self):
        client = History()
        client.restart = 355
        out = report(client, MODEL, 0, 1000)
        self.assertEqual(out["processes"][0]["wake"], {"samples": 0})
        self.assertIn("engine restarted", out["rejected"][0]["reason"])
        out = report(History(park=360), MODEL, 0, 1000)
        self.assertEqual(out["events"], [])
        self.assertEqual(out["rejectedCount"], 2)

    def test_missing_interior_sample_rejects_only_affected_event(self):
        client = History()
        client.missing.add(310)
        out = report(client, MODEL, 0, 1000)
        self.assertEqual([r["direction"] for r in out["events"]], ["park"])
        self.assertIn("incomplete local samples", [g["reason"] for g in out["rejected"]])

    def test_boundary_at_chunk_split_is_counted_once(self):
        out = report(History(wake=DAY, park=DAY+400), MODEL, 0, DAY+900)
        self.assertEqual([r["direction"] for r in out["events"]], ["wake", "park"])
        self.assertEqual(out["gaps"], [])

    def test_insufficient_or_ambiguous_evidence_does_not_invent_zero_change(self):
        client = History()
        client.duplicates = True
        out = report(client, MODEL, 0, 1000)
        self.assertEqual(out["events"], [])
        self.assertTrue(out["gaps"])
        self.assertEqual(out["processes"], [])
        data, reason = measure(Series({}, []), Series({}, []), Series({}, []), 350, 0)
        self.assertIsNone(data)
        self.assertTrue(reason)

    def test_median_excludes_transient_samples_and_reports_spread(self):
        state = Series({}, [(t, int(t < 300)) for t in range(100, 501)])
        epoch = Series({}, [(t, 42) for t in range(100, 501)])
        ram = Series({}, [(t, (t//30 if t < 300 else 12)*GIB) for t in range(120, 510, 30)])
        ram.points[6] = 300, 100*GIB
        event, reason = measure(state, epoch, ram, 300, 0)
        self.assertIsNone(reason)
        self.assertEqual(event["before"], {"samples": 5, "minBytes": 5*GIB,
                                           "medianBytes": 7*GIB, "maxBytes": 9*GIB})
        self.assertEqual(event["after"]["maxBytes"], 12*GIB)
        self.assertEqual(event["deltaBytes"], 5*GIB)
        self.assertTrue(event["unexpectedDirection"])
        ram.points.pop(4)
        self.assertIsNone(measure(state, epoch, ram, 300, 0)[0])

    def test_stale_marker_has_local_scope(self):
        for metric in ("tensorfold:engine_parked", "node_memory_MemAvailable_bytes", "tensorfold:process_start_time_seconds"):
            client = History()
            client.stale[metric] = (925,)
            out = report(client, MODEL, 0, 1000)
            self.assertEqual(out["acceptedCount"], 2)
            client.stale[metric] = (285,)
            out = report(client, MODEL, 0, 1000)
            self.assertEqual(out["acceptedCount"], 1)
            self.assertEqual(out["rejected"][0]["direction"], "wake")

    def test_never_pool_processes_or_join_mismatched_pods_and_recipes(self):
        client = History()
        client.restart = 500
        out = report(client, MODEL, 0, 1000)
        self.assertEqual(len(out["processes"]), 2)
        for key in ("pod", "recipe"):
            client = History()
            client.process_labels[key] = "other"
            out = report(client, MODEL, 0, 1000)
            self.assertEqual((out["acceptedCount"], out["rejectedCount"]), (0, 2))

    def test_rollout_in_one_day_is_matched_per_event(self):
        class Rollout(History):
            def read(self, expr, first, last):
                rows = super().read(expr, first, last)
                if expr.startswith("node_memory"):
                    return rows
                source, = rows
                return [Series(source.labels, [(t, v) for t, v in source.points if t < 500]),
                        Series({"pod": "new", "recipe": "new"}, [(t, v) for t, v in source.points if t >= 500])]

        out = report(Rollout(), MODEL, 0, 1000)
        self.assertEqual([s["recipe"] for s in out["processes"]], ["synthetic", "new"])
        self.assertEqual(out["acceptedCount"], 2)
        self.assertTrue(out["gaps"])

    def test_failed_query_is_not_an_empty_history(self):
        cluster = Mock()
        cluster.call.side_effect = Error("unavailable")
        with self.assertRaisesRegex(Error, "metrics response"):
            report(Metrics(cluster, strict=True), MODEL, 0, 1000)

    def test_pair_unknown_model_and_impossible_interval_rejected_before_query(self):
        client = History()
        for model, end in (("unknown", 600), ("GLM-5.3-Flash", 600), (MODEL, 120), (MODEL, 9*DAY)):
            with self.assertRaises(Error):
                report(client, model, 0, end)
        self.assertEqual(client.queries, [])
