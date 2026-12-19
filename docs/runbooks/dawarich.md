# Dawarich

Dawarich is Matt's private location-history archive ([#1419](https://github.com/kelchm/home-lab/issues/1419)). It runs in `personal`, a namespace for personal-data apps, at `https://dawarich.home.kelch.io` on `gateway-services`. At home, UniFi resolves the name; away, NetBird's split DNS resolves it and NetBird's existing permit to the household gateway carries the traffic. Nothing is published to the internet, and the network policy gives the pod no internet egress.

The raw Google Timeline export on Athena (`/volume1/homes/kelchm/cloud-backups/google-timeline/`) is the durable archive. Dawarich is the way to view it and to keep collecting new points; it can be replaced without losing the history.

## What runs

| Part | Detail |
|---|---|
| App | `freikin/dawarich`, one pod with a web container and a worker container. The web container runs migrations and seeds on every start, then serves; the worker runs background jobs (`sidekiq-entrypoint.sh`). Jobs used to run embedded in the web process, but after the first big import their CPU load starved the web process until health checks timed out and the site returned 503. |
| Valkey | Sidecar on `127.0.0.1:6379` holding the job queue, cache and websocket state. Not persisted: a restart of the Valkey container or a pod replacement drops queued and running jobs. Re-run an import that was in flight (delete it under Imports and upload the file again), and re-queue track generation for untracked points (below). Stats recalculate hourly on their own. |
| Database | `dawarich-db`, CloudNativePG PostgreSQL 17.11 with PostGIS 3.7.0, two instances, WAL archiving and daily base backups to Athena bucket `k8s-prod-dawarich-db`. See the [CloudNativePG runbook](cnpg-backup-restore.md). |
| Files | 20 GiB Longhorn volume at `/var/app/storage` for uploaded imports and exports. `/var/app/public`, `/var/app/tmp` and `/tmp` are scratch. |

## After the first deployment

1. **Replace the seeded admin.** On an empty database, the seeds create the admin `demo@dawarich.app` with password `safepassword`. Change both before anything else. Either sign in and change them under the account settings, or set them from the pod, with the new password stored in 1Password first. The values travel on stdin, so they appear in neither the command line nor the shell history:

   ```sh
   printf '%s\n%s\n' 'you@example.com' "$(op read 'op://<vault>/<item>/password')" |
     kubectl -n personal exec -i deploy/dawarich -c app -- bin/rails runner '
       email, password = $stdin.read.split("\n").first(2)
       User.find_by!(email: "demo@dawarich.app").update!(email: email, password: password, password_confirmation: password)'
   ```

   Self-registration is off by default (`ALLOW_EMAIL_PASSWORD_REGISTRATION`).
