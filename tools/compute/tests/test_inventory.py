"""Synthetic inventories and raw scrape fixtures. No network or kubeconfig."""

import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from labrun import ID, PREFIX, VERSION, Error
from labrun.board import render, save
from labrun.inventory import GIB, GPU, amount, public_run, resources, topology
from labrun.telemetry import ROUTES, Metrics, Series, enrich, inspect_window, selectors

START, END = 100, 220


def node(name):
    return {"metadata": {"name": name, "labels": {"kubernetes.io/arch": "arm64"}}, "spec": {},
            "status": {"allocatable": {"cpu": "19.95", "memory": "126Gi", GPU: "2"},
                       "conditions": [{"type": "Ready", "status": "True"}]}}


def pod(name, worker, model=None):
    labels = {"inference.model": model} if model else {}
    return {"metadata": {"name": name, "namespace": "inference" if model else "apps", "labels": labels,
                         "annotations": {"description": "do not expose"}},
            "spec": {"nodeName": worker, "containers": [
                {"name": "payload", "command": ["do not expose"], "env": [{"name": "PRIVATE", "value": "do not expose"}],
                 "resources": {"limits": {GPU: "1"}, "requests": {"memory": "4Gi"}}}]},
            "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}],
                       "containerStatuses": [{"name": "payload", "state": {"running": {}}}]}}


def snapshot():
    fleet = {"apiVersion": VERSION, "workers": {"one": {"memory": "unified", "devices": 1}},
             "services": {"pair": {"workers": ["one", "two"], "intent": "serving"}}}
    nodes = [node("one"), node("two")]
    nodes[1]["metadata"]["labels"][PREFIX+"memory"] = "separate"
    data = topology(nodes, [pod("rank0", "one", "pair"), pod("rank1", "two", "pair")], [], fleet)
    data.update(observedAt="2026-01-01T00:00:00Z", runsAvailable=True)
    return data


def series(period=30, n=0, **labels):
    return Series(labels, [(t, n) for t in range(START, END+1, period)])


class Samples:
    def __init__(self, data):
        self.queries = selectors(data)
        self.out = {
            "replicas": [series(n=1, pod=g) for g in ("gw1", "gw2")],
            "gateway": [series(n=9, pod=g) for g in ("gw1", "gw2")],
            "ksm": [series(n=1)],
            "parked": [series(1, model="pair", instance="one")],
            "active": [series(1, model="pair", instance="one", route=r) for r in ROUTES],
            "started": [series(1, model="pair", instance="one")],
            "pods": [], "restarts": [], "jobs": [], "cpu": [], "gpuBusy": [],
            "availableBytes": [], "scratchBytes": [],
        }
        for i, worker in enumerate(("one", "two")):
            args = {"pod": "rank"+str(i), "namespace": "inference"}
            self.out["pods"].append(series(node=worker, created_by_kind="StatefulSet", **args))
            self.out["restarts"].append(series(container="payload", **args))
            self.out["cpu"].append(series(node=worker, container="payload", **args))
            self.out["gpuBusy"].append(series(5, instance=worker))
            self.out["availableBytes"].append(series(n=20*GIB, instance=worker))
            self.out["scratchBytes"].append(series(n=120*GIB, instance=worker))

    def read(self, expr, start, end):
        if expr.startswith("kube_pod_container_status_restarts_total"):
            return self.out["restarts"]
        if expr.startswith("kube_pod_status_phase"):
            return self.out["jobs"]
        return self.out[next(k for k, v in self.queries.items() if v == expr)]


