#!/usr/bin/env python3
"""Offline unit and mutation regression tests for validate-longhorn-backup-policy.py."""

from __future__ import annotations

import importlib.util
from pathlib import Path
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location(
    "validate_longhorn_backup_policy",
    ROOT / "scripts/ci/validate-longhorn-backup-policy.py",
)
MOD = importlib.util.module_from_spec(SPEC)
assert SPEC and SPEC.loader
SPEC.loader.exec_module(MOD)


BASE_POLICY = """---
volumes:
  app/pvc-default-sc:
    policy: backup
    reason: Implicit default StorageClass is longhorn
  app/pvc-source-only:
    policy: backup
    reason: Re-enabled backup keeping source=enabled
  app/pvc-explicit-default:
    policy: backup
    reason: Explicit default recurring-job group
  app/pvc-3replica:
    policy: no-backup
    reason: Longhorn-3replica class opted out
  app/sts/data:
    policy: no-backup
    reason: StatefulSet VCT opted out
  app/db:
    policy: backup
    reason: CNPG cluster primary data
  app/db/wal:
    policy: backup
    reason: CNPG cluster WAL volume
  app/db/tablespace/extra:
    policy: backup
    reason: CNPG cluster tablespace volume
  identity/kanidm:
    policy: backup
    reason: Kanidm Kaniop VCT
  obs/vmsingle/metrics:
    policy: no-backup
    reason: VMSingle ephemeral metrics omitting storageClassName
  obs/vlsingle/logs:
    policy: no-backup
    reason: VLSingle ephemeral logs
  obs/vmalertmanager/am:
    policy: backup
    reason: VMAlertmanager VCT
  obs/vmcluster/cluster:
    policy: backup
    reason: VMCluster vmstorage VCT
"""

BASE_MANIFESTS = """---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-default-sc
  namespace: app
spec:
  accessModes: [ReadWriteOnce]
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-source-only
  namespace: app
  labels:
    recurring-job.longhorn.io/source: enabled
spec:
  storageClassName: longhorn
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-explicit-default
  namespace: app
  labels:
    recurring-job.longhorn.io/source: enabled
    recurring-job-group.longhorn.io/default: enabled
spec:
  storageClassName: longhorn
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-3replica
  namespace: app
  labels:
    recurring-job.longhorn.io/source: enabled
    recurring-job-group.longhorn.io/no-backup: enabled
spec:
  storageClassName: longhorn-3replica
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: static-empty-sc
  namespace: app
spec:
  storageClassName: ""
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: nfs-share
  namespace: app
spec:
  storageClassName: nfs-media-static
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: sts
  namespace: app
spec:
  volumeClaimTemplates:
    - metadata:
        name: data
        labels:
          recurring-job.longhorn.io/source: enabled
          recurring-job-group.longhorn.io/no-backup: enabled
      spec:
        accessModes: [ReadWriteOnce]
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: db
  namespace: app
spec:
  storage:
    storageClass: longhorn
  walStorage:
    storageClass: longhorn-3replica
  tablespaces:
    - name: extra
      storage:
        size: 5Gi
---
apiVersion: kaniop.rs/v1beta1
kind: Kanidm
metadata:
  name: kanidm
  namespace: identity
spec:
  storage:
    volumeClaimTemplate:
      spec:
        storageClassName: longhorn
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMSingle
metadata:
  name: metrics
  namespace: obs
spec:
  storageMetadata:
    labels:
      recurring-job.longhorn.io/source: enabled
      recurring-job-group.longhorn.io/no-backup: enabled
  storage:
    resources:
      requests:
        storage: 10Gi
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VLSingle
metadata:
  name: logs
  namespace: obs
spec:
  storageMetadata:
    labels:
      recurring-job.longhorn.io/source: enabled
      recurring-job-group.longhorn.io/no-backup: enabled
  storage:
    resources:
      requests:
        storage: 10Gi
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMAlertmanager
metadata:
  name: am
  namespace: obs
spec:
  storage:
    volumeClaimTemplate:
      spec:
        storageClassName: longhorn
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMCluster
metadata:
  name: cluster
  namespace: obs
spec:
  vmstorage:
    storage:
      volumeClaimTemplate:
        spec:
          storageClassName: longhorn
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: longhorn-3replica
provisioner: driver.longhorn.io
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: ignored-source-hr
  namespace: app
spec:
  values:
    persistence:
      config:
        storageClass: longhorn
"""


