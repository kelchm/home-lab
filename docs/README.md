# Documentation

Reference, runbooks, and design records for the home-lab cluster. For a
high-level overview start with the [repo README](../README.md).

## Reference

Current-state, authoritative docs.

- [**architecture.md**](architecture.md) — infrastructure architecture: network
  / VLAN layout, the IP-addressing convention, LB pools, BGP, DNS, and storage
  strategy. The source of truth for how the cluster is wired and why.
- [**dgx-spark-thermal.md**](dgx-spark-thermal.md) — measured thermal headroom for the two DGX Sparks: what the cabinet does and does not constrain, and the ambient ceiling.
- [**compute/builds.md**](compute/builds.md) — scale-to-zero Kueue-queued BuildKit (`24Gi`) and separated `spark-nix` (`4Gi`) build architecture against the `28Gi` `spark-residual` pool, interactive session wrapper, and cutover from `spark-builder-0`.
- [**compute/ci-runners.md**](compute/ci-runners.md) — staged Tier-1 x86 Kata Containers ARC runners (`ci-runners`), `#1968` capacity bounds, public-PR isolation rule, and gated future Tier-2 Kueue `Job` dispatch design.
- [**compute/inference-elasticity.md**](compute/inference-elasticity.md) — operational boundary between always-on inference, Kueue batch queueing, `agentgateway` handoff coordination, planned `compute-controller` / Transition Holder (`:8081`), and Glimmer `0 ↔ 1` scaling activation gates.
- [**compute/workload-profiles.md**](compute/workload-profiles.md) — arbitrary OCI compute workload profiles in `compute` (`sparks/compute-profiles/`), native pool, queue, and VLAN 25 S3-direct labels, `spark-nvme-scratch` Generic Ephemeral Volumes, and Hangar stage-in/stage-out patterns.
- [**repository-validation.md**](repository-validation.md) — CI event semantics,
  concurrency, aggregate-check invariants, and the boundary between validation
  and Flux deployment.
- [**proxmox/README.md**](../proxmox/README.md) — live `pve-sbx` endpoints, routine checks, shared storage, backups, restore drills, node maintenance, design decisions and deferrals, and manually applied host baseline.
- [**synology/README.md**](../synology/README.md) — Compose workloads on the Synology NAS: the doco-cd deployment model, project contract, rollback, and break-glass apply.

## Further reading

- [**other-labs.md**](other-labs.md) — curated external home labs grouped by the architectural question each one helps answer.

## Runbooks

Step-by-step operational procedures — reach for these when something needs doing
or fixing.

