"""Controller contract, launch races and result checks without a cluster."""

import json
import os
import sys
import tempfile
import unittest
import uuid
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from controller_manifest import bundle
from labrun import (
    BUILD_FILES,
    CUDA,
    FILES,
    ID,
    Error,
    Request,
    canonical,
    digest,
    timestamp,
)
from labrun.api import API
from labrun.controller import Reconcile, evidence
from labrun.inventory import public_run
from labrun.jobs import HARDWARE_NODE, PYTHON, images
from labrun.stages import child, freeze, name
from labrun.workflow import PARENT, PLAN, manifest, public_status, verify
from queue_policy import yaml_documents
from worker.check import stage
from worker.permit import allowed


def uid():
    return str(uuid.uuid4())


def make_run(recipe="fixture"):
    request = json.loads((ROOT / "examples/fixture.json").read_text())
    request.update(recipe=recipe, reason="omit this private note", expiresAt="2027-01-01T01:00:00Z")
    run = manifest(Request.parse(request), "submitter")
    run["metadata"].update(
        namespace="compute-test" if recipe != CUDA else "build",
        generation=1,
        resourceVersion="5",
        uid=uid(),
        creationTimestamp="2027-01-01T00:00:00Z",
    )
    return run


def terminated(job, state, rec, container):
    meta = {
        "uid": state["podUID"],
        "labels": job["spec"]["template"]["metadata"]["labels"],
        "ownerReferences": [{"controller": True, "kind": "Job", "uid": state["jobUID"]}],
    }
    term = {"exitCode": 0, "finishedAt": "2027-01-01T00:10:00Z", "message": canonical(rec)}
    return {
        "metadata": meta,
        "spec": {"nodeName": state["node"]},
        "status": {
            "phase": "Succeeded",
            "containerStatuses": [{"name": container, "restartCount": 0, "state": {"terminated": term}}],
        },
    }


