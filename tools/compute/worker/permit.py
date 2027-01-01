"""Read-only start gate. Only this init container receives a projected API token."""

import http.client
import json
import os
import ssl
import time
from pathlib import Path

mount = Path("/permit")
env = os.environ


def allowed(run):
    meta, status = run["metadata"], run.get("status", {})
    if meta["uid"] != env["RUN_UID"] or meta.get("deletionTimestamp") or run["spec"]["intent"] == "Cancel":
        raise SystemExit("run withdrawn or replaced")
    if status.get("completedAt") or status.get("phase") in ("stopping", "canceling", "holding", "held"):
        raise SystemExit("run stopped")
    if status.get("podUID") and status["podUID"] != env["POD_UID"]:
        raise SystemExit("different attempt authorized")
    return (
        status.get("stage") == env["STAGE"]
        and status.get("jobUID") == env["JOB_UID"]
        and status.get("podUID") == env["POD_UID"]
        and status.get("node") == env["NODE_NAME"]
        and status.get("phase") in ("starting", "building", "testing")
    )


def main():
    deadline = min(time.time() + 120, int(env["LAB_END"]))
    context = ssl.create_default_context(cafile=str(mount / "ca.crt"))
    while time.time() < deadline:
        conn = http.client.HTTPSConnection("kubernetes.default.svc", timeout=4, context=context)
        try:
            conn.request(
                "GET", env["RUN_PATH"], headers={"Authorization": "Bearer " + (mount / "token").read_text()}
            )
            response = conn.getresponse()
            if response.status == 200:
                if allowed(json.loads(response.read())) and time.time() < deadline:
                    return
            elif response.status < 500 and response.status != 429:
                raise SystemExit("run authorization unavailable")
        except (OSError, http.client.HTTPException):
            pass
        finally:
            conn.close()
        time.sleep(1)
    # The controller may issue a replacement only if it never recorded a grant.
    raise SystemExit(75)


if __name__ == "__main__":
    main()