| Runbook | Use when |
|---|---|
| [alerting](runbooks/alerting.md) | Receiving, silencing, testing, and troubleshooting Alertmanager notifications and control-plane coverage. |
| [athena-acme](runbooks/athena-acme.md) | Athena certificates, Lego renewal with file-based credentials, local DSM import and recovery. |
| [netbird-remote-access](runbooks/netbird-remote-access.md) | NetBird remote access: current configuration, Cloud read-back, client upgrades, the admin HTTPS extension and VM 103 management. |
| [logging](runbooks/logging.md) | Querying Kubernetes, Talos node and UniFi console logs, rolling out Talos log delivery, the UniFi log alerts, and diagnosing the Fluent Bit-to-VictoriaLogs ingestion path. |
| [local-ntp](runbooks/local-ntp.md) | Connecting Talos and DHCP clients to the UPS Pi time servers, the current UniFi change, client acceptance and rollback. |
| [longhorn-backup-restore](runbooks/longhorn-backup-restore.md) | Restoring a PV from a Longhorn backup; DR drills. |
| [longhorn-engine-upgrades](runbooks/longhorn-engine-upgrades.md) | Consolidating V1 engines with a recovery-tested canary and one-volume-at-a-time checks. |
| [cnpg-backup-restore](runbooks/cnpg-backup-restore.md) | CloudNativePG WAL archiving and base backups to the NAS S3 endpoint: alerts, the emergency archiver switch, and the three restore paths. |
| [longhorn-storage-network-cutover](runbooks/longhorn-storage-network-cutover.md) | Moving Longhorn replica traffic onto the dedicated storage VLAN. |
| [longhorn-storage-boundary](runbooks/longhorn-storage-boundary.md) | Preparing and, after a separate decision, running the eight bounded tenant-to-Longhorn storage-network attempts for #226. |
| [kanidm-restore](runbooks/kanidm-restore.md) | Restoring the three-replica Kanidm cluster from a backup or after losing claims. |
| [kanidm-kaniop-cutover](runbooks/kanidm-kaniop-cutover.md) | Migrating Kanidm from the hand-rolled StatefulSet to the kaniop operator. |
| [kanidm-oauth2-client-drift](runbooks/kanidm-oauth2-client-drift.md) | Recovering a KanidmOAuth2Client when its K8s secret drifts. |
| [kanidm-person-accounts](runbooks/kanidm-person-accounts.md) | Adding a person and setting their first credentials without a reset link in Events. |
| [arr-suite-bootstrap](runbooks/arr-suite-bootstrap.md) | The *arr suite's NAS identity, ACL layout, and NFS export — current state. |
| [seerr-bootstrap](runbooks/seerr-bootstrap.md) | Wiring Seerr to Jellyfin/Radarr/Sonarr, household request policy, and break-glass admin (the non-GitOps UI steps). |
| [multus-conf-absent-recovery](runbooks/multus-conf-absent-recovery.md) | Recovering pods stuck on an absent Multus network config. |
| [multus-fail-closed-cutover](runbooks/multus-fail-closed-cutover.md) | Moving Cilium's conflist out of containerd's live CNI directory so Multus is the only publisher. |
| [metamcp-bootstrap](runbooks/metamcp-bootstrap.md) | Retirement notice and pointer to the current MCPHub gateway. |
| [ai-mcp-reliability-and-containment](runbooks/ai-mcp-reliability-and-containment.md) | Post-deploy checks for MCPHub/backend connectivity and Grafana MCP functional monitoring. |
| [scrobl](runbooks/scrobl.md) | Accepting and observing the nightly Last.fm sync, keeping one writer, and managing its intentionally unbacked database. |
| [audiomuse](runbooks/audiomuse.md) | AudioMuse music analysis for Navidrome: first setup, updating its Navidrome plugin by hand, and removal. |
| [bambuddy-bootstrap](runbooks/bambuddy-bootstrap.md) | Bringing up Bambuddy, validating printer containment and OIDC, and exercising backup recovery. |
| [dawarich](runbooks/dawarich.md) | Dawarich location history: first-start admin, database backup activation, Google Timeline import and privacy notes. |
| [hangar](runbooks/hangar.md) | Hangar pilot for datasets and model weights: naming, cards and commands, adding projects and machines, turning it on, and getting files out without it. |
| [lurker](runbooks/lurker.md) | Lurker IRC client and bouncer: claiming the admin account, phones, upgrades and lockouts. |
| [trmnl-trials](runbooks/trmnl-trials.md) | Opening, comparing, validating and retiring the isolated TRMNL server trials. |
| [visionect-migration](runbooks/visionect-migration.md) | Staging, cutting over, validating, and rolling back the Synology-to-k8s Visionect migration. |
| [host-monitoring](runbooks/host-monitoring.md) | Enrolling, verifying, and removing PVE and DGX Spark hosts in metrics collection; the Proxmox API exporter. |
| [dependency-updates](runbooks/dependency-updates.md) | Holding a dependency back with a version constraint, review approval or exact-content lock, recording why, reading a failed Renovate lookup, and responding to a Renovate problems alert. |
| [doco-cd-self-update](runbooks/doco-cd-self-update.md) | Migrating doco-cd to native self-update, verifying handover, and recovering a failed update. |
| [dgx-spark-bringup](runbooks/dgx-spark-bringup.md) | Configuring, validating, troubleshooting, and recovering the two-node DGX Spark LAN/storage/RDMA setup. |
| [pve-node-bootstrap](runbooks/pve-node-bootstrap.md) | Using GLKVM and Athena netboot.xyz to inventory, PXE-boot, install, accept, join, and recover a PVE node. |
| [talos-pod-security-rollout](runbooks/talos-pod-security-rollout.md) | Applying and validating Talos Pod Security Admission namespace exceptions after Flux reconciles the labels. |
| [talos-1.14-upgrade](runbooks/talos-1.14-upgrade.md) | Upgrading k8s-prod to Talos 1.14 one node at a time and verifying Cilium's SELinux AVCs. |
| [terminated-pod-gc](runbooks/terminated-pod-gc.md) | Sizing terminated-pod history against namespace quotas and verifying the held Talos controller-manager rollout. |
| [talos-ephemeral-storage](runbooks/talos-ephemeral-storage.md) | Diagnosing /var usage and applying the image-GC headroom policy one node at a time. |
| [traefik-oidc-plugin-startup](runbooks/traefik-oidc-plugin-startup.md) | Recovering OIDC-protected routes when traefik-admin started without the OIDC plugin. |

