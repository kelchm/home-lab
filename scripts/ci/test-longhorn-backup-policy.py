#!/usr/bin/env python3
"""Offline unit tests for scripts/ci/validate-longhorn-backup-policy.py."""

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


def write(base: Path, rel: str, content: str) -> None:
    target = base / rel
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(content)


def make_fixture(base: Path) -> None:
    write(
        base,
        "kubernetes/apps/longhorn-system/backup-policy.yaml",
        """---
volumes:
  app/my-pvc:
    policy: backup
    reason: App state (re-enabled with source=enabled retained)
  app/my-hr/cache:
    policy: no-backup
    reason: Regenerable cache
  app/my-hr/implicit-pvc:
    policy: backup
    reason: app-template entry omitting both type and storageClass
  app/my-db:
    policy: backup
    reason: Postgres cluster
  app/my-sts/server:
    policy: no-backup
    reason: Ephemeral logs omitting storageClassName
  app/my-vm/vmsingle:
    policy: no-backup
    reason: Ephemeral metrics omitting storageClassName
  app/my-grafana:
    policy: no-backup
    reason: Grafana-style single persistence with extraPvcLabels
  app/default-sc-pvc:
    policy: backup
    reason: Implicit default StorageClass is longhorn
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/pvc.yaml",
        """---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
  labels:
    recurring-job.longhorn.io/source: enabled
spec:
  storageClassName: longhorn
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: default-sc-pvc
spec:
  accessModes: [ReadWriteOnce]
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: static-no-sc
spec:
  storageClassName: ""
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: nfs-media
spec:
  storageClassName: nfs-media-static
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/hr.yaml",
        """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-hr
spec:
  values:
    persistence:
      cache:
        type: persistentVolumeClaim
        storageClass: longhorn
        labels:
          recurring-job.longhorn.io/source: enabled
          recurring-job-group.longhorn.io/no-backup: enabled
      implicit-pvc:
        accessMode: ReadWriteOnce
        size: 1Gi
      existing:
        type: persistentVolumeClaim
        existingClaim: my-pvc
      disabled-vol:
        enabled: false
        type: persistentVolumeClaim
        storageClass: longhorn
      empty-sc:
        type: persistentVolumeClaim
        storageClass: ""
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/cluster.yaml",
        """---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: my-db
spec:
  storage:
    storageClass: longhorn
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/sts-hr.yaml",
        """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-sts
spec:
  values:
    server:
      persistentVolume:
        enabled: true
        size: 10Gi
        extraLabels:
          recurring-job.longhorn.io/source: enabled
          recurring-job-group.longhorn.io/no-backup: enabled
    existing-server:
      persistentVolume:
        enabled: true
        existingClaim: my-pvc
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/vm-hr.yaml",
        """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-vm
spec:
  values:
    vmsingle:
      enabled: true
      spec:
        storageMetadata:
          labels:
            recurring-job.longhorn.io/source: enabled
            recurring-job-group.longhorn.io/no-backup: enabled
        storage:
          resources:
            requests:
              storage: 10Gi
""",
    )
    write(
        base,
        "kubernetes/apps/app/demo/grafana-hr.yaml",
        """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-grafana
spec:
  values:
    persistence:
      enabled: true
      type: pvc
      size: 5Gi
      storageClassName: longhorn
      extraPvcLabels:
        recurring-job.longhorn.io/source: enabled
        recurring-job-group.longhorn.io/no-backup: enabled
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-grafana-existing
spec:
  values:
    persistence:
      enabled: true
      type: pvc
      existingClaim: my-pvc
""",
    )
    # Non-claim Longhorn chart config under longhorn-system must produce no false positives.
    write(
        base,
        "kubernetes/apps/longhorn-system/longhorn/app/helmrelease.yaml",
        """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: longhorn
spec:
  values:
    persistence:
      defaultClassReplicaCount: 2
      reclaimPolicy: Delete
""",
    )


def expect_valid(base: Path, expected_count: int) -> None:
    errors, count = MOD.validate(base)
    assert not errors, f"expected valid fixture, got: {errors}"
    assert count == expected_count, f"expected {expected_count} volumes, got {count}"


def expect_error(base: Path, needle: str) -> None:
    errors, _ = MOD.validate(base)
    assert any(needle in err for err in errors), f"expected error containing {needle!r}, got: {errors}"


def main() -> int:
    # 1. Real repository must pass.
    real_errors, real_count = MOD.validate(ROOT)
    assert not real_errors, f"real repo validation failed: {real_errors}"

    # 2. Healthy synthetic fixture passes (covers default SC, omitted app-template type,
    #    VMSingle & VictoriaLogs without explicit SC, backup with source=enabled alone,
    #    and ignores storageClassName: "", NFS, existingClaim, disabled, and longhorn chart config).
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        expect_valid(base, 8)

    # 3. Undeclared new Longhorn PVC fails (including inside longhorn-system/).
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        write(
            base,
            "kubernetes/apps/longhorn-system/extra/pvc.yaml",
            """---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: surprise
spec:
  storageClassName: longhorn
""",
        )
        expect_error(base, "undeclared Longhorn volume 'longhorn-system/surprise'")

    # 4. Undeclared app-template PVC omitting both type and storageClass fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(
            p.read_text().replace(
                "  app/my-hr/implicit-pvc:\n    policy: backup\n    reason: app-template entry omitting both type and storageClass\n",
                "",
            )
        )
        expect_error(base, "undeclared Longhorn volume 'app/my-hr/implicit-pvc'")

    # 5. Stale policy entry fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(p.read_text() + "  app/removed:\n    policy: backup\n    reason: Gone\n")
        expect_error(base, "stale policy entry 'app/removed'")

    # 6. no-backup declared in policy but missing labels in manifest fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(p.read_text().replace("app/my-pvc:\n    policy: backup", "app/my-pvc:\n    policy: no-backup"))
        expect_error(base, "declared 'no-backup'")

    # 7. backup declared in policy but manifest has no-backup label fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(p.read_text().replace("app/my-hr/cache:\n    policy: no-backup", "app/my-hr/cache:\n    policy: backup"))
        expect_error(base, "declared 'backup'")

    # 8. Misplaced labels fail: VictoriaLogs 'labels' instead of 'extraLabels'.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        sts = base / "kubernetes/apps/app/demo/sts-hr.yaml"
        sts.write_text(sts.read_text().replace("extraLabels:", "labels:"))
        expect_error(base, "app/my-sts/server: declared 'no-backup'")

    # 9. Misplaced labels fail: app-template 'extraLabels' instead of 'labels'.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        hr = base / "kubernetes/apps/app/demo/hr.yaml"
        hr.write_text(hr.read_text().replace("labels:", "extraLabels:"))
        expect_error(base, "app/my-hr/cache: declared 'no-backup'")

    # 10. Misplaced labels fail: VMSingle 'storage.labels' instead of 'storageMetadata.labels'.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        vm = base / "kubernetes/apps/app/demo/vm-hr.yaml"
        vm.write_text(
            """---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: my-vm
spec:
  values:
    vmsingle:
      enabled: true
      spec:
        storage:
          labels:
            recurring-job.longhorn.io/source: enabled
            recurring-job-group.longhorn.io/no-backup: enabled
          resources:
            requests:
              storage: 10Gi
"""
        )
        expect_error(base, "app/my-vm/vmsingle: declared 'no-backup'")

    # 11. Misplaced labels fail: Grafana 'labels' instead of 'extraPvcLabels'.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        gr = base / "kubernetes/apps/app/demo/grafana-hr.yaml"
        gr.write_text(gr.read_text().replace("extraPvcLabels:", "labels:"))
        expect_error(base, "app/my-grafana: declared 'no-backup'")

    # 12. Misplaced labels fail: CNPG 'storage.labels' instead of 'inheritedMetadata.labels'.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(p.read_text().replace("app/my-db:\n    policy: backup", "app/my-db:\n    policy: no-backup"))
        cl = base / "kubernetes/apps/app/demo/cluster.yaml"
        cl.write_text(
            """---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: my-db
spec:
  storage:
    storageClass: longhorn
    labels:
      recurring-job.longhorn.io/source: enabled
      recurring-job-group.longhorn.io/no-backup: enabled
"""
        )
        expect_error(base, "app/my-db: declared 'no-backup'")

    # 13. no-backup label without source=enabled fails (Longhorn ignores it).
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        hr = base / "kubernetes/apps/app/demo/hr.yaml"
        hr.write_text(hr.read_text().replace("          recurring-job.longhorn.io/source: enabled\n", ""))
        expect_error(base, "without recurring-job.longhorn.io/source=enabled")

    # 14. Invalid label value (e.g. 'true' instead of 'enabled') fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        hr = base / "kubernetes/apps/app/demo/hr.yaml"
        hr.write_text(hr.read_text().replace("no-backup: enabled", "no-backup: 'true'"))
        expect_error(base, "must be 'enabled'")

    # 15. Invalid policy value or blank reason fails.
    with tempfile.TemporaryDirectory() as td:
        base = Path(td)
        make_fixture(base)
        p = base / "kubernetes/apps/longhorn-system/backup-policy.yaml"
        p.write_text(p.read_text().replace("reason: App state (re-enabled with source=enabled retained)", "reason: ''"))
        expect_error(base, "non-empty 'reason' is required")

    print(f"Longhorn backup policy regression tests passed ({real_count} repo volumes verified).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