2. **Accept the database backups** as for the other databases: after the instances are Ready, [take a backup by hand](cnpg-backup-restore.md#take-a-backup-by-hand) and require it to complete, with objects on Athena and a nonzero last-backup metric. A base backup alone does not prove later changes are saved: also require WAL objects under `k8s-prod-dawarich-db` to keep advancing and `cnpg_collector_pg_wal_archive_status{namespace="personal", value="ready"}` to stay at 0 for at least 15 minutes, as in the [activation checks](cnpg-backup-restore.md#turn-backups-on). [WAL archiving is stalled](cnpg-backup-restore.md#wal-archiving-is-stalled) covers a failure.
3. **Permanent bootstrap.** The first start used `bootstrap.initdb`, which created the empty database and its PostGIS and pgcrypto extensions. After the first base backup completed on 2026-11-11, `cluster.yaml` switched to the `bootstrap.recovery` stanza and `cnpg.io/skipEmptyWalArchiveCheck` annotation the other databases use, so a rebuild restores the archive instead of starting empty. CloudNativePG reads the bootstrap only when it creates a data directory; the switch did not touch the running database.

## PostGIS upgrade acceptance

PostGIS 3.6.4 → 3.7.0 completed on 2026-11-12 UTC through [#1427](https://github.com/kelchm/home-lab/pull/1427), keeping PostgreSQL at 17.11. Fresh CNPG backup `dawarich-pre-postgis37-jpwfm` (Barman `20261112T035206`) was restored alongside production, with no archiver on the copy. The restored copy and its rehearsed target-image/extension upgrade matched all 289,961 points, 14,248 tracks and ordered geometry hashes. The same checks passed after production's rolling image upgrade and configured switchover to `dawarich-db-2`; SQL, spatial queries, Rails counts, HTTPS readiness and streaming replication passed. Existing degenerate track paths were unchanged. Post-upgrade backup `dawarich-post-postgis37-bx244` (Barman `20261112T040222`) completed with its final WAL confirmed archived. The scratch Cluster and claim were removed; application pod identity/restarts and the alert baseline were preserved.

An image update installs the extension binaries; it does not finish the SQL extension upgrade. Once both CNPG instances ran the target image and were Ready, `SELECT postgis_extensions_upgrade();` ran in `dawarich` on the current primary, as specified by [PostGIS's upgrade instructions](https://www.postgis.net/2026/10/PostGIS-3.7.0/). Check `pg_extension` and `postgis_full_version()` afterward. Preserve the pre-change CNPG recovery point and take a new backup after acceptance; do not assume an image downgrade reverses extension changes. A newly completed standby backup can still need its final WAL segment archived: the drill required a normal `pg_switch_wal()` on the primary and confirmation in `pg_stat_archiver` before recovery completed. The [CNPG restore procedure](cnpg-backup-restore.md#1-alongside-the-running-database) remains the recovery path.

## Dawarich 1.25 upgrade and recovery

The 2026-12-12 UTC rehearsal used Barman backup `20261212T055219` on timeline 9. The pinned 1.25.0 image applied four migrations and removed the one synthetic point without coordinates. All 292,760 original points and 14,281 tracks matched their ordered fingerprints. The France rebuild finished and a two-point GPX import completed in the isolated app. A second restore returned the 1.24.0 schema and matching history, and the 1.24.0 app read the restored points. Both databases passed `pg_amcheck`. [Qualification record](https://github.com/kelchm/home-lab/issues/1812)

Version 1.25.0 queues a permanent deletion of points with `lonlat IS NULL` and a rebuild of France achievements. Before the upgrade, count those points, check that imports and Sidekiq are idle, and [take a manual database backup](cnpg-backup-restore.md#take-a-backup-by-hand). Confirm the primary archived the backup's final WAL segment. Keep the backup ID, schema version and ordered fingerprints of point IDs, owners, timestamps and coordinates and of track IDs and paths for recovery checks.

For the rehearsal, [restore alongside production](cnpg-backup-restore.md#1-alongside-the-running-database) with the exact `backupID`, `targetImmediate: true` and `cnpg.io/skipWalArchiving: enabled`. Run the pinned image with its own Valkey, temporary storage, a fresh Rails secret and the clone's generated database credentials. Restrict the test pod to DNS and its cloned database. Verify that the cleanup removes a synthetic point with missing coordinates, the valid history matches the source and a small GPX import succeeds. Restore the same backup independently and check that 1.24 can read it.

For rollout, suspend the Dawarich HelmRelease while Flux applies the new pin. Confirm the app, worker and init container select the reviewed digest and that the upgrade strategy is `RetryOnFailure` with no remediation block. Confirm the queue is still quiet before resuming. Check HTTPS readiness, point reads, the historical fingerprints and WAL archiving. Verify the worker completes both `DataMigrations::DeletePointsWithoutCoordinatesJob` and the `Achievements::BulkCheckJob` rebuild including its per-user jobs. If a migration failed to enqueue a job, follow the [1.25.0 upgrade notes](https://github.com/Freika/dawarich/blob/1.25.0/CHANGELOG.md#1250---2026-12-10-berlin).

If recovery is needed, suspend the Dawarich Kustomization and HelmRelease, stop the application and follow the [database replacement procedure](cnpg-backup-restore.md#replace-a-database) with the verified pre-upgrade backup. Stage the previous 1.24 image with the recovery target. Resume the Kustomization first, verify the recovered schema and history, then resume the HelmRelease. Replay imports or phone fixes received after the recovery point. The image revert alone cannot restore deleted rows.

## Dawarich 1.24 upgrade

The web startup applies schema changes before it accepts requests. Before merging the 1.24 bump, confirm the worker queue is quiet, verify a database restore and suspend `HelmRelease/personal/dawarich`. The app keeps serving on 1.23 while suspended. After merging, reconcile the root `flux-system` Kustomization, then `cluster-apps` and `personal/dawarich`, in that order. Check the live HelmRelease for `spec.suspend: true`, the 1.24 app and worker image, the skip flag and `RetryOnFailure` with no remediation block. Resume only after those checks, then verify the app serves historical points, the worker is healthy and WAL archiving advances.

To return to 1.23, follow the [CloudNativePG replacement procedure](cnpg-backup-restore.md#replace-a-database) with these changes. Verify a pre-upgrade recovery point alongside production, then suspend the Dawarich Kustomization and HelmRelease and scale the app to zero. Stage the 1.23 image in Git alongside the database recovery target. After removing the old database resources as described in that procedure, resume only the Kustomization. Confirm the database is Ready, its schema and history match the recovery point, and the still-suspended HelmRelease selects 1.23. Then resume the HelmRelease and verify the web and worker against the restored database. Replay any point imports or phone fixes received after the recovery point.

`SKIP_POINT_DIMENSION_BACKFILL=1` defers flight-speed derivation and country-name linking while the schema upgrade runs. The migrations are recorded as applied. Agree on a quiet window in [#1674](https://github.com/kelchm/home-lab/issues/1674), confirm the worker is quiet and capture point and country totals and a fresh recovery point. Enqueue country linking first.

```sh
kubectl -n personal exec deploy/dawarich -c app -- bin/rails runner 'DataMigrations::LinkCountryNamesJob.perform_later'
```

Wait for `[LinkCountryNames] completed at id ...` or `tallied ... 0 can be linked` in the worker logs. A scheduled pause between batches can leave the active queue empty. Then enqueue the speed job.

```sh
kubectl -n personal exec deploy/dawarich -c app -- bin/rails runner 'DataMigrations::BackfillMissingVelocitiesJob.perform_later'
```

Check the speed job's per-import completion logs, compare the resulting totals and confirm WAL archiving advances. After both jobs finish, remove the flag so later point-dimension migrations can schedule their own backfills. Removing it replaces the pod and clears Valkey. Before reconciling, verify there are no busy workers, queued jobs, scheduled continuations or retries in Sidekiq.

## Import Google Timeline

Use the phone's own export (Google Maps → Settings → Personal content → Export Timeline data). Dawarich detects the format, including the on-device `Timeline.json`, Takeout `Records.json` and Semantic Location History. Upload it under Imports → New from a browser on the LAN; the import runs as a background job. Spot-check a few days you remember against the export.

## Re-queue track generation

Imports queue track building per day of history; a large import leaves thousands of jobs. If Valkey restarts or the pod is replaced before they finish, re-queue the remainder. It only touches points not yet in a track:

```sh
kubectl -n personal exec deploy/dawarich -c app -- bin/rails runner '
  User.find_each do |u|
    first, last = u.points.pick(Arel.sql("MIN(timestamp), MAX(timestamp)"))
    next unless first
    Tracks::ParallelGeneratorJob.perform_later(u.id, start_at: Time.zone.at(first), end_at: Time.zone.at(last), mode: :bulk, untracked_only: true)
  end'
```

It runs for every user with points; `untracked_only` makes it a no-op where tracks are complete.

## Reverse geocoding

[Photon](https://github.com/komoot/photon), from `rtuszik/photon-docker`, runs beside Dawarich in `personal` with the prebuilt US index (`REGION=usa`, about 10.6 GB compressed, rebuilt weekly upstream). Dawarich reaches it at `photon.personal.svc.cluster.local:2322`, capped at 25 lookups per second. Every location in the archive is in the US; a trip abroad needs a larger region, such as `north-america` or `planet`.

- **First start** downloads and unpacks the index before Photon listens. On 2026-11-11 it took about 14 minutes: a 9.85 GB download at about 195 Mbit/s, 7 minutes unpacking and a 15-second start. Lookups made meanwhile fail and are retried by Dawarich's nightly geocoding job.
- **Measured use** (2026-11-11): the unpacked US index is 14 GB of the 49 GB volume, so an update peaks around 38 GB. Photon uses 2.1 GiB of memory idle and peaked at 2.7 GiB during the backfill.
- **Updates**: photon-docker checks every 30 days and, with `UPDATE_STRATEGY=PARALLEL`, downloads and unpacks the new index beside the current one while Photon keeps serving, then restarts Photon briefly to switch to it. Lookups during that restart fail and are retried by the nightly geocoding job. The 50 GiB volume is sized to hold two indexes and the compressed download; the first install left 36 GB free, enough for an update by about 10 GB. It is excluded from Longhorn backups because the index can be downloaded again.
- **Backfill**: Dawarich looks up each point once and stores the result. To geocode existing points, use Settings → Background jobs → **Continue reverse geocoding**, or let the nightly job at 01:15 queue them. Either queues one job per point, about 290k for the imported history, which is why Valkey's cap is 768 MB. The 2026-11-11 backfill of 289,961 points ran at the 25-per-second cap for 3 hours 15 minutes with no failed jobs: 97.4% of points got a city and 99.9% a country (the rest are off the coast or outside any city), across 1,375 distinct cities.
- **Re-geocoding** already geocoded points after an index update is optional and manual (**Start reverse geocoding**); it redoes every point.

## Phone tracking

The Dawarich iOS app connects with the server URL and the API key from Account → API access. Dawarich accepts the key as an `Authorization: Bearer` header or as `?api_key=`. Prefer a client that sends the header: `traefik-services` drops all query strings from its access logs at the source (so neither gateway pod logs nor VictoriaLogs store query parameters from it), and Fluent Bit still redacts `api_key` on `traefik-public`, failed-mapping raw lines, and Kubernetes events, but Dawarich's own application logs are not redacted. Confirm which form the iOS app uses from its first requests before relying on it. OwnTracks (`/api/v1/owntracks/points`) and Overland (`/api/v1/overland/batches`) also work. Uploads need NetBird connected when away; the app keeps unsent points and retries. Check that the queue survives a phone restart before relying on it, as described in #1419.

## Privacy notes

- Telemetry, analytics and the update check are off on a self-hosted instance.
- Reverse geocoding and place search go to the in-cluster Photon only. Dawarich still has no internet egress, so a misconfigured geocoder fails closed rather than falling back to public Nominatim.
- The browser loads map tiles from `tyles.dwri.xyz` and fonts and sprites from `protomaps.github.io`. Those hosts see which map areas are viewed, not the stored points. Each user can point the map at another tile or style URL in the map settings.
