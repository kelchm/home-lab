"""Exercise admission invariants without downloading Helm charts in the unit tests."""

import copy
import json
import sys
import unittest
from pathlib import Path
from unittest.mock import Mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from labrun.kube import Cluster
from queue_policy import CONTROLLER, POLICY, manifest, validate, yaml_documents


class QueueTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        values = manifest(CONTROLLER / "helmrelease.yaml")["spec"]["values"]
        config = values["managerConfig"]["structuredOverrides"]
        ns = config["managedJobsNamespaceSelector"]
        rules = [{"apiGroups": ["batch"], "resources": ["jobs"], "apiVersions": ["v1"], "operations": ["CREATE"]}]
        template = {"namespaceSelector": ns, "objectSelector": values["integrationWebhooks"]["objectSelector"],
                    "failurePolicy": "Fail", "rules": rules}
        cls.resources = [
            {"kind": "ConfigMap", "metadata": {"name": "kueue-manager-config"},
             "data": {"controller_manager_config.yaml": json.dumps(config)}},
            {"kind": "MutatingWebhookConfiguration", "webhooks": [dict(template, name="mjob.kb.io")]},
            {"kind": "ValidatingWebhookConfiguration", "webhooks": [dict(template, name="vjob.kb.io")]},
        ]
        cls.queues = yaml_documents(POLICY.read_text())

    def test_current_values(self):
        validate(self.resources, self.queues)

    def test_reject_wider_scope(self):
        for field, val in [("objectSelector", {}), ("namespaceSelector", {}), ("failurePolicy", "Ignore")]:
            with self.subTest(field=field), self.assertRaises(ValueError):
                resources = copy.deepcopy(self.resources)
                resources[1]["webhooks"][0][field] = val
                validate(resources, self.queues)

    def test_reject_extra_fail_closed_pod_hook(self):
        resources = copy.deepcopy(self.resources)
        resources[1]["webhooks"].append({"name": "mpod.kb.io", "failurePolicy": "Fail",
                                        "namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "build"}},
                                        "rules": [{"apiGroups": [""], "resources": ["pods"]}]})
        with self.assertRaisesRegex(ValueError, "ordinary pods"):
            validate(resources, self.queues)

    def test_reject_second_slot(self):
        policy = copy.deepcopy(self.queues)
        cq = next(obj for obj in policy if obj["kind"] == "ClusterQueue")
        cq["spec"]["resourceGroups"][0]["flavors"][0]["resources"][0]["nominalQuota"] = "2"
        with self.assertRaisesRegex(ValueError, "heavy pod"):
            validate(self.resources, policy)

    def test_reject_missing_create_or_borrowing(self):
        resources = copy.deepcopy(self.resources)
        resources[1]["webhooks"][0]["rules"][0]["operations"] = ["UPDATE"]
        with self.assertRaisesRegex(ValueError, "Job integration"):
            validate(resources, self.queues)
        for extra in ({"cohortName": "other"}, {"preemption": {"withinClusterQueue": "Never",
                                                              "reclaimWithinCohort": "Any"}}):
            policy = copy.deepcopy(self.queues)
            next(o for o in policy if o["kind"] == "ClusterQueue")["spec"].update(extra)
            with self.assertRaises(ValueError):
                validate(self.resources, policy)

    def test_runtime_hold_owned_by_operator(self):
        cluster = object.__new__(Cluster)
        cluster.namespace = "build"
        queue = {"metadata": {"uid": "queue", "resourceVersion": "5", "name": "heavy"},
                 "spec": {"clusterQueue": "compute-heavy"}}
        cluster.get = Mock(return_value=queue)
        cluster.call = Mock(return_value=Mock(stdout=json.dumps(queue)))
        cluster.queue("hold")
        self.assertIn("--field-manager=flux-client-side-apply", cluster.call.call_args.args)
