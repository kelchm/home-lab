---
name: talos-rollout
description: Safely upgrade or reboot Talos nodes and upgrade Kubernetes in the k8s-prod homelab cluster. Use for Talos version rollouts, Kubernetes upgrades (task talos:upgrade-k8s), node restarts, post-reboot validation, moving a database primary off a node before draining it, or recovery from a stuck reboot, failed drain, unhealthy Longhorn volume, or missing Longhorn lhnet1 storage-network attachment.
---

# Talos rollout

Roll Talos through the `k8s-prod` nodes (the three combined control-plane/storage nodes and any dedicated worker nodes declared in `talos/cluster.yaml`) without losing etcd quorum, storage health, or remote access. Treat every control-plane node as stateful.

This is an operator-led procedure. The scripts collect facts and enforce mechanical invariants; they do not decide anything. Database strategy, recovery choices, and every go/no-go remain explicit human actions.

## Safety invariants

- Operate on exactly one node at a time.
- Take an etcd snapshot before the first node and verify it at its path.
- Use `task talos:upgrade-node IP=<node-ip>` for upgrades. It runs preflight for that node and stops if any gate fails, resolves the per-node `UnattendedInstallConfig.installer.image` from the rendered Talos config (honoring custom worker installer overrides), routes `--endpoints` through the control-plane nodes when upgrading a non-control-plane worker (so `talosctl upgrade`'s client-side drain/uncordon can fetch kubeconfig from a control plane), and pins `--reboot-mode=powercycle`; never use Talos's default kexec reboot path on these nodes.
- Never force a drain. `--force` and `--disable-eviction` bypass Longhorn's drain policy for every workload on the node, not only the one blocking you.
- Check etcd and Talos health after every node.
- Require every in-use Longhorn volume attached and healthy, no volume degraded or faulted, and every instance-manager Running and Ready with `longhorn-system/storage-network`, interface `lhnet1`, and a `10.32.25.x` address before moving to the next node. A sandbox recreated without Multus keeps the previous sandbox's network-status annotation, so the gates also require the annotation's default network to name the current `status.podIP` and ask the pod itself whether `lhnet1` carries the annotated address.
- Require every endpoint on the rolled node to enforce the Cilium policies that select it (#1348).
- Stop after any failed check. Never continue merely because Kubernetes marks the rebooted node Ready.
- Keep an out-of-band power path available, especially for `k8s-prod-1`.

Two more, learned from the v1.13.9 rollout:

- **Flux reverts live patches.** Any temporary topology change — a scaled database, a disabled PodDisruptionBudget — is owned by the Kustomization that manages it and is undone at the next reconcile, including mid-rollout after the controllers themselves move. Suspend only that Kustomization or stage a temporary Git change, record what you changed, and restore it deliberately.
- **Verify your own access path, don't infer it.** A `10.32.30.x` destination does not mean a direct LAN link. Confirm which interface actually carries the Kubernetes API and Talos endpoints before assuming a reboot cannot cut you off.

## Establish the rollout target

1. Confirm the Talos image/version change is merged to `main`; Flux does not apply Talos configuration or OS upgrades.
2. Update the checkout from `main` and compare the target in `talos/talenv.yaml`, the `talosctl` pin in `.mise.toml`, and the installer images in `talos/cluster.yaml`.
3. Work where `KUBECONFIG` and `TALOSCONFIG` point to usable credentials. The bundled scripts honor explicit environment paths.

Preflight selects the exact talosctl version independently for each node from Kubernetes's reported OS image, using `scripts/with-node-client.sh`. The guarded upgrade task uses the same helper for its candidate. This supports mixed Talos versions without relying on one global client override. The helper checks credential files and uses an explicit kubeconfig; a failed version lookup aborts execution. It is for healthy pre-upgrade nodes; after reboot, select the expected target client and verify the server version before further checks.

## Preflight the cluster

Run preflight against the node you intend to roll first. The candidate argument makes the access-path and CloudNativePG checks specific to it:

```bash
.agents/skills/talos-rollout/scripts/preflight.sh <candidate-node>
```

Preflight prints a one-line summary per check and expands raw output only for checks that fail. Set `VERBOSE=1` to see every table. It exits non-zero listing every failed check, so read the whole list rather than fixing the first line and re-running. A query it cannot run at all stops it on the spot with that command's error.

It gates on: routes to every rollout destination, Talos reachable at each node declared in `talos/cluster.yaml`, `talosctl health` passing across all control-plane and worker nodes in `cluster.yaml`, every control-plane node answering an etcd member query, all Kubernetes nodes Ready **and uncordoned**, Multus safeguards Ready, every in-use Longhorn volume attached and healthy, and all instance-managers Ready with `lhnet1` present in the pod at the address its network-status names. Because preflight reads the live node inventory from `talos/cluster.yaml`, add new worker nodes to `cluster.yaml` only in the same window they are installed and joined (one at a time) so unenrolled entries do not block x86 maintenance. Given a candidate, it also records how many endpoints already fail to enforce their Cilium policy, for comparison after the roll. It reports without judging: which interface carries your API and Talos paths, any idle Longhorn volume, every CloudNativePG cluster with its instance count and primary placement, every suspended Flux Kustomization, and every PodDisruptionBudget at zero allowed disruptions.

It also reads the `talosctl` client pin from `.mise.toml`, prints it alongside the desired target (`talos/talenv.yaml`) and each node's live version, and warns when any pair is more than one minor apart. The pin drives manual and `apply-node` commands; preflight's own queries select a matching client per node as described above. Talos upgrades only between adjacent minors, so a wider skew is an unsupported combination: settle it before go/no-go, but a warning does not by itself block the rollout. Unparsed versions make the comparison incomplete rather than confirming agreement.

Then, in order:

1. Save an etcd snapshot before the first node, to an operator-chosen local path outside the repository:

   ```bash
   talosctl -n <healthy-control-plane-ip> etcd snapshot <snapshot-path>
   ```

   Verify the snapshot at that path before relying on it.

2. **Settle the access path.** Preflight reports whether your route to the Kubernetes API and each Talos node runs over a direct link or a tunnel. A direct link survives the rollout. A tunnelled path only survives if the router serving it lives outside this cluster — confirm that before you start, not mid-drain.

3. **Decide about database primaries.** Preflight flags any CloudNativePG singleton primary on the candidate. This needs an explicit availability decision — a temporary replica and switchover, or accepted downtime with a verified restorable backup. Follow [references/cnpg-failover.md](references/cnpg-failover.md). Do not automatically patch or scale a database cluster.

4. **Resolve remaining eviction blockers.** Review the candidate's workloads and the PodDisruptionBudgets preflight listed at zero allowed disruptions. Resolve each deliberately. Do not use a server-side drain dry-run: its simulated cordon is not persisted, so Longhorn cannot react to it and its instance-manager PDB produces a false failure.

5. Let the real Talos cordon/drain exercise Longhorn's drain policy.

## Roll one node

Use the inventory in `talos/cluster.yaml` (control-plane/storage nodes `k8s-prod-1`–`k8s-prod-3` at `10.32.30.11`–`10.32.30.13`, plus any enrolled worker nodes). Non-control-plane workers do not run etcd or Longhorn instance-managers; `verify-node.sh` skips the per-node instance-manager wait for workers while still gating on Talos API version (matched to the node's rendered `UnattendedInstallConfig.installer.image`), Kubernetes Ready, Multus CNI config, cluster-wide Longhorn health, and Cilium policy enforcement.

On NVIDIA DGX Sparks, AMI Aptio UEFI appends a freshly installed NVMe UKI entry (`UEFI OS (SAMSUNG MZALC4T0HBL1-00B07)`) behind PXE and USB in the boot order. After any fresh NVMe install or UEFI reset, move that NVMe entry to `Boot Option #1` in Aptio Setup (reachable from `systemd-boot` → `Reboot Into Firmware Interface`) before relying on unattended `--reboot-mode=powercycle` upgrades; otherwise cold reboots fall through to PXE or a plugged-in USB stick (`talos.halt_if_installed=1`).

For the selected node:

1. Keep its KVM or physical power control open.
2. Run the guarded upgrade task:

   ```bash
   task talos:upgrade-node IP=<node-ip>
   ```

   The task re-runs preflight for this node and refuses to upgrade on any failure. It does not stop for the facts preflight only reports, so settle those before running it.

3. Observe the real drain in the task output. If it times out or fails, stop and inspect the node and remaining workloads before choosing recovery; see [references/recovery.md](references/recovery.md) for the clean-retry path.
4. Read the tracker carefully. Lines containing `error` frequently describe shutdown tasks that completed, and are not by themselves proof of failure. A zero exit code is not proof of success either. Neither is a health signal.
5. If issuing a raw `talosctl upgrade` for diagnosis, include `--drain-timeout=15m`, `--timeout=20m`, and `--reboot-mode=powercycle`. Stop if the rendered command lacks them.
6. Verify the node and wait for storage recovery:

   ```bash
   .agents/skills/talos-rollout/scripts/verify-node.sh <node-name-or-ip>
   talosctl health --nodes <healthy-control-plane-ip>
   ```

   The volume watcher reports unhealthy counts, the trend since it started, and which volumes changed state, with a full snapshot every two minutes rather than reprinting everything each poll. It also prints Longhorn's configured rebuild concurrency and replenishment interval so you can tell normal pacing from a stall.

   Last, it runs `scripts/policy-enforcement.sh <node>`, which matches every endpoint against the policy entries its agent holds and flags any endpoint a default-deny policy selects that does not enforce that direction. Until Cilium 1.20.5, agents that restored endpoints at their last start keep identities whose cached policy enforces nothing ([#1348](https://github.com/kelchm/home-lab/issues/1348)). Every endpoint on the rebooted node was created after its agent started, so any failure there fails the gate. On the other nodes it fails for any identity with more unenforced endpoints than preflight recorded there before the drain, such as a pod drained onto a node whose agent holds that identity's stale policy, even if it was already unenforced on the rolled node. Preflight refuses to record while an endpoint is still regenerating. Either is new: stop and record it in #1348. Without a recorded count it fails on every unenforced endpoint. A `PENDING` endpoint on any node fails the run because it is still regenerating; re-run the script before concluding.

7. Re-run the candidate review for the next node — access path, database primaries, disruption budgets — then repeat the full preflight. Placement changed when the last node drained.

## Apply a configuration change

`task talos:apply-node IP=<node-ip>` regenerates `talos/clusterconfig/` from `cluster.yaml`, `talenv.yaml`, the patches, and the secrets on every run, prints the requested Talos and Kubernetes versions, shows the dry-run diff against the node, and asks before applying. The generated directory is gitignored and is never trusted as-is.

Read the dry-run before answering: the diff must contain only the change you intend. On the pinned Talos 1.14.4, `auto` mode becomes `no-reboot`; the dry-run summary alone does not prove that every intended change takes effect live. Check the change's supported application behavior and verify the resulting state after applying. The task does not gate on cluster health. If the change needs a reboot, treat it as a node roll: preflight first, one node at a time, and verify afterwards. A change Talos applies live does not restart the kubelet; reboot deliberately when the change needs a fresh one.

## Finish the rollout

After all nodes have been rolled:

```bash
.agents/skills/talos-rollout/scripts/preflight.sh
```

Confirm every Talos server reports its target version, all nodes are Ready and uncordoned, etcd is healthy, every in-use Longhorn volume is attached and healthy, and all instance-managers are Running and Ready with `lhnet1`.

Then check policy enforcement on every node:

```bash
.agents/skills/talos-rollout/scripts/policy-enforcement.sh
```

Every pod has now been created after its node's agent started, so this is expected to pass, clearing the stale set #1348 lists. That is inferred, not yet observed: record the result in #1348 either way. Run the same command, with no node, after any cilium-agent restart.

The rollout is not complete until every temporary change is reversed: database topologies restored with no leftover PVCs, Longhorn volumes, or inactive replication slots; and no Flux Kustomization left suspended. Preflight lists suspended Kustomizations for exactly this reason.

Report the node order, target version, etcd snapshot path, any drain, database, or storage intervention, what was temporarily changed and how it was restored, and final cluster health.

## Kubernetes upgrade (`task talos:upgrade-k8s`)

Flux does not apply `talos/`. Confirm the `kubernetesVersion` change in `talos/talenv.yaml` is merged to `main` and pulled locally. When upgrading both Talos and Kubernetes in the same maintenance window, finish rolling Talos on all nodes first so every node runs a Talos release that supports the target Kubernetes version; minor and major Kubernetes upgrades are paired manually with a compatible Talos upgrade.

`task talos:upgrade-k8s` reads `.kubernetesVersion` from `talos/talenv.yaml` and runs `talosctl upgrade-k8s` via `scripts/talos/run-command.sh`, updating the control-plane static pods (`kube-apiserver`, `kube-controller-manager`, `kube-scheduler`) and kubelet across all nodes in place without rebooting them. Unlike `task talos:upgrade-node`, it does not run `preflight.sh` automatically, and it requires `talos/clusterconfig/talosconfig` to exist (run `task talos:generate-config` first if this checkout does not have it yet).

1. Run cluster preflight to confirm Talos health, etcd quorum, Ready and uncordoned nodes, Longhorn volume and `lhnet1` health, and no unexpected Flux suspensions:

   ```bash
   .agents/skills/talos-rollout/scripts/preflight.sh
   ```

2. For any minor or major Kubernetes upgrade (skip for patch bumps), verify no workload or manifest uses an API removed in the target release and preview the upgrade plan before taking the snapshot: query `max_over_time(apiserver_requested_deprecated_apis{removed_release!=""}[30d])` in VictoriaMetrics, check the target Kubernetes release's removed APIs against the rendered cluster manifests (and `kubeconform` schemas for the target version), and run `(cd talos && ../scripts/talos/run-command.sh upgrade-k8s --extra-flags "--to '$(yq .kubernetesVersion talenv.yaml)' --dry-run")`. Do not proceed until every API removed in the target release has zero active consumers.

3. Save an off-cluster etcd snapshot to a local path outside the repository and verify it at that path before modifying the control plane:

   ```bash
   talosctl -n <healthy-control-plane-ip> etcd snapshot <snapshot-path>
   ```

4. Run the Kubernetes upgrade:

   ```bash
   task talos:upgrade-k8s
   ```

5. Verify node versions, control-plane pods and images on all three control-plane nodes, cluster health, and Cilium policy enforcement:

   ```bash
   kubectl get nodes -o wide
   kubectl -n kube-system get pods -l tier=control-plane -o custom-columns='NAME:.metadata.name,READY:.status.containerStatuses[*].ready,STATUS:.status.phase,NODE:.spec.nodeName,IMAGE:.status.containerStatuses[*].image'
   .agents/skills/talos-rollout/scripts/preflight.sh
   .agents/skills/talos-rollout/scripts/policy-enforcement.sh
   ```

   Confirm every node reports the target `kubernetesVersion`, every control-plane pod (`kube-apiserver`, `kube-controller-manager`, `kube-scheduler` on `k8s-prod-1`–`k8s-prod-3`) reports `READY=true`, `STATUS=Running`, and the target `IMAGE` tag, `preflight.sh` passes, and `policy-enforcement.sh` reports zero unenforced or `PENDING` endpoints. Stop and investigate any failure before continuing other maintenance.

## Recover safely

Read [references/recovery.md](references/recovery.md) when a reboot stalls, the API route moves, a drain fails, Longhorn looks stalled or degraded, or an instance-manager returns without `lhnet1`. It covers how to read the upgrade tracker, what independent evidence to gather before touching power, and how to retry cleanly. Follow the linked repository runbooks rather than improvising pod deletion around active volumes.
