#!/usr/bin/env python3
"""Verify every rendered Longhorn volume has an explicit backup policy.

Renders the cluster via `flate build all --path kubernetes/flux/cluster` (or
reads pre-rendered YAML from `--manifests`) and checks every Longhorn-backed
PersistentVolumeClaim, StatefulSet volumeClaimTemplate, CloudNativePG Cluster,
Kaniop Kanidm, and VictoriaMetrics/VictoriaLogs operator CR against
kubernetes/apps/longhorn-system/backup-policy.yaml. Fails closed if any other
rendered kind declares Longhorn storage or a volumeClaimTemplate.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
POLICY_REL = Path("kubernetes/apps/longhorn-system/backup-policy.yaml")
FLUX_CLUSTER_REL = Path("kubernetes/flux/cluster")
LONGHORN_SC = re.compile(r"^longhorn($|-)")
RECURRING_JOB_PREFIX = "recurring-job.longhorn.io/"
RECURRING_GROUP_PREFIX = "recurring-job-group.longhorn.io/"
SOURCE_LABEL = "recurring-job.longhorn.io/source"
DEFAULT_GROUP_LABEL = "recurring-job-group.longhorn.io/default"
NO_BACKUP_LABEL = "recurring-job-group.longhorn.io/no-backup"
VALID_POLICIES = {"backup", "no-backup"}
SAFETY_NET_SKIP_KINDS = {
    "CustomResourceDefinition",
    "HelmRelease",
    "Kustomization",
    "PersistentVolume",
    "StorageClass",
}


def parse_yaml_stream(yaml_text: str) -> list[dict]:
    if not yaml_text.strip():
        return []
    out = subprocess.run(
        ["yq", "-o=json", "-I=0", "."],
        input=yaml_text,
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    docs: list[dict] = []
    for line in out.splitlines():
        stripped = line.strip()
        if not stripped or stripped == "null":
            continue
        parsed = json.loads(stripped)
        if isinstance(parsed, dict):
            docs.append(parsed)
    return docs


def load_yaml_file(path: Path) -> list[dict]:
    return parse_yaml_stream(path.read_text())


def render_cluster_manifests(root: Path) -> list[dict]:
    cluster_path = root / FLUX_CLUSTER_REL
    proc = subprocess.run(
        ["flate", "build", "all", "--path", str(cluster_path), "--no-progress"],
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        raise RuntimeError(
            f"flate build all failed (exit {proc.returncode}): {proc.stderr.strip()}"
        )
    docs = parse_yaml_stream(proc.stdout)
    if not docs:
        raise RuntimeError(f"flate build all produced no manifests from {cluster_path}")
    return docs


def expand_lists(docs: list[dict]) -> list[dict]:
    expanded: list[dict] = []
    for doc in docs:
        kind = doc.get("kind") or ""
        items = doc.get("items")
        if (kind == "List" or kind.endswith("List")) and isinstance(items, list):
            nested = [item for item in items if isinstance(item, dict)]
            expanded.extend(expand_lists(nested))
        else:
            expanded.append(doc)
    return expanded


def get_sc(mapping: dict, *keys: str) -> object:
    """Return the first present storageClass field, preserving explicit ''."""
    for key in keys:
        if key in mapping:
            return mapping[key]
    return None


def is_longhorn_sc(value: object, *, default_is_longhorn: bool) -> bool:
    if value is None:
        return default_is_longhorn
    # Explicit storageClassName: "" disables default StorageClass assignment in Kubernetes.
    if value == "":
        return False
    return isinstance(value, str) and bool(LONGHORN_SC.match(value))


def normalize_labels(raw: object) -> dict[str, str]:
    if not isinstance(raw, dict):
        return {}
    return {str(k): str(v) for k, v in raw.items()}


def metadata_labels(node: object) -> dict[str, str]:
    if not isinstance(node, dict):
        return {}
    meta = node.get("metadata")
    return normalize_labels(meta.get("labels") if isinstance(meta, dict) else None)


def record_volume(
    found: dict[str, dict],
    errors: list[str],
    vid: str,
    source: str,
    labels: dict[str, str],
) -> None:
    if vid in found:
        errors.append(
            f"{source}: duplicate Longhorn volume id '{vid}' (already defined by {found[vid]['source']})"
        )
        return
    found[vid] = {"source": source, "labels": labels}


def has_unhandled_longhorn_storage(node: object) -> bool:
    if isinstance(node, list):
        return any(has_unhandled_longhorn_storage(item) for item in node)
    if not isinstance(node, dict):
        return False
    vct = node.get("volumeClaimTemplate")
    if isinstance(vct, dict) and vct:
        vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
        sc = get_sc(vct_spec, "storageClassName", "storageClass")
        if is_longhorn_sc(sc, default_is_longhorn=True):
            return True
    vcts = node.get("volumeClaimTemplates")
    if isinstance(vcts, list):
        for item in vcts:
            if isinstance(item, dict):
                vct_spec = item.get("spec") if isinstance(item.get("spec"), dict) else {}
                sc = get_sc(vct_spec, "storageClassName", "storageClass")
                if is_longhorn_sc(sc, default_is_longhorn=True):
                    return True
    for key in ("storageClassName", "storageClass"):
        if key in node and is_longhorn_sc(node[key], default_is_longhorn=False):
            return True
    return any(has_unhandled_longhorn_storage(val) for val in node.values())


def discover_volumes(docs: list[dict]) -> tuple[dict[str, dict], list[str]]:
    found: dict[str, dict] = {}
    errors: list[str] = []

    for doc in expand_lists(docs):
        kind = doc.get("kind") or ""
        api = doc.get("apiVersion") or ""
        meta = doc.get("metadata") if isinstance(doc.get("metadata"), dict) else {}
        name = str(meta.get("name") or "")
        ns = str(meta.get("namespace") or "default")
        spec = doc.get("spec") if isinstance(doc.get("spec"), dict) else {}
        source = f"{kind} {ns}/{name}"

        if kind == "PersistentVolumeClaim":
            sc = get_sc(spec, "storageClassName")
            if is_longhorn_sc(sc, default_is_longhorn=True):
                record_volume(found, errors, f"{ns}/{name}", source, metadata_labels(doc))
            continue

        if kind == "StatefulSet":
            vcts = spec.get("volumeClaimTemplates")
            if isinstance(vcts, list):
                for idx, vct in enumerate(vcts):
                    if not isinstance(vct, dict):
                        continue
                    vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
                    sc = get_sc(vct_spec, "storageClassName")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        vct_name = (vct.get("metadata") or {}).get("name") or str(idx)
                        record_volume(
                            found,
                            errors,
                            f"{ns}/{name}/{vct_name}",
                            source,
                            metadata_labels(vct),
                        )
            # Still fail closed if the pod template uses a Longhorn ephemeral VCT.
            pod_spec = ((spec.get("template") or {}).get("spec")) if isinstance(spec.get("template"), dict) else None
            if has_unhandled_longhorn_storage(pod_spec):
                errors.append(
                    f"{source}: pod template declares unsupported Longhorn storage; "
                    "add explicit support to scripts/ci/validate-longhorn-backup-policy.py"
                )
            continue

        if kind == "Cluster" and api.startswith("postgresql.cnpg.io/"):
            inherited = spec.get("inheritedMetadata")
            labels = normalize_labels(
                inherited.get("labels") if isinstance(inherited, dict) else None
            )
            for field, suffix in (("storage", ""), ("walStorage", "/wal")):
                block = spec.get(field)
                if isinstance(block, dict):
                    sc = get_sc(block, "storageClass")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        record_volume(found, errors, f"{ns}/{name}{suffix}", source, labels)
            tablespaces = spec.get("tablespaces")
            if isinstance(tablespaces, list):
                for idx, ts in enumerate(tablespaces):
                    if not isinstance(ts, dict) or not isinstance(ts.get("storage"), dict):
                        continue
                    ts_name = str(ts.get("name") or idx)
                    sc = get_sc(ts["storage"], "storageClass")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        record_volume(
                            found,
                            errors,
                            f"{ns}/{name}/tablespace/{ts_name}",
                            source,
                            labels,
                        )
            continue

        if kind == "Kanidm" and api.startswith("kaniop.rs/"):
            storage = spec.get("storage")
            if isinstance(storage, dict) and isinstance(storage.get("volumeClaimTemplate"), dict):
                vct = storage["volumeClaimTemplate"]
                vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
                sc = get_sc(vct_spec, "storageClassName")
                if is_longhorn_sc(sc, default_is_longhorn=True):
                    record_volume(found, errors, f"{ns}/{name}", source, metadata_labels(vct))
            continue

        if api.startswith("operator.victoriametrics.com/"):
            if kind in ("VMSingle", "VLSingle"):
                storage = spec.get("storage")
                if isinstance(storage, dict) and storage:
                    sc = get_sc(storage, "storageClassName")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        storage_meta = spec.get("storageMetadata")
                        labels = normalize_labels(
                            storage_meta.get("labels") if isinstance(storage_meta, dict) else None
                        )
                        record_volume(
                            found, errors, f"{ns}/{kind.lower()}/{name}", source, labels
                        )
                continue

            if kind in ("VMAlertmanager", "VMAgent"):
                storage = spec.get("storage")
                if isinstance(storage, dict) and isinstance(storage.get("volumeClaimTemplate"), dict):
                    vct = storage["volumeClaimTemplate"]
                    vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
                    sc = get_sc(vct_spec, "storageClassName")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        record_volume(
                            found,
                            errors,
                            f"{ns}/{kind.lower()}/{name}",
                            source,
                            metadata_labels(vct),
                        )
                continue

            if kind == "VMCluster":
                vmstorage = spec.get("vmstorage")
                storage = vmstorage.get("storage") if isinstance(vmstorage, dict) else None
                if isinstance(storage, dict) and isinstance(storage.get("volumeClaimTemplate"), dict):
                    vct = storage["volumeClaimTemplate"]
                    vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
                    sc = get_sc(vct_spec, "storageClassName")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        record_volume(
                            found,
                            errors,
                            f"{ns}/vmcluster/{name}",
                            source,
                            metadata_labels(vct),
                        )
                continue

        if kind not in SAFETY_NET_SKIP_KINDS and has_unhandled_longhorn_storage(spec):
            errors.append(
                f"{source} ({api}): unsupported rendered resource declares Longhorn storage; "
                "add explicit support to scripts/ci/validate-longhorn-backup-policy.py"
            )

    return found, errors


def validate_recurring_job_labels(
    vid: str, source: str, policy: str, labels: dict[str, str]
) -> list[str]:
    errors: list[str] = []
    rj_labels = {
        k: v
        for k, v in labels.items()
        if k.startswith((RECURRING_JOB_PREFIX, RECURRING_GROUP_PREFIX))
    }

    bad_values = [
        (k, v) for k, v in sorted(rj_labels.items()) if v != "enabled"
    ]
    for key, val in bad_values:
        errors.append(f"{source}: {vid}: {key} must be 'enabled', got {val!r}")
    if bad_values:
        return errors

    selectors = set(rj_labels) - {SOURCE_LABEL}
    has_src = SOURCE_LABEL in rj_labels

    if selectors and not has_src:
        errors.append(
            f"{source}: {vid}: sets recurring-job selectors {sorted(selectors)} without "
            f"{SOURCE_LABEL}=enabled (Longhorn ignores recurring-job labels without the source label)"
        )
        return errors

    if policy == "no-backup":
        expected = {SOURCE_LABEL, NO_BACKUP_LABEL}
        if set(rj_labels) != expected:
            extra = sorted(set(rj_labels) - expected)
            missing = sorted(expected - set(rj_labels))
            parts = []
            if missing:
                parts.append(f"missing {missing}")
            if extra:
                parts.append(f"contradictory selectors {extra}")
            errors.append(
                f"{source}: {vid}: declared 'no-backup' in {POLICY_REL} ({', '.join(parts)})"
            )
    elif policy == "backup":
        if NO_BACKUP_LABEL in rj_labels:
            errors.append(
                f"{source}: {vid}: declared 'backup' in {POLICY_REL} "
                f"but manifest sets {NO_BACKUP_LABEL}=enabled"
            )
        elif selectors and DEFAULT_GROUP_LABEL not in selectors:
            errors.append(
                f"{source}: {vid}: declared 'backup' in {POLICY_REL} but recurring-job "
                f"selectors {sorted(selectors)} omit {DEFAULT_GROUP_LABEL}=enabled "
                "(Longhorn does not auto-add 'default' when other recurring-job labels exist)"
            )

    return errors


def validate_docs(policy_path: Path, docs: list[dict]) -> tuple[list[str], int]:
    errors: list[str] = []
    if not policy_path.is_file():
        return [f"Missing Longhorn backup policy registry: {policy_path}"], 0

    policy_docs = load_yaml_file(policy_path)
    if len(policy_docs) != 1 or not isinstance(policy_docs[0].get("volumes"), dict):
        return [
            f"{POLICY_REL}: expected a single YAML mapping with a top-level 'volumes' map"
        ], 0

    declared: dict[str, dict] = policy_docs[0]["volumes"]
    discovered, discovery_errors = discover_volumes(docs)
    errors.extend(discovery_errors)

    for vid, entry in sorted(declared.items()):
        if not isinstance(entry, dict):
            errors.append(
                f"{POLICY_REL}: {vid}: expected a mapping with 'policy' and 'reason'"
            )
            continue
        pol = entry.get("policy")
        reason = entry.get("reason")
        if pol not in VALID_POLICIES:
            errors.append(
                f"{POLICY_REL}: {vid}: policy must be one of {sorted(VALID_POLICIES)}, got {pol!r}"
            )
        if not isinstance(reason, str) or not reason.strip():
            errors.append(f"{POLICY_REL}: {vid}: non-empty 'reason' is required")

    for vid in sorted(set(discovered) - set(declared)):
        errors.append(
            f"{discovered[vid]['source']}: undeclared Longhorn volume '{vid}'; "
            f"add an explicit 'backup' or 'no-backup' entry to {POLICY_REL}"
        )

    for vid in sorted(set(declared) - set(discovered)):
        errors.append(
            f"{POLICY_REL}: stale policy entry '{vid}' has no matching rendered Longhorn volume; "
            "remove it and review any leftover NAS BackupVolume"
        )

    for vid in sorted(set(discovered) & set(declared)):
        entry = declared[vid]
        if not isinstance(entry, dict):
            continue
        pol = entry.get("policy")
        if pol not in VALID_POLICIES:
            continue
        info = discovered[vid]
        errors.extend(
            validate_recurring_job_labels(vid, info["source"], pol, info["labels"])
        )

    return errors, len(discovered)


def validate(root: Path, manifests: Path | None = None) -> tuple[list[str], int]:
    policy_path = root / POLICY_REL
    if manifests is not None:
        docs = parse_yaml_stream(sys.stdin.read()) if str(manifests) == "-" else load_yaml_file(manifests)
    else:
        docs = render_cluster_manifests(root)
    return validate_docs(policy_path, docs)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument(
        "--manifests",
        type=Path,
        help="Read pre-rendered multi-document YAML instead of invoking flate ('-' for stdin)",
    )
    parser.add_argument(
        "--list",
        action="store_true",
        help="Print discovered rendered Longhorn volumes and exit",
    )
    args = parser.parse_args()

    try:
        docs = (
            (parse_yaml_stream(sys.stdin.read()) if str(args.manifests) == "-" else load_yaml_file(args.manifests))
            if args.manifests is not None
            else render_cluster_manifests(args.root)
        )
    except Exception as exc:
        print(str(exc), file=sys.stderr)
        return 1

    if args.list:
        found, errors = discover_volumes(docs)
        for vid, info in sorted(found.items()):
            print(f"{vid}\t{info['source']}\t{info['labels']}")
        if errors:
            print("\n".join(errors), file=sys.stderr)
            return 1
        return 0

    errors, count = validate_docs(args.root / POLICY_REL, docs)
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    print(f"Longhorn backup policy OK ({count} rendered volumes verified against {POLICY_REL}).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