## Planning and work tracking

New plans live in [GitHub issues](https://github.com/kelchm/home-lab/issues). Use [Work item](../.github/ISSUE_TEMPLATE/1-work-item.md) for a change or operational task and [Investigation](../.github/ISSUE_TEMPLATE/2-investigation.md) for a question or evaluation. The [working conventions](../AGENTS.md#planning-issues-and-documentation) cover scope, completion, and documentation updates.

The [roadmap](roadmap.md) provides orientation to future work; issues own its execution status. Repository documentation preserves current behavior, operating procedures, decisions, and useful evidence.

## Existing plans

These documents predate issue-based planning. Do not add new plan files. Retire the existing ones incrementally after their unfinished work and durable knowledge have appropriate homes, following the [working conventions](../AGENTS.md#planning-issues-and-documentation).

Retained dated plans keep the status header `**Status:** <Proposed|Active|Implemented|Superseded> — <date>; <detail or current-state link>`. The grouping below reflects those headers; it does not replace verification of outstanding work.

### Historical

Implemented or superseded plans preserve context. Use the maintained documentation linked from each plan for current operations.

- [20260508-arr-suite-setup](plans/20260508-arr-suite-setup.md) — the original media-stack deployment plan.
- [20260509-kaniop-migration](plans/20260509-kaniop-migration.md) — Kanidm → kaniop operator pivot.
- [20260513-arr-hardlink-rework](plans/20260513-arr-hardlink-rework.md) — single share-root mount + NFSv4 ACL isolation.
- [20260620-nas-out-of-cluster-workloads](plans/20260620-nas-out-of-cluster-workloads.md) — superseded Synology S3 and deployment proposal; current operations live under `synology/`, with remaining deployment acceptance in [#379](https://github.com/kelchm/home-lab/issues/379).
- [20260620-metamcp-mcp-rollout](plans/20260620-metamcp-mcp-rollout.md) — MetaMCP gateway + curated backend MCP server rollout.
- [20260622-sequenced-dependency-upgrades](plans/20260622-sequenced-dependency-upgrades.md) — ordered major-version upgrade pass for k8s-prod (Longhorn → Talos → k8s → Gateway API/Traefik → kaniop).
- [20260622-tailscale-operator](plans/20260622-tailscale-operator.md) — superseded Kubernetes-operator subnet-router design retained as historical context.
- [20260703-observability-rework](plans/20260703-observability-rework.md) — superseded estate-wide proposal; current operations live in the monitoring, logging and alerting runbooks, with remaining work and accepted alternatives linked from the plan's handoff.
- [20260705-broadsheet-rename-migration](plans/20260705-broadsheet-rename-migration.md) — paperboy → broadsheet rename with PVC-preserving migration.
- [20260802-lemon-manuals-selfhost](plans/20260802-lemon-manuals-selfhost.md) — self-host the LEMON manuals archive on NFS with an MCP server in front.
- [20260814-pve-cluster](plans/20260814-pve-cluster.md) — superseded design for the independent three-node `pve-sbx` cluster, retired 2026-11-14 with its 2026-08-27 acceptance record; current operations live under `proxmox/`, and the remaining commissioning gates and guest-provisioning decision are in the issues linked from its handoff.
- [20260818-sn770-zfs-qualification-procedure](plans/20260818-sn770-zfs-qualification-procedure.md) — the bounded, destructive test procedure and safety guards used for the SN770 reproduction run.
- [20260821-network-topology](plans/20260821-network-topology.md) — superseded VLAN/zone topology, DGX Spark placement, PVE wiring and second-cluster reservations, retired 2026-11-14; current state lives in architecture, the UniFi overview and the Spark and PVE docs, VLAN 40 retired on 2026-12-19 ([#662](https://github.com/kelchm/home-lab/issues/662)), and the remaining firewall and Spark commissioning work is in the issues linked from its handoff.
- [20260902-tailscale-remote-admin](plans/20260902-tailscale-remote-admin.md) — superseded two-VM PVE Tailscale subnet-router pair on isolated VLAN 19, retired 2026-10-25; routing and failover evidence retained.

## Decision records & benchmarks

- [Ethernet PAUSE and etcd quorum](evaluations/realtek-pause.md) — December 2026 incident, peer latency, switch and driver evidence, and [offline calculations](../tools/realtek-pause/README.md).
- [Hugging Face cache on Athena](evaluations/hugging-face-nas-cache.md) — evaluation findings and replacement requirements.
- [Kubernetes log collectors](evaluations/kubernetes-log-collectors.md) — delivery measurements, application query compatibility, and migration recommendation.
- [Grafana VictoriaLogs Drilldown](evaluations/grafana-victorialogs-drilldown.md) — v0.33.1 candidate qualification, observed UX limits and operator acceptance.
- [Log schema and collector](evaluations/log-schema-and-collector.md) — OpenTelemetry log schema decisions, collector measurements and Fluent Bit delivery drill.
- [Log-content alerting](evaluations/log-alerting.md) — which application log conditions page, rejected candidates with evidence, and how LogsQL rules are tested.
- [Sharing the DGX Sparks between workloads](evaluations/spark-workload-sharing.md) — measured demand, options considered, Talos OOM ranking, and staged settings; scheduling prototype not deployed.
- [Inference requests during compute handoffs](evaluations/inference-handoff.md) — local `agentgateway` retry, cut-stream, drain, and client replay evaluation.
- [Lending memory while serving inference](evaluations/tensorfold-residency.md) — TensorFold source compatibility, 7-day Glimmer park/wake observations, and upstream contribution assessment.
- [storage-benchmarks](storage-benchmarks.md) — Longhorn fio results, pre/post storage-network cutover.
- [**sn770-zfs-qualification.md**](sn770-zfs-qualification.md) — WD_BLACK SN770 reproduction matrix, evidence index, and the remaining qualification gates for the PVE storage decision.
- [observability-bakeoff](observability-bakeoff.md) — VictoriaMetrics/Logs vs. Prometheus/Loki evaluation.

## Related docs elsewhere in the repo

- [network/unifi/README.md](../network/unifi/README.md) — UniFi-side BGP/FRR, firewall, and IDS/IPS suppression intent (UniFi isn't GitOps-managed).
- [sparks/README.md](../sparks/README.md) — DGX Spark inference on `k8s-prod` (Talos GPU worker nodes): manually applied [Kubernetes manifests](../sparks/inference/k8s/README.md) and the [serving log](../sparks/inference/deployments/README.md) (outside Flux).
- [tools/compute-controller/README.md](../tools/compute-controller/README.md) — zero-dependency Go `ComputeReservation` controller and embedded pre-dispatch Transition Holder / Refusal Responder (`:8081`) managing exclusive Spark capacity leases (`--dry-run=true` by default).
- [tools/inference-handoff-test/README.md](../tools/inference-handoff-test/README.md) — zero-dependency Go OpenAI/Anthropic SSE handoff harness (`--mode offline` and `--mode live`) verifying streaming, `503` `Retry-After` recovery, refusal, cancellation, and transition-hold behavior.
- [tools/rig/README.md](../tools/rig/README.md) — stateless Go CLI (`rig`) compiling human and AI-agent compute intent (`run`, `shell`, `build`, `status`, `logs`, `cancel`, `wait`) into guardrail-compliant Kubernetes `Job` and `Pod` manifests.
- [tools/spark-memguard/README.md](../tools/spark-memguard/README.md) — DGX Spark unified-memory DaemonSet (`spark-memguard`) sensing `/proc/meminfo`, `/proc/zoneinfo`, and memory PSI to shed lower-priority pods before UMA wedges or GLM evictions.
- [AGENTS.md](../AGENTS.md) — working conventions, including branch vs. direct-to-main, issue-based planning, and documentation ownership.