def run_fixture(policy: str, manifests: str) -> tuple[list[str], int]:
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        policy_path = base / MOD.POLICY_REL
        policy_path.parent.mkdir(parents=True, exist_ok=True)
        policy_path.write_text(policy)
        manifest_path = base / "rendered.yaml"
        manifest_path.write_text(manifests)
        return MOD.validate(base, manifests=manifest_path)


def expect_valid(policy: str, manifests: str, expected_count: int) -> None:
    errors, count = run_fixture(policy, manifests)
    assert not errors, f"expected valid fixture, got: {errors}"
    assert count == expected_count, f"expected {expected_count} volumes, got {count}"


def expect_error(policy: str, manifests: str, needle: str) -> None:
    errors, _ = run_fixture(policy, manifests)
    assert any(needle in err for err in errors), (
        f"expected error containing {needle!r}, got: {errors}"
    )


def main() -> int:
    # 1. Baseline covering all supported resource kinds, default SC, longhorn-3replica,
    #    backup with source-only or explicit default, and ignoring "" / NFS / StorageClass / HelmRelease.
    expect_valid(BASE_POLICY, BASE_MANIFESTS, 13)

    # 2. Undeclared PVC inside a Kubernetes List fails.
    list_doc = """---
apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: PersistentVolumeClaim
    metadata:
      name: hidden-in-list
      namespace: app
    spec:
      accessModes: [ReadWriteOnce]
"""
    expect_error(BASE_POLICY, BASE_MANIFESTS + list_doc, "undeclared Longhorn volume 'app/hidden-in-list'")

    # 3. Stale policy entry fails.
    expect_error(
        BASE_POLICY + "  app/removed:\n    policy: backup\n    reason: Gone\n",
        BASE_MANIFESTS,
        "stale policy entry 'app/removed'",
    )

    # 4. Duplicate Longhorn volume ID fails.
    dup_pvc = """---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-default-sc
  namespace: app
spec:
  storageClassName: longhorn
"""
    expect_error(BASE_POLICY, BASE_MANIFESTS + dup_pvc, "duplicate Longhorn volume id 'app/pvc-default-sc'")

    # 5. Unsupported rendered CRD declaring Longhorn storage fails closed.
    unknown_crd = """---
apiVersion: custom.example.io/v1
kind: WidgetCluster
metadata:
  name: widgets
  namespace: app
spec:
  volumeClaimTemplate:
    spec:
      storageClassName: longhorn
"""
    expect_error(BASE_POLICY, BASE_MANIFESTS + unknown_crd, "unsupported rendered resource")

    # 6. Pod template ephemeral Longhorn VCT on a Deployment fails closed.
    ephemeral_deploy = """---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: scratch
  namespace: app
spec:
  template:
    spec:
      volumes:
        - name: tmp
          ephemeral:
            volumeClaimTemplate:
              spec:
                accessModes: [ReadWriteOnce]
"""
    expect_error(BASE_POLICY, BASE_MANIFESTS + ephemeral_deploy, "unsupported rendered resource")

    # 7. no-backup declared in policy but labels missing in manifest fails.
    expect_error(
        BASE_POLICY.replace("app/pvc-default-sc:\n    policy: backup", "app/pvc-default-sc:\n    policy: no-backup"),
        BASE_MANIFESTS,
        "app/pvc-default-sc: declared 'no-backup'",
    )

    # 8. no-backup carrying contradictory default group fails.
    expect_error(
        BASE_POLICY,
        BASE_MANIFESTS.replace(
            "    recurring-job-group.longhorn.io/no-backup: enabled\nspec:\n  storageClassName: longhorn-3replica",
            "    recurring-job-group.longhorn.io/no-backup: enabled\n"
            "    recurring-job-group.longhorn.io/default: enabled\nspec:\n  storageClassName: longhorn-3replica",
        ),
        "contradictory selectors",
    )

    # 9. no-backup carrying an extra recurring-job selector fails.
    expect_error(
        BASE_POLICY,
        BASE_MANIFESTS.replace(
            "    recurring-job-group.longhorn.io/no-backup: enabled\nspec:\n  storageClassName: longhorn-3replica",
            "    recurring-job-group.longhorn.io/no-backup: enabled\n"
            "    recurring-job.longhorn.io/backup-daily: enabled\nspec:\n  storageClassName: longhorn-3replica",
        ),
        "contradictory selectors",
    )

    # 10. backup declared in policy but manifest sets no-backup fails.
    expect_error(
        BASE_POLICY.replace("app/pvc-3replica:\n    policy: no-backup", "app/pvc-3replica:\n    policy: backup"),
        BASE_MANIFESTS,
        "app/pvc-3replica: declared 'backup'",
    )

    # 11. backup with source=enabled + unrelated group (drops default!) fails.
    expect_error(
        BASE_POLICY,
        BASE_MANIFESTS.replace(
            "    recurring-job-group.longhorn.io/default: enabled",
            "    recurring-job-group.longhorn.io/custom-only: enabled",
        ),
        "omit recurring-job-group.longhorn.io/default=enabled",
    )

    # 12. Recurring-job selector without source=enabled fails (Longhorn ignores it).
    expect_error(
        BASE_POLICY,
        BASE_MANIFESTS.replace(
            "  labels:\n    recurring-job.longhorn.io/source: enabled\n    recurring-job-group.longhorn.io/no-backup: enabled\nspec:\n  storageClassName: longhorn-3replica",
            "  labels:\n    recurring-job-group.longhorn.io/no-backup: enabled\nspec:\n  storageClassName: longhorn-3replica",
        ),
        "without recurring-job.longhorn.io/source=enabled",
    )

    # 13. Non-'enabled' recurring-job label value fails.
    expect_error(
        BASE_POLICY,
        BASE_MANIFESTS.replace(
            "    recurring-job-group.longhorn.io/no-backup: enabled\nspec:\n  storageClassName: longhorn-3replica",
            "    recurring-job-group.longhorn.io/no-backup: 'true'\nspec:\n  storageClassName: longhorn-3replica",
        ),
        "must be 'enabled'",
    )

    # 14. Invalid policy value fails.
    expect_error(
        BASE_POLICY.replace("app/pvc-default-sc:\n    policy: backup", "app/pvc-default-sc:\n    policy: maybe"),
        BASE_MANIFESTS,
        "policy must be one of",
    )

    # 15. Blank reason fails.
    expect_error(
        BASE_POLICY.replace("reason: Implicit default StorageClass is longhorn", "reason: ''"),
        BASE_MANIFESTS,
        "non-empty 'reason' is required",
    )

    # 16. Removing any of walStorage, tablespaces, VMSingle, VLSingle, or StatefulSet VCT from policy fails.
    for dropped in (
        "app/db/wal",
        "app/db/tablespace/extra",
        "obs/vmsingle/metrics",
        "obs/vlsingle/logs",
        "app/sts/data",
        "app/pvc-3replica",
    ):
        lines = BASE_POLICY.splitlines()
        out = []
        skip = False
        for line in lines:
            if line == f"  {dropped}:":
                skip = True
                continue
            if skip and line.startswith("    "):
                continue
            skip = False
            out.append(line)
        expect_error("\n".join(out) + "\n", BASE_MANIFESTS, f"undeclared Longhorn volume '{dropped}'")

    print("Longhorn backup policy regression tests passed (16 offline scenarios verified).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
