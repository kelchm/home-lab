"""Versioned requests and observations for the detached compute pilot."""

import hashlib
import json
import re
from dataclasses import asdict, dataclass
from datetime import UTC, datetime

VERSION = "compute.home.kelch.io/v1alpha1"
PREFIX = "compute.home.kelch.io/"
ID = PREFIX + "run"
REQUEST = PREFIX + "request"
RESULT = PREFIX + "result"
FIXTURE = "fixture"
CUDA = "tensorfold-smoke"
BUILD_FILES = ("BUILD-INFO", "tf-cuda-test", "build.log")
FILES = (*BUILD_FILES, "smoke.log")
SHA = re.compile(r"[0-9a-f]{64}")


class Error(Exception):
    """A failed operation the caller should report without a traceback."""


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False)


def digest(value):
    return hashlib.sha256(canonical(value).encode()).hexdigest()


def timestamp(value):
    """Use UTC seconds, including in the worker's independent deadline check."""
    if not isinstance(value, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", value):
        raise Error("expiresAt must use UTC YYYY-MM-DDTHH:MM:SSZ")
    try:
        return int(datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=UTC).timestamp())
    except (ValueError, TypeError) as exc:
        raise Error("expected a UTC timestamp such as 2027-01-01T15:00:00Z") from exc


def identifier(value):
    if not isinstance(value, str) or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?", value):
        raise Error("expected a lower-case DNS label of up to 40 characters")
    return value


@dataclass(frozen=True)
class Request:
    """The client supplies the ID before sending anything, including on a retry."""
    apiVersion: str
    id: str
    project: str
    owner: str
    reason: str
    recipe: str
    revision: str
    expiresAt: str
    priority: str = "normal"

    @classmethod
    def parse(cls, value):
        try:
            req = cls(**value)
        except TypeError as exc:
            raise Error("invalid request fields, see examples/") from exc
        if req.apiVersion != VERSION:
            raise Error(f"expected apiVersion {VERSION}")
        for field in (req.id, req.owner, req.project):
            identifier(field)
        if (not isinstance(req.reason, str) or not req.reason.isprintable()
                or not req.reason.strip() or len(req.reason) > 120):
            raise Error("reason must be 1–120 printable characters")
        if req.recipe not in (FIXTURE, CUDA):
            raise Error("unknown recipe")
        if not isinstance(req.revision, str) or not re.fullmatch(r"[a-f0-9]{40}", req.revision):
            raise Error("revision must be a full lowercase Git commit SHA")
        if req.priority not in ("background", "normal", "interactive"):
            raise Error("invalid priority")
        timestamp(req.expiresAt)
        return req

    @property
    def name(self):
        return "lab-" + self.id

    @property
    def fingerprint(self):
        return digest(asdict(self))