class ReconciliationTests(unittest.TestCase):
    def setUp(self):
        self.run = make_run()
        self.req = Request.parse(self.run["spec"]["request"])
        self.worker = "lab-000000000000-worker"
        self.now = timestamp(self.req.expiresAt) - 3000
        self.api = Mock()
        self.api.get.return_value = None
        self.api.create.side_effect = lambda obj: {**obj, "metadata": {**obj["metadata"], "uid": uid()}}
        self.api.patch.side_effect = self.write
        self.snap = SimpleNamespace(
            api=self.api,
            now=self.now,
            profile="fixture-v1",
            pins=[PYTHON, PYTHON],
            revision=None,
            runs={self.req.id: self.run},
            jobs={},
            pods=[],
            workloads=[],
            worker_name=self.worker,
            worker={
                "metadata": {"uid": uid()},
                "spec": {},
                "status": {"conditions": [{"type": "Ready", "status": "True"}]},
            },
            queue={"spec": {"clusterQueue": "compute-heavy"}},
        )

    def write(self, kind, obj, path, value):
        self.assertEqual((kind, path), ("runs", "/status"))
        self.run["status"] = value

    @property
    def status(self):
        return self.run.get("status", {})

    def step(self):
        Reconcile(self.snap, self.run).step()

    def plan(self):
        self.step()
        self.assertIn("plan", self.status)
        self.frozen = self.api.create.call_args.args[0]
        self.api.get.return_value = self.frozen

    def launch(self, stage_name="build"):
        if stage_name == "build":
            self.plan()
        self.step()
        self.job = self.api.create.call_args.args[0]
        self.assertEqual(self.job["metadata"]["name"], name(self.run, stage_name))
        self.job["metadata"]["uid"] = self.status["jobUID"]
        self.job["spec"]["suspend"] = False
        self.snap.jobs[self.job["metadata"]["name"]] = self.job
        rec = {
            "job": self.status["jobUID"],
            "attempt": uid(),
            "request": self.req.fingerprint,
            "files": {k: "a" * 64 for k in (BUILD_FILES if stage_name == "build" else FILES)},
        }
        who = {**self.status, "podUID": rec["attempt"]}
        p = terminated(self.job, who, rec, "publish" if stage_name == "build" else "check")
        self.pending_pod = {**p, "status": {"phase": "Pending"}}
        self.snap.pods = [self.pending_pod]
        self.snap.workloads = [
            {
                "metadata": {"ownerReferences": p["metadata"]["ownerReferences"]},
                "spec": {"queueName": "heavy"},
                "status": {
                    "admission": {"clusterQueue": "compute-heavy"},
                    "conditions": [{"type": "Admitted", "status": "True"}],
                },
            }
        ]
        self.step()
        self.assertEqual(self.status["podUID"], rec["attempt"])
        self.complete_pod = p

    def finish(self):
        self.snap.pods = [self.complete_pod]
        self.job["status"] = {"conditions": [{"type": "Complete", "status": "True"}]}
        self.step()

    def test_handoff_recovery_and_replay(self):
        self.launch()
        original = self.status["jobUID"]
        self.finish()
        self.assertEqual(self.status["artifact"]["job"], original)
        self.assertNotIn("podUID", self.status)
        self.snap.pods.clear()
        self.snap.jobs.clear()
        self.snap.pins = ["different", "changed"]
        self.snap.revision = "f" * 40
        self.launch("check")
        self.assertNotEqual(self.status["jobUID"], original)
        self.assertEqual(self.job["spec"]["template"]["spec"]["containers"][0]["image"], PYTHON)
        self.finish()
        self.assertEqual(public_status(self.run)["phase"], "succeeded")
        self.assertEqual(verify(self.run)["job"], self.status["jobUID"])
        self.step()
        self.api.delete.assert_called_once_with(self.job)
        self.snap.jobs.clear()
        self.snap.pods.clear()
        self.api.reset_mock()
        self.step()
        self.api.create.assert_not_called()
        self.api.patch.assert_not_called()
        self.assertNotIn("omit this private note", canonical(self.status))
        self.assertNotIn("omit this private note", canonical(public_run(public_status(self.run))))

    def test_revision_policy_change_does_not_abandon_active_child(self):
        self.launch()
        self.snap.revision = "b" * 40
        self.step()
        self.assertNotIn("completedAt", self.status)
        self.finish()
        self.assertEqual(self.status["stage"], "check")

    def test_failed_job_evidence_survives_late_observation(self):
        self.launch()
        self.job["status"] = {"conditions": [{"type": "FailureTarget", "status": "True"}]}
        self.snap.pods.clear()
        self.step()
        self.assertEqual(self.status["phase"], "waiting")
        self.job["status"]["conditions"].append(
            {"type": "Failed", "status": "True", "reason": "DeadlineExceeded"}
        )
        self.snap.now += 3600
        self.step()
        self.assertEqual((self.status["phase"], self.status["reason"]), ("failed", "DeadlineExceeded"))
        self.api.delete.assert_not_called()

    def test_no_replacement_after_authorization(self):
        self.launch()
        self.snap.pods[0]["metadata"]["uid"] = uid()
        self.step()
        self.assertEqual(self.status["stopAs"], "unverified")
        self.step()
        self.api.delete.assert_called_once_with(self.job)
        self.snap.jobs.clear()
        self.snap.pods.clear()
        self.step()
        self.assertEqual(self.status["phase"], "unverified")
        self.api.reset_mock()
        self.step()
        self.api.create.assert_not_called()

    def test_failed_gate_before_authorization_can_be_retried(self):
        self.plan()
        self.step()
        job = self.api.create.call_args.args[0]
        job["metadata"]["uid"] = self.status["jobUID"]
        job["status"] = {"conditions": [{"type": "Failed", "status": "True"}]}
        self.snap.jobs[job["metadata"]["name"]] = job
        self.snap.pods = [
            {
                "metadata": {"labels": job["spec"]["template"]["metadata"]["labels"]},
                "status": {
                    "initContainerStatuses": [{"name": "permit", "state": {"terminated": {"exitCode": 75}}}]
                },
            }
        ]
        self.step()
        self.assertEqual(self.status["phase"], "holding")
        self.step()
        self.api.delete.assert_called_once_with(job)
        self.snap.jobs.clear()
        self.snap.pods.clear()
        self.step()
        self.step()
        self.step()
        self.assertNotEqual(self.status["jobUID"], job["metadata"]["uid"])

    def test_cancellation_waits_for_exit_and_reaps_late_create(self):
        self.launch()
        self.run["spec"]["intent"] = "Cancel"
        self.step()
        self.assertEqual(self.status["phase"], "canceling")
        self.step()
        self.api.delete.assert_called_once()
        self.snap.jobs.clear()
        self.step()
        self.assertEqual(self.status["phase"], "canceling")
        self.snap.pods.clear()
        self.step()
        self.assertEqual(self.status["phase"], "canceled")
        self.job["metadata"]["uid"] = uid()
        self.snap.jobs[self.job["metadata"]["name"]] = self.job
        self.api.reset_mock()
        self.step()
        self.api.delete.assert_called_once()
        self.job["metadata"]["ownerReferences"][0]["uid"] = uid()
        self.api.reset_mock()
        self.step()
        self.api.delete.assert_not_called()

    def test_missing_plan_or_replaced_node_cannot_start_check(self):
        self.launch()
        self.finish()
        self.snap.pods.clear()
        self.api.get.return_value = None
        self.api.reset_mock()
        self.step()
        self.assertEqual(self.status["phase"], "unverified")
        self.api.create.assert_not_called()

    def test_missing_worker_or_unapproved_revision(self):
        self.snap.worker = None
        self.step()
        self.assertEqual(self.status["phase"], "waiting")
        self.snap.revision = "f" * 40
        self.step()
        self.assertEqual(self.status["phase"], "failed")
        self.api.create.assert_not_called()

    def test_replaced_dependency_does_not_qualify(self):
        self.run["spec"]["dependsOn"] = [{"name": "other", "uid": uid()}]
        self.snap.runs["other"] = make_run()
        self.step()
        self.assertEqual(self.status["phase"], "failed")
        self.api.create.assert_not_called()

    def test_complete_without_correct_exit_or_artifact_is_unverified(self):
        self.launch()
        self.finish()
        self.snap.pods.clear()
        self.launch("check")
        term = self.complete_pod["status"]["containerStatuses"][0]["state"]["terminated"]
        raw = json.loads(term["message"])
        raw["files"]["tf-cuda-test"] = "f" * 64
        term["message"] = canonical(raw)
        self.finish()
        self.assertEqual(self.status["phase"], "unverified")
        with self.assertRaises(Error):
            evidence(self.req, self.status, self.job, [])

    def test_already_complete_before_expiry_is_preserved_after_restart(self):
        self.run["spec"]["goal"] = "Build"
        self.launch()
        self.snap.now += 5000
        self.finish()
        self.assertEqual(self.status["phase"], "succeeded")
        verify(self.run)

    def test_replaced_node_stops_an_unlaunched_stage(self):
        self.plan()
        self.snap.worker["metadata"]["uid"] = uid()
        self.api.reset_mock()
        self.step()
        self.assertEqual(self.status["stopAs"], "unverified")
        self.api.create.assert_not_called()

    def test_gate_exit_before_terminal_job_never_gains_authorization(self):
        self.launch()
        del self.status["podUID"]
        self.pending_pod["status"] = {"phase": "Failed"}
        self.step()
        self.assertNotIn("podUID", self.status)
        self.assertEqual(self.status["phase"], "waiting")

    def test_mismatched_queue_cannot_authorize_a_bound_pod(self):
        self.launch()
        del self.status["podUID"]
        self.snap.workloads[0]["status"]["admission"]["clusterQueue"] = "different"
        self.step()
        self.assertNotIn("podUID", self.status)
        self.assertEqual(self.status["reason"], "unexpected queue admission")

    def test_expired_during_hold(self):
        self.run["spec"]["intent"] = "Hold"
        self.step()
        self.assertEqual(self.status["phase"], "held")
        self.snap.now += 5000
        self.step()
        self.step()
        self.assertEqual(self.status["phase"], "expired")
        self.api.create.assert_not_called()

    def test_no_new_grant_for_incompatible_or_missing_queue(self):
        self.snap.queue = None
        self.step()
        self.assertEqual(self.status["phase"], "waiting")
        self.api.create.assert_not_called()

    def test_lost_child_create_response_adopts_retained_job(self):
        self.plan()
        job = child(self.run, self.frozen, self.now)
        job["metadata"]["uid"] = uid()
        self.snap.jobs[job["metadata"]["name"]] = job
        self.api.reset_mock()
        self.step()
        self.api.create.assert_not_called()
        self.assertEqual(self.status["jobUID"], job["metadata"]["uid"])

    def test_plan_write_lost_ack_then_upgrade_recovers_pinned_template(self):
        create = self.api.create.side_effect
        self.api.create.side_effect = Error("response lost")
        with self.assertRaisesRegex(Error, "lost"):
            self.step()
        saved = self.api.create.call_args.args[0]
        self.assertEqual(self.status["plan"], digest(saved["data"]))
        self.api.create.side_effect = create
        self.api.get.return_value = saved
        self.snap.pins = ["next-builder", "next-runtime"]
        self.step()
        job = self.api.create.call_args.args[0]
        self.assertEqual(job["kind"], "Job")
        self.assertEqual(job["spec"]["template"]["spec"]["initContainers"][-1]["image"], PYTHON)

    def test_missing_precommitted_plan_only_rebuilt_if_identical(self):
        self.plan()
        self.api.get.return_value = None
        self.api.reset_mock()
        self.snap.pins = ["next-builder", "next-runtime"]
        self.step()
        self.api.create.assert_not_called()
        self.assertEqual(self.status["phase"], "waiting")
        self.snap.pins = [PYTHON, PYTHON]
        self.step()
        self.assertEqual(
            [args.args[0]["kind"] for args in self.api.create.call_args_list], ["ConfigMap", "Job"]
        )

    def test_late_grant_cannot_replace_a_canceled_parent(self):
        self.launch()
        grant = {
            "RUN_UID": self.run["metadata"]["uid"],
            "POD_UID": self.status["podUID"],
            "JOB_UID": self.status["jobUID"],
            "NODE_NAME": self.worker,
            "STAGE": "build",
        }
        with patch.dict(os.environ, grant):
            self.assertTrue(allowed(self.run))
            for key in ("STAGE", "NODE_NAME", "JOB_UID"):
                with patch.dict(os.environ, {key: "wrong"}):
                    self.assertFalse(allowed(self.run))
            for key in ("RUN_UID", "POD_UID"):
                with patch.dict(os.environ, {key: uid()}), self.assertRaises(SystemExit):
                    allowed(self.run)
            self.run["spec"]["intent"] = "Cancel"
            with self.assertRaises(SystemExit):
                allowed(self.run)


