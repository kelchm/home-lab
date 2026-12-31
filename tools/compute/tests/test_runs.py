"""Offline contract and recovery tests. No Docker, credentials, model or cluster required."""

import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
import uuid
from dataclasses import asdict
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from labrun import CUDA, FILES, ID, REQUEST, RESULT, Error, Request, canonical
from labrun.collect import fetch
from labrun.jobs import HARDWARE_NODE, POOL, QUEUE, SLOT, render
from labrun.kube import Cluster
from labrun.state import CANCEL, observe, receipt, request_for


def fixture():
    return json.loads((ROOT / "examples/fixture.json").read_text())


def running():
    req = Request.parse(fixture())
    job_uid, attempt = str(uuid.uuid4()), str(uuid.uuid4())
    job = {"metadata": {"uid": job_uid, "name": req.name, "resourceVersion": "10",
                        "creationTimestamp": "2026-01-01T00:00:00Z",
                        "labels": {ID: req.id}, "annotations": {REQUEST: canonical(asdict(req))}},
           "spec": {}, "status": {}}
    pod = {"metadata": {"uid": attempt, "creationTimestamp": "2026-01-01T00:00:01Z",
                        "ownerReferences": [{"controller": True, "kind": "Job", "uid": job_uid}]},
           "spec": {"nodeName": "local-worker"},
           "status": {"phase": "Pending", "initContainerStatuses": [
               {"name": "build", "state": {"running": {"startedAt": "2026-01-01T00:00:02Z"}}}]}}
    return req, job, pod


def completed():
    req, job, pod = running()
    rec = {"job": job["metadata"]["uid"], "attempt": pod["metadata"]["uid"],
           "request": req.fingerprint, "files": {name: "b" * 64 for name in FILES}}
    job["status"] = {"conditions": [{"type": "Complete", "status": "True"}]}
    pod["status"] = {"phase": "Succeeded", "containerStatuses": [
        {"name": "check", "state": {"terminated": {"exitCode": 0, "message": canonical(rec)}}}]}
    return req, job, pod, rec


class RequestTest(unittest.TestCase):
    def test_bad_requests(self):
        for field, value in (("apiVersion", "v2"), ("id", "../../host"), ("project", "A B"),
                             ("owner", ""), ("reason", "a\nb"), ("revision", "main"),
                             ("revision", "a" * 39 + ";"), ("recipe", "unknown"),
                             ("expiresAt", "2026-01-01"), ("priority", "evict"),
                             ("command", ["sh"])):
            with self.subTest(field=field), self.assertRaises(Error):
                Request.parse({**fixture(), field: value})

    def test_ambient_context_is_never_used(self):
        with patch("subprocess.run") as call:
            for cfg, ctx in ((None, None), (__file__, "default"), ("no-such-file", "kind-lab-test")):
                with self.assertRaises(Error):
                    Cluster(cfg, ctx)
            call.assert_not_called()
            call.return_value.stdout = "https://not-loopback.invalid:443"
            call.return_value.returncode = 0
            with self.assertRaisesRegex(Error, "loopback"):
                Cluster(__file__, "kind-lab-test")
            self.assertIn("config", call.call_args.args[0])

    def test_immutable_selection_and_replay(self):
        req, job, _ = running()
        self.assertEqual(Cluster.match(req, False, job), job)
        with self.assertRaisesRegex(Error, "different"):
            Cluster.match(Request.parse({**fixture(), "revision": "b"*40}), False, job)
        with self.assertRaisesRegex(Error, "different"):
            Cluster.match(req, True, job)
        job["metadata"]["name"] = "unrelated"
        with self.assertRaises(Error):
            request_for(job)

    def test_manifest_is_offline_and_bounded(self):
        for example in ("fixture", "tensorfold"):
            proc = subprocess.run([str(ROOT / "lab"), "render", str(ROOT / f"examples/{example}.json")],
                                  text=True, capture_output=True, check=True)
            obj = json.loads(proc.stdout)
            req = request_for(obj)
            self.assertEqual(obj["spec"]["backoffLimit"], 0)
            pod = obj["spec"]["template"]["spec"]
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertEqual(pod["restartPolicy"], "Never")
            self.assertGreater(pod["activeDeadlineSeconds"], 0)
            setup, build = pod["initContainers"]
            check, = pod["containers"]
            self.assertEqual(build["securityContext"]["runAsUser"], 1000)
            self.assertEqual([v["name"] for v in check["volumeMounts"]], ["runs"])
            self.assertEqual(setup["env"][0]["name"], "POD_UID")
            for c in (setup, build, check):
                self.assertRegex(c["image"], r"@sha256:[0-9a-f]{64}$")
                self.assertIn(req.fingerprint, [v.get("value") for v in c["env"]])
            if req.recipe == CUDA:
                self.assertEqual(pod["nodeSelector"]["kubernetes.io/hostname"], HARDWARE_NODE)
                self.assertEqual(check["resources"]["limits"]["nvidia.com/gpu"], "1")
                self.assertIn("build-arg:TF_REF=" + req.revision, build["command"])
                self.assertIn("target=smoke-output", build["command"])
                self.assertNotIn("spark-builder", proc.stdout)
            else:
                self.assertNotIn("nvidia.com/gpu", proc.stdout)
                self.assertEqual(pod["nodeSelector"], {POOL: "fixture"})
                self.assertIn(SLOT, check["resources"]["limits"])

    def test_priority_requires_an_admission_queue(self):
        req = Request.parse({**fixture(), "priority": "interactive"})
        with self.assertRaises(Error):
            render(req)
        queued = render(req, queued=True)
        self.assertTrue(queued["spec"]["suspend"])
        self.assertEqual(queued["metadata"]["labels"][QUEUE], "heavy")


