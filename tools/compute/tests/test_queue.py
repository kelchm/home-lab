"""Exercise admission invariants without downloading Helm charts in the unit tests."""

import copy
import json
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from queue_policy import CONTROLLER, POLICY, manifest, validate, yaml_documents


class QueueTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        values = manifest(CONTROLLER / "helmrelease.yaml")["spec"]["values"]
        config = values["managerConfig"]["structuredOverrides"]
        ns = config["managedJobsNamespaceSelector"]
        template = {"namespaceSelector": ns, "objectSelector": values["integrationWebhooks"]["objectSelector"],
                        "failurePolicy": "Fail", "rules": [{"apiGroups": ["batch"], "resources": ["jobs"]}]}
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