class InventoryTests(unittest.TestCase):
    def test_quantity_accounting_and_pod_overrides(self):
        self.assertEqual(amount({"cpu": "19950m"}, "cpu"), 19950)
        self.assertEqual(amount({"cpu": ".1"}, "cpu"), 100)
        self.assertEqual(amount({"memory": "1.5Gi"}, "memory"), 3*GIB//2)
        with self.assertRaises(Error):
            amount({"cpu": "bogus"}, "cpu")
        spec = {"containers": [{"resources": {"requests": {"memory": "3Gi"}}}],
                "resources": {"requests": {"memory": "64Mi"}, "limits": {"memory": "24Gi"}}}
        self.assertEqual(resources(spec, "memory"), GIB//16)
        self.assertEqual(resources(spec, "memory", "limits"), 24*GIB)
        del spec["resources"]
        spec["initContainers"] = [{"resources": {"requests": {"memory": "1Gi"}}, "restartPolicy": "Always"},
                                  {"resources": {"requests": {"memory": "5Gi"}}}]
        spec["overhead"] = {"memory": "32Mi"}
        self.assertEqual(resources(spec, "memory"), 6*GIB + GIB//32)
        self.assertIsNone(resources(spec, "memory", "limits"))

    def test_untrusted_label_is_not_run_ownership(self):
        p = pod("spoof", "one")
        p["metadata"]["labels"][ID] = "abc"
        p["metadata"]["ownerReferences"] = [{"kind": "Job", "name": "lab-abc", "uid": "different", "controller": True}]
        req = json.loads((ROOT / "examples/fixture.json").read_text())
        req.update(reason="do not expose", id="abc")
        run = public_run({"request": req, "uid": "job-id", "phase": "testing", "priority": "normal"})
        fleet = {"apiVersion": VERSION, "workers": {}, "services": {}}
        data = topology([node("one")], [p], [run], fleet)
        self.assertIsNone(data["workers"][0]["occupants"][0]["owner"])
        self.assertNotIn("do not expose", json.dumps(data))
        p["metadata"]["ownerReferences"][0]["uid"] = "job-id"
        data = topology([node("one")], [p], [run], fleet)
        self.assertEqual(data["workers"][0]["occupants"][0]["owner"], "operator")
        data = topology([node("one")], [p], None, fleet)
        self.assertEqual(data["workers"][0]["occupants"][0]["role"], "unknown")

    def test_missing_rank_and_gpu_capacity_are_unknown(self):
        fleet = {"apiVersion": VERSION, "workers": {}, "services": {"pair": {"workers": ["one", "two"]}}}
        worker = node("one")
        del worker["status"]["allocatable"][GPU]
        copied = pod("copy", "two", "pair")
        copied["metadata"]["namespace"] = "other"
        data = topology([worker, node("two")], [pod("rank0", "one", "pair"), copied], [], fleet)
        self.assertFalse(data["services"][0]["podsReady"])
        self.assertEqual(data["workers"][0]["requested"]["slots"], 1)
        self.assertIsNone(data["workers"][0]["allocatable"]["slots"])

    def test_running_container_without_cpu_is_unknown(self):
        data = snapshot()
        samples = Samples(data)
        data["workers"][0]["occupants"][0]["runningContainers"].append("extra")
        enrich(data, samples, END)
        self.assertIsNone(data["workers"][0]["cpuUsed"])
        self.assertEqual(data["workers"][1]["cpuUsed"], 0)

    def test_paired_model_and_unknown_stale_samples(self):
        data = snapshot()
        samples = Samples(data)
        samples.out["active"][0].points[-1] = END, 1
        samples.out["availableBytes"][0].points = [(START, 4412)]
        samples.out["parked"] = []
        enrich(data, samples, END)
        pair, = data["services"]
        self.assertEqual((pair["active"], pair["workers"]), (1, ["one", "two"]))
        self.assertIsNone(pair["parked"])
        self.assertIsNone(pair["wakeBudgetBytes"])
        first, second = data["workers"]
        self.assertIsNone(first["availableBytes"])
        self.assertEqual(second["availableBytes"], 20*GIB)
        self.assertEqual((first["memoryType"], second["memoryType"]), ("unified", "separate"))
        self.assertEqual((first["devices"], first["allocatable"]["slots"], first["requested"]["slots"]), (1, 2, 1))
        self.assertTrue(data["gaps"])

    def test_projection_escapes_html_and_never_overwrites_an_existing_file(self):
        data = snapshot()
        data["workers"][0]["occupants"][0]["pod"] = "<script>danger()</script>"
        page = render(data)
        self.assertNotIn("<script>", page)
        self.assertIn("&lt;script&gt;", page)
        self.assertNotIn("do not expose", page)
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "inventory.html"
            save(data, path)
            self.assertEqual(path.stat().st_mode & 0o077, 0)
            with self.assertRaises(FileExistsError):
                save(data, path)

    def test_partial_or_failed_query_is_unknown(self):
        cluster = Mock()
        cluster.call.return_value.stdout = '{"status":"success","isPartial":true,"data":{"resultType":"matrix"}}'
        self.assertEqual(Metrics(cluster).read("up", START, END), [])
        self.assertEqual(cluster.call.call_args.args[:2], ("get", "--raw"))
        self.assertIn("/proxy/api/v1/query?", cluster.call.call_args.args[2])
        cluster.call.side_effect = Error("unavailable")
        self.assertEqual(Metrics(cluster).read("up", START, END), [])

    def test_one_stale_counter_keeps_other_evidence(self):
        cluster = Mock()
        cluster.call.return_value.stdout = json.dumps({
            "status": "success", "data": {"resultType": "matrix", "result": [
                {"metric": {"pod": "gw1"}, "values": [[START, "NaN"]]},
                {"metric": {"pod": "gw2", "client": "private"}, "values": [[START, "9"], [END, "10"]]},
            ]}})
        rows = Metrics(cluster).read("up", START, END)
        self.assertTrue(rows[0].incomplete)
        self.assertNotIn("client", rows[1].labels)
        data = snapshot()
        samples = Samples(data)
        samples.out["gateway"] = rows
        evidence = inspect_window(data, samples, START, END)
        self.assertEqual(evidence["verdict"], "disturbed")
        self.assertTrue(evidence["gaps"])


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.data = snapshot()
        self.samples = Samples(self.data)

    def verdict(self):
        return inspect_window(self.data, self.samples, START, END)["verdict"]

    def test_clean_requires_complete_bracketed_samples(self):
        self.assertEqual(self.verdict(), "clean")
        for key in self.samples.out.keys() - {"jobs", "availableBytes", "scratchBytes"}:
            with self.subTest(signal=key):
                s = self.samples.out[key][0]
                point = s.points.pop(1)
                self.assertEqual(self.verdict(), "inconclusive")
                s.points.insert(1, point)

    def test_missing_replica_or_counter_reset_is_inconclusive(self):
        self.samples.out["gateway"][0].points[-1] = END, 0
        self.assertEqual(self.verdict(), "inconclusive")
        self.samples.out["gateway"].pop(0)
        self.assertEqual(self.verdict(), "inconclusive")
        self.samples.out["active"][0].points[-1] = END, 1
        self.assertEqual(self.verdict(), "disturbed")

    def test_missing_rank_container_and_orphaned_cpu(self):
        for key in ("pods", "restarts", "cpu"):
            with self.subTest(signal=key):
                self.samples = Samples(self.data)
                if key == "pods":
                    for kind in ("pods", "restarts", "cpu"):
                        self.samples.out[kind][1].labels["pod"] = "replacement"
                elif key == "restarts":
                    self.samples.out[key].append(series(container="another", namespace="inference", pod="rank0"))
                else:
                    self.samples.out[key].append(series(container="payload", node="one", namespace="other", pod="rank0"))
                self.assertEqual(self.verdict(), "inconclusive")
        self.samples = Samples(self.data)
        self.data["services"][0]["placementMatches"] = False
        self.assertEqual(self.verdict(), "inconclusive")

    def test_past_engine_missing_from_current_catalog(self):
        self.assertNotIn("model=~", self.samples.queries["active"])
        self.samples.out["active"].append(series(1, model="retired", route="messages", n=3))
        self.assertEqual(self.verdict(), "disturbed")

    def test_completed_job_requires_terminal_coverage_to_skip_cpu(self):
        args = {"namespace": "build", "pod": "retained"}
        self.samples.out["pods"].append(series(node="one", created_by_kind="Job", **args))
        self.samples.out["jobs"].append(series(phase="Running", **args))
        self.assertEqual(self.verdict(), "inconclusive")
        self.samples.out["jobs"].append(series(n=1, phase="Succeeded", **args))
        self.assertEqual(self.verdict(), "clean")
        self.samples.out["jobs"][1].points.pop(1)
        self.assertEqual(self.verdict(), "inconclusive")

    def test_separate_disturbances(self):
        for key in ("gateway", "restarts", "active", "cpu", "started", "gpuBusy", "parked"):
            with self.subTest(signal=key):
                self.samples = Samples(self.data)
                self.samples.out[key][0].points[-1] = END, 90
                self.assertEqual(self.verdict(), "disturbed")
        self.samples = Samples(self.data)
        self.samples.out["pods"][0].labels["created_by_kind"] = "Job"
        self.samples.out["jobs"].append(series(pod="rank0", namespace="inference", n=1, phase="Running"))
        self.assertEqual(self.verdict(), "disturbed")
