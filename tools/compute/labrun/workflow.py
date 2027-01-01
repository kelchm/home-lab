"""Shared API contract. Only immutable input selects a recipe, files or placement."""

from dataclasses import asdict

from . import BUILD_FILES, CUDA, FILES, PREFIX, VERSION, Error, Request, canonical
from .state import TERMINAL, receipt

RESOURCE = "labruns.compute.home.kelch.io"
KIND = "LabRun"
PARENT = PREFIX + "parent"
STAGE = PREFIX + "stage"
PLAN = PREFIX + "plan"
FINISHED = TERMINAL | {"expired"}


def profile(req):
    return "spark1-v1" if req.recipe == CUDA else "fixture-v1"


def manifest(req, actor, *, goal="Check", depends=(), hold=False):
    return {
        "apiVersion": VERSION,
        "kind": KIND,
        "metadata": {"name": req.id},
        "spec": {
            "request": asdict(req),
            "profile": profile(req),
            "goal": goal,
            "dependsOn": list(depends),
            "submittedBy": actor,
            "actor": actor,
            "intent": "Hold" if hold else "Run",
            "priority": req.priority,
        },
    }


def inputs(run):
    spec = run["spec"]
    req = Request.parse(spec["request"])
    if (
        req.id != run["metadata"]["name"]
        or spec["profile"] != profile(req)
        or spec["goal"] not in ("Build", "Check")
    ):
        raise Error("inconsistent run identity or profile")
    return req


def verify(run):
    """Check both receipts even after the Job and pod have gone."""
    status = run.get("status", {})
    req = inputs(run)
    if status.get("phase") != "succeeded" or not status.get("completedAt"):
        raise Error("run has no completed result")
    artifact = status.get("artifact", {})
    receipt(canonical(artifact), req, artifact.get("job"), expected_files=BUILD_FILES)
    build_only = run["spec"]["goal"] == "Build"
    result = receipt(
        canonical(status.get("result")),
        req,
        status.get("jobUID"),
        status.get("podUID"),
        expected_files=BUILD_FILES if build_only else FILES,
    )
    if (
        not status.get("podUID")
        or not status.get("node")
        or not status.get("nodeUID")
        or (build_only and result != artifact)
        or (not build_only and (result["job"] == artifact["job"] or result["attempt"] == artifact["attempt"]))
        or any(result["files"][name] != artifact["files"][name] for name in BUILD_FILES)
    ):
        raise Error("result does not match the published build")
    return result


def public_status(run):
    """Use the pilot response shape and expose run identity separately from child identities."""
    spec, meta, state = run["spec"], run["metadata"], run.get("status", {})
    # Older admission schemas could accept non-printable Unicode. A rejected
    # request must remain inspectable and never break the rest of the list.
    request = spec["request"]
    try:
        inputs(run)
    except Error:
        request = {**request, "reason": "[invalid request]"}
    out = {
        "apiVersion": VERSION,
        "uid": meta["uid"],
        "request": request,
        "queue": "heavy",
        "submittedAt": meta["creationTimestamp"],
        "phase": state.get("phase", "pending"),
        "reason": state.get("reason", ""),
        "generation": meta["generation"],
        "observedGeneration": state.get("observedGeneration", 0),
        "history": state.get("history", []),
    }
    out.update(
        {
            key: spec[key]
            for key in ("profile", "goal", "dependsOn", "priority", "intent", "submittedBy", "actor")
        }
    )
    out.update(
        {
            key: state.get(key)
            for key in (
                "startedAt",
                "completedAt",
                "node",
                "nodeUID",
                "stage",
                "jobUID",
                "podUID",
                "artifact",
                "result",
                "plan",
            )
        }
    )
    if out["phase"] == "succeeded":
        try:
            verify(run)
        except Error as exc:
            out.update(phase="unverified", reason=str(exc), result=None)
    return out
