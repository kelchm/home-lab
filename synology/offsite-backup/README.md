# Off-site backup from Athena

One [Kopia](https://kopia.io) container snapshots Athena's backup shares to a Backblaze B2 bucket every day. The bucket uses Object Lock, and the key on Athena cannot delete, so neither a compromised NAS nor a compromised cluster can destroy the off-site copy. Background and the decisions behind this are in [home-lab#297](https://github.com/kelchm/home-lab/issues/297).

State as of 2026-10-05: running on Athena. The first snapshot (90.6 GB, 81,844 files) took 7h25m at about 3.5 MB/s, and one Kanidm volume has been restored from the off-site copy without using the NAS; see [Restore drill](#restore-drill-2026-10-05).

## What is where

| Thing | Value |
|---|---|
| Bucket | `athena-home-kelch-io`, Backblaze B2 `us-west-000`, private, Object Lock enabled |
| Repository | Kopia, under `kopia/`, encrypted client-side, owner `offsite@athena` |
| Lock | Compliance mode, 30 days, renewed by daily full maintenance while data is still referenced |
| Bucket lifecycle | Hidden and superseded versions are removed 30 days later, once unlocked |
| Snapshots kept | 14 daily, 4 weekly, 3 latest (repository global policy) |
| Schedule | 10:00 UTC daily: start ping, source checks, snapshot every directory under `/sources`, full maintenance, then a ping with the exit status |
| Dead-man check | healthchecks.io `athena-offsite-backup`, cron `0 10 * * *` UTC, 3 hours grace, Pushover and email |
| Runtime state | `/volume1/docker/offsite-backup/{cache,logs,scripts,state}`; disposable |
| Metrics | `metrics` container writes `/volume1/docker/monitoring/textfile/offsite_backup.prom` (active/hidden B2 bucket bytes, Kopia snapshot size/duration/retention, per-bucket object-storage sizes, and run exit/duration) for Athena's `node-exporter` textfile collector → `vmagent` → VictoriaMetrics |

Sources:

| Mounted at | Share | Contents |
|---|---|---|
| `/sources/longhorn` | `/volume1/backups-k8s-prod/longhorn` | Longhorn backup store for `k8s-prod` |
| `/sources/object-storage/{data,meta}/<bucket>` | Explicitly mounted buckets from `/volume1/object-storage` | Selected [`s3-storage`](../s3-storage/README.md) buckets only: `k8s-prod-visionect-db`, `k8s-prod-bambuddy-db`, `k8s-prod-dawarich-db`, `k8s-prod-hangar-db`, and `visionect-re-archive` (`k8s-prod-hangar` and any unlisted buckets are never mounted) |

As of 2026-10-29 UTC, `/sources/object-storage` is mounted read-only and both live databases have accepted base backups and advancing WAL on Athena. No completed Kopia snapshot of this new source was observed at database sign-off; the subsequent normal run completed at 10:32:48 UTC with both accepted base archives and selected WAL objects verified in its immutable catalog. The [dated database runbook record](../../docs/runbooks/cnpg-backup-restore.md#first-normal-object-storage-snapshot-2026-10-29) identifies the snapshot and limits: payload readability, complete required WAL continuity and a CNPG restore from B2 remain unverified.

Before each scheduled snapshot, the job requires at least one nonempty regular `backupstore/volumes/*/*/*/volume.cfg` file in the Longhorn source, one `base/*/backup.info` file in each CloudNativePG archive (`k8s-prod-visionect-db/visionect-db-pg17`, `k8s-prod-bambuddy-db/bambuddy-db-pg18`, `k8s-prod-dawarich-db/dawarich-db-pg17`, and `k8s-prod-hangar-db/hangar-db-pg18`), and at least one nonempty Restic snapshot file under `visionect-re-archive/visionect-re/snapshots/`. Missing or empty markers log the affected archive, skip both snapshot and maintenance, and send a failure ping; the container waits for the next daily run. These checks detect missing or emptied archives, not backup integrity or freshness.

Object-storage backup selection uses an explicit mount allowlist: a new bucket on Athena stays local unless both its `data/<bucket>` and `meta/<bucket>` directories are bind-mounted read-only with `create_host_path: false` under `/sources/object-storage/` in `compose.yaml` and guarded by a nonempty marker in `check_sources` (plus `scripts/ci/test-offsite-backup.py`). Create the bucket directories on Athena before merging, because `create_host_path: false` makes Docker refuse to start the container rather than silently creating an empty directory when a bind source is missing. To add another non-S3 share, mount it read-only under `/sources/` and add a matching archive marker to `check_sources`. Every directory under `/sources/` is snapshotted on the next successful run.

Every source shares this one repository, and with it one lock period, one password and one key. Data that needs a different lock period or its own password gets a second repository under its own prefix; repositories do not deduplicate against each other. The lock period for new uploads can be changed with `kopia repository set-parameters --retention-period`, but a lock already applied to an object can only be extended.

## Credentials

| Secret | On Athena | In 1Password (Private) |
|---|---|---|
| B2 key `athena-kopia` | Yes, in `secrets.sops.env` | No; create a replacement with the master key |
| Repository password | Yes, in `secrets.sops.env` | `athena-kopia-repository` |
| healthchecks.io ping URL | Yes, in `secrets.sops.env` | No; read it back with the project API key |
| NAS age private key | `/volume1/docker/doco-cd/sops_age_key` | `athena-doco-cd-sops-age-key` |
| B2 master key | No | `blackblaze-master-key` |

The `athena-kopia` key is limited to this bucket and can list, read, write and extend locks. It has no `deleteFiles`, so Kopia's deletions only hide files and Backblaze's lifecycle rule does the removal. `secrets.sops.env` is encrypted to the NAS-scoped age recipient in [`.sops.yaml`](../../.sops.yaml); the cluster's age key cannot read it.

Edit the secrets with the NAS key:

```sh
SOPS_AGE_KEY="$(op read 'op://Private/athena-doco-cd-sops-age-key/password')" sops synology/offsite-backup/secrets.sops.env
```

## First deployment

1. Give doco-cd the NAS age key, as described in the [doco-cd README](../platform/doco-cd/README.md#nas-age-key).
2. Create the runtime directories:

   ```sh
   ssh kelchm@10.32.20.5 'sudo mkdir -p /volume1/docker/offsite-backup/cache /volume1/docker/offsite-backup/logs /volume1/docker/offsite-backup/scripts /volume1/docker/offsite-backup/state /volume1/docker/monitoring/textfile && sudo chmod 0755 /volume1/docker/offsite-backup/scripts /volume1/docker/offsite-backup/state /volume1/docker/monitoring/textfile'
   ```

3. Merge. doco-cd deploys the project, and the container waits for 10:00 UTC. To start the first upload immediately:

   ```sh
   ssh kelchm@10.32.20.5 'sudo /usr/local/bin/docker exec offsite-backup-kopia-1 kopia snapshot create /sources/longhorn'
   ```

## Check on it

```sh
ssh kelchm@10.32.20.5 'sudo /usr/local/bin/docker logs --since 26h offsite-backup-kopia-1'
ssh kelchm@10.32.20.5 'sudo /usr/local/bin/docker exec offsite-backup-kopia-1 kopia snapshot list --all'
```

A failed or missed run pages through healthchecks.io about three hours after 10:00 UTC. Backblaze's daily storage cap also stops uploads when it is reached, which shows up the same way.

## Metrics and alerting

After connecting on startup and after every scheduled 10:00 UTC run (once the healthchecks.io completion ping has already been sent), the `kopia` container exports read-only JSON snapshots (`snapshots.json`, `object_storage_data.json`) into `/volume1/docker/offsite-backup/state` under a 60-second per-command timeout. Run telemetry (`run.env`) is written after each scheduled 10:00 UTC run (so the Grafana run-status stat waits for the first scheduled run after a fresh deployment, and the 7-day active delta populates after 7 days of history). Metrics export is isolated so a timeout or export error never delays or alters the backup run or healthchecks.io ping, and never overwrites last-known-good state files.

The sibling `metrics` container (`export-metrics.py`, published into `/volume1/docker/offsite-backup/scripts` by the one-shot `publish` service) uses the existing bucket-scoped `athena-kopia` S3 key to call `ListObjectVersions` on `athena-home-kelch-io` on startup, whenever Kopia updates `/state`, and every six hours (~112 Class C calls/day across ~28 pages, well under Backblaze's 2,500 free Class C transactions/day; retries every 15 minutes on error). It atomically writes `/volume1/docker/monitoring/textfile/offsite_backup.prom` (`0644`), which Athena's `node-exporter` textfile collector exposes to `vmagent`. Because `metrics` loads `/scripts/export-metrics.py` at startup, run `docker restart offsite-backup-metrics-1` on Athena after editing `export-metrics.py` when `compose.yaml` itself did not change.

Grafana displays these series in the **Off-site backups · Backblaze B2** row on `Synology / Storage and hardware health` (`kubernetes/apps/observability/grafana/app/synology-dashboard.json`). `vmalert` rules in `kubernetes/apps/observability/metrics-ingest/app/alerts.yaml` (`offsite-backup` group) alert on missing or stale collector scrapes (including missing `longhorn` or `object-storage` snapshot metrics), stale Kopia snapshots, failed runs, B2 storage budget overruns, and >25 GB weekly source growth.

## Restore

This works from any machine with Kopia installed; Athena is not needed. Take the repository password from 1Password and create a short-lived read key for the bucket with the master key. The master key itself does not work with the S3 endpoint ("Malformed Access Key Id").

```sh
# Read key: capabilities listBuckets, readBuckets, listFiles, readFiles, readBucketRetentions, readFileRetentions
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
export KOPIA_PASSWORD="$(op read 'op://Private/athena-kopia-repository/password')"
kopia repository connect s3 --bucket athena-home-kelch-io --endpoint s3.us-west-000.backblazeb2.com \
  --prefix kopia/ --readonly --override-hostname restore --override-username restore
kopia snapshot list --all
kopia restore <snapshot-id> /path/to/restored/longhorn
```

To restore one Longhorn volume's backups instead of the whole store, restore its directory: `kopia restore <snapshot-id>/backupstore/volumes/<aa>/<bb>/<volume> <dest>/backupstore/volumes/<aa>/<bb>/<volume>`, where `<aa>` and `<bb>` are the first two pairs of hex digits of the SHA-512 of the volume name.

Add `--point-in-time=2026-10-01T00:00:00Z` to `connect` to see the repository as it was at that moment, which is how to recover after files were hidden or overwritten by a stolen key. Raise the Backblaze download cap first if the restore is larger than the free allowance.

Longhorn cannot read the bucket directly: it writes lock files into a backup store even when restoring. Serve the directory that contains `backupstore/`, not `backupstore/` itself, from somewhere writable, over NFS or through an S3 gateway. Longhorn appends `backupstore/volumes/...` to the target it is given: the live target, `nfs://10.32.25.5:/volume1/backups-k8s-prod/longhorn`, is the directory holding `backupstore/`, and `/path/to/restored/longhorn` above is its restored equivalent. The target URL is the URL of that directory, for example `nfs://<host>:/path/to/restored/longhorn`, or `s3://<bucket>@<region>/` when `backupstore/` sits at the bucket root. Then either:

- **Without a Longhorn system:** run the engine binary against it. `longhorn backup restore-to-file '<target-url>?backup=<backup>&volume=<volume>' --output-file vol.raw --output-format raw` from the `longhornio/longhorn-engine` image produces the volume as a disk image. This is the path the drill below exercised, through an S3 gateway.
- **With Longhorn:** make it the cluster's backup target and continue with the [Longhorn restore runbook](../../docs/runbooks/longhorn-backup-restore.md). Not drilled. Do this only on a cluster that does not also have the original target. Backup names are the same in both stores, and Longhorn resolves a restore by backup name, so it silently restores from the original target.

When copying a restored tree from macOS, remove the `._*` files that `tar` adds.

### Restore drill, 2026-10-05

One volume, `identity/kanidm-data-kanidm-default-0`, with the NAS used only as a checksum reference afterwards.

| Step | Result |
|---|---|
| Restore the volume's directory from B2 to a workstation with a temporary read key | 539 files, 70 MB, 17 seconds |
| Compare with the NAS copy | All 539 files identical by SHA-256 |
| Serve the copy over S3 from a throwaway versitygw pod, as a bucket `drill` with `backupstore/` at its root, and run `longhorn backup restore-to-file 's3://drill@us-east-1/?backup=backup-1ca3d4fa57d34be5&volume=pvc-d0a45a01-b999-4109-9edd-34f2a635e343'` (engine v1.12.1) | 2 GiB raw image; the gateway logged 75 block reads and the lock file being written and removed |
| Check the image | ext4, `e2fsck -fn` clean; `kanidm.db` passes `PRAGMA integrity_check`, 122 tables, 323 entries |

A first attempt through a second Longhorn backup target on `k8s-prod` restored from the NAS instead, for the reason given above; it is not counted. Not exercised: serving the restored store over NFS, a restore through Longhorn itself, a full 90 GB restore, and starting Kanidm on the restored volume.

## Recovery objectives

| | |
|---|---|
| Data age (RPO) | At worst, 27 hours plus the duration of the run in progress, when runs succeed. Longhorn backs up at 07:00 UTC and this job starts at 10:00 UTC, so when a run starts the newest off-site backup is already 27 hours old, and it stays the newest until that run completes. The first run took 7h25m. Daily runs from 2026-10-31 to 11-07 snapshotted `/sources/longhorn` in 6m24s–14m35s and `/sources/object-storage` in 1m24s–33m01s, measured from the container log. The worst observed age of off-site Longhorn data was therefore about 27h15m, and of database WAL about 24h40m; see [measured data age](../../docs/runbooks/longhorn-backup-restore.md#measured-data-age-2026-11-08). Each failed or unfinished run adds a day; the dead-man check reports those |
| Time to restore (RTO) | Not measured for the full store. On 2026-11-08 the 2026-11-07 snapshot of `/sources/longhorn` held 112.7 GB in 34 volume directories. VictoriaMetrics (55.2 GB), Jellyfin (27.2 GB) and VictoriaLogs (9.2 GB) account for 91.6 GB; every other volume totals 21.2 GB. One 1.13 GB volume directory (`visionect-db-1`) restored to a workstation in 135 seconds, about 8.4 MB/s with Kopia 0.23.1 at parallelism 8. At that rate the full store takes about 3.7 hours and the store without those three volumes about 42 minutes. These are estimates from one sample; higher parallelism was not tried ([#224](https://github.com/kelchm/home-lab/issues/224#issuecomment-6715151256)). Earlier, one 70 MB volume directory took 17 seconds |
| History | 14 daily and 4 weekly snapshots of the store, each holding Longhorn's own 7 daily and 4 weekly backups |
| Drill cadence | None fixed. Repeat the drill above after changing the Kopia version, the repository layout or the provider |

## Limits

- Closing the Backblaze account deletes everything, locked or not. The account login and its two-factor device are the last line of defence.
- A snapshot taken while Longhorn is writing can capture a backup half-written. The next day's snapshot has it complete.
- The same holds for a database base backup being uploaded during a run; they are scheduled for 08:30 and 08:40 UTC to finish well before it. A WAL segment written during a run is in the next day's snapshot, so the off-site copy of a database restores to within about a day, not 5 minutes.
- Verified on a scratch bucket on 2026-10-05: locked versions could not be deleted or have their lock shortened with the master key, and a point-in-time restore after a simulated attack matched the source. Not yet verified: removal of hidden data after 30 days.
- The first upload took longer than the dead-man check's 3-hour grace. A large new source needs the grace raised for its first run.
