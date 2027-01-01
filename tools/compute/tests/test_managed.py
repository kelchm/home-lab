"""Tests of the opt-in CLI path, including old records and concurrent control updates."""

import sys
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from labrun import BUILD_FILES, Error, Request
from labrun.board import run_row
from labrun.client import Runs
from labrun.inventory import public_run
from labrun.kube import Cluster
from labrun.workflow import public_status
from test_controller import make_run, uid


class ClientTests(unittest.TestCase):
    def test_history_projection_matches_status_without_free_text_or_credentials(self):
        run = make_run()
        run["spec"]["intent"] = "Hold"
        run["status"] = {
            "stage": "check",
            "phase": "queued",
            "observedGeneration": 0,
            "history": [
                {
                    "actor": "private-identity",
                    "generation": 1,
                    "at": "2027-01-01T00:01:00Z",
                    "stage": "build",
                    "phase": "building",
                    "priority": "normal",
                    "intent": "Run",
                    "reason": "<script>do not expose</script>",
                }
            ],
        }

        public = public_run(public_status(run))
        markup = run_row(public)
        self.assertIn("Hold requested", markup)
        self.assertIn(run["metadata"]["uid"], markup)
        self.assertIn("building", markup)
        self.assertIn("2027-01-01 00:01:00 UTC", markup)
        for private in ("private-identity", "do not expose", "omit this private note"):
            self.assertNotIn(private, markup)
            self.assertNotIn(private, str(public))

    def test_collection_before_first_observation_is_rejected(self):
        client = Runs(Mock())
        client.get = Mock(return_value=make_run())
        with self.assertRaisesRegex(Error, "no completed result"):
            client.collect("local-proof", Path("unused"))

    def test_invalid_display_text_cannot_hide_other_runs(self):
        self.run = make_run()
        malformed = make_run()
        malformed["spec"]["request"]["reason"] = "fixture\u200binput"
        malformed["status"] = {"phase": "failed", "reason": "invalid run request"}
        with self.assertRaises(Error):
            Request.parse(malformed["spec"]["request"])
        cluster = Mock()
        cluster.get.return_value = {"items": [malformed, self.run]}
        bad, good = Runs(cluster).list()
        self.assertEqual(bad["phase"], "failed")
        self.assertEqual(bad["request"]["reason"], "[invalid request]")
        self.assertEqual(good["uid"], self.run["metadata"]["uid"])
        self.assertNotIn("fixture\u200binput", public_run(bad).values())

    def test_wait_does_not_follow_reused_name(self):
        client = Runs(Mock())
        client.get = Mock(side_effect=[make_run(), make_run()])
        with patch("labrun.client.time.sleep"), self.assertRaisesRegex(Error, "replaced"):
            client.wait("local-proof", 5)

    def test_changed_priority_cannot_override_concurrent_cancel(self):
        client = Runs(Mock())
        client.actor = Mock(return_value="operator")
        run = make_run()
        newer = {
            **run,
            "metadata": {**run["metadata"], "resourceVersion": "7"},
            "spec": {**run["spec"], "intent": "Cancel"},
        }
        client.get = Mock(side_effect=[run, newer])
        client.cluster.patch.side_effect = Error("conflict")
        with self.assertRaisesRegex(Error, "conflict"):
            client.control("local-proof", "priority", "interactive")
        client.cluster.patch.assert_called_once()

    def test_queue_retries_only_status_churn(self):
        target = object.__new__(Cluster)
        target.namespace = "compute-test"
        original = {
            "spec": {"clusterQueue": "compute-heavy"},
            "metadata": {"name": "heavy", "uid": uid(), "resourceVersion": "2"},
        }
        changed = {**original, "metadata": {**original["metadata"], "resourceVersion": "3"}}
        done = {**changed, "spec": {"clusterQueue": "compute-heavy", "stopPolicy": "Hold"}}
        target.get = Mock(side_effect=[original, changed])
        target.patch = Mock(side_effect=[Error("conflict"), done])
        self.assertEqual(target.queue("hold")["stopPolicy"], "Hold")
        self.assertEqual(target.patch.call_count, 2)
        target.get = Mock(side_effect=[original, done])
        target.patch = Mock(side_effect=Error("conflict"))
        with self.assertRaisesRegex(Error, "conflict"):
            target.queue("resume")
        target.patch.assert_called_once()

    def test_collector_does_not_read_a_replaced_worker(self):
        run = make_run()
        run["spec"]["goal"] = "Build"
        artifact = {
            "job": uid(),
            "attempt": uid(),
            "request": Request.parse(run["spec"]["request"]).fingerprint,
            "files": {k: "a" * 64 for k in BUILD_FILES},
        }
        run["status"] = {
            "phase": "succeeded",
            "stage": "build",
            "node": "lab-abc-worker",
            "nodeUID": uid(),
            "jobUID": artifact["job"],
            "podUID": artifact["attempt"],
            "artifact": artifact,
            "result": artifact,
            "completedAt": "2027-01-01T00:10:00Z",
        }
        cluster = Mock(hardware=False, context="kind-lab-abc")
        client = Runs(cluster)
        client.get = Mock(return_value=run)
        cluster.get.return_value = {"metadata": {"uid": uid()}}
        with self.assertRaisesRegex(Error, "missing or replaced"):
            client.collect("local-proof", Path("unused"))
        cluster.call.assert_not_called()
