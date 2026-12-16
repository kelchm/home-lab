#!/usr/bin/env python3
"""Shared input scope and artifact verification for the Fluent Bit 64K image workflow."""

import argparse
import json
import re
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
IMAGE_DIR = Path("kubernetes/apps/observability/fluent-bit/image")
UPSTREAM_ENV = IMAGE_DIR / "upstream.env"
# Only source/build inputs trigger automatic publication or invalidate promotion.
# Workflow/qualification changes can be republished deliberately via workflow_dispatch.
PUBLISH_INPUTS = (
    str(UPSTREAM_ENV),
    str(IMAGE_DIR / "fetch-source.sh"),
)
# PR qualification is intentionally broader than automatic publication.
INPUTS = (
    ".github/workflows/fluent-bit-image.yaml",
    ".github/workflows/repository-validation.yaml",
    ".renovaterc.json5",
    ".mise.toml",
    ".shellcheckrc",
    *PUBLISH_INPUTS,
    str(IMAGE_DIR),
    "kubernetes/apps/observability/fluent-bit/app/config",
    "scripts/ci/fluent-bit-inputs.py",
    "scripts/ci/fluent-bit-promote.sh",
    "scripts/ci/test-fluent-bit-image.py",
    "scripts/ci/test-renovate-fluent-bit.mjs",
)

REQUIRED_BUILD_FLAGS = {
    "FLB_HAVE_LUAJIT",
    "FLB_HAVE_TLS",
    "FLB_HAVE_HTTP_SERVER",
    "FLB_HAVE_IN_STORAGE_BACKLOG",
    "FLB_HAVE_PARSER",
}
FORBIDDEN_BUILD_FLAGS = {
    "FLB_HAVE_JEMALLOC",
    "JEMALLOC_MANGLE",
}
REQUIRED_MARKERS = {
    "fb-qualify-plain-probe",
    "fb-qualify-json-probe",
    "fb-qualify-unifi-probe",
    "fb-qualify-cef-probe",
    "fb-qualify-talos-probe",
    "cef.device_product",
}
REQUIRED_STREAMS = {
    "service.name,k8s.namespace.name,k8s.pod.name,k8s.container.name,k8s.node.name",
    "service.name,cef.device_product,cef.device_event_class_id",
    "service.name,k8s.node.name",
}


def relevant(path, publish=False):
    paths = PUBLISH_INPUTS if publish else INPUTS
    return any(path == item or path.startswith(item + "/") for item in paths)


def changed(base, head, publish=False):
    # --no-renames includes both old and new paths for a rename across scope.
    result = subprocess.run(
        ["git", "-C", str(ROOT), "diff", "--no-renames", "--name-only", "-z", base, head, "--"],
        check=True,
        capture_output=True,
    )
    return any(relevant(path, publish) for path in result.stdout.decode().split("\0") if path)


def expected(text):
    versions = re.findall(r"^FLUENT_BIT_VERSION=(v(\d+\.\d+\.\d+))$", text, re.M)
    commits = re.findall(r"^FLUENT_BIT_COMMIT=([a-f0-9]{40})$", text, re.M)
    if len(versions) != 1:
        raise ValueError("one exact FLUENT_BIT_VERSION=vX.Y.Z pin is required")
    if len(commits) != 1:
        raise ValueError("one exact 40-char lowercase hex FLUENT_BIT_COMMIT pin is required")
    return {
        "version": versions[0][0],
        "release": versions[0][1],
        "commit": commits[0],
    }


def parse_build_flags(text):
    match = re.search(r"Build Flags\s*=\s*(.+)", text)
    if not match:
        raise ValueError("missing Build Flags line in fluent-bit -h output")
    return set(match.group(1).split())


def verify_artifact(expect, report, arch):
    inspect_data = json.loads((report / "inspect.json").read_text())[0]
    if inspect_data.get("Os") != "linux" or inspect_data.get("Architecture") != arch:
        raise ValueError(
            f"image platform mismatch: got {inspect_data.get('Os')}/{inspect_data.get('Architecture')}, expected linux/{arch}"
        )

    version_lines = [line.strip() for line in (report / "version.txt").read_text().splitlines()]
    want_version = f"Fluent Bit {expect['version']}"
    if want_version not in version_lines:
        raise ValueError(f"version mismatch: expected exact line {want_version!r}, got {version_lines!r}")

    flags = parse_build_flags((report / "build-flags.txt").read_text())
    forbidden = sorted(flags & FORBIDDEN_BUILD_FLAGS)
    if forbidden:
        raise ValueError(f"forbidden jemalloc build flags present (breaks 64K arm64 kernels): {', '.join(forbidden)}")
    missing = sorted(REQUIRED_BUILD_FLAGS - flags)
    if missing:
        raise ValueError(f"missing required build flags: {', '.join(missing)}")

    stats = json.loads((report / "sink-stats.json").read_text())
    seen_markers = set(stats.get("markers", {}).keys())
    missing_markers = sorted(REQUIRED_MARKERS - seen_markers)
    if missing_markers:
        raise ValueError(f"missing OTLP smoke markers: {', '.join(missing_markers)}")
    seen_streams = set(stats.get("streams", {}).keys())
    missing_streams = sorted(REQUIRED_STREAMS - seen_streams)
    if missing_streams:
        raise ValueError(f"missing OTLP stream pipelines: {', '.join(missing_streams)}")

    return {
        "arch": arch,
        "commit": expect["commit"],
        "jemalloc_enabled": False,
        "markers": sorted(seen_markers),
        "release": expect["release"],
        "total_posts": stats.get("total_posts", 0),
        "version": expect["version"],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    scope = sub.add_parser("scope")
    scope.add_argument("base")
    scope.add_argument("head")
    scope.add_argument("--publish", action="store_true")
    paths = sub.add_parser("paths")
    paths.add_argument("--publish", action="store_true")
    sub.add_parser("expected")
    artifact = sub.add_parser("verify")
    artifact.add_argument("report", type=Path)
    artifact.add_argument("--arch", required=True, choices=("amd64", "arm64"))
    args = parser.parse_args()

    if args.command == "paths":
        print("\n".join(PUBLISH_INPUTS if args.publish else INPUTS))
    elif args.command == "scope":
        # Missing history (including a branch-creation push) selects qualification.
        try:
            selected = changed(args.base, args.head, args.publish)
        except subprocess.CalledProcessError:
            selected = True
        print(str(selected).lower())
    else:
        expect = expected((ROOT / UPSTREAM_ENV).read_text())
        if args.command == "expected":
            print("\n".join(f"{key}={value}" for key, value in expect.items()))
        else:
            print(json.dumps(verify_artifact(expect, args.report, args.arch), indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
