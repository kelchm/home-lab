# Longhorn Backup & Restore

Runbook for the Longhorn-native backup MVP: scheduled backups to Synology NFS, restoring an individual PV, and the broader disaster-recovery shape.

## What this protects

- **PV data** — every Longhorn volume in the `default` recurring-job group, captured nightly to NFS.

## What this does NOT protect

- **Kubernetes manifests, Secrets, CRDs, HelmReleases.** Recovery rebuilds them from this repository with `task bootstrap:talos` and `task bootstrap:apps`; see [Disaster recovery](#disaster-recovery-rebuild-the-cluster-and-restore-data).
- **The sops `age.key`.** Without it, sops-encrypted Secrets in this repo cannot be decrypted. Stored in 1Password (`k8s-prod-sops-age-key`); a copy on a separate device is the recovery path. **If the 1Password entry and your laptop both burn, the cluster's secret state is lost.**
- **Anything not in git and not Longhorn-resident.** Manually-applied resources, drift in cluster-scoped Longhorn settings, cert-manager Order/Challenge state, etc.
- **NFS-backed PVs (csi-driver-nfs).** Bulk media on the Synology is the Synology's backup problem, not Longhorn's.

If any of those gaps grow load-bearing, layer Velero on top — the BackupTarget already has a `longhorn/` subdir, so Velero gets its own sibling subdir without disturbing this setup.

## Backup target

- BackupTarget URL: `nfs://10.32.25.5:/volume1/backups-k8s-prod/longhorn`
- Path on NAS: `/volume1/backups-k8s-prod/longhorn/` (Longhorn writes `backupstore/{volumes,backups}/...` underneath)
- Network path: instance-manager pods reach `10.32.25.5` via the `lhnet1` storage-network attachment. Longhorn peers use `10.32.25.128/28`, with an explicit `10.32.25.5/32` route to the NAS; backup transfer rides the 2.5GbE storage NIC. This filtered path completed an on-demand backup on 2026-10-29; see [storage-interface isolation](longhorn-storage-network-cutover.md#storage-interface-isolation-1120).
- Synology NFS export rules (verified against DSM 2026-08-02):

  | Client | Privilege | Squash | Async | Non-priv ports | Cross-mount |
  |---|---|---|---|---|---|
  | `10.32.25.128/28` | Read/Write | Map root to admin | Yes | Allowed | Denied |
  | `10.32.25.11`, `.12`, `.13`, `.14` | Read/Write | Map root to admin | Yes | Allowed | Denied |

  - The `/28` admits the Longhorn instance-manager pods, which mount the target from their Multus storage-VLAN IPs. `.11`–`.13` are the node storage NICs (longhorn-manager traffic SNATs to these); `.14` is from the host-expansion reservation (`architecture.md`).
  - Root squashes to admin because Longhorn writes as root in-pod; admin holds rights on the share ACL. Non-root UIDs pass through unmapped.
  - Contrast with the read-only `lemon-manuals-k8s-prod` share (all users → admin, reserved ports only): that share serves kubelet-initiated read-only mounts, this one takes root writes from in-pod clients.

## Schedule and retention

Defined in `kubernetes/apps/longhorn-system/longhorn-config/app/recurringjobs.yaml`:

Cron is evaluated in UTC, so the America/New_York wall time shifts an hour across daylight saving:

| Job | Cron (UTC) | Local | Retain | Group |
|---|---|---|---|---|
| `backup-daily` | `0 7 * * *` | 03:00 EDT / 02:00 EST | 7 | default |
| `backup-weekly` | `0 8 * * 0` | Sunday 04:00 EDT / 03:00 EST | 4 | default |

`retain` is a **count**, not a time window. If a job is unable to run for several days the count doesn't reset; you just have a sparser series until the schedule catches up.

## Group membership and opt-out

**Policy: use recurring backups by default, with explicit opt-outs recorded below.** Longhorn adds `recurring-job-group.longhorn.io/default: enabled` to a volume with no recurring-job labels, so a new PVC that says nothing is backed up unless its volume still carries `no-backup` from an earlier opt-out (see below before removing opt-out labels). Opt-outs are limited to regenerable data, ephemeral observability/log buffers, trials, and owner-approved exceptions below. Declare exclusions in the claim manifest for managed PVCs. Record exemptions for retained claims in this table and apply the labels to those PVCs directly.

Currently excluded:

| Volume | Reason and revisit trigger |
|---|---|
| `ai/lemon-manuals-mcp` `search` (100 GiB) | SQLite FTS index built lazily from the read-only `lemon-manuals-k8s-prod` NFS share |
| `personal/photon` `data` (50 GiB) | Photon's US geocoding index, downloaded from the photon-docker mirror on start and every 30 days |
| `ai/scrobl` `data` (1 GiB; prepared deployment) | Owner-accepted exception: normally detached outside the nightly sync, with detached-volume backups intentionally disabled. History can be fetched again, but `removed` cannot. Revisit when `serve` keeps the claim attached; see [scrobl](scrobl.md). |
| `observability/vmsingle-victoria-metrics-k8s-stack` (50 GiB) | Ephemeral 30-day metrics store; dashboards and alert rules live in Git. Revisit if long-term metrics retention becomes required ([#2055](https://github.com/kelchm/home-lab/issues/2055)). |
| `observability/victoria-logs-single` (30 GiB) | Ephemeral 30-day log buffer ([#2055](https://github.com/kelchm/home-lab/issues/2055)). Existing StatefulSet rejects in-place `volumeClaimTemplates` label changes; see [StatefulSet PVC opt-out rollout](#statefulset-pvc-opt-out-rollout) below. |
| `iot/visionect-logs` (4 GiB) | Dedicated `/var/log/vss` log volume; stays persistent across restarts but needs no off-site copy ([#2055](https://github.com/kelchm/home-lab/issues/2055)). |
| `media/jellyfin-cache` (40 GiB) | Jellyfin `/config/data/trickplay` thumbnails and `/config/metadata` artwork/metadata cache; `media/jellyfin` keeps the database, config, and plugins backed up ([#2055](https://github.com/kelchm/home-lab/issues/2055)). Provider metadata and trickplay regenerate from the media library (all libraries set `SaveSubtitlesWithMedia=true`), though any manually uploaded custom artwork under `/config/metadata` is not reconstructed automatically. |
| `trmnl-trials/*` (active trial claims + retained PG18 rollback claims `byos-next` and `terminus-database`) | Temporary evaluation deployments ([#1219](https://github.com/kelchm/home-lab/issues/1219), [#2055](https://github.com/kelchm/home-lab/issues/2055)). Re-enable backups if a selected server graduates to production. |
| One standby PVC per CloudNativePG cluster (`iot/visionect-db`, `personal/dawarich-db`, `personal/hangar-db`, `printing/bambuddy-db`) *(planned live rollout)* | Intended to be applied directly to one standby PVC per cluster after merge to halve duplicate Longhorn block backups while Barman Cloud ships continuous WAL and daily base backups to Athena/B2 ([#2055](https://github.com/kelchm/home-lab/issues/2055)). Because the exclusion attaches to a specific instance PVC rather than the standby role, a switchover, failover, or instance PVC replacement can leave the current primary opted out and only a standby backed up by Longhorn; check and transfer the label to the new standby after role changes or PVC replacement. Opt all CNPG PVCs out declaratively via `Cluster.spec.inheritedMetadata.labels` after a verified B2 CNPG restore drill ([#224](https://github.com/kelchm/home-lab/issues/224)). |

### How to opt a volume out

Label the PVC with **both** of these:

```yaml
metadata:
  labels:
    recurring-job.longhorn.io/source: enabled
    recurring-job-group.longhorn.io/no-backup: enabled
```

- `recurring-job.longhorn.io/source: enabled` is what makes Longhorn read the PVC's recurring-job labels at all. Without it the volume controller logs `Ignoring recurring job labels ... due to missing source label` and the other label is inert.
- `recurring-job-group.longhorn.io/no-backup: enabled` is copied onto the `Volume`. No `RecurringJob` CR names `no-backup`, so it schedules nothing — but its presence is enough to stop Longhorn from adding the `default` group.

The source label itself is deliberately *not* copied to the `Volume`, so it cannot stand in for the group label. Source-only leaves the volume with zero recurring-job labels, and Longhorn re-adds `default`.

Verify after Flux reconciles:

```sh
kubectl -n longhorn-system get volumes.longhorn.io \
  -o custom-columns='PVC:.status.kubernetesStatus.pvcName,LABELS:.metadata.labels' \
  | grep <pvc-name>
```

`recurring-job-group.longhorn.io/default` must be gone and `no-backup` present.

To put it back, drop **only** `no-backup` and leave `source` in place. Sync then removes `no-backup` from the `Volume`, which leaves zero recurring-job labels, and Longhorn re-adds `default`. Removing `source` in the same edit strands the volume: sync stops running, `no-backup` is never cleared off the `Volume`, and `default` never returns. `source` alone is a stable steady state meaning "backed up", so there is no need to take it off afterwards.

### StatefulSet PVC opt-out rollout

Kubernetes forbids in-place edits to `StatefulSet.spec.volumeClaimTemplates`, and cluster HelmReleases default to `RemediateOnFailure` with `retries: 2` (`kubernetes/flux/cluster/ks.yaml`). Once retries exhaust, an ordinary `flux reconcile helmrelease` refuses to upgrade without `--reset`.

Preferred sequence (avoids failed upgrade attempts):

```sh
flux suspend helmrelease -n <ns> <release>
# Merge the manifest change, then label the existing PVC and orphan-delete the StatefulSet:
kubectl -n <ns> label pvc <pvc-name> \
  recurring-job.longhorn.io/source=enabled \
  recurring-job-group.longhorn.io/no-backup=enabled
kubectl -n <ns> delete sts <sts-name> --cascade=orphan
flux resume helmrelease -n <ns> <release>
```

If the change already merged and the HelmRelease exhausted its retries, wait for remediation to settle, apply the PVC labels and `--cascade=orphan` delete above, then run `flux reconcile helmrelease -n <ns> <release> --reset`. Afterward verify that the HelmRelease is Ready, the recreated StatefulSet adopted the running pod, the PVC UID did not change, and the Longhorn `Volume` carries `recurring-job-group.longhorn.io/no-backup: enabled` without `default`.

### Existing backups survive the opt-out

Retention (`retain: N`) is enforced by the job as it runs, per volume. Once a volume leaves the group the job never visits it again, so whatever is already on the NAS stays there indefinitely. Before deleting anything, inspect the volume's individual `Backup` CRs and confirm no tracked hold (such as #925 or #1282) lives on that volume:

```sh
kubectl -n longhorn-system get backups.longhorn.io -l backup-volume=<volume-name>
```

If a hold must stay, delete only the unwanted individual `Backup` CRs (`kubectl -n longhorn-system delete backups.longhorn.io <backup-name>`). Only delete the entire `BackupVolume` CR (or delete the backup volume in Longhorn UI → **Backup**) once you have confirmed no held backup remains on it:

```sh
kubectl -n longhorn-system delete backupvolumes.longhorn.io <backup-volume-name>
```

### Retiring manual backups

Manual (on-demand) backups carry no `RecurringJob` label and never expire under `backup-daily` or `backup-weekly` retention; `LonghornManualBackupAged` warns after 14 days for any unallowlisted manual backup. List manual backups, verify the backup is not a tracked hold, and delete only the individual `Backup` CR (never the whole `BackupVolume` CR) plus any matching local `Snapshot` CR (`auto-cleanup-when-delete-backup` is disabled):

```sh
kubectl -n longhorn-system get backups.longhorn.io <backup-name> -o jsonpath='volume={.status.volumeName} snapshot={.spec.snapshotName}{"\n"}'
kubectl -n longhorn-system delete backups.longhorn.io <backup-name>
kubectl -n longhorn-system delete snapshots.longhorn.io <snapshot-name> --wait=false
```

## Routine monitoring

vmalert evaluates the Longhorn rules in `kubernetes/apps/longhorn-system/longhorn/app/alerts.yaml`; VMAlertmanager delivers warnings and critical alerts through the `k8s-prod Alerts` Pushover application. The rules cover BackupTarget availability, cluster-wide backup staleness, per-volume stale or never-completed backups, volume robustness, Longhorn node readiness, disk capacity/schedulability, and missing metric coverage. See [alerting](alerting.md) for ownership, silence policy, and end-to-end tests.

Open [Longhorn / Operations in Grafana](https://grafana.home.kelch.io/d/longhorn-operations) for volume health, backup freshness, capacity, and I/O. Start with **Scrape coverage**: expect 100% of desired Longhorn manager pods; anything else is red because missing scrapes can undercount the other panels. Namespace and PVC selectors filter volume and backup panels; node capacity, node conditions, CPU, and BackupTarget availability remain cluster-wide. Missing metrics display **No data**, not a healthy zero. **Unknown health** is advisory (amber): detached volumes normally report unknown robustness. Check attachment state in the Longhorn UI before treating this as a fault.

Backup counts exclude PVCs explicitly labeled `no-backup`, using the same exemption rule as the alerts. **Stale backup** uses the per-volume 30-hour threshold; **Never backed up** shows new volumes immediately, while the alert grants 30 hours for a first backup. **Missing timestamps** identifies expected volumes with no timestamp metric. The separate cluster-wide stalled-backup alert still uses 26 hours. Backup age proves freshness only; use the restore drill below to verify recoverability.

Node disk usage measures physical storage, while scheduled replica sizes represent logical allocations. Volume actual size includes snapshots and is not the filesystem usage inside the PVC. The dashboard is provisioned from [versioned JSON](../../kubernetes/apps/observability/grafana/app/longhorn-dashboard.json), adapted from the pinned onzack upstream source linked in its description. Change it in Git; Grafana UI edits are not the source of truth.

Use these checks to investigate a notification or audit the automation:

- **Longhorn UI → Backup → Backup Volume** — every active PV except those listed under "Currently excluded" should show backups within the last ~24h.
- `kubectl -n longhorn-system get backuptargets.longhorn.io default -o yaml` — `status.available` must be `true` and `status.lastSyncedAt` recent.
- `kubectl -n longhorn-system get backups.longhorn.io --sort-by=.metadata.creationTimestamp` — last few entries should be recent.
- `longhorn_backup_target_available{backup_target="default"}` — must be `1`.
- `longhorn_volume_last_backup_at` — drives the 26-hour cluster-wide and 30-hour per-volume thresholds.
- Longhorn manager logs containing `backup failed` or `BackupTarget unavailable` — use when the CR status and timestamp alerts fire.
- Free space on the NAS share — DSM → Storage Manager → Volume 1 utilization.

## Review orphaned backup volumes

`LonghornBackupVolumeOrphaned` reports each backup volume whose source name has been absent from the observed live volume inventory continuously for 21 days. Each volume has its own timer; Alertmanager groups these by alert name and cluster into normal-priority `warning` notifications (12-hour repeats, no critical page). Backup presence uses a one-hour lookback to bridge brief scrape failures and collector ownership handoffs; a stale backup sample must not erase weeks of pending time. Live source presence stays instant, so a source recreated with the same name resets its timer immediately; a restore under a new name leaves the original backup volume a candidate. This is a review prompt, never permission to delete. Missing source-volume scrapes can make a live volume look absent. Backup-metric gaps of an hour or more and evaluator interruptions can reset the observed wait; it is not an authoritative deletion timestamp.

**Stop cleanup during a cluster rebuild, incomplete recovery, a restore drill, or a Talos rollout.** After a rebuild, every old backup volume can look orphaned: those backups are exactly what recovery needs. Coordinate with the owner of any off-site restore work (including #297) before touching the backup target. Keep backups needed for recovery even if the alert has fired; use a bounded, volume-specific silence with a reason and revisit date when appropriate.

1. **Confirm that the live volume list is complete before deleting anything.** Check the intended kube context, all nodes Ready, all Longhorn manager pods Ready, and full Longhorn scrape coverage in the Operations dashboard. Resolve `LonghornMetricsMissing`, failed scrapes, API/list errors, or controller errors first. Compare the complete Longhorn volume list with PV CSI handles, expected application PVCs, and the Longhorn UI → Volume list. Bound PVCs alone do not prove completeness after a rebuild: confirm that every expected application and recovery claim is present and restored, and that the owner has declared recovery complete.

   ```sh
   kubectl config current-context
   kubectl get nodes
   kubectl -n longhorn-system get pods -l app=longhorn-manager
   kubectl -n longhorn-system get volumes.longhorn.io \
     -o custom-columns='VOLUME:.metadata.name,STATE:.status.state,NAMESPACE:.status.kubernetesStatus.namespace,PVC:.status.kubernetesStatus.pvcName,RESTORE_REQUIRED:.status.restoreRequired'
   kubectl get pv -o json | jq -r '.items[] | select(.spec.csi.driver == "driver.longhorn.io") | [.metadata.name, .spec.csi.volumeHandle, .status.phase, .spec.claimRef.namespace, .spec.claimRef.name] | @tsv'
   kubectl get pvc -A
   kubectl -n longhorn-system get backuptargets.longhorn.io
   ```

2. **Find candidates, then inspect the backup metadata.** In Grafana Explore, use the same presence query as the rule; an empty result means no candidates, not a scalar zero. The metrics count Backup CRs, so a backup volume with no Backup CRs is outside this alert's coverage. State values must not be filtered: detached/restoring volumes still exist, `longhorn_volume_state` includes zero-valued states, and `longhorn_backup_state` can itself be zero.

   ```promql
   count by (volume) (last_over_time(longhorn_backup_state{cluster="k8s-prod"}[1h]))
   unless on (volume)
   count by (volume) (longhorn_volume_state{cluster="k8s-prod"})
   ```

   Cross-check each candidate against the complete API inventory and BackupTarget availability/sync status. The BackupVolume CR's name can differ from its source volume name; select it by `.spec.volumeName` and the intended target, not by a guessed CR name. Inspect its recorded namespace/PVC, backup dates, size, and messages:

   ```sh
   source_volume='<volume label from the alert>'
   kubectl -n longhorn-system get volumes.longhorn.io "$source_volume"
   kubectl -n longhorn-system get backupvolumes.longhorn.io -o json | jq --arg volume "$source_volume" '
     .items[] | select(.spec.volumeName == $volume) |
     {name: .metadata.name, target: .spec.backupTargetName, source: .spec.volumeName, status: .status}'
   kubectl -n longhorn-system get backups.longhorn.io -l "backup-volume=$source_volume" \
     --sort-by=.status.backupCreatedAt -o custom-columns='BACKUP:.metadata.name,CREATED:.status.backupCreatedAt,STATE:.status.state,URL:.status.url'
   ```

   Also list restore/standby references across all live volumes, including volumes with different names from the source. Compare `FROM_BACKUP` URLs with the candidate's backup URLs and source volume parameter/target; a matching standby volume or unfinished restore still depends on those backups. An empty list does not prove a rebuild is complete or remove the need to review recovery plans.

   ```sh
   kubectl -n longhorn-system get volumes.longhorn.io -o json | jq -r '
     .items[] | select((.spec.fromBackup // "") != "" or .spec.standby == true or .status.restoreRequired == true or .status.restoreInitiated == true) |
     [.metadata.name, .spec.fromBackup, .spec.standby, .status.restoreRequired, .status.restoreInitiated] | @tsv'
   ```

   Only an explicit `NotFound` for the source, after the completeness checks, supports absence; a timeout, forbidden response, or other API failure does not. Confirm why the original volume was deleted, whether a replacement now owns the same application's data, and whether any rollback, restore, retention, or off-site recovery plan still needs its backups. Age alone is insufficient. Record the decision and exact source, target, and BackupVolume CR name in the operational issue before proceeding.

3. **Delete one reviewed backup volume by hand.** Recheck source absence and that no rebuild/restore/rollout has begun immediately before deletion. In Longhorn UI → Backup, select the exact target and backup volume and choose Delete, or use the reviewed CR name:

   ```sh
   backup_volume_cr='<reviewed BackupVolume metadata.name>'
   kubectl -n longhorn-system delete backupvolumes.longhorn.io "$backup_volume_cr"
   ```

   This removes the backup volume and its backups from the target; it is destructive. Do not bulk-delete query output, delete the BackupTarget, or remove target files directly. Let Longhorn reconcile, then verify that the BackupVolume and its Backup CRs disappear, the target remains available with unrelated backups intact, and the candidate disappears from the query and alert once the one-hour backup-presence lookback expires and evaluation catches up. Investigate controller errors or a stuck deletion instead of stripping finalizers. Off-site retention may preserve older copies; this operation does not remove them.

Rule logic and the full 21-day wait are tested offline by `scripts/ci/validate-longhorn-alerts.sh`, using the committed production expression and delay. Fixtures cover pending before the boundary, firing at the boundary despite a stale backup sample midway through the wait, resolution after the backup-presence lookback expires, same-name restoration resetting the timer, detached/restoring/never-backed-up volumes, duplicate backups/scrapes, zero-valued states, and isolation from other clusters. This proves Prometheus rule semantics on synthetic samples; it does not prove production vmalert loading, a real orphan remaining for weeks, or Pushover delivery.

## Retained orphan replica directories

When replica data is left on a node disk with no volume using it, Longhorn records it as an `Orphan` (`orphans.longhorn.io`). These are not active replicas: no Volume, Replica, Engine, PV or PVC references them. They are also not orphaned backup volumes: [Review orphaned backup volumes](#review-orphaned-backup-volumes) and `LonghornBackupVolumeOrphaned` cover backups on the target, and deleting a backup volume leaves replica directories alone.

Two orphaned replica directories on k8s-prod-3 are kept on purpose following the 2026-10-21 inventory and the 2026-10-25 retention decision ([#925](https://github.com/kelchm/home-lab/issues/925)). Each is a copy of an original database volume, replaced when its successor instance was promoted on 2026-08-23, and holds named historical checkpoints paired with application-side recovery assets verified present in that inventory:

| Directory | GiB | Holds | Paired asset |
|---|---:|---|---|
| `pvc-9ce0f3c1-0579-44ad-8848-ef747d47a935-023042dc` | 5.34 | Original `iot/visionect-db-1` volume, with the `vss-cutover-db` snapshot | The `vss-cutover-data` backup |
| `pvc-c09ee0bc-9bfe-4eec-87a9-588f065e71be-d7c59992` | 2.61 | Original `printing/bambuddy-db-1` volume, with the pre- and post-historical-import snapshots | The post-import application backup and the pre-import local snapshot on the live `printing/bambuddy` volume |

They are not a verified backup. Their consistent recoverability has never been tested, and the Longhorn backups of their original volumes were deleted in [#297](https://github.com/kelchm/home-lab/issues/297). The running databases do not use them.

- Exclude both from any orphan cleanup, and do not enable automatic deletion of orphaned replica data (Longhorn's `orphan-resource-auto-deletion` setting) while they exist.
- Decide a directory's fate when its paired application-side asset is retired, and decide both before k8s-prod-3 is reinstalled or its disk is replaced: installing wipes the Longhorn data partition.
- Retention does not authorize deletion; any later cleanup needs an explicit decision and fresh reference and health checks as recorded in #925.

## Drill: restore a single PV

Use case: an app's data is corrupted/wiped and you want the previous night's copy back.

### 0. Identify the source backup

In the Longhorn UI: **Backup → Backup Volume → \<volume name\>** lists all backups for that volume. Pick the one you want by timestamp. Note the volume name (e.g. `pvc-7c2f...`) and the backup name.

CLI equivalent:

```sh
kubectl -n longhorn-system get backupvolumes
kubectl -n longhorn-system get backups -l backup-volume=<volume-name> \
  --sort-by=.metadata.creationTimestamp
```

The `backupvolumes` NAME column is not the volume name: Longhorn 1.12 appends a suffix, as in `pvc-d0a45a01-…-f1a920a9`. The `backup-volume` label, the backup URL and every `<backup-volume-name>` below take the volume name without it, which is the BackupVolume's `.spec.volumeName`. The suffixed name matches no backups.

### 1. Restore through an explicit Volume

Longhorn restores only into a `Volume` whose `spec.fromBackup` names the backup. Use the Volume/PV/claim recipe in [Restore one claim](#restore-one-claim) for every restore. That recipe is written for a rebuilt cluster; on a running cluster, ignore its step 1 warning about backup volumes named after a current PV: the live volume's own backup volume is the one you want, and the backup to pick is the last one before the damage. Shortcuts that do not work on Longhorn 1.12, and that this runbook used to suggest:

- **The UI's "Use Previous Name" restore over a live claim.** It needs the original volume name to be free, and the claim's own volume still holds it.
- **A claim annotated `longhorn.io/from-backup`.** The CSI driver ignores the annotation; it reads `fromBackup` only from StorageClass parameters, which our classes leave empty. The claim binds to a new, empty volume and looks like a successful restore.
- **Renaming a claim.** Kubernetes cannot rename a PVC. Point the workload at a new claim in Git, or recreate the claim under its old name against the restored PV.

Choose one shape:

- **Inspect a copy first.** Recommended for a first restore, and whenever you are not sure which backup is good. It leaves the live claim and its volume untouched. Follow [Restore one claim](#restore-one-claim) steps 1 and 3, skipping step 2, in the application's namespace or a disposable one. In step 3's manifest, replace every `<backup-volume-name>` with a new name such as `<claim>-restore`: the Volume's name, the PV's name, the PV's `volumeHandle` and the claim's `volumeName`. A `volumeHandle` left at the backup volume's name is the live volume, and the copy's claim would mount it. Give the claim a new name too, and set the PV's `claimRef.name` to it. Keep `fromBackup` as the backup URL. Add the label `recurring-job-group.longhorn.io/no-backup: enabled` to the Volume's metadata, so the copy starts no backup history of its own; it does not need the existing one. Wait for the restore as in step 4, then inspect it (step 2 below). **Drilled** on 2026-11-08 for `identity/kanidm-data-kanidm-default-0` and `printing/bambuddy-db-1` ([#224](https://github.com/kelchm/home-lab/issues/224)): both copies restored into two-replica volumes named `<claim>-restore` in a disposable namespace, the only reference to the live volume was the backup URL, and the live volumes stayed attached and healthy. A 2 GiB volume holding 172 MB restored in 16 seconds; a 20 GiB volume holding 1.28 GB restored in 53 seconds. A copy reports `degraded` for a few seconds while it restores.
- **Replace the live claim.** Follow [Restore one claim](#restore-one-claim) steps 1–4. Deleting the claim destroys the current volume and its local snapshots, because the `longhorn` class reclaims with `Delete`. If anything on it may still matter, back it up first (Longhorn UI → **Volume** → select → **Create Backup**) or inspect a copy first. On a running cluster the backup volume's name is the live volume's name, so before step 3 wait until the old volume and PV are gone:

  ```sh
  kubectl -n longhorn-system get volumes.longhorn.io <backup-volume-name>   # until NotFound
  kubectl get pv <backup-volume-name>                                       # until NotFound
  ```

### 2. Inspect

Mount the restored claim read-only from a debug pod while nothing else uses it. The scratch directory is for copies of files that need writing to open:

```sh
kubectl -n <ns> run restore-inspect --rm -it --restart=Never \
  --image=alpine \
  --overrides='{"spec":{"containers":[{"name":"x","image":"alpine","command":["sh"],"stdin":true,"tty":true,"volumeMounts":[{"name":"d","mountPath":"/data","readOnly":true},{"name":"s","mountPath":"/scratch"}]}],"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"<restored-claim>","readOnly":true}},{"name":"s","emptyDir":{}}]}}'
```

Check for content you know was there before the backup, not just that the filesystem mounts: an empty volume also mounts and binds. Only the pod's view is read-only: the CSI driver mounts the filesystem read-write on the node, so ext4 replays its journal there.

- **SQLite in WAL mode, such as Kanidm.** A crash-consistent copy holds `-wal` and `-shm` files, and SQLite cannot open it on a read-only mount. Copy the database and both files to `/scratch` and run `PRAGMA integrity_check` on the copy. On 2026-11-08 Kanidm's copy returned `ok` with 122 tables and 323 `id2entry` rows.
- **PostgreSQL.** Run `pg_controldata -D <pgdata>` from the cluster's own CNPG image as uid 26, and compare the database system identifier and timeline with `kubectl -n <ns> get clusters.postgresql.cnpg.io <cluster> -o jsonpath='{.status.systemID} {.status.timelineID}'`. A primary's copy has no `standby.signal` and reports `in production`, because the snapshot is crash-consistent. Starting PostgreSQL on a copy is covered by the [2026-09-30 Visionect drill](visionect-migration.md#restore-drill-2026-09-30).

### 3. Verify

- Workload comes back healthy
- Application-level smoke test (DB query, dashboard load, etc.)
- New backup runs that night and shows up alongside the restored volume

### 4. Cleanup

- An inspection copy uses a `Retain` PV, so deleting its claim leaves the volume behind. Stop any pod still using the claim, then delete the claim, the PV and the Longhorn volume:

  ```sh
  kubectl -n <ns> delete pvc <claim>-restore
  kubectl delete pv <claim>-restore
  kubectl -n longhorn-system delete volumes.longhorn.io <claim>-restore
  ```

  Then confirm nothing is left. **Drilled** on 2026-11-08: Longhorn removed the volumes, engines, replicas and VolumeAttachments within 35 seconds, and no backup volume or backup was created for either copy. The drill ran equivalent queries rather than these exact commands.

  ```sh
  kubectl -n longhorn-system get volumes.longhorn.io,engines.longhorn.io,replicas.longhorn.io | grep <claim>-restore
  kubectl get volumeattachments,pv | grep <claim>-restore
  kubectl -n longhorn-system get backupvolumes.longhorn.io -o jsonpath='{.items[*].spec.volumeName}' | tr ' ' '\n' | grep <claim>-restore
  ```

- If you scaled down a workload, ensure it scales back to declared replicas

## Disaster recovery: rebuild the cluster and restore data

Use this when all three nodes are lost or wiped and the NAS backup share is intact. It rebuilds Talos and Flux from this repository, then restores volume data from the Longhorn backups.

**If the NAS is also lost,** the Longhorn backup store has an off-site copy in Backblaze B2, taken daily at 10:00 UTC. Restore it first by following [Off-site backup from Athena](../../synology/offsite-backup/README.md#restore), and serve the directory that contains `backupstore/` over NFS.

The replacement NFS server must reuse `10.32.25.5`, or its address must first receive a reviewed explicit `/32` route in `kubernetes/apps/longhorn-system/longhorn/app/networkattachmentdefinition.yaml`. Being on VLAN 25 or in `10.32.25.0/24` is insufficient: the pods use `/28` addresses and strict `rp_filter`. A NAD edit applies only to newly created pods; commit the reviewed route and confirm Flux has applied it before recreating affected manager and instance-manager pods through the [storage-network cutover procedure](longhorn-storage-network-cutover.md). Substitute the replacement address for `10.32.25.5` in that procedure's route checks and backup acceptance target. Verify that every affected pod routes to the replacement through its storage attachment (`lhnet1` for instance-managers, `net1` for managers) and can reach its NFS export before restoring. Check the replacement's NFS export permissions for the storage pod and node addresses too. In the step 4 commit, also change `backupTargetURL` in `kubernetes/apps/longhorn-system/longhorn-config/app/backuptarget.yaml` to that NFS URL, so the Flux-managed `default` target points at the restored store. Do not add it as a second target.

Serving the restored store over NFS and restoring through a repointed `default` target are both **undrilled**. What was **drilled**, on 2026-10-05 ([restore drill](../../synology/offsite-backup/README.md#restore-drill-2026-10-05)): restoring one Kanidm volume's backups from B2 with Kopia, serving them over S3 from a throwaway versitygw pod, and rebuilding the volume as a disk image with the engine's `restore-to-file` command, outside Longhorn's control plane. A full restore of the store is **undrilled**. The media and manuals shares are not in the off-site copy and are gone with the NAS.

### What has been exercised

Do not read this section as a tested procedure. Each step below is tagged with one of these:

| Tag | Meaning |
|---|---|
| **Drilled** | Performed on this cluster, with the date and record linked. |
| **Undrilled** | Traced from the Taskfiles, scripts and manifests, or the intended procedure. Never run end to end. |

- The cluster was created on 2026-04-24. No rebuild from `task bootstrap:talos` and `task bootstrap:apps` is recorded since, and `scripts/bootstrap-apps.sh` has changed since then. Steps 1–7 are **undrilled**.
- One thing was **drilled**, on 2026-09-30 ([Visionect restore drill](visionect-migration.md#restore-drill-2026-09-30)): restoring the `visionect-db-1` and `visionect` backups into new single-replica volumes in a disposable namespace, and starting PostgreSQL on the restored database volume. Everything else, including the same restore for any other application, is **undrilled**.
- On 2026-11-08 ([#224](https://github.com/kelchm/home-lab/issues/224)), on the running cluster: [Inspect a copy first](#1-restore-through-an-explicit-volume) for Kanidm replica 0 and `bambuddy-db-1`, with file-level checks only, and the [Kanidm restore and reseed](kanidm-restore.md#restore-drill-2026-11-08) in a disposable Kaniop cluster. Both are **drilled**. Neither rebuilt anything, restored over a live claim or exercised the rebuild steps below.
- `task bootstrap:apps` could not finish on a clean cluster ([#758](https://github.com/kelchm/home-lab/issues/758)). The bootstrap now installs Multus itself. That was tested on 2026-10-05 on a disposable three-node Talos v1.13.11 cluster of PVE guests, which overrode the NIC selection, dropped the node patches and volume configs, skipped `sops-age` and never synced this repository. On this cluster's hardware it is **undrilled**; those checks and cold image-pull timing are acceptance criteria in [#224](https://github.com/kelchm/home-lab/issues/224). Step 5 says what to check if it stalls.
- Whole-cluster recovery time is unmeasured. Single-volume restores took 16 seconds for 172 MB and 53 seconds for 1.28 GB on 2026-11-08. Backups run daily at 07:00 UTC, so data loss is one day when the schedule was healthy and longer if backups were failing before the outage; record the timestamp of each backup you restore. [Measured data age](#measured-data-age-2026-11-08) has the observed values. The drill and its measurements are tracked in [#224](https://github.com/kelchm/home-lab/issues/224).

### Prerequisites

Confirm all of these before touching a node.

| Need | Where it comes from |
|---|---|
| `age.key` | 1Password item `k8s-prod-sops-age-key`. Save it as `age.key` in the repository root. It decrypts `talos/talsecret.sops.yaml` and every Secret in the repository. Without it nothing below works and every secret must be reissued. |
| This repository | `https://github.com/kelchm/home-lab`. Flux syncs `main` over anonymous HTTPS, so GitHub must be reachable and the repository public. |
| Tools and environment | `mise trust && mise install` installs the versions pinned in `.mise.toml`. Work in a shell with mise activated, or prefix each command with `mise exec --`: `.mise.toml` is what points `sops`, `kubectl`, `flux` and `talosctl` at `age.key`, `kubeconfig` and `talos/clusterconfig/talosconfig` in this repository. On macOS also `brew install bash`; `task bootstrap:apps` refuses to run without it. |
| Network | VLAN 30 on the node 1GbE ports, VLAN 25 on the 2.5GbE ports, and UniFi BGP, as in [architecture.md](../architecture.md#bootstrap-sequence) step 1. Node addresses and the API VIP `10.32.30.8` are static in `talos/cluster.yaml` and `talos/patches/<node>/machine.yaml`. |
| Matching hardware | `talos/patches/<node>/machine.yaml` selects each node's install disk by serial number and its primary NIC by MAC address. If a disk or node was replaced, edit it first, together with that node's `talos/patches/<node>/network-extras.yaml` (storage NIC MAC address and `br-storage` bridge) and the `devices` pattern in the Cilium HelmRelease if the NIC is no longer named `eno*`. |
| NAS | Athena up at `10.32.25.5`, exporting `backups-k8s-prod` with the rules under [Backup target](#backup-target), plus the media and manuals shares. |
| Talos installer USB | `https://factory.talos.dev/image/<schematic-id>/<talos-version>/metal-amd64.iso`. The schematic ID is the SHA-256 of `talos/schematic.yaml` (and the path segment in `defaultInstallImage` in `talos/cluster.yaml`); the version is `talosVersion` in `talos/talenv.yaml`. |

### External dependencies

Everything a full recovery needs from outside the cluster, as recorded in this repository on 2026-11-08. **Gap** marks a dependency whose own loss has no documented recovery path.

| Dependency | Where it lives | Recovery path |
|---|---|---|
| Cluster age key | 1Password `k8s-prod-sops-age-key`, plus a copy on a separate device. Decrypts `talos/talsecret.sops.yaml` and every `kubernetes/` Secret, including the Cloudflare, BGP and Flux webhook credentials below. | [Prerequisites](#prerequisites). **Gap:** the separate device is not named, and losing both copies means reissuing every secret; no procedure covers that. |
| NAS age key | `/volume1/docker/doco-cd/sops_age_key` on Athena and 1Password `athena-doco-cd-sops-age-key`. Decrypts `synology/**/*.sops.env`: the Kopia repository password, B2 key, healthchecks.io ping URL and object-store credentials. | [doco-cd](../../synology/platform/doco-cd/README.md#nas-age-key). |
| `talsecret` | `talos/talsecret.sops.yaml` in Git, encrypted to the cluster age key. | Procedure steps 1 and 3. |
| 1Password | Vaults `Private` and `Project - home-lab`: both age keys, the Kopia repository password, the B2 master key, the healthchecks.io API key, object-store and UniFi credentials. | **Gap:** account recovery (Emergency Kit, second device) is not documented here, and this one account holds both age keys. |
| NAS (Athena) and its NFS export | `10.32.25.5`; export rules under [Backup target](#backup-target); also hosts the CloudNativePG object store and the off-site job. | NAS lost: restore the stores from B2 to another machine ([off-site restore](../../synology/offsite-backup/README.md#restore)); serving them over NFS is undrilled. **Gap:** rebuilding Athena itself (DSM, shares, export rules, doco-cd, `s3-storage`) on new hardware is undocumented, and the media and manuals shares have no off-site copy. |
| Backblaze B2 and Kopia | Bucket `athena-home-kelch-io`; repository password `athena-kopia-repository` and master key `blackblaze-master-key` in 1Password. | [Off-site restore](../../synology/offsite-backup/README.md#restore), drilled for one volume on 2026-10-05. **Gap:** the Backblaze account login and its second factor are the last line of defence, with no recovery procedure. |
| Cloudflare | `kelch.io` DNS, the tunnel, and API tokens for cert-manager DNS-01 (`cert-manager-secret`) and external-dns (`cloudflare-dns-secret`); tunnel credentials in `cloudflare-tunnel-secret`. All three are SOPS Secrets in Git. | Flux reapplies the Secrets after a rebuild, and cert-manager reissues certificates. **Gap:** account recovery, and reissuing a revoked token or tunnel, are undocumented. |
| LAN DNS | The UniFi gateway answers static infrastructure records and forwards app names to `k8s-gateway` ([DNS plan](../architecture.md#dns-plan)). | The cluster-derived records come back with the cluster. **Gap:** the gateway's static records are not exported to Git. |
| UniFi and BGP | Gateway ASN 65000 peering with the nodes; FRR config in [`network/unifi/frr.conf`](../../network/unifi/frr.conf); MD5 password in `kubernetes/apps/kube-system/cilium-bgp/app/bgp-secret.sops.yaml`. | [UniFi README](../../network/unifi/README.md) reapplies FRR. **Gap:** the rest of the console's configuration (VLANs, zones, firewall policies, DHCP reservations) has no documented backup or restore. |
| GitHub and Flux | Public repository, synced by Flux over anonymous HTTPS with no deploy key. The webhook Receiver token in `kubernetes/apps/flux-system/flux-instance/app/secret.sops.yaml` must match the repository webhook's secret. | Nothing to restore while GitHub is up. **Gap:** no mirror; without GitHub, a local clone is the only copy and the FluxInstance sync URL must change. |
| Container registries | Public images from `ghcr.io` (most), `docker.io`, `quay.io`, `registry.k8s.io` and `mirror.gcr.io`; no pull secrets. Spegel shares images only between the running nodes. | **Gap:** no local mirror, so a cold rebuild pulls everything from the Internet, subject to Docker Hub's anonymous rate limit; cold-pull time is unmeasured ([#224](https://github.com/kelchm/home-lab/issues/224)). |
| healthchecks.io | Checks `k8s-prod Watchdog` and `Athena off-site backup`, declared in [`healthchecks/checks.json`](../../healthchecks/checks.json); API key `healthchecksio-home-lab-rw` in 1Password; ping URLs in SOPS. | [Alerting](alerting.md#healthchecksio-checks). Pause the Watchdog check during a planned rebuild. |
| Talos Image Factory | `factory.talos.dev` builds the installer from the schematic ID in Git. | **Gap:** no local copy of the installer image is kept. |

### Measured data age (2026-11-08)

Data age at recovery (RPO), measured from timestamps over 2026-11-01 to 2026-11-08 UTC, a week in which every scheduled job succeeded. Each missed run adds a day to the worst case. Targets are not set here.

| Tier | Evidence | Typical age | Worst observed |
|---|---|---|---|
| Longhorn backups on the NAS | 33 backed-up volumes, 7 daily and 1 weekly backup each, every one `Completed`. `snapshotCreatedAt` between 07:00:06 and 07:03:35; uploads finished within 29 seconds. | 0–24 hours, by time of day | 24.04 hours between consecutive snapshots |
| CloudNativePG WAL on Athena | `cnpg_pg_stat_archiver_seconds_since_last_archival` over 7 days, both databases; no failed archivals. | About 2.5 minutes (median) | 301 seconds, the 5-minute archive timeout |
| CloudNativePG base backups | Daily from the standby: Visionect at 08:30, about 3.5 minutes; Bambuddy at 08:40, about 18 seconds. 9 of 9 completed each since 2026-10-30. | Sets the WAL replay length, not the data age | 24 hours of WAL to replay |
| Kanidm online backups | Seven files written at 05:00:00 UTC on 2026-11-01 to -07, read from replica 0's restored volume. Each reaches the NAS inside the 07:00 Longhorn backup. | 0–24 hours on the volume; 2–26 hours on the NAS | About 26 hours on the NAS |
| Off-site copy in B2 | Kopia runs from 2026-10-31 to -11-07 all completed. Longhorn source: 6m24s–14m35s, done by 10:06–10:15. Object store: 1m24s–33m01s, done by 10:11–10:45. | Longhorn data about 3–27 hours; database WAL about 0–24 hours | Longhorn data about 27h15m; database WAL about 24h40m |

Off-site timings come from the `offsite-backup-kopia-1` container log on Athena; the healthchecks.io history was not read, because it needs the API key.

### Recovery targets

Adopted on 2026-11-08 ([#224](https://github.com/kelchm/home-lab/issues/224)): the targets are what the current schedule delivers, as measured above. This is a home lab, so tighter targets are not worth more frequent backups. If one application needs less data loss, give that application its own schedule rather than changing these.

| Scenario | Data loss (RPO) | Downtime (RTO) |
|---|---|---|
| One application or volume lost, cluster healthy | 24 hours for application data; 5 minutes for the CloudNativePG databases through point-in-time recovery | About 1 hour of hands-on work. Single-volume restores took under a minute on 2026-11-08 |
| Cluster lost, NAS healthy | As above | About a day. Not measured: the whole-cluster rebuild has not been drilled |
| Cluster and NAS lost | About 27 hours for Longhorn data and about 25 hours for the databases, from the B2 copy | A few days, mostly replacing the storage. Downloading every volume except VictoriaMetrics, VictoriaLogs and Jellyfin takes about 42 minutes, and the full store about 3.7 hours ([off-site restore](../../synology/offsite-backup/README.md#restore)) |

If a restored backup turns out bad, restore the previous daily backup, then the weekly one; for a CloudNativePG database, choose an earlier recovery target instead. Whenever you are not sure which backup is good, [inspect a copy first](#1-restore-through-an-explicit-volume) and leave the live claim in place.

### Procedure

Run every command from the repository root.

1. **Check the key.** `sops -d talos/talsecret.sops.yaml > /dev/null` must exit 0. *Undrilled.*
2. **Boot all three nodes from the USB installer** and leave them in maintenance mode. `talosctl -n 10.32.30.11 get disks --insecure` must answer for each node address. Installing wipes the whole system disk, including the Longhorn data partition, so do not continue on a node whose replicas you still need. *Undrilled.*
3. **`task bootstrap:talos`.** It generates the node configs from the committed `talsecret.sops.yaml`, applies them to the nodes in maintenance mode, bootstraps etcd, and writes `kubeconfig` to the repository root. The etcd and kubeconfig steps retry every 10 seconds without a limit; nodes need several minutes to install and reboot. Done when `kubectl get nodes` lists three nodes. They stay `NotReady` until step 5 installs the CNI. *Undrilled.*
4. **Hold back paired and special-bootstrap applications before Flux first syncs.** Bambuddy's database refers to files on its `bambuddy` claim, and Visionect's server needs its `visionect` claim (`visionect-logs` is excluded from backups and starts empty). Each Cluster manifest restores its database from the CNPG archive the moment Flux first creates it, to the newest point unless `recoveryTarget` is set, and CloudNativePG reads that only at creation. Their volumes come back later, from a nightly Longhorn backup, so the database and file restore points must be chosen before either application is created. In addition, if `kubernetes/apps/personal/hangar/app/cluster.yaml` still declares `bootstrap.initdb`, creating it on first sync would initialize an empty Hangar database instead of recovering from `hangar-db-pg18` on Athena; and `trmnl-trials/byos-next` and `trmnl-trials/terminus` refuse to start on an empty excluded `*-pg19` PVC without their `.trmnl-pg19-restored` marker. Push one commit to `main` that sets `spec.suspend: true` in `kubernetes/apps/printing/bambuddy/ks.yaml`, `kubernetes/apps/iot/visionect/ks.yaml`, `kubernetes/apps/printing/bambuddy/app/helmrelease.yaml`, `kubernetes/apps/iot/visionect/app/helmrelease.yaml`, `kubernetes/apps/personal/hangar/ks.yaml` (while `hangar-db` uses `bootstrap.initdb`), and `kubernetes/apps/trmnl-trials/ks.yaml` (or the `byos-next` and `terminus` HelmReleases). Flux then creates none of those held Kustomizations' objects on first sync. *Undrilled.*
5. **`task bootstrap:apps`.** Do not run `flux bootstrap`: Flux here is installed and owned by Flux Operator through the bootstrap Helmfile. The task waits up to 10 minutes for three nodes to register, creates the namespaces, applies the `sops-age` Secret to `flux-system`, applies the bootstrap CRDs, then installs Multus with its `cni-ready-untaint` DaemonSet, Cilium, CoreDNS, Spegel, cert-manager, Flux Operator and the FluxInstance in that order. It is safe to rerun after a failure. Done when it logs `The cluster is bootstrapped and Flux is syncing the Git repository`. *Undrilled.*

   **Multus step ([#758](https://github.com/kelchm/home-lab/issues/758)):** nodes register with the `node.multus.io/not-ready` taint and stay `NotReady` until Multus writes `/etc/cni/net.d/00-multus.conf`, so nothing that needs a pod network can start before Multus does. Three things in the repository cover that. The Helmfile applies `kubernetes/apps/kube-system/multus/app`, the same kustomization Flux owns afterwards, before it installs Cilium: the Multus pods are what create `/etc/cni/multus/net.d`, which the Cilium agents mount and the kubelet cannot create. `cilium-operator` tolerates the taint, so the Cilium release can finish. Before CoreDNS the Helmfile waits up to 10 minutes each for the `cni-ready-untaint` pods to start and for every node to be `Ready`. The `kube-multus-ds` pods exit and restart until Cilium has written its config, and the `cilium` pods log `mkdir /etc/cni/multus: read-only file system` until a Multus pod has started on their node; both are expected and clear on retry, so the Cilium step is allowed 10 minutes. *Tested on a disposable PVE cluster on 2026-10-05; undrilled on this hardware.*

   If the task stalls, find what is `Pending` or stuck in `Init` and which taints remain, then read the pod's events and the node's `Ready` message for the cause. The cases seen or expected: `cilium` pods still in `Init` after several minutes with `mkdir /etc/cni/multus: read-only file system` (Multus has not started on that node; check the `kube-multus-ds` pods, and apply the kustomization by hand if they are missing); `cilium-operator` Pending on the Multus taint (the toleration is not in effect); nodes `Ready` but still tainted `node.multus.io/not-ready` with `coredns` Pending (`cni-ready-untaint` has not started or cannot patch the node; check its pods and logs). Rerun the task afterwards. *Undrilled.*

   ```sh
   kubectl -n kube-system get pods -o wide
   kubectl get nodes -o custom-columns='NAME:.metadata.name,READY:.status.conditions[?(@.type=="Ready")].status,TAINTS:.spec.taints[*].key'
   kubectl describe node <node> | grep -A8 Conditions
   kubectl apply --server-side --force-conflicts -k kubernetes/apps/kube-system/multus/app
   ```
6. **Wait for Flux and Longhorn.** *Undrilled.*

   ```sh
   flux get kustomizations -A
   kubectl -n longhorn-system get backuptargets.longhorn.io default
   ```

   Continue when the `longhorn` and `longhorn-config` Kustomizations are Ready and the BackupTarget shows `AVAILABLE true`. `longhorn-config` applies the BackupTarget and RecurringJobs only after the HelmRelease has installed Longhorn's CRDs. Flux has by now started every application except those held in step 4 on a new, empty volume. That is expected; step 8 replaces those volumes.
7. **Stage the held applications**, one at a time, before releasing them. *Undrilled*, including CloudNativePG recovery to a `targetTime` taken from a Longhorn backup. If `personal/hangar` was held in step 4 because `kubernetes/apps/personal/hangar/app/cluster.yaml` still used `bootstrap.initdb`, switch `cluster.yaml` to `bootstrap.recovery` pointing at `hangar-db-pg18` on Athena (per [hangar.md](hangar.md)) before removing `spec.suspend: true` from `kubernetes/apps/personal/hangar/ks.yaml`. Keep `trmnl-trials` (or `byos-next` and `terminus`) suspended until deliberately retired or reinitialized. For `printing/bambuddy` and `iot/visionect`:
   1. **Choose the restore points.** For each of `printing/bambuddy` and `iot/visionect` (`iot/visionect-logs` is excluded from backups and starts empty), find the backup to restore as in [Restore one claim](#restore-one-claim) step 1. Record each backup's name, URL and `snapshotCreatedAt`, the moment its data was captured; `backupCreatedAt` is when the upload finished, which can be minutes later:

      ```sh
      kubectl -n longhorn-system get backups.longhorn.io <backup-name> -o jsonpath='{.status.snapshotCreatedAt}{"\n"}'
      ```

   2. **Set the recovery target and create the database only.** In `kubernetes/apps/printing/bambuddy/app/cluster.yaml`, add `recoveryTarget.targetTime` under `bootstrap.recovery`, set to the `bambuddy` backup's `snapshotCreatedAt` in RFC 3339 form, for example `"2026-11-06T07:00:41Z"`. Remove `suspend: true` from the application's `ks.yaml` and leave it on its HelmRelease. Visionect needs no target unless its files must match a past database state; without one it takes the newest archived state. To match them, set `recoveryTarget.targetTime` the same way in `kubernetes/apps/iot/visionect/app/cluster.yaml` from the `visionect` backup's `snapshotCreatedAt`, and check and release it as below. Push. Flux creates the Cluster, which recovers to the target, while the suspended HelmRelease starts no application and creates no claim. The Kustomization's HelmRelease health check fails until release; that is expected.
   3. **Restore the claims** with [Restore one claim](#restore-one-claim) step 3, including the Helm adoption metadata, and wait for each restore with only the first command of step 4. Do not scale or resume anything yet: the release step below starts the application. Skip step 2: no claim exists yet.
   4. **Check the pair before the application starts.** The Cluster is healthy (`kubectl -n printing get clusters.postgresql.cnpg.io bambuddy-db`) and its recovery stopped at the target, not at the end of the archive: the newest timestamps in the application's tables are no later than the target. Mount the restored claim from a debug pod as in [Inspect](#2-inspect) and check that the files of the newest archive records in the database are present. Do not drop the target to get past a failure. If the recovery job fails because no completed base backup predates the target, an earlier target cannot help: choose a newer Longhorn backup taken after a completed base backup, or use the Longhorn database fallback under [Restore order](#restore-order) group 2. If PostgreSQL reports that recovery ended before the target, the archived WAL stops short of it: choose an earlier Longhorn backup.
   5. **Release.** Push one commit that removes `suspend: true` from the HelmRelease and removes `recoveryTarget` from `cluster.yaml`. CloudNativePG reads the target only at creation, so removing it changes nothing on the running Cluster; leaving it would send a future rebuild back to this moment. Check that the application is Ready and shows its old data.
8. **Restore every other claim** in the order under [Restore order](#restore-order), using [Restore one claim](#restore-one-claim). *Undrilled.*
9. **Verify.** Every unsuspended Kustomization is Ready (any `trmnl-trials` trial releases held in step 4 stay suspended until retired or explicitly reinitialized), each restored application shows its old data, and after the next 07:00 UTC run every restored volume has a new backup (`kubectl -n longhorn-system get volumes.longhorn.io -o custom-columns='PVC:.status.kubernetesStatus.pvcName,LAST:.status.lastBackupAt'`). Volumes listed under [Group membership and opt-out](#group-membership-and-opt-out) stay excluded; `observability/vmsingle`, `observability/victoria-logs-single`, `iot/visionect-logs`, `ai/lemon-manuals-mcp` `search`, and `personal/photon` start empty. *Undrilled.*

### Restore one claim

**Undrilled** as written. The 2026-09-30 drill used the same three kinds of object, but with one replica, a new volume name, a disposable namespace and a recurring-job label that kept the volume out of backups. The 2026-11-08 drill ran steps 1 and 3 with two replicas, in the [inspect-a-copy](#1-restore-through-an-explicit-volume) shape: renamed objects in a disposable namespace. Reusing the backup volume's name, replacing a claim Flux already created, and the Helm ownership metadata have not been exercised.

1. List what the backup target holds. A backup volume is named after the old cluster's PV, so match on the claim it recorded:

   ```sh
   kubectl -n longhorn-system get backupvolumes.longhorn.io -o json | jq -r '
     .items[] | [((.status.labels.KubernetesStatus // "{}") | fromjson | "\(.namespace)/\(.pvcName)"),
     .spec.volumeName, .status.lastBackupAt, .status.size] | @tsv' | sort
   ```

   A claim can appear more than once. Rows whose volume name is a PV in the rebuilt cluster (`kubectl get pv`) are the new, empty volumes, which join the daily backup as soon as they exist: never restore from those. Of the remaining rows, take the one with the newest backup from before the outage; older ones belong to volumes deleted earlier. Note the volume name and size in bytes, then get the backup URL and pick a backup created before the outage:

   ```sh
   kubectl -n longhorn-system get backups.longhorn.io -l backup-volume=<backup-volume-name> \
     --sort-by=.status.backupCreatedAt -o custom-columns='CREATED:.status.backupCreatedAt,URL:.status.url'
   ```

2. Stop the application and remove its empty claim. Deleting the claim deletes the empty volume.

   ```sh
   flux suspend kustomization <app> -n <ns>
   flux suspend helmrelease <app> -n <ns>   # skip if the application has no HelmRelease
   kubectl -n <ns> scale <deployment|statefulset>/<name> --replicas=0
   kubectl -n <ns> get pods   # wait until the application's pods are gone
   kubectl -n <ns> delete pvc <claim>
   ```

   Note the replica count before scaling down. A workload owned by an operator (Kanidm, and the VictoriaMetrics `VMSingle` and `VMAlertmanager`) is scaled through its custom resource instead; the operator reverts a direct scale. VictoriaLogs is a plain StatefulSet.

3. Create the volume, PV and claim. Naming the volume after the backup volume keeps new backups in the existing backup history.

   ```yaml
   apiVersion: longhorn.io/v1beta2
   kind: Volume
   metadata:
     name: <backup-volume-name>
     namespace: longhorn-system
   spec:
     fromBackup: "<backup-url>"
     size: "<size-in-bytes>"
     numberOfReplicas: 2
     frontend: blockdev
   ---
   apiVersion: v1
   kind: PersistentVolume
   metadata:
     name: <backup-volume-name>
   spec:
     capacity:
       storage: <claim-size>
     accessModes: [ReadWriteOnce]
     persistentVolumeReclaimPolicy: Retain
     storageClassName: longhorn
     claimRef:
       namespace: <ns>
       name: <claim>
     csi:
       driver: driver.longhorn.io
       fsType: ext4
       volumeHandle: <backup-volume-name>
   ---
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: <claim>
     namespace: <ns>
   spec:
     accessModes: [ReadWriteOnce]
     storageClassName: longhorn
     volumeName: <backup-volume-name>
     resources:
       requests:
         storage: <claim-size>
   ```

   For a claim that a Helm chart creates (every `media`, `ai`, `personal`, and `iot` application claim except `broadsheet`, plus Grafana and Bambuddy's archive), also add the label `app.kubernetes.io/managed-by: Helm` and the annotations `meta.helm.sh/release-name: <release>` and `meta.helm.sh/release-namespace: <ns>`, so the release can adopt it.

4. Wait for the restore, then start the application:

   ```sh
   kubectl -n longhorn-system get volumes.longhorn.io <backup-volume-name> -w \
     -o custom-columns='STATE:.status.state,RESTORING:.status.restoreRequired'   # until detached and false
   kubectl -n <ns> scale <deployment|statefulset>/<name> --replicas=<previous-count>
   flux resume helmrelease <app> -n <ns>
   flux resume kustomization <app> -n <ns>
   kubectl -n <ns> get pods   # until Running and Ready
   ```

   Scale back explicitly: resuming does not undo the manual scale, because the Helm release itself has not changed.

### Restore order

Claims and sizes reflect the active backed-up Longhorn inventory (2026-12-26). Restore each group before the one below it.

| Order | Application | Claims | Notes |
|---|---|---|---|
| 1 | `identity/kanidm` | `kanidm-data-kanidm-default-0`, `-1`, `-2` (2Gi each) | Sign-in for every other application. Follow [All claims lost](kanidm-restore.md#all-claims-lost): restore replica 0's claim only, then let replicas 1 and 2 start empty and reload from it. Restoring all three from their own backups would let the replicas replicate inconsistent states into each other. **Undrilled** in a rebuild. The restore-and-reseed sequence it relies on was **drilled** on 2026-11-08 in a disposable cluster, from an online backup ([record](kanidm-restore.md#restore-drill-2026-11-08)). |
| 2 | CNPG databases | `iot/visionect-db-*` (30Gi each), `printing/bambuddy-db-*` (20Gi each), `personal/dawarich-db-*` (20Gi each), `personal/hangar-db-*` (20Gi each); inventory actual PVC UIDs | Procedure steps 4 and 7 hold the paired consumers (`visionect`, `bambuddy`) back until their claims are restored; otherwise they run against the recovered database with empty application volumes. Where the store has a completed base backup, do not restore these claims: `visionect-db`, `bambuddy-db`, and `dawarich-db` declare `bootstrap.recovery` and bootstrap directly from the Barman Cloud store on Athena, restoring the newest base backup and replaying archived WAL; see [cnpg-backup-restore](cnpg-backup-restore.md#2-after-the-cluster-or-the-whole-kubernetes-cluster-is-rebuilt) (**drilled** on scratch clusters only). `personal/hangar-db` currently still declares `bootstrap.initdb` until switched to `bootstrap.recovery` per [hangar.md](hangar.md), so during DR its `cluster.yaml` must be switched to `bootstrap.recovery` pointing at `hangar-db-pg18` before Flux creates it (or it will initialize empty). Native recovery needs `s3-storage` on Athena, or a served copy of its share when Athena is lost too. **Before a cluster's first completed base backup, that recovery path is unavailable:** WAL alone cannot bootstrap a database, so use the Longhorn fallback below. Longhorn backups remain a reduced secondary fallback: once a standby PVC is opted out live per [#2055](https://github.com/kelchm/home-lab/issues/2055), only one instance PVC per cluster gets nightly Longhorn backups, and an unmaintained switchover, failover, or PVC replacement can leave the current primary opted out and only a standby copy backed up. Always prefer Barman Cloud native recovery, and check/move the standby exclusion after role changes. If using the Longhorn fallback, inspect the recovered PGDATA and confirm a primary copy without `standby.signal`; do not guess from its instance number or start an isolated standby expecting it to promote itself. If zero or multiple copies appear primary, or their backup-time roles and intended recovery point cannot be established, stop with consumers still off: absence of `standby.signal` alone does not select the authoritative copy. Standby-volume recovery is undrilled. Restore the selected primary backup to a scratch claim, start PostgreSQL on it as in the [2026-09-30 drill](visionect-migration.md#restore-drill-2026-09-30) (**drilled** to that point for `visionect-db` only), `pg_dump --format=custom` each application database, load it into a fresh `bootstrap.initdb` cluster with the `pg_restore` invocation in [visionect-migration](visionect-migration.md#phase-3-cold-cutover) (**undrilled**), take a completed manual base backup, and restore `bootstrap.recovery`. |
| 3 | `iot/visionect`, `printing/bambuddy` | `visionect` (5Gi), `bambuddy` (100Gi) | Restored in procedure step 7, which pairs Bambuddy's archive with its database recovery target before either starts; see also [bambuddy-bootstrap](bambuddy-bootstrap.md#backup-and-restore-drill). `visionect-logs` (4Gi) is excluded and starts empty. |
| 4 | `iot/broadsheet`, `personal` | `iot/broadsheet` (20Gi; declared in Git, not by Helm), `personal/dawarich` storage (20Gi), `personal/lurker` data (10Gi) | `broadsheet` holds archived newspaper PDFs; `dawarich` holds uploaded location imports/exports; `lurker` holds IRC bouncer accounts and message history. |
| 5 | `media` | `prowlarr` first, then `sonarr`, `radarr`, `lidarr`, `qbittorrent`, `sabnzbd`, `bazarr`, `seerr-config`, `navidrome` (5Gi each), `jellyfin` (20Gi) | Needs the NAS media share. `jellyfin-cache` (40Gi) is excluded; after restoring `jellyfin`, refresh metadata with *Search for missing metadata* and run the *Generate Trickplay Images* task (manually uploaded custom artwork under `/config/metadata` is not reconstructed automatically). |
| 6 | `ai` | `ai/digikey-mcp` (100Mi), `ai/x-search-mcp` (100Mi) | Persisted OAuth refresh token caches. |
| 7 | `observability` | the `vmalertmanager` claim (1Gi), `grafana` (10Gi) | Grafana preserves UI-created service accounts and API tokens; VMAlertmanager preserves silences. `vmsingle` and `victoria-logs-single` are excluded from backups and start empty. |

Not restored: the excluded volumes listed under [Group membership and opt-out](#group-membership-and-opt-out) (`ai/lemon-manuals-mcp` `search`, `personal/photon` `data`, `ai/scrobl` `data`, `observability/vmsingle`, `observability/victoria-logs-single`, `iot/visionect-logs`, `media/jellyfin-cache`, and `trmnl-trials/*`). During a DR rebuild, hold `trmnl-trials/byos-next` and `trmnl-trials/terminus` suspended because their PostgreSQL 19 containers refuse to start on an empty PVC without the `.trmnl-pg19-restored` marker.

## Known gotchas

- **NFS server unavailable at backup time.** The job will fail; the next scheduled run retries. No automatic catch-up — if NFS was down for 3 days, you have a 3-day gap. The retain count is unaffected.
- **`retain` deletes the *backup*, not the local snapshot.** Local snapshots accumulate independently per Longhorn's snapshot retention. Keep an eye on Longhorn UI → Volume → Snapshots if disk pressure shows up.
- **Changing the backup target.** The target is the Flux-managed `default` BackupTarget CR in `backuptarget.yaml`, not the chart's `defaultSettings.backupTarget`, which Longhorn 1.7 and later ignore on an installed cluster. Changing its `backupTargetURL` is non-destructive: existing backups stay on the old store and new ones go to the new store. Longhorn re-syncs its BackupVolume and Backup records against the new store, so the backup list in the UI flaps briefly and then shows only what the new store holds.
- **Re-bootstrapped cluster sees old Backup Volumes.** This is the *point* — it's how DR works — but it can be confusing during routine drills if you delete a PVC expecting its backup history to disappear. The BackupVolume CR persists in the cluster's etcd until manually removed via UI/CRD.
- **Synology snapshot replication on the same volume is not a substitute.** It protects against bit rot on the NAS but not against Longhorn-side corruption (a bad app write that overwrites the volume gets faithfully snapshotted by both Longhorn and DSM). The independence of the backup chain is the value.
