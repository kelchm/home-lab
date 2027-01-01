"""Executed inside the selected runtime image, never from inside the builder."""

import hashlib
import json
import os
import stat
import subprocess
import time
from pathlib import Path

BUILD = ("tf-cuda-test", "BUILD-INFO", "build.log")


def stage(source, expected):
    """The independent controller receipt covers the private bytes we will execute."""
    if set(expected) != set(BUILD):
        raise ValueError("invalid build file list")
    for name in BUILD:
        fd = os.open(source / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, "rb") as src:
            info = os.fstat(fd)
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= 2**31:
                raise ValueError("invalid build file")
            with open(name, "xb") as out:
                remaining = info.st_size
                while remaining:
                    chunk = src.read(min(remaining, 1024 * 1024))
                    if not chunk:
                        raise ValueError("short copy")
                    out.write(chunk)
                    remaining -= len(chunk)
                if src.read(1):
                    raise ValueError("build file grew")
    if {name: checksum(name) for name in BUILD} != expected:
        raise ValueError("published artifact mismatch")
    Path("tf-cuda-test").chmod(0o500)


def checksum(name):
    if Path(name).is_symlink() or not Path(name).is_file():
        raise ValueError(f"expected regular file {name}")
    with open(name, "rb") as stream:
        h = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
        return h.hexdigest()


def check():
    role = os.environ.get("LAB_STAGE")
    if role == "check":
        hashes = json.loads(os.environ["LAB_DIGESTS"])
        stage(Path("/input"), hashes)
    else:
        hashes = {name: checksum(name) for name in BUILD}
        expected = "".join(f"{sha}  {name}\n" for name, sha in hashes.items())
        if Path("SHA256SUMS").read_text() != expected:
            raise ValueError("artifact manifest mismatch")
    revision = os.environ["LAB_REVISION"]
    if f"tf_commit={revision}" not in Path("BUILD-INFO").read_text().splitlines():
        raise ValueError("wrong TensorFold revision")
    if role != "publish":
        smoke(revision)
        hashes["smoke.log"] = checksum("smoke.log")
    if time.time() >= int(os.environ["LAB_END"]):
        raise ValueError("window closed before publication")
    result = {"job": os.environ["JOB_UID"], "attempt": os.environ["POD_UID"], "request": os.environ["LAB_REQUEST"],
              "files": hashes}
    payload = json.dumps(result, sort_keys=True, separators=(",", ":"))
    Path("receipt.tmp").write_text(payload)
    os.replace("receipt.tmp", "receipt.json")
    Path("/dev/termination-log").write_text(payload)
    print(payload)


def smoke(revision):
    seconds = min(120, int(os.environ["LAB_END"]) - int(time.time()))
    if seconds <= 0:
        raise ValueError("window closed before smoke test")
    # Never fall back to the image's own installed TensorFold binary.
    with open("smoke.log", "xb") as log:
        subprocess.run(["./tf-cuda-test", "smoke"], stdout=log, stderr=subprocess.STDOUT,
                       timeout=seconds, check=True)
    lines = Path("smoke.log").read_text().splitlines()
    if os.environ["LAB_RECIPE"] == "fixture":
        passed = lines == [f"FIXTURE {revision}"]
    else:
        passed = any(line.startswith("PASS launches: fill, fill, axpy") for line in lines)
    if not passed or any(line.startswith("FAIL ") for line in lines):
        raise ValueError("missing or failing smoke result")


if __name__ == "__main__":
    os.chdir("/out")
    check()
