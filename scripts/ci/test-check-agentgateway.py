#!/usr/bin/env python3
"""Offline unit tests for scripts/ci/check-agentgateway.py (no Docker or cluster access)."""

import importlib.util
import json
import unittest
from pathlib import Path

SPEC = importlib.util.spec_from_file_location("check_agentgateway", Path(__file__).with_name("check-agentgateway.py"))
MOD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MOD)


class AgentGatewayCheckTests(unittest.TestCase):
    def test_load_settings_uses_synthetic_backends_and_dynamic_catalog(self):
        image, cfg, plan = MOD.load_settings()
        self.assertIn("@sha256:", image)
        llm = cfg["llm"]
        self.assertNotIn("retry", llm["policies"])
        self.assertEqual([k["key"] for k in llm["policies"]["apiKey"]["keys"]], ["fixture"])
        self.assertTrue(all(m["params"]["baseUrl"].startswith("http://engine:") for m in llm["models"]))
        self.assertNotIn(".svc.", json.dumps(cfg))
        self.assertEqual(plan["catalog"], [v["name"] for v in llm["virtualModels"]])
        self.assertEqual(set(plan["ports"]), {m["name"] for m in llm["models"]})

    def test_path_matching_boundaries(self):
        paths = [{"type": "Exact", "value": MOD.MESSAGES}, {"type": "PathPrefix", "value": MOD.RESPONSES}]
        self.assertTrue(MOD.matches(paths, MOD.MESSAGES))
        self.assertTrue(MOD.matches(paths, MOD.RESPONSES + "/r1"))
        self.assertFalse(MOD.matches(paths, MOD.MESSAGES + "/count_tokens"))
        self.assertFalse(MOD.matches(paths, MOD.RESPONSES + "extra"))

    def test_check_route_rejects_timeouts_or_retries(self):
        route, = MOD.load_manifest(MOD.INFERENCE / "ingress/app/httproute.yaml")["spec"]["rules"]
        MOD.check_route(route)
        for bad in ({"timeouts": {"request": "30s", "backendRequest": "5s"}}, {"retry": {"attempts": 1}}):
            with self.assertRaises(ValueError):
                MOD.check_route({**route, **bad})

    def test_terminal_markers_require_valid_protocol_end(self):
        for path in (MOD.CHAT, MOD.MESSAGES, MOD.RESPONSES):
            with self.subTest(path=path):
                chunks = [
                    "data: " + (ev if isinstance(ev, str) else json.dumps(ev)) + "\n\n"
                    for _, ev in MOD.mock_events(path, "model-a")
                ]
                self.assertTrue(MOD.terminal(path, "".join(chunks)))
                self.assertFalse(MOD.terminal(path, "".join(chunks[:-1])))
                self.assertFalse(MOD.terminal(path, "data: invalid"))
                self.assertFalse(MOD.terminal(path, 'data: {"type":"response.failed"}'))

    def test_interrupted_requires_partial_without_terminal_marker(self):
        self.assertTrue(MOD.interrupted({"status": 200, "complete": False, "partial": True, "terminal": False}))
        self.assertFalse(MOD.interrupted({"status": 200, "complete": False, "partial": True, "terminal": True}))
        self.assertFalse(MOD.interrupted({"status": 200, "complete": False, "partial": False, "terminal": False}))

    def test_drop_scenario_fails_only_first_dispatch(self):
        scenario = MOD.Scenario("drop")
        self.assertEqual(scenario.dispatch(MOD.CHAT, "m", 8001, False)[0], "drop")
        self.assertEqual(scenario.dispatch(MOD.CHAT, "m", 8001, False)[0], "healthy")
        self.assertEqual(len(scenario.calls), 2)

    def test_has_key_detects_nested_retry_policies(self):
        self.assertFalse(MOD.has_key({"llm": {"policies": {"apiKey": {}}, "models": [{"name": "a"}]}}, "retry"))
        self.assertTrue(MOD.has_key({"llm": {"models": [{"name": "a", "policies": {"retry": {"attempts": 1}}}]}}, "retry"))


if __name__ == "__main__":
    unittest.main()
