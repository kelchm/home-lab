"""Namespace-scoped in-cluster calls for the controller. No kubeconfig or subprocesses."""

import http.client
import json
import ssl
from pathlib import Path
from urllib.parse import urlencode

from . import VERSION, Error, canonical

ACCOUNT = Path("/var/run/secrets/kubernetes.io/serviceaccount")
GROUPS = {
    "jobs": "/apis/batch/v1",
    "pods": "/api/v1",
    "configmaps": "/api/v1",
    "runs": f"/apis/{VERSION}",
    "workloads": "/apis/kueue.x-k8s.io/v1beta2",
    "queues": "/apis/kueue.x-k8s.io/v1beta2",
}
RESOURCE = {"runs": "labruns", "queues": "localqueues"}


class API:
    def __init__(self):
        self.namespace = (ACCOUNT / "namespace").read_text().strip()
        self.context = ssl.create_default_context(cafile=str(ACCOUNT / "ca.crt"))

    def path(self, kind):
        return f"{GROUPS[kind]}/namespaces/{self.namespace}/{RESOURCE.get(kind, kind)}"

    def call(self, method, path, body=None, *, optional=False):
        # Read the rotating token for each request. Never include API bodies or headers in errors.
        headers = {
            "Authorization": "Bearer " + (ACCOUNT / "token").read_text().strip(),
            "Content-Type": "application/json-patch+json" if method == "PATCH" else "application/json",
        }
        conn = http.client.HTTPSConnection("kubernetes.default.svc", timeout=6, context=self.context)
        try:
            conn.request(method, path, None if body is None else canonical(body).encode(), headers)
            response = conn.getresponse()
            if optional and response.status == 404:
                return None
            if not 200 <= response.status < 300:
                raise Error(f"{method} {path} returned {response.status}")
            return json.loads(response.read())
        finally:
            conn.close()

    def get(self, kind, name):
        path = "/api/v1/nodes" if kind == "nodes" else self.path(kind)
        return self.call("GET", path + "/" + name, optional=True)

    def list(self, kind, selector=None):
        query = "?" + urlencode({"labelSelector": selector}) if selector else ""
        return self.call("GET", self.path(kind) + query)["items"]

    def create(self, obj):
        return self.call("POST", self.path({"Job": "jobs", "ConfigMap": "configmaps"}[obj["kind"]]), obj)

    def patch(self, kind, obj, path, value):
        meta = obj["metadata"]
        operations = [
            {"op": "test", "path": "/metadata/" + k, "value": meta[k]} for k in ("uid", "resourceVersion")
        ]
        operations.append({"op": "add", "path": path, "value": value})
        endpoint = self.path(kind) + "/" + meta["name"] + ("/status" if kind == "runs" else "")
        return self.call("PATCH", endpoint, operations)

    def delete(self, job):
        meta = job["metadata"]
        self.call(
            "DELETE",
            self.path("jobs") + "/" + meta["name"],
            {
                "apiVersion": "v1",
                "kind": "DeleteOptions",
                "propagationPolicy": "Foreground",
                "preconditions": {"uid": meta["uid"]},
            },
            optional=True,
        )
