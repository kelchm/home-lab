# Longhorn V1 engine upgrades

Procedures for moving existing V1/blockdev volumes to the default engine of the already-installed manager, tracked in [#1282](https://github.com/kelchm/home-lab/issues/1282). The [1.13.1 manager transition](#1131-manager-transition-2026-12-15) left every volume on engine 1.12.2; [offline 1.13.1 engine upgrades](#offline-1131-engine-upgrades) is the current procedure. The 1.12.2 consolidation below is the completed historical window and remains the reference for the shared gates, canary recovery evidence, Scrobl's owned maintenance attachment and recovery.

## 1.13.1 manager transition (2026-12-15)

The [Longhorn-only Helm failure guard](https://github.com/kelchm/home-lab/pull/1863) went live first: `cleanupOnFail: false`, `timeout: 20m`, `RetryOnFailure` without remediation. [#686](https://github.com/kelchm/home-lab/pull/686) merged at 19:08:02 UTC in the owner-approved window. The old managers exited at about 19:09:15 and the new managers were Running at 19:09:29. Two upgrade leaders exited once because the admission webhook was not yet serving. The third completed the resource migration at 19:09:51, and Helm recorded release v18 `UpgradeSucceeded` at about 19:10. The three 1.13.1 instance-managers were Running by 19:11:15. Manager logs were clean from 19:11:30.

Accepted state:

- `current-longhorn-version=v1.13.1`; 28 Longhorn CRDs Established.
- The global-manager Lease renews; its three pods use the manager service account and stay off the storage network.
- The CSI attacher, provisioner (v6.4.1), resizer and snapshotter run as `longhorn-csi-service-account`; the node plugin keeps the manager account. The only sidecar permission denial is the snapshotter disabling VolumeGroupSnapshot, because the chart grants `groupsnapshot.storage.k8s.io` to the manager role rather than the CSI role; this cluster has no VolumeSnapshotClass or group-snapshot use.
- Six instance-managers: three 1.12.2 IMs still host all existing engines and replicas unchanged, and three idle 1.13.1 IMs. Every manager and IM passed the [storage-interface check](longhorn-storage-network-cutover.md#prove-each-replacement-has-the-filter). The `/28` holds nine allocations: retired manager addresses were reused and the old IMs kept theirs.
- Recurring jobs kept retain 7/4 and gained `retentionPolicy: count-based`. Automatic engine upgrades stayed at zero. Snapshots, engines and replicas were otherwise identical to the pre-merge baseline.

Measured interruption: one-second fsync writers on fresh scratch volumes on each node logged no failed writes, with a maximum gap of 2 s between entries, and all 34 consumer pods kept their identities and restart counts. CNPG streaming and WAL archiving continued, with no PostgreSQL errors. Kanidm stayed Available. Post-upgrade, scratch PVCs on each node passed provisioning, attach, a 64 MiB checksum write, online expansion to 2 GiB, a Longhorn snapshot and a clean detach. A fresh NFS backup restored on another node with a matching checksum. All scratch volumes and the scratch backup were removed.

One observation: 22 ms after a scratch volume's capacity change on k8s-prod-3, the kernel logged a single `critical medium error` reading the last 4 KiB; the ext4 online resize then succeeded and the data verified. Watch for it on production expansions.

## Offline 1.13.1 engine upgrades

Planned detaches are the default. Live replacement keeps the open [replacement-timeout bug](https://github.com/longhorn/longhorn/issues/14520) risk and needs a separate explicit choice. Each window is approved separately and names its volumes and the accepted downtime. Start with the DigiKey canary. Group the remaining claims by owning workload. Use HA databases' planned role changes and identity's one-replica-at-a-time handling only when the owner approves that availability plan. The engine motivation is the V1 [trim/unmap fix](https://github.com/longhorn/longhorn-engine/commit/8119cd0c). Mounts use no `discard` and no filesystem-trim recurring job exists, so exposure is limited to manual trims; Photon and Lemon (regenerable) currently carry removed, unpurged snapshots.

Before each workload, rerun the [gates](#gates-before-each-engine-change). Record the claim UID, volume, pod UIDs and restart counts, replicas, HelmRelease revision and an application check. Require a Completed backup from the last 24 hours, or for the canary, the restored-copy evidence below. Keep `concurrent-automatic-engine-upgrade-per-node-limit=0`.

1. Detach through the owner, preserving the claim. For a Flux HelmRelease Deployment or plain StatefulSet: `flux suspend hr <release> -n <ns>`, then `kubectl -n <ns> scale <kind>/<name> --replicas=0`. Operator-owned workloads (Kanidm, VMSingle, VMAlertmanager, CNPG) scale through their custom resource or CNPG hibernation, because the operator reverts a direct scale. CNPG instance scale-down can delete a standby's PVC. Every StatefulSet here retains claims when scaled. Never delete a PVC, force-detach or drain a node.
2. Wait for the pods to be gone and the Longhorn volume `detached`, with its attachment-ticket map empty or equal to its recorded baseline.
3. Open the frontend API forward and set `volume` and `lh_api` as in [Upgrade one volume](#upgrade-one-volume); that section's attached-state check and 1.12.2 body do not apply here. Confirm `engineUpgrade` is offered, then submit it once. Require `spec.image == status.currentImage ==` 1.13.1 and every Replica's image at 1.13.1 while detached.

   ```sh
   curl --noproxy '*' --connect-timeout 5 --max-time 30 --fail-with-body --silent --show-error \
     -H 'Content-Type: application/json' \
     --data '{"image":"docker.io/longhornio/longhorn-engine:v1.13.1"}' \
     "$lh_api/volumes/$volume?action=engineUpgrade"
   ```

4. Scale back to the recorded replicas, then `flux resume hr <release> -n <ns>` (operator-owned workloads follow their handle below). Require the original claim UID, the volume attached/healthy, one running Engine at 1.13.1 in a 1.13.1 instance-manager, `numberOfReplicas` RW replicas, the application check, and no new kernel or application I/O errors. Release the next workload only after this converges.

Detached claims (Scrobl and the two retained TRMNL PostgreSQL 18 claims) upgrade without attachment. Follow [Detached Scrobl](#detached-scrobl) for Scrobl's schedule and ticket checks. If a step fails, stop. Leave the volume detached or the workload scaled down rather than forcing it, preserve the JSON and logs, and follow [Stop and recovery](#stop-and-recovery).

Owner-specific detach handles used on 2026-12-15:

- **VMSingle and VMAlertmanager:** suspend the `victoria-metrics-k8s-stack` HelmRelease, set `spec.paused: true` on both CRs, scale the Deployment or StatefulSet directly, then remove `paused` and resume. The VMAlertmanager StatefulSet uses `OnDelete`, so wait for pod readiness instead of `rollout status`.
- **CNPG:** scale the application to 0 first, then suspend the app's Kustomization and HelmRelease and annotate the Cluster `cnpg.io/hibernation=on`. Upgrade both instance volumes and the app's claims. Set the annotation to `off`, wait for the same primary and timeline with `ContinuousArchiving=True`, remove the annotation, then scale the app back and run `flux resume hr <app> -n <ns>` and `flux resume ks <app> -n <ns>`.
- **Kanidm:** suspend the `kanidm` Kustomization and the `kaniop` HelmRelease, scale the `kaniop` operator to 0, then scale `kanidm-default` to 0. Upgrade all three claims, scale back to 3, and require replication success before restoring the operator and resuming Flux.

### Verified outcome (2026-12-15)

All 42 volumes moved to engine 1.13.1 between 19:28 and 20:16 UTC through planned detaches: the DigiKey canary, the three detached claims, 17 application workloads, observability, the three CNPG stacks and Kanidm. No live replacement, force-detach, drain, switchover or claim deletion was used. Each application was down for about 40–90 s. Each CNPG database was hibernated for about 1 minute, with about 2–3 minutes of application downtime. Identity was down for about 90 s. Every claim kept its UID; CNPG kept its primaries and timelines with streaming and archiving resumed; Kanidm reported incremental replication success.

Final state: 39 attached/healthy and 3 detached volumes, with requested/current engines, 78 running replicas and 39 running engines all at 1.13.1. The 1.12.2 EngineImage has reference count zero. Longhorn retired the three 1.12.2 instance-managers itself once they were empty, leaving three 1.13.1 IMs that pass the storage-interface check and six `/28` allocations. Flux is fully Ready with nothing suspended. Automatic engine upgrades remain zero.

The DigiKey canary recovery point, backup `backup-1fe48ed44bab4b49`, is retained outside recurring-job retention. Kernel logs showed two iSCSI teardown messages, each after its filesystem had cleanly unmounted: a workqueue `check_flush_dependency` warning in `__iscsi_unbind_session` on k8s-prod-3, and a `device offline error` on a sector-0 probe read of an already-unmounted device on k8s-prod-1. Neither affected application I/O; no other I/O, SCSI timeout or ext4 errors appeared. The restart churn also raised etcd's fragmentation warning (in use about 43% of about 245 MiB; defragment separately).

## Longhorn 1.12.2 engine consolidation (completed 2026-11-12)

Procedure for moving existing V1/blockdev volumes to the default engine of the already-installed manager. The owner approved consolidation on 2026-11-11 in [#1282](https://github.com/kelchm/home-lab/issues/1282). This window targets `docker.io/longhornio/longhorn-engine:v1.12.2`; it does not upgrade the manager, chart, Talos, or Kubernetes.

## Intended behavior and baseline

The [upstream V1 procedure](https://longhorn.io/docs/1.12.2/deploy/upgrade/upgrade-engine/) supports a live upgrade of a healthy blockdev volume after the manager is upgraded. Replica processes temporarily double; afterward the original replica count returns. `iscsi` frontend volumes, V2 volumes, degraded volumes and strict-local attached volumes are outside this procedure. The [1.12.2 API implementation](https://github.com/longhorn/longhorn-manager/blob/v1.12.2/manager/volume.go) checks image availability, competing upgrades/migration and volume health before changing the requested image.

Read-only inventory on 2026-11-11: 39 V1/blockdev volumes, 38 attached/healthy and one detached/idle. Nineteen use 1.12.0; nineteen use 1.12.1, including detached Scrobl; Photon already uses 1.12.2. Each requested/current image agrees. The 1.12.2 engine is deployed on all three nodes. Six instance-managers span 1.12.1 and 1.12.2; all are Running/Ready with their current storage-network address present on `lhnet1`. Automatic engine upgrades remain disabled (`concurrent-automatic-engine-upgrade-per-node-limit=0`).

The canary is the two-replica 100 MiB `ai/digikey-mcp` claim, volume `pvc-31e77fda-b254-437d-9c9e-dc31ed1571f9`, initially on 1.12.0. Its rotating OAuth-token cache is sensitive: inspect JSON validity, size and file hashes without printing the contents. Its latest nightly backup completed on 2026-11-11 at 07:02 UTC. The API-backed workflow below must establish a new backup and inspect a restored copy before the first engine change.

## Gates before each engine change

Record a baseline and the exact volume/claim mapping, source and target images, replica count, engine/replica process state, instance-manager assignment, backup, workload identity and application check. Store raw operational evidence outside Git; record outcomes in #1282.

- All Kubernetes nodes are Ready and uncordoned. Flux is healthy; no unrelated rollout or maintenance runs concurrently.
- Every in-use volume is attached/healthy; none is degraded or faulted. No other volume has differing desired/current images, rebuild, migration, expansion, restore or backup activity. The deliberately detached Scrobl volume is not a failure while idle.
- All Longhorn nodes/disks are Ready and schedulable. Require the target EngineImage deployed and compatible on all nodes involved. Live-upgrade replica processes reuse their data directories; temporary duplicate processes do not imply a second full data copy.
- Every instance-manager is Running/Ready, and its current sandbox has the storage network on `lhnet1`. Use the shared read-only check, which verifies the actual interface as well as the annotation:

  ```sh
  (
    set -euo pipefail
    im_pods="$(kubectl -n longhorn-system get pods -l longhorn.io/component=instance-manager -o json)"
    printf '%s\n' "$im_pods" | jq -e '
      (.items | length >= 3) and
      ([.items[].spec.nodeName] | unique == ["k8s-prod-1", "k8s-prod-2", "k8s-prod-3"])
    ' >/dev/null
    im_failures="$(printf '%s\n' "$im_pods" |
      .agents/skills/talos-rollout/scripts/failing-instance-managers.sh)"
    if [ -n "$im_failures" ]; then
      printf '%s\n' "$im_failures" >&2
      exit 1
    fi
  )
  ```

  An empty result is success only if the input contains the expected instance-managers and the command succeeds. Stop if any check fails.
- The default BackupTarget is available and synced. Each backed-up candidate has a Completed backup less than 24 hours old with no error. Existing tested CNPG/Kanidm recovery procedures remain required for their application data; a successful snapshot alone does not prove recovery. Regenerable Lemon/Photon exclusions retain their declared policy. Scrobl gets the one-time backup described below.
- Warning/critical alerts match the recorded baseline (currently the sandbox guest and Spark metrics); stop for any new alert or application error. Check the same baseline after each volume.

### Known replacement timeout and window limits

[longhorn#14520](https://github.com/longhorn/longhorn/issues/14520) is open as of 2026-11-11. The tagged 1.12.1 and 1.12.2 instance-manager `ProcessReplace` code waits up to 30 seconds for a replacement to become Running, but then stops the original process even if the replacement remains Starting. The manager's healthy result can therefore miss a transient EIO window. Blockdev volumes share the affected target/socket-reload path. Low I/O and serialized upgrades reduce exposure; they cannot guarantee that a first slow replacement will avoid interruption. Confirm the live-versus-offline availability decision against this known risk before an engine action, especially on database volumes.

Use a low-I/O window without active recurring/manual backups or heavy media/download activity. Issue no further engine actions at or after 06:30 UTC; the default group's nightly backup starts at 07:00 UTC. Resume only after its backups finish and all gates pass again. Complete Scrobl's owned-attachment/restore work by 05:00 UTC, at least 30 minutes before its next 05:30 UTC scheduled writer; otherwise suspend through Git or defer it. Recheck these limits before every action, not only when starting the window.

For every live upgrade, capture the hosting instance-manager's logs starting before the action. Require both `prepare to replace process` and `replacement process ... started running` for the selected engine, with elapsed time below 10 seconds, followed by successful replacement. Missing timing evidence or a transition at/above 10 seconds stops the sequence. This stop condition protects later volumes, not the already-submitted action. Check target-node kernel logs for EIO, SCSI timeouts and ext4 read-only/errors, and application logs for corresponding database/I/O errors before choosing the next volume. Read the current upstream [release known issues](https://github.com/longhorn/longhorn/wiki/Release-Known-Issues) before the window.

## Canary backup and restore evidence

1. Capture the live `tokens.json` hash, byte count and JSON validity immediately before creating a uniquely named snapshot through Longhorn's normal API; capture the hash again immediately after snapshot creation. Wait for its Snapshot CR to exist and report `status.readyToUse=true` before requesting its backup to the existing `default` target: the legacy snapshot-create action returns before the controller registers its CR, and an immediate backup is rejected with `snapshot <nil> is invalid`. Prefer `snapshotCRCreate` and wait for readiness. Do not change retention or backup-target settings. Wait for the matching Backup CR to become Completed; record its URL, snapshot time and backup name.
2. Follow [inspect a copy](longhorn-backup-restore.md#1-restore-through-an-explicit-volume): create a uniquely named two-replica Longhorn Volume with `spec.fromBackup` set to that URL, a Retain PV and a PVC in a disposable namespace. The Volume/PV/CSI handle/claimRef must all use the new restore name, never the live volume's handle. Label the restore Volume `recurring-job-group.longhorn.io/no-backup: enabled`.
3. Wait for restore completion, then mount only the copy read-only in an inspection pod. Check that `tokens.json` exists, parses as JSON and matches the hashes captured in step 1 when both live hashes agree. If they differ because a token rotated, JSON validity/size alone does not establish byte identity: take another bounded snapshot or document the narrower recovery evidence. Do not expose token values or use restored credentials against DigiKey. The live workload and claim remain mounted and healthy throughout.
4. Stop the inspection pod, then delete only the recorded disposable PVC, PV, restore Volume and namespace. Verify their engines, replicas and VolumeAttachments disappear and that no backup history was created for the restore copy. Preserve the source recovery backup. Re-run the full production health gates before upgrading the canary.

## Upgrade one volume

Use the manager's `engineUpgrade` action, not a direct patch of the Volume's image or controller-owned Engine/Replica objects. Forward the existing Longhorn frontend's API proxy over authenticated Kubernetes port-forwarding. The manager binds its pod IP rather than localhost, so forwarding its own port fails. The Kubernetes Service-proxy path was unreliable under the current network policy; no requests through it should be retried without first checking their effects. The frontend's existing `/v1` proxy was verified with read-only GET and POST actions before use. Construct local action paths rather than following advertised backend URLs.

```sh
kubectl -n longhorn-system port-forward --address=127.0.0.1 service/longhorn-frontend 19500:80
```

In another terminal, inspect the exact candidate immediately before the action:

```sh
volume='pvc-31e77fda-b254-437d-9c9e-dc31ed1571f9'
lh_api='http://127.0.0.1:19500/v1'
curl --noproxy '*' --connect-timeout 5 --max-time 30 --fail-with-body --silent --show-error "$lh_api/volumes/$volume"
```

Require `image == currentImage ==` the reviewed source image, `state=attached`, `robustness=healthy`, V1/blockdev, the expected replica count and the gates above. Confirm `engineUpgrade` is offered. An offline availability decision means deferring this action: this procedure does not detach ordinary workloads. Submit exactly once, with the fixed target:

```sh
curl --noproxy '*' --connect-timeout 5 --max-time 30 --fail-with-body --silent --show-error \
  -H 'Content-Type: application/json' \
  --data '{"image":"docker.io/longhornio/longhorn-engine:v1.12.2"}' \
  "$lh_api/volumes/$volume?action=engineUpgrade"
```

Record the response and observe without issuing a second action. Stop if the API rejects the request. If the POST times out, re-read the requested/current image and engine state before considering any recovery; do not blindly resubmit. Allow temporary extra replicas, but do not proceed while any volume is degraded/faulted, the target is stuck, or logs show new storage/I/O errors.

Completion requires the Volume's `spec.image` and `status.currentImage` both equal the target, attached/healthy state, exactly one running Engine at the target, Replica CR count equal to `numberOfReplicas`, every Replica at the target image with empty `failedAt` and Running state, and exactly that many Engine `replicaModeMap` entries, all RW. Record old replica names before the action; require that none remains in any instance-manager's process status. Validate all instance-manager storage interfaces and cluster health again, plus the replacement timing and node/application I/O checks above. For the canary, also require the original application pod remains Ready without new restarts, token-cache JSON remains readable, and a non-mutating DigiKey catalog tool succeeds. Observe the canary for at least two minutes after convergence before the next volume.

## Continue one volume at a time

After the canary, process ordinary application volumes, then monitoring, then each HA database/identity replica volume individually with application checks between them. For every CNPG cluster, require `ContinuousArchiving=True`, record the current primary immediately before each action, and upgrade its standby volume before its primary volume. Stop if roles change unexpectedly or any member is unhealthy. Never upgrade both volumes of a CNPG cluster or multiple Kanidm replicas concurrently. The manager/engine API upgrade does not itself authorize restarting applications, moving database primaries or draining nodes. Preserve each workload's original pod identities and restart counts as evidence.

Use only volumes from the reviewed inventory whose requested/current source image still agrees and differs from the target. Re-run the gates for every candidate and wait for full convergence before selecting another; do not fire all actions and wait at the end. Keep automatic engine upgrades at zero. Do not delete old instance-managers or engine images to accelerate cleanup; let Longhorn retire unreferenced processes normally.

### Detached Scrobl

Confirm the scheduled writer is inactive, no running pod uses its claim, and the window ends well before its next 00:30 America/New_York run. If that cannot be guaranteed, suspend its CronJob through Git and wait for Flux before proceeding, then restore the schedule afterward. Do not start a second sync.

Require no active Job or running pod uses the claim, including manually created Jobs. Record the Longhorn VolumeAttachment's complete `spec.attachmentTickets` map before this operation. Use a normal maintenance attachment (frontend disabled, unique attachment owner) on one healthy node to take a one-time snapshot/backup of the idle volume. Run both blocks in the same shell and retain the printed owner ID and `scrobl_ticket_baseline` with the operation evidence. Each `&&` chain prevents the API action if a preceding check fails; stop on any nonzero result. Generate the owner ID once per operation and reuse it for detach:

```sh
scrobl_volume="$(kubectl -n ai get pvc scrobl -o jsonpath='{.spec.volumeName}')" &&
test -n "$scrobl_volume" &&
scrobl_volume_json="$(kubectl -n longhorn-system get volumes.longhorn.io "$scrobl_volume" -o json)" &&
printf '%s\n' "$scrobl_volume_json" |
  jq -e '.status.kubernetesStatus.namespace == "ai" and .status.kubernetesStatus.pvcName == "scrobl" and .status.state == "detached"' >/dev/null &&
scrobl_attachment_id="engine-consolidation-$(uuidgen)" &&
scrobl_attachment_json="$(kubectl -n longhorn-system get volumeattachments.longhorn.io "$scrobl_volume" -o json)" &&
printf '%s\n' "$scrobl_attachment_json" | jq -e --arg volume "$scrobl_volume" '.spec.volume == $volume' >/dev/null &&
scrobl_ticket_baseline="$(printf '%s\n' "$scrobl_attachment_json" | jq -cS '.spec.attachmentTickets // {}')" &&
printf '%s\n' "$scrobl_ticket_baseline" | jq -e --arg id "$scrobl_attachment_id" 'has($id) | not' >/dev/null &&
scrobl_attach_body="$(jq -cn --arg id "$scrobl_attachment_id" '{hostId:"k8s-prod-1",disableFrontend:true,attachedBy:$id,attacherType:"longhorn-api",attachmentID:$id}')" &&
printf 'Attachment owner: %s\nTicket baseline: %s\n' "$scrobl_attachment_id" "$scrobl_ticket_baseline" &&
curl --noproxy '*' --connect-timeout 5 --max-time 30 --fail-with-body -sS \
  -H 'Content-Type: application/json' \
  --data "$scrobl_attach_body" \
  "$lh_api/volumes/$scrobl_volume?action=attach"
```

Wait for attached/healthy state and confirm the frontend remains disabled and the new ticket has the intended node/owner. Verify a restored copy with SQLite `PRAGMA integrity_check`, `scrobbles` (history), `loved` and `removed` row counts and the `user`, `history_read_at` and `loved_read_at` metadata; never point an application writer at the copy. Remove the inspection resources. Keep the existing `no-backup` label and detached-volume-backup setting unchanged. Release only this operation's attachment ticket:

```sh
test -n "${scrobl_volume:-}" &&
test -n "${scrobl_attachment_id:-}" &&
scrobl_detach_body="$(jq -cn --arg id "$scrobl_attachment_id" '{attachmentID:$id,hostId:"k8s-prod-1"}')" &&
curl --noproxy '*' --connect-timeout 5 --max-time 30 --fail-with-body -sS \
  -H 'Content-Type: application/json' \
  --data "$scrobl_detach_body" \
  "$lh_api/volumes/$scrobl_volume?action=detach"
```

Never send `forceDetach`: it clears every attachment ticket. Wait for detached state and require the ticket map to equal its baseline, then use the normal Engine Upgrade action for the offline change. Verify requested/current images and stopped replica image assignments converge to 1.12.2 while it stays detached. If attachment is needed to complete verification, use another owned maintenance attachment with the same checks and release it afterward. Finish with the original detached/idle state and exactly the original ticket map.

Manual backups are outside recurring-job retention. Record their URLs in #1282 and retain them as this window's recovery points; do not silently delete them or expect the daily retention count to expire them. Manual snapshot cleanup, if needed, is a separately recorded action and must not purge a backup's recovery source while a restore is in progress.

## Stop and recovery

An engine action is not undone by reverting Git. On failure, stop the sequence, preserve Volume/Engine/Replica/IM JSON, events and logs, and leave healthy replicas and attachment owners alone. Do not force detach, delete instance-managers, delete a PVC or drain a node to make the image counts converge.

If `spec.image` has changed but `status.currentImage` is still the original image, the API permits requesting that current image to cancel the pending attempt; inspect the actual engine/replica state before choosing that recovery. A completed upgrade is not a pending attempt: do not guess that an image downgrade restores the earlier state. Prefer a diagnosed forward fix. If data recovery is required, preserve the failed source and restore the recorded backup into a separately named copy using the tested procedure; inspect and validate it before any separately chosen application cutover. CNPG and Kanidm follow their maintained application-specific recovery procedures rather than restoring arbitrary live replica volumes.

## Completion

Require every inventoried volume's requested/current image and its active or stopped replica assignments at 1.12.2, all in-use volumes attached/healthy, original application replicas healthy with output checks, no new warning/critical alerts, and Flux back at baseline. Confirm no restore resources, temporary attachment tickets, suspended CronJobs or altered automatic-upgrade settings remain. Old unused IM/image cleanup may lag; record their reference counts instead of forcing deletion. Record per-volume results and any exception in #1282, update this runbook's verified outcome, and retain the separate 1.13 hold.

## Verified outcome

Consolidation completed on 2026-11-11 (2026-11-12 UTC), following the owner's explicit approval of the full live sequence including database volumes after disclosure of the replacement-timeout/EIO risk. Fresh DigiKey backup `backup-f094b773b9c24512` restored into a separate two-replica copy; read-only inspection parsed the 135-byte token-cache JSON and matched its SHA-256 to both live snapshot-boundary hashes without exposing or using tokens. The live canary then upgraded successfully, passed a DigiKey catalog call and remained stable for at least two minutes before the next volume.

Thirty-seven attached volumes were upgraded serially; each measured replacement took 3.000648–3.002734 seconds, below the ten-second stop gate. All three CNPG clusters went standby before primary, retained their primaries and streaming standbys, and passed SQL and archiving checks. Kanidm remained 3/3 Ready and passed per-replica status and OIDC discovery checks. All 33 original consumer pods kept their identities and restart counts; application response checks passed, with no new kernel/application I/O errors or warning/critical alerts over the window.

Scrobl's one-time backup `backup-35b8f599768b43c9` restored into a separate read-only inspection copy. SQLite integrity was `ok`; it contained 242,328 `scrobbles`, 259 `loved`, zero `removed` rows and the expected user/sync metadata (2026-11-12 00:54 UTC). After removing the copy and releasing only the owned maintenance ticket, its offline upgrade converged while detached. Its original empty ticket map, idle state, `no-backup` policy and CronJob schedule were preserved; no extra sync was started.

Final verification at 2026-11-12 03:21 UTC found all 39 inventoried volumes' requested/current images and engine/replica image assignments at 1.12.2: 38 attached/healthy and Scrobl detached/idle. Photon already used the target and required no action. All 75 Flux Kustomizations and 62 HelmReleases were Ready, all nodes and instance-manager storage interfaces passed, and automatic engine upgrades remained disabled. Both old EngineImages have reference count zero. Three healthy 1.12.1 instance-managers still host the 37 upgraded engines, while their old replica processes are gone; the three 1.12.2 instance-managers host the replicas and Photon's engine. They were left for normal lifecycle management, with no forced detach, deletion or node operation. All scratch restore resources and temporary attachment tickets were removed. Backup URLs and per-volume evidence are recorded in [#1282](https://github.com/kelchm/home-lab/issues/1282); the manual recovery backups are retained outside recurring-job retention. The open upstream timeout bug and the separate 1.13 manager-transition hold remain.
