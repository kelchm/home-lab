#!/usr/bin/env python3
"""Offline unit tests for scripts/ci/fluent-bit-inputs.py."""

import importlib.util
import json
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("fluent_bit_inputs", ROOT / "scripts/ci/fluent-bit-inputs.py")
MOD = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(MOD)


class FluentBitInputsTests(unittest.TestCase):
    def test_real_upstream_env_parses_cleanly(self):
        expect = MOD.expected((ROOT / MOD.UPSTREAM_ENV).read_text())
        self.assertRegex(expect["version"], r"^v\d+\.\d+\.\d+$")
        self.assertEqual(expect["version"], "v" + expect["release"])
        self.assertRegex(expect["commit"], r"^[a-f0-9]{40}$")

    def test_expected_rejects_missing_or_malformed_pins(self):
        with self.assertRaises(ValueError):
            MOD.expected("FLUENT_BIT_VERSION=5.2.1\nFLUENT_BIT_COMMIT=" + "a" * 40 + "\n")
        with self.assertRaises(ValueError):
            MOD.expected("FLUENT_BIT_VERSION=v5.2.1\nFLUENT_BIT_COMMIT=short\n")

    def test_scope_distinguishes_publish_from_qualification_inputs(self):
        self.assertTrue(MOD.relevant("kubernetes/apps/observability/fluent-bit/image/upstream.env", publish=True))
        self.assertTrue(MOD.relevant("kubernetes/apps/observability/fluent-bit/image/fetch-source.sh", publish=True))
        self.assertFalse(MOD.relevant("kubernetes/apps/observability/fluent-bit/image/qualify.sh", publish=True))
        self.assertTrue(MOD.relevant("kubernetes/apps/observability/fluent-bit/image/qualify.sh", publish=False))
        self.assertTrue(MOD.relevant("kubernetes/apps/observability/fluent-bit/app/config/normalize.lua", publish=False))
        self.assertFalse(MOD.relevant("kubernetes/apps/observability/fluent-bit/app/config/normalize.lua", publish=True))
        self.assertFalse(MOD.relevant("docs/architecture.md", publish=False))

    def _write_report(self, directory: Path, *, arch="arm64", version="Fluent Bit v5.2.1",
                      flags="FLB_HAVE_LUAJIT FLB_HAVE_TLS FLB_HAVE_HTTP_SERVER FLB_HAVE_IN_STORAGE_BACKLOG FLB_HAVE_PARSER",
                      markers=None, streams=None):
        (directory / "inspect.json").write_text(json.dumps([{"Os": "linux", "Architecture": arch}]))
        (directory / "version.txt").write_text(version + "\nGit commit: \n")
        (directory / "build-flags.txt").write_text(f" Build Flags = {flags}\n")
        if markers is None:
            markers = {
                "fb-qualify-plain-probe": 1,
                "fb-qualify-json-probe": 1,
                "fb-qualify-unifi-probe": 1,
                "fb-qualify-cef-probe": 1,
                "fb-qualify-talos-probe": 1,
                "cef.device_product": 1,
            }
        if streams is None:
            streams = {
                "service.name,k8s.namespace.name,k8s.pod.name,k8s.container.name,k8s.node.name": 1,
                "service.name,cef.device_product,cef.device_event_class_id": 1,
                "service.name,k8s.node.name": 1,
            }
        (directory / "sink-stats.json").write_text(json.dumps({"total_posts": 3, "markers": markers, "streams": streams}))

    def test_verify_artifact_passes_clean_report_and_rejects_regressions(self):
        expect = {"version": "v5.2.1", "release": "5.2.1", "commit": "a" * 40}
        with tempfile.TemporaryDirectory() as tmp:
            report = Path(tmp)
            self._write_report(report)
            inv = MOD.verify_artifact(expect, report, "arm64")
            self.assertEqual(inv["arch"], "arm64")
            self.assertFalse(inv["jemalloc_enabled"])

            # Prefix-matching version (v5.2.10 for v5.2.1) must fail loudly.
            self._write_report(report, version="Fluent Bit v5.2.10")
            with self.assertRaisesRegex(ValueError, "version mismatch"):
                MOD.verify_artifact(expect, report, "arm64")

            # Forbidden jemalloc flag must fail loudly (breaks 64K arm64 kernels).
            self._write_report(
                report,
                flags="FLB_HAVE_JEMALLOC FLB_HAVE_LUAJIT FLB_HAVE_TLS FLB_HAVE_HTTP_SERVER FLB_HAVE_IN_STORAGE_BACKLOG FLB_HAVE_PARSER",
            )
            with self.assertRaisesRegex(ValueError, "forbidden jemalloc"):
                MOD.verify_artifact(expect, report, "arm64")

            # Missing LuaJIT must fail loudly.
            self._write_report(
                report,
                flags="FLB_HAVE_TLS FLB_HAVE_HTTP_SERVER FLB_HAVE_IN_STORAGE_BACKLOG FLB_HAVE_PARSER",
            )
            with self.assertRaisesRegex(ValueError, "FLB_HAVE_LUAJIT"):
                MOD.verify_artifact(expect, report, "arm64")

            # Wrong architecture must fail loudly.
            self._write_report(report, arch="amd64")
            with self.assertRaisesRegex(ValueError, "platform mismatch"):
                MOD.verify_artifact(expect, report, "arm64")

            # Missing smoke marker must fail loudly.
            self._write_report(report, markers={"fb-qualify-plain-probe": 1})
            with self.assertRaisesRegex(ValueError, "missing OTLP smoke markers"):
                MOD.verify_artifact(expect, report, "arm64")

            # Wrong stream headers (even with 3 distinct keys) must fail loudly.
            self._write_report(report, streams={"s1": 1, "s2": 1, "s3": 1})
            with self.assertRaisesRegex(ValueError, "missing OTLP stream pipelines"):
                MOD.verify_artifact(expect, report, "arm64")


if __name__ == "__main__":
    suite = unittest.defaultTestLoader.loadTestsFromTestCase(FluentBitInputsTests)
    result = unittest.TextTestRunner(verbosity=2).run(suite)
    sys.exit(0 if result.wasSuccessful() else 1)