class WorkerTests(unittest.TestCase):
    def test_hardware_separates_device_cache_and_credentials(self):
        run = make_run(CUDA)
        frozen = freeze(run, images(True), HARDWARE_NODE)
        self.assertNotIn("omit this private note", canonical(frozen))
        run["status"] = {"plan": digest(frozen["data"]), "stage": "build", "node": HARDWARE_NODE}
        now = timestamp(run["spec"]["request"]["expiresAt"]) - 30
        build = child(run, frozen, now)
        self.assertEqual(build["spec"]["activeDeadlineSeconds"], 30)
        self.assertNotIn(ID, build["metadata"]["labels"])
        self.assertEqual(build["metadata"]["labels"][PARENT], run["metadata"]["uid"])
        self.assertEqual(build["metadata"]["annotations"][PLAN], run["status"]["plan"])
        self.assertEqual(build["spec"]["podReplacementPolicy"], "Failed")
        b = build["spec"]["template"]["spec"]
        self.assertNotIn("runtimeClassName", b)
        self.assertEqual([x["name"] for x in b["initContainers"]], ["permit", "prepare", "build"])
        for ctr in b["initContainers"] + b["containers"]:
            self.assertNotIn("nvidia.com/gpu", canonical(ctr["resources"]))
        artifact = {
            "job": uid(),
            "attempt": uid(),
            "request": Request.parse(run["spec"]["request"]).fingerprint,
            "files": {k: "a" * 64 for k in BUILD_FILES},
        }
        run["status"].update(stage="check", artifact=artifact)
        check = child(run, frozen, now)
        t = check["spec"]["template"]["spec"]
        self.assertEqual(t["containers"][0]["resources"]["requests"]["nvidia.com/gpu"], "1")
        self.assertEqual(t["runtimeClassName"], "nvidia")
        self.assertNotIn("cache", [v["name"] for v in t["volumes"]])
        mounted = next(v for v in t["containers"][0]["volumeMounts"] if v["name"] == "input")
        self.assertTrue(mounted["readOnly"])
        for pod in (b, t):
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertEqual(pod["nodeSelector"]["kubernetes.io/hostname"], HARDWARE_NODE)
            for container in pod["initContainers"] + pod["containers"]:
                self.assertEqual(
                    any(v["name"] == "permit" for v in container["volumeMounts"]), container["name"] == "permit"
                )
        with self.assertRaises(Error):
            child(run, frozen, now + 31)
        artifact["job"] = "../unrelated"
        with self.assertRaises(Error):
            child(run, frozen, now)

    def test_tampered_snapshot_is_not_used(self):
        run = make_run()
        frozen = freeze(run, [PYTHON, PYTHON], "worker")
        run["status"] = {"plan": digest(frozen["data"]), "stage": "build"}
        frozen["data"]["plan"] += " "
        with self.assertRaises(Error):
            child(run, frozen, 0)

    def test_conflicting_manifest_rejected_before_exec(self):
        import contextlib
        import hashlib

        with tempfile.TemporaryDirectory() as src, tempfile.TemporaryDirectory() as out, contextlib.chdir(out):
            path = Path(src)
            for file in BUILD_FILES:
                (path / file).write_bytes(b"original")
            files = {f: hashlib.sha256((path / f).read_bytes()).hexdigest() for f in BUILD_FILES}
            (path / "tf-cuda-test").write_bytes(b"new version")
            (path / "SHA256SUMS").write_text(
                "".join(f"{hashlib.sha256((path / f).read_bytes()).hexdigest()}  {f}\n" for f in BUILD_FILES)
            )
            with self.assertRaisesRegex(ValueError, "published artifact mismatch"):
                stage(path, files)
            self.assertFalse(os.access("tf-cuda-test", os.X_OK))

    def test_status_operation_requires_same_uid_and_version(self):
        api = object.__new__(API)
        api.namespace = "compute-test"
        api.call = Mock()
        run = make_run()
        api.patch("runs", run, "/status", {"phase": "waiting"})
        method, path, ops = api.call.call_args.args
        self.assertTrue(path.endswith("/local-proof/status"))
        self.assertEqual(method, "PATCH")
        self.assertEqual([op["value"] for op in ops if op["op"] == "test"], [run["metadata"]["uid"], "5"])
        api.delete(run)
        self.assertEqual(api.call.call_args.args[2]["preconditions"], {"uid": run["metadata"]["uid"]})

    def test_manifest_scopes_workers_and_separates_user_roles(self):
        resources = bundle(hardware_revision="a" * 40)["items"]
        deployment = next(o for o in resources if o["kind"] == "Deployment")
        self.assertEqual(deployment["spec"]["replicas"], 0)
        self.assertEqual(
            deployment["spec"]["template"]["spec"]["nodeSelector"], {"kubernetes.io/arch": "amd64"}
        )
        role = next(o for o in resources if o["kind"] == "ClusterRole")
        self.assertEqual(
            role["rules"],
            [{"apiGroups": [""], "resources": ["nodes"], "verbs": ["get"], "resourceNames": [HARDWARE_NODE]}],
        )
        for obj in resources:
            if obj["kind"] == "Role" and obj["metadata"]["name"] != "compute-controller":
                self.assertTrue(all(r["resources"] == ["labruns"] for r in obj["rules"]))
        with self.assertRaises(ValueError):
            bundle(fixture_worker=HARDWARE_NODE)
        schema, policy, binding = yaml_documents((ROOT / "controller/definition.yaml").read_text())
        self.assertEqual(schema["spec"]["versions"][0]["subresources"], {"status": {}})
        self.assertEqual(policy["spec"]["matchConstraints"]["resourceRules"][0]["resources"], ["labruns"])
        self.assertEqual(binding["spec"]["validationActions"], ["Deny"])
