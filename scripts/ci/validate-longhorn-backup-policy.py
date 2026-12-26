#!/usr/bin/env python3
"""Verify every Longhorn volume under kubernetes/apps/ has an explicit backup policy.

Checks kubernetes/apps/longhorn-system/backup-policy.yaml against every Longhorn
PVC, HelmRelease persistence/VCT block, CloudNativePG Cluster, and Kaniop Kanidm
manifest under kubernetes/apps/. Fails on undeclared volumes, stale policy
entries, misplaced or incomplete opt-out labels, or policy/manifest mismatches.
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
LONGHORN_SC = re.compile(r"^longhorn($|-)")
SOURCE_LABEL = "recurring-job.longhorn.io/source"
NO_BACKUP_LABEL = "recurring-job-group.longhorn.io/no-backup"
VALID_POLICIES = {"backup", "no-backup"}


def load_yaml_docs(path: Path) -> list[dict]:
    out = subprocess.run(
        ["yq", "-o=json", "-I=0", ".", str(path)],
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


def compact_subpath(parts: tuple[str, ...]) -> str:
    trimmed = list(parts)
    while len(trimmed) > 1 and trimmed[-1] in (
        "storage",
        "persistence",
        "persistentVolume",
        "volumeClaimTemplate",
        "volumeClaimTemplates",
        "spec",
    ):
        trimmed.pop()
    return ".".join(trimmed) if trimmed else "default"


def infer_namespace(doc: dict, rel: Path) -> str:
    meta_ns = (doc.get("metadata") or {}).get("namespace")
    if isinstance(meta_ns, str) and meta_ns:
        return meta_ns
    parts = rel.parts
    if len(parts) >= 3 and parts[0] == "kubernetes" and parts[1] == "apps":
        return parts[2]
    return "default"


def record_volume(
    found: dict[str, dict],
    duplicates: list[str],
    vid: str,
    rel: Path,
    labels: dict[str, str],
) -> None:
    if vid in found:
        duplicates.append(
            f"{rel}: duplicate Longhorn volume id '{vid}' (already defined in {found[vid]['file']})"
        )
        return
    found[vid] = {"file": str(rel), "labels": labels}


def discover_in_tree(
    node: object,
    *,
    ns: str,
    res_name: str,
    rel: Path,
    path: tuple[str, ...],
    found: dict[str, dict],
    duplicates: list[str],
    skip_keys: set[str] | None = None,
) -> None:
    if isinstance(node, list):
        for idx, item in enumerate(node):
            discover_in_tree(
                item,
                ns=ns,
                res_name=res_name,
                rel=rel,
                path=path + (str(idx),),
                found=found,
                duplicates=duplicates,
            )
        return
    if not isinstance(node, dict):
        return
    if node.get("enabled") is False:
        return

    # VictoriaMetrics VMSingle block inside victoria-metrics-k8s-stack HelmRelease values.
    if path and path[-1] == "vmsingle" and isinstance(node.get("spec"), dict):
        vm_spec = node["spec"]
        storage = vm_spec.get("storage")
        if isinstance(storage, dict) and storage:
            sc = get_sc(storage, "storageClassName", "storageClass")
            if is_longhorn_sc(sc, default_is_longhorn=True):
                storage_meta = vm_spec.get("storageMetadata")
                labels = normalize_labels(
                    storage_meta.get("labels") if isinstance(storage_meta, dict) else None
                )
                vid = f"{ns}/{res_name}/{compact_subpath(path)}"
                record_volume(found, duplicates, vid, rel, labels)
        return

    # VictoriaLogs / VictoriaMetrics chart persistentVolume block (uses extraLabels only).
    if path and path[-1] == "persistentVolume":
        if node.get("enabled") is True and not node.get("existingClaim"):
            sc = get_sc(node, "storageClassName", "storageClass")
            if is_longhorn_sc(sc, default_is_longhorn=True):
                vid = f"{ns}/{res_name}/{compact_subpath(path)}"
                record_volume(found, duplicates, vid, rel, normalize_labels(node.get("extraLabels")))
        return

    if isinstance(node.get("volumeClaimTemplate"), dict):
        vct = node["volumeClaimTemplate"]
        vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
        sc = get_sc(vct_spec, "storageClassName", "storageClass")
        if is_longhorn_sc(sc, default_is_longhorn=True):
            vid = f"{ns}/{res_name}/{compact_subpath(path)}" if path else f"{ns}/{res_name}"
            record_volume(found, duplicates, vid, rel, metadata_labels(vct))
        return

    if isinstance(node.get("volumeClaimTemplates"), list):
        for idx, vct in enumerate(node["volumeClaimTemplates"]):
            if not isinstance(vct, dict):
                continue
            vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
            sc = get_sc(vct_spec, "storageClassName", "storageClass")
            if is_longhorn_sc(sc, default_is_longhorn=True):
                vct_name = (vct.get("metadata") or {}).get("name") or str(idx)
                vid = f"{ns}/{res_name}/{vct_name}"
                record_volume(found, duplicates, vid, rel, metadata_labels(vct))
        return

    if "storageClass" in node or "storageClassName" in node:
        sc = get_sc(node, "storageClassName", "storageClass")
        if is_longhorn_sc(sc, default_is_longhorn=False):
            vid = f"{ns}/{res_name}/{compact_subpath(path)}" if path else f"{ns}/{res_name}"
            labels = metadata_labels(node) or normalize_labels(node.get("labels"))
            record_volume(found, duplicates, vid, rel, labels)
            return

    for key, val in node.items():
        if skip_keys and not path and key in skip_keys:
            continue
        discover_in_tree(
            val,
            ns=ns,
            res_name=res_name,
            rel=rel,
            path=path + (str(key),),
            found=found,
            duplicates=duplicates,
        )


def discover_volumes(root: Path) -> tuple[dict[str, dict], list[str]]:
    apps_dir = root / "kubernetes/apps"
    found: dict[str, dict] = {}
    duplicates: list[str] = []
    if not apps_dir.exists():
        return found, duplicates

    for path in sorted(apps_dir.rglob("*.y*ml")):
        if path.suffix not in (".yaml", ".yml") or path.stem.endswith(".sops"):
            continue
        rel = path.relative_to(root)
        if rel == POLICY_REL:
            continue

        for doc in load_yaml_docs(path):
            kind = doc.get("kind") or ""
            api = doc.get("apiVersion") or ""
            meta = doc.get("metadata") if isinstance(doc.get("metadata"), dict) else {}
            name = str(meta.get("name") or path.stem)
            ns = infer_namespace(doc, rel)
            spec = doc.get("spec") if isinstance(doc.get("spec"), dict) else {}

            if kind == "PersistentVolumeClaim":
                sc = get_sc(spec, "storageClassName")
                if is_longhorn_sc(sc, default_is_longhorn=True):
                    record_volume(found, duplicates, f"{ns}/{name}", rel, metadata_labels(doc))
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
                            record_volume(found, duplicates, f"{ns}/{name}{suffix}", rel, labels)
                continue

            if kind == "Kanidm" and api.startswith("kaniop.rs/"):
                storage = spec.get("storage")
                if isinstance(storage, dict) and isinstance(storage.get("volumeClaimTemplate"), dict):
                    vct = storage["volumeClaimTemplate"]
                    vct_spec = vct.get("spec") if isinstance(vct.get("spec"), dict) else {}
                    sc = get_sc(vct_spec, "storageClassName", "storageClass")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        record_volume(found, duplicates, f"{ns}/{name}", rel, metadata_labels(vct))
                continue

            if kind == "VMSingle" and api.startswith("operator.victoriametrics.com/"):
                storage = spec.get("storage")
                if isinstance(storage, dict) and storage:
                    sc = get_sc(storage, "storageClassName", "storageClass")
                    if is_longhorn_sc(sc, default_is_longhorn=True):
                        storage_meta = spec.get("storageMetadata")
                        labels = normalize_labels(
                            storage_meta.get("labels") if isinstance(storage_meta, dict) else None
                        )
                        record_volume(found, duplicates, f"{ns}/{name}", rel, labels)
                continue

            if kind == "HelmRelease":
                values = spec.get("values") if isinstance(spec.get("values"), dict) else {}
                skip: set[str] = set()
                pers = values.get("persistence")
                if isinstance(pers, dict):
                    skip.add("persistence")
                    if "enabled" in pers:
                        # Single-PVC Helm charts such as Grafana (uses persistence.extraPvcLabels).
                        pers_type = pers.get("type", "pvc")
                        if (
                            pers.get("enabled") is True
                            and not pers.get("existingClaim")
                            and pers_type in ("pvc", "statefulset")
                        ):
                            sc = get_sc(pers, "storageClassName", "storageClass")
                            if is_longhorn_sc(sc, default_is_longhorn=True):
                                record_volume(
                                    found,
                                    duplicates,
                                    f"{ns}/{name}",
                                    rel,
                                    normalize_labels(pers.get("extraPvcLabels")),
                                )
                    else:
                        # bjw-s app-template persistence map: type defaults to persistentVolumeClaim
                        # when omitted, and PVC labels come strictly from cfg.labels.
                        for mount_key, cfg in pers.items():
                            if not isinstance(cfg, dict) or cfg.get("enabled") is False:
                                continue
                            if cfg.get("existingClaim"):
                                continue
                            vol_type = cfg.get("type", "persistentVolumeClaim")
                            if vol_type != "persistentVolumeClaim":
                                continue
                            sc = get_sc(cfg, "storageClass", "storageClassName")
                            if is_longhorn_sc(sc, default_is_longhorn=True):
                                record_volume(
                                    found,
                                    duplicates,
                                    f"{ns}/{name}/{mount_key}",
                                    rel,
                                    normalize_labels(cfg.get("labels")),
                                )

                discover_in_tree(
                    values,
                    ns=ns,
                    res_name=name,
                    rel=rel,
                    path=(),
                    found=found,
                    duplicates=duplicates,
                    skip_keys=skip,
                )
                continue

            discover_in_tree(
                spec,
                ns=ns,
                res_name=name,
                rel=rel,
                path=(),
                found=found,
                duplicates=duplicates,
            )

    return found, duplicates


def validate(root: Path) -> tuple[list[str], int]:
    errors: list[str] = []
    policy_path = root / POLICY_REL
    if not policy_path.is_file():
        return [f"Missing Longhorn backup policy registry: {POLICY_REL}"], 0

    policy_docs = load_yaml_docs(policy_path)
    if len(policy_docs) != 1 or not isinstance(policy_docs[0].get("volumes"), dict):
        return [f"{POLICY_REL}: expected a single YAML mapping with a top-level 'volumes' map"], 0

    declared: dict[str, dict] = policy_docs[0]["volumes"]
    discovered, duplicates = discover_volumes(root)
    errors.extend(duplicates)

    for vid, entry in sorted(declared.items()):
        if not isinstance(entry, dict):
            errors.append(f"{POLICY_REL}: {vid}: expected a mapping with 'policy' and 'reason'")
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
            f"{discovered[vid]['file']}: undeclared Longhorn volume '{vid}'; "
            f"add an explicit 'backup' or 'no-backup' entry to {POLICY_REL}"
        )

    for vid in sorted(set(declared) - set(discovered)):
        errors.append(
            f"{POLICY_REL}: stale policy entry '{vid}' has no matching Longhorn volume under kubernetes/apps/; "
            "remove it and review any leftover NAS BackupVolume"
        )

    for vid in sorted(set(discovered) & set(declared)):
        entry = declared[vid]
        if not isinstance(entry, dict):
            continue
        pol = entry.get("policy")
        info = discovered[vid]
        labels = info["labels"]

        for key in (SOURCE_LABEL, NO_BACKUP_LABEL):
            if key in labels and labels[key] != "enabled":
                errors.append(
                    f"{info['file']}: {vid}: {key} must be 'enabled', got {labels[key]!r}"
                )

        has_src = labels.get(SOURCE_LABEL) == "enabled"
        has_no_bkp = labels.get(NO_BACKUP_LABEL) == "enabled"

        if has_no_bkp and not has_src:
            errors.append(
                f"{info['file']}: {vid}: sets {NO_BACKUP_LABEL}=enabled without {SOURCE_LABEL}=enabled "
                "(Longhorn ignores recurring-job labels without the source label)"
            )
            continue

        if pol == "no-backup" and not (has_src and has_no_bkp):
            errors.append(
                f"{info['file']}: {vid}: declared 'no-backup' in {POLICY_REL} "
                f"but manifest is missing {SOURCE_LABEL}=enabled and {NO_BACKUP_LABEL}=enabled"
            )
        elif pol == "backup" and has_no_bkp:
            errors.append(
                f"{info['file']}: {vid}: declared 'backup' in {POLICY_REL} "
                f"but manifest sets {NO_BACKUP_LABEL}=enabled"
            )

    return errors, len(discovered)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument("--list", action="store_true", help="Print discovered Longhorn volumes and exit")
    args = parser.parse_args()

    if args.list:
        found, duplicates = discover_volumes(args.root)
        for vid, info in sorted(found.items()):
            print(f"{vid}\t{info['file']}\t{info['labels']}")
        if duplicates:
            print("\n".join(duplicates), file=sys.stderr)
            return 1
        return 0

    errors, count = validate(args.root)
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    print(f"Longhorn backup policy OK ({count} volumes verified against {POLICY_REL}).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
