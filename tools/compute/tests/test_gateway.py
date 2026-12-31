"""Exercise the fixture checks themselves, without running or contacting a gateway."""

import json
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "gateway"))

from engine import CHAT, GLM, MESSAGES, RESPONSES, Scenario, events
from gateway_drill import INFERENCE, check_route, matches, settings
from probe import interrupted, terminal
from queue_policy import manifest


class GatewayProbeTests(unittest.TestCase):
    def test_config_uses_synthetic_peers_and_credentials(self):
        image, cfg = settings()
        self.assertIn("@sha256:", image)
        llm = cfg["llm"]
        self.assertEqual([k["key"] for k in llm["policies"]["apiKey"]["keys"]], ["fixture"])
        self.assertTrue(all(m["params"]["baseUrl"].startswith("http://engine:") for m in llm["models"]))
        self.assertNotIn(".svc.", json.dumps(cfg))
        self.assertNotIn("retry", llm["policies"])

    def test_exact_and_prefix_path_boundaries(self):
        paths = [{"type": "Exact", "value": MESSAGES}, {"type": "PathPrefix", "value": RESPONSES}]
        self.assertTrue(matches(paths, RESPONSES + "/r1"))
        self.assertTrue(matches(paths, MESSAGES))
        self.assertFalse(matches(paths, MESSAGES + "/count_tokens"))
        self.assertFalse(matches(paths, RESPONSES + "oops"))

    def test_check_rejects_route_timeout_or_retry_change(self):
        route, = manifest(INFERENCE / "ingress/app/httproute.yaml")["spec"]["rules"]
        check_route(route)
        for change in ({"timeouts": {"request": "15s", "backendRequest": "5s"}}, {"retry": {"attempts": 1}}):
            with self.assertRaises(ValueError):
                check_route({**route, **change})

    def test_clean_end_without_final_answer_cannot_pass_as_a_cut(self):
        result = {"status": 200, "complete": False, "partial": True, "terminal": False}
        self.assertTrue(interrupted(result))
        self.assertFalse(interrupted({**result, "terminal": True}))
        self.assertFalse(interrupted({**result, "partial": False}))

    def test_success_requires_protocol_specific_end(self):
        for path in (CHAT, MESSAGES, RESPONSES):
            with self.subTest(path=path):
                chunks = ["data: " + (obj if isinstance(obj, str) else json.dumps(obj)) + "\n\n"
                          for _, obj in events(path, GLM)]
                self.assertTrue(terminal(path, "".join(chunks)))
                self.assertFalse(terminal(path, "".join(chunks[:-1])))
                self.assertFalse(terminal(path, "data: garbage"))
                self.assertFalse(terminal(path, 'data: {"type":"response.failed"}'))

    def test_only_the_first_dispatch_fails_in_a_replay_case(self):
        scenario = Scenario("drop")
        self.assertEqual(scenario.dispatch(CHAT, GLM, 8001)[0], "drop")
        self.assertEqual(scenario.dispatch(CHAT, GLM, 8001)[0], "healthy")
        self.assertEqual(scenario.report()["dispatched"], 2)
        self.assertEqual(scenario.report()["accepted"], 0)

    def test_unrelated_call_does_not_consume_the_injected_failure(self):
        s = Scenario("drop", "tag-2")
        self.assertEqual(s.dispatch(CHAT, GLM, 8001, {"input": "previous tag-1"})[0], "unrelated")
        body = {"input": "private test tag-2", "stream": True}
        self.assertEqual(s.dispatch(CHAT, GLM, 8001, body)[0], "drop")
        self.assertEqual(s.dispatch(CHAT, GLM, 8001, dict(reversed(body.items())))[0], "healthy")
        report = s.report()
        self.assertEqual((report["unrelated"], report["dispatched"]), (1, 2))
        self.assertEqual(len(set(report["bodyDigests"])), 1)
        self.assertNotIn("private test", json.dumps(report))