class LifecycleTest(unittest.TestCase):
    def test_identity_and_diagnostics(self):
        _, job, pod = running()
        self.assertEqual(observe(job, [pod])["phase"], "building")
        pod["metadata"]["ownerReferences"][0]["uid"] = "old"
        self.assertEqual(observe(job, [pod])["phase"], "pending")
        job["metadata"]["annotations"][CANCEL] = "true"
        job["spec"]["suspend"] = True
        self.assertEqual(observe(job, [])["phase"], "canceling")
        job["status"]["conditions"] = [{"type": "Suspended", "status": "True"}]
        self.assertEqual(observe(job, [])["phase"], "canceled")
        pod["metadata"]["ownerReferences"][0]["uid"] = job["metadata"]["uid"]
        self.assertEqual(observe(job, [pod])["phase"], "canceling")
        job["status"]["conditions"] = [{"type": "Failed", "status": "True", "reason": "DeadlineExceeded"}]
        self.assertEqual(observe(job, [])["reason"], "DeadlineExceeded")

    def test_termination_message_requires_complete_job(self):
        _, job, pod, rec = completed()
        self.assertEqual(observe(job, [pod])["result"], rec)
        self.assertEqual(observe(job, [])["phase"], "unverified")
        self.assertEqual(observe(job, [pod, pod])["phase"], "unverified")
        job["status"].clear()
        self.assertIsNone(observe(job, [pod])["result"])

    def test_invalid_or_replayed_receipts(self):
        req, job, pod, rec = completed()
        uid = job["metadata"]["uid"]
        for bad in ({"attempt": "../old"}, {"job": str(uuid.uuid4())}, {"files": []},
                    {"attempt": str(uuid.uuid4())}, {"request": "other"},
                    {"files": {**rec["files"], "build.log": "invalid"}},
                    {"files": {**rec["files"], "../name": "f"*64}}):
            with self.subTest(bad=bad), self.assertRaises(Error):
                receipt(canonical({**rec, **bad}), req, uid, rec["attempt"])
        pod["status"]["containerStatuses"][0]["state"]["terminated"]["message"] = "{"
        self.assertEqual(observe(job, [pod])["phase"], "unverified")
        self.assertNotIn("recoverable", observe(job, [pod]))
        job["metadata"]["annotations"][RESULT] = canonical({"node": "local-worker", "receipt": rec})
        self.assertEqual(observe(job, [])["result"], rec)
        job["metadata"]["uid"] = str(uuid.uuid4())
        self.assertEqual(observe(job, [])["phase"], "unverified")

    def test_inactive_workload_is_not_a_healthy_queue(self):
        _, job, pod = running()
        job["metadata"]["labels"][QUEUE] = "heavy"
        job["spec"]["suspend"] = True
        wl = {"metadata": pod["metadata"], "spec": {"active": False}}
        self.assertEqual(observe(job, [], wl)["phase"], "held")

    def test_missing_queue_does_not_create_a_stranded_job(self):
        req, job, _ = running()
        job["metadata"]["labels"][QUEUE] = "heavy"
        job["spec"]["suspend"] = True
        c = object.__new__(Cluster)
        c.hardware = False
        c.call = Mock(return_value=Mock(stdout=""))
        c.get = Mock(side_effect=Error("no Kueue"))
        with self.assertRaisesRegex(Error, "no Kueue"):
            c.submit(req, queued=True)
        self.assertEqual([t.args[0] for t in c.call.call_args_list], ["get"])
        c.call.return_value.stdout = canonical(job)
        self.assertEqual(c.submit(req, queued=True), job)
        self.assertEqual(c._observe([job], [])[0]["reason"], "queue status unavailable")

    def test_queued_cancellation_tolerates_concurrent_status_updates(self):
        _, job, pod = running()
        job["metadata"]["labels"][QUEUE] = "heavy"
        wl = {"metadata": {**pod["metadata"], "name": "wl"}, "spec": {"active": True}}
        c = object.__new__(Cluster)
        c.get = Mock(return_value={"items": [wl]})
        c.call = Mock(return_value=Mock(stdout=canonical(job)))
        c.cancel(job)
        for command, obj in zip(c.call.call_args_list, [wl, job], strict=True):
            ops = json.loads(command.args[command.args.index("-p")+1])
            guards = [op for op in ops if op["op"] == "test"]
            self.assertEqual(guards, [{"op": "test", "path": "/metadata/uid", "value": obj["metadata"]["uid"]}])
        self.assertEqual(ops[-1]["value"], "true")

    def test_reader_cleanup_does_not_mask_valid_result(self):
        req, job, pod, rec = completed()
        content = f"tf_commit={req.revision}\n".encode()
        rec["files"] = {f: hashlib.sha256(content).hexdigest() for f in FILES}
        state = {**observe(job, [pod]), "result": rec}
        client = Mock()
        client.status.return_value = state

        def operation(action, *args, **kwargs):
            if action == "create":
                return Mock(stdout='{"metadata":{"name":"reader"}}')
            if action == "delete":
                raise Error("cleanup failed")
            if action == "exec":
                kwargs["stdout"].write(content)

        client.call.side_effect = operation
        with tempfile.TemporaryDirectory() as temp, patch("sys.stderr"):
            dest = Path(temp) / "bundle"
            fetch(client, job, dest)
            self.assertEqual(json.loads((dest / "result.json").read_text()), state)

    def test_bad_download_cannot_publish_or_overwrite(self):
        _, job, pod, _ = completed()
        client = Mock()
        client.status.return_value = observe(job, [pod])
        client.call.return_value.stdout = '{"metadata":{"name":"reader"}}'
        with tempfile.TemporaryDirectory() as temp:
            dest = Path(temp)/"result"
            with self.assertRaisesRegex(Error, "checksum"):
                fetch(client, job, dest)
            self.assertFalse(dest.exists())
            client.annotate.assert_not_called()
            self.assertEqual(client.call.call_args.args[:3], ("delete", "pod", "reader"))
            dest.mkdir()
            with self.assertRaisesRegex(Error, "new output"):
                fetch(client, job, dest)


if __name__ == "__main__":
    unittest.main()
