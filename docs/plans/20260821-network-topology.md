# Network topology: workloads VLAN, DGX Spark placement, VLAN 40 retirement

**Status:** Superseded — 2026-11-14; VLAN 21, the Spark placement and fabric, the PVE wiring and the second-cluster reservations are implemented and documented in maintained docs, and the remaining work is owned by the issues below. The proposal is retained as history; retiring it does not claim that any unperformed test passed or adopt any policy it proposed.

## Handoff to maintained documentation and issues

[Architecture](../architecture.md) owns the VLAN layout, the Workloads allocation, the firewall-zone target model, the non-routed fabric and the design decisions carried forward from this plan. The [UniFi overview](../../network/unifi/README.md) records applied controller state. The [DGX Spark bring-up runbook](../runbooks/dgx-spark-bringup.md) owns Spark host configuration and validation. [`proxmox/README.md`](../../proxmox/README.md) and the [PVE node bootstrap runbook](../runbooks/pve-node-bootstrap.md) own the PVE wiring and guest placement rules. The [roadmap](../roadmap.md#second-kubernetes-cluster) owns the second-cluster reservation.

| Remaining subject | Governing work or disposition |
|---|---|
| Phase 1: retire VLAN 40, the legacy L2 pools and Cilium settings, and the node subinterfaces | Completed on 2026-12-19 under [#662](https://github.com/kelchm/home-lab/issues/662); current state lives in [Architecture](../architecture.md#vlan-layout) and [`network/unifi/README.md`](../../network/unifi/README.md#guest-containment) |
| Phase 2: the rest of the firewall matrix | [#348](https://github.com/kelchm/home-lab/issues/348). Architecture's trust-level zone model replaces this plan's one-zone-per-VLAN matrix. The IoT/Guest pool denies are applied; Guest still reaches `services-prod` until #348 moves the household devices. |
| Home Assistant placement, Workloads mDNS and its rule set | [#1365](https://github.com/kelchm/home-lab/issues/1365) (stop-gap `10.32.21.150`, replacing the `.101` VM example below) |
| Kubernetes egress identity for narrow cross-zone exceptions | [#355](https://github.com/kelchm/home-lab/issues/355). The proposed observability pull and `admin-prod` push exceptions are not carried forward: hosts push through `services-prod` ([host monitoring](../runbooks/host-monitoring.md)). |
| Phase 3: Spark storage-leg `iperf3` with one-hop trace, and gateway read-back proving no fabric route | [#1516](https://github.com/kelchm/home-lab/issues/1516) |
| Phase 3: the bring-up passwordless sudo file | [#1517](https://github.com/kelchm/home-lab/issues/1517): current procedures depend on non-interactive sudo, so removing it is a decision, not cleanup |
| Phase 3: Spark firewall tests | Not carried forward as written. Standalone DGX OS inference admission ([#1093](https://github.com/kelchm/home-lab/pull/1093)) was retired when both Sparks moved to Talos Kubernetes workers in [#1722](https://github.com/kelchm/home-lab/issues/1722); Workloads zone placement and its fresh verification belong to #348. |
| Phase 3: DSM NFS exports for the Sparks | Deferred. No Spark workload mounts Athena NFS, so there is nothing to scope. Revisit when one first needs a mount: export to `10.32.25.31-.32` only ([runbook](../runbooks/dgx-spark-bringup.md#remaining-work)). |
| Phase 0: gateway inter-VLAN throughput, and the Spark-to-Main routed contrast | Deferred, with its trigger in the [UniFi overview](../../network/unifi/README.md#idsips-signature-suppression) |
| Phase 0: gateway ECMP and BGP session behaviour | [#222](https://github.com/kelchm/home-lab/issues/222); the one-off question about the 2026-08-20 session re-establishment is dropped as obsolete |
| Phase 4: Corosync under 2.5 GbE load and a pulled 1 GbE link | Deferred to the PVE HA trigger in [`proxmox/README.md`](../../proxmox/README.md#design-decisions-and-deferrals). Without HA resources the watchdog is disarmed, and the 2026-08-27 acceptance proved failover between the two links. |
| Phase 5: second Kubernetes cluster | Reservation and prerequisites in the [roadmap](../roadmap.md#second-kubernetes-cluster); no date committed |

Completed or closed since the proposal: the Lab Switch LAG runs at 2×10G ([#347](https://github.com/kelchm/home-lab/issues/347)), the Spark DNS records exist, and the VLAN names dropped "Lab". Not carried forward: a static gateway, switch and port inventory in the repository. The gateway is a UDM Pro, Unpoller collects device and port state ([host monitoring](../runbooks/host-monitoring.md#unifi)), #348 keeps detailed topology private, and host-specific ports stay in their runbooks. Also not carried forward: the generic `mgmt-infra` and `storage` switch profiles and a PVE SDN layer. The applied `pve-guest-trunk` and `spark-trunk` profiles are documented, and Lab Switch ports 4–6 moved from `Trunk - Lab Prod (30+40)` to `Access - Lab Prod (30)` when VLAN 40 retired under #662 on 2026-12-19. Fronting Spark inference through Traefik remains a reversible option, not pending work. Retiring this plan is the last part of [#1361](https://github.com/kelchm/home-lab/issues/1361).

## Historical proposal

The remainder preserves the plan as last updated before retirement, unchanged, including its "live", "remaining" and phase-status wording as of those dates and its original `Active` status. Use the handoff above for present state and work tracking.

**Original status:** Active — 2026-09-02; partially implemented; current host state and remaining phase-3 work: [DGX Spark bring-up runbook](../runbooks/dgx-spark-bringup.md). The later Remote Admin VLAN is described in [`network/unifi/README.md`](../../network/unifi/README.md#remote-admin-applied-state); its original Tailscale router design is in the superseded [remote-admin plan](20260902-tailscale-remote-admin.md).

**Scope:** VLAN/zone model for the whole lab — DGX Spark placement and
interconnect, PVE guest wiring (integrated into the
[PVE cluster plan](20260814-pve-cluster.md)), VLAN 40 teardown, and the
reserved identity for a second Kubernetes cluster. Each migration phase lists
its runtime and repository changes.

## Implementation status

- Phase 2 is partial: VLAN 21 `Workloads`, the `spark-trunk` switch profile, and the three PVE containment rules are applied. The rest of the firewall matrix remains deferred.
- Phase 3 is active: both Sparks have their LAN, storage, and direct-fabric
  interfaces configured; jumbo Ethernet, raw RDMA, NCCL, reboot persistence,
  RTL8127 burn-in, and host anti-transit have passed. DSM/NFS throughput, DNS,
  gateway route read-back, firewall tests, and temporary-access cleanup remain.
- All unlisted phases remain planned rather than applied.

The implemented fabric allocation differs from the original proposal. The
initial `192.168.100/101.0/31` subnets overlapped the gateway's existing
Starlink-management meaning for `192.168.100.1`. On 2026-08-22 the Sparks were
readdressed onto the isolated `/24` subnets documented below, then revalidated.

The Spark LAN addresses likewise moved on 2026-08-22 from `10.32.21.11/.12` to
`10.32.21.31/.32`, adopting the system-identity octets that mirror their storage
legs. Storage addresses were unchanged; routes, the fabric guard, and NCCL were
revalidated after the move.

## Decision summary

- Add exactly one VLAN: **21 — Workloads** (`10.32.21.0/24`) for LAN-serving servers that aren't part of a more specific plane: the two DGX Sparks and general-purpose PVE guests.
- Retire VLAN 40 end-to-end. Live-verified 2026-08-21: zero `CiliumL2AnnouncementPolicy` objects exist (CRD installed, never instantiated), legacy `admin`/`services` pools show 0 IPs used, and all three LoadBalancer services hold BGP-pool addresses. The L2 path is dead code.
- The Spark-to-Spark QSFP interconnect is one physical, unrouted point-to-point link with two logical PCIe/RDMA paths — not a VLAN, not in `10.32.0.0/16`, never advertised.
- The PVE plan puts guests on the 2.5 GbE trunk; the onboard 1 GbE carries only management + Corosync link 0. Guest network is VLAN 21, not VLAN 31.
- VLAN 31, LB pools `10.32.131/141.0/24`, ASN 65021, and storage slots `10.32.25.41-.43` + `.144/28` stay coherently reserved for a second Kubernetes cluster — whether it lands as PVE VMs or bare metal.
- VLAN 19 is a later, deliberately narrow Remote Admin trust zone for remote-access routing peers: originally two Tailscale router VMs (stopped 2026-10-25, destroyed 2026-10-28), now the single NetBird peer tracked in #625. It is not a general-purpose management or guest network.
- Service reachability policy continues to live on routed BGP prefixes; VLANs are reserved for genuinely different link-layer needs (quorum latency, bulk L2 adjacency, RDMA, management blast radius, client trust grades).

## Traffic and trust model

Seven classes:

| Class | Members | Boundary mechanism |
|---|---|---|
| Client zones | Main, IoT, Guest, Cameras | VLANs 10/90/99/5 + gateway policy |
| Remote ingress | NetBird routing peer VM | VLAN 19; dedicated zone; explicit destination allows only |
| Management plane | NAS admin, PVE/Talos/K8s APIs, GLKVM, PDM/PBS | VLAN 20; admin-clients-only ingress |
| Bulk storage | Longhorn replication, NFS, migration, backups, Spark model reads | VLAN 25, switched at L2, off the gateway |
| Workload servers | Sparks, general PVE guests, future standalone servers | VLAN 21; client-reachable service ports only |
| Cluster-internal planes | K8s pod/node east-west; Corosync; NCCL/RDMA | VLAN 30/31; dedicated NIC; physical fabric |
| Routed service prefixes | BGP LB pools 130/140/150 (+131/141 reserved) | Per-prefix gateway policy; no VLAN membership |

A dedicated Spark VLAN was rejected: two devices whose policy profile is identical to Workloads, and their unique east-west need is already a separate physical network. Placing Sparks in VLAN 20 or 30 was rejected as the wrong trust class in both directions. Switch-local L3 routing for bulk flows was rejected because it bypasses the gateway firewall entirely and splits the routing brain; the flows that would benefit are instead kept switched at L2 on VLAN 25.

### Why VLAN 21 and not 50

The LB-pool tens digit is inherited from the VLANs the legacy L2 pools were carved out of: `admin` lived in VLAN 30's subnet, `services` in VLAN 40's, and the BGP pools are those prefixes plus 100 (`130`, `140`). That makes `150 = shared` a phantom VLAN 50. Numbering Workloads as 50 would falsely pair it with the shared pool for any reader who spots the pattern. VLAN 21 avoids the pool-digit namespace entirely and makes the decades read as families:

| Range | Meaning |
|---|---|
| 1–19 | Client/edge networks (1 UniFi mgmt, 5 cameras, 10 main) |
| 20–29 | Server-side shared planes (20 infra mgmt, 21 workloads, 25 storage) |
| 30–39 | Kubernetes compute; units digit = cluster index (30 prod, 31 reserved) |
| 90–99 | Untrusted (90 IoT, 99 guest) |
| 100+ | Not VLANs — routed BGP pool space; tens digit = policy class |

VLAN names drop the "Lab" prefix; it no longer distinguishes anything: 20 **Infra Mgmt**, 25 **Storage**, 30 **K8s Prod**, 31 **K8s 2 (reserved)**.

## Addressing

### VLAN 21 — Workloads, `10.32.21.0/24`

| Range | Allocation |
|---|---|
| `.1` | UniFi gateway (`gateway-workloads.home.kelch.io`) |
| `.2-.10` | Network/service anchors (reserved) |
| `.31` | `spark-1.home.kelch.io` (10 GbE, native) |
| `.32` | `spark-2.home.kelch.io` |
| `.33-.39` | Future workload hosts and storage-attached guests (system 3) |
| `.11-.29`, `.41-.99` | Unallocated identity octets — other systems' decades; PVE hosts trunk this VLAN but hold no address |
| `.100-.149` | Fixed platform/application guests (OpenTofu/cloud-init static; e.g. `.101` Home Assistant VM, `ha.home.kelch.io`) |
| `.150-.199` | Long-lived DHCP reservations |
| `.200-.239` | Dynamic DHCP |
| `.240-.254` | Reserved |

### VLAN 25 — Storage additions

Storage decades allocate **per registered system in commissioning order** — `.1X` k8s-prod, `.2X` pve-sbx, `.3X` workload hosts, `.4X` second Kubernetes cluster — and each member keeps one final octet across every VLAN it touches. The registry and mirror rule are canonical in [architecture.md](../architecture.md#storage-vlan-registry).

| Address | DNS | Use |
|---|---|---|
| `10.32.25.31` | `spark-1-storage.home.kelch.io` | Spark 1 tagged storage leg |
| `10.32.25.32` | `spark-2-storage.home.kelch.io` | Spark 2 tagged storage leg |
| `10.32.25.41-.43` | — | Reserved: k8s cluster 2 storage NICs |
| `10.32.25.144-.159` | — | Reserved: k8s cluster 2 storage-pod `/28` (only if it runs Longhorn+Multus) |

### Spark interconnect fabric

Each QSFP port exposes two logical ~100 G interfaces (the ConnectX-7 connects to the SoC through two PCIe Gen5 x4 links), so a single DAC yields two netdev pairs; NVIDIA's playbook addresses them as two subnets. At each endpoint, both paths share the same ConnectX-7 and QSFP cage; end to end, they share the single DAC. They are not independent physical rails or failure domains. The lab reserves `198.19.240.0/20` from the RFC 2544 benchmarking block for isolated machine fabrics and assigns one `/24` per logical path:

| Link | spark-1 | spark-2 | MTU |
|---|---|---|---|
| Subnet A | `198.19.240.11/24` | `198.19.240.12/24` | 9000 |
| Subnet B | `198.19.241.11/24` | `198.19.241.12/24` | 9000 |

The third octet is the logical-path identifier beginning at 240; `.11/.12` are member indexes within this non-routed fabric rather than instances of the VLAN system-identity rule. A `/24` per path permits a future switched fabric without renumbering. No gateway, no DNS, `/etc/hosts` entries only. `NCCL_SOCKET_IFNAME` pins control traffic to the 10 GbE. Fabric prefixes exist only as directly connected routes on participating endpoints. They never enter the gateway routing table, router firewall/address objects, BGP/OSPF, or Tailscale advertisements. Workload and service software uses `10.32.21.x`; fabric addresses are limited to RDMA/NCCL and explicit operator diagnostics. If that boundary changes, renumber to fallback subnets `10.254.240.0/24` and `10.254.241.0/24` rather than adding exceptions.

## PVE wiring decision

This wiring is integrated into the
[PVE cluster plan](20260814-pve-cluster.md); its addressing, storage, backup,
IaC, and rollout content stands.

- **Onboard 1 GbE**: access port on VLAN 20, plain static interface, no bridge. Carries PVE UI/API, SSH, and Corosync link 0 — nothing else. UI/SSH traffic is negligible, so this is effectively the dedicated Corosync NIC the [Proxmox docs](https://pve.proxmox.com/pve-docs/chapter-pvecm.html) recommend.
- **RTL8125 2.5 GbE**: trunk carrying one VLAN-aware bridge (`bridge-vids 10 19 21 25 90`, no native VLAN — an untagged guest NIC still fails closed). Host addresses only on the `.25` subinterface (storage, migration, Corosync link 1). Guests attach tagged: 21 by default; 19 is restricted to remote-access routing peers; 90 or 10 require deliberate zone placement; and 25 is only for a registered storage-attached guest with an explicit per-IP NAS/export ACL. Keep the explicit bridge tag set identical on all three hosts; defer an SDN zone/VNet layer until it solves a repeated management problem.
- Rationale for moving guests off the 1 GbE: the original wiring put guest traffic on the same physical link as Corosync link 0, contradicting its own jitter rationale for keeping link 0 off VLAN 25 — a guest saturating 1 GbE creates exactly the congestion [Proxmox staff warn about](https://forum.proxmox.com/threads/proxmox-corosync-cluster-dedicated-network-why.139557/). Under this wiring a 2.5 GbE/RTL8125 failure costs a node its storage and guests but not quorum or management; the reverse held before.
- Trade accepted: guests now contend with storage/migration/backup on the 2.5 GbE. Quorum stability is the higher-value invariant, and guests also gain 2.5× the bandwidth ceiling.
- A VM needing L2/mDNS adjacency to IoT (Home Assistant) starts in VLAN 21 with an allow rule plus the UniFi mDNS repeater; a second vNIC tagged 90 is the escalation if discovery breaks empirically.

## Switch-port profiles

| Profile | Native | Tagged | Applied to |
|---|---|---|---|
| `mgmt-infra` (access 20) | 20 | — | PVE 1 GbE ×3, NAS 1 GbE, GLKVM |
| `storage` (access 25) | 25 | — | k8s 2.5 GbE ×3, NAS SFP+ |
| `k8s-node` (access 30) | 30 | — (VLAN 40 tag removed) | k8s 1 GbE ×3 |
| `pve-guest-trunk` | none | 10, 19, 21, 25, 90 (+31 when cluster 2 lands) | PVE 2.5 GbE ×3 |
| `spark-trunk` | 21 | 25 | Spark 10 GbE ×2 (aggregation switch) |
| Uplinks/LAGs | all | — | Restore the lab-switch LAG to 2×10 G first |

## Firewall-policy matrix

One UniFi zone per VLAN — never merge two VLANs into a zone, since intra-zone traffic is unconditionally allowed. Zone rules are stateful. Ordinary Kubernetes pod egress arrives SNAT'd as node IPs, so general K8s-sourced rules key on `10.32.30.11-.13`; the observability plan requires a separate fixed egress identity before granting its narrow external-scrape exceptions.

| From ↓ To → | Mgmt 20 | Storage 25 | K8s 30 | Workloads 21 | LB-admin 130 | LB-services 140 | IoT 90 | Guest/Cam | WAN |
|---|---|---|---|---|---|---|---|---|---|
| Admin devices (Main group) | allow 8006/22/443/DSM | allow (diagnostics) | allow 6443/50000 | allow all | allow | allow | allow | allow | allow |
| Main (rest) | deny | deny | deny | service ports only | deny | allow | mDNS repeater only | deny | allow |
| Mgmt 20 | — | allow (NAS backup paths) | deny | deny | exact PVE `10.32.20.21-.23` and Synology `10.32.20.5` sources to their dedicated observability listener VIPs/ports; else deny | deny | deny | deny | DNS/NTP/HTTPS; PVE repository HTTP |
| Storage 25 | deny | L2 enclave; deny all routed | deny | deny | deny | deny | deny | deny | deny |
| K8s 30 | deny except the dedicated observability egress identity to declared PVE/Synology monitoring ports | (L2, not routed; Multus/storage paths require endpoint binding and host firewall) | — | dedicated observability egress identity to Spark TCP 22 for restricted monitoring tunnels plus declared inference metric ports on `.21.31-.32`; else deny | — | — | deny | deny | allow |
| Workloads 21 | deny | deny routed (Sparks use the L2 leg; guest NFS by per-IP exception) | deny | intra-zone open (accepted) | exact Spark `10.32.21.31-.32` sources to their dedicated observability listener VIPs/ports; else deny | allow | HA VM `.21.101` → allow; else deny | deny | allow |
| IoT / Guest / Cameras | deny | deny | deny | deny | deny | deny | — | — | Guest/IoT allow; Cameras deny |
| WAN | deny | deny | deny | deny | deny | deny | deny | deny | — |

Most of this table does not exist on the controller today, and the general `bgp-lb-restricted` IoT/Guest posture remains unapplied intent. Three PVE-specific rules were applied and negative-tested on 2026-08-27: Workloads is blocked from Infra Mgmt, Storage, K8s Prod, and `admin-prod`; K8s Prod is blocked from initiating into Workloads. `services-prod`, DNS, Internet access, and Main administration remained available. UniFi classifies the Cilium BGP-routed `admin-prod` prefix in the `External` destination zone, so the live rule matches `10.32.130.0/24` there rather than treating it as an `Internal` network. Exact policy names and probe results are in [`network/unifi/README.md`](../../network/unifi/README.md).

Remote Admin is intentionally outside the older matrix. Its applied baseline is a dedicated zone with default blocks to Internal, VPN, Hotspot, DMZ, and itself; gateway and Internet access remain available. The former Tailscale routers advertised the aggregate `10.32.0.0/16`, independently of gateway authorization. `Allow Main to Tailscale Routers` permitted Main to reach only `10.32.19.101` and `.102`. `Allow Tailscale Routers to Routed LAN` permitted those two sources to six destination prefixes only: `10.32.1.0/24`, `10.32.10.0/24`, `10.32.20.0/24`, `10.32.30.0/24`, `10.32.130.0/24`, and `10.32.140.0/24`. Both policies and their generated established/related returns were removed on 2026-10-29 under [#1069](https://github.com/kelchm/home-lab/issues/1069), preserving VLAN 19, its zone and the NetBird policies. Main → Remote Admin is now blocked. The single NetBird peer's per-address allows remain as recorded in [`network/unifi/README.md`](../../network/unifi/README.md#remote-admin-applied-state); all other Remote Admin → Internal initiation remains blocked.

## Migration phases

### Phase 0 — verification, no windows

1. Inventory and record in `network/unifi/README.md`: gateway model, switch models, and a port map (the only port documentation today is a comment in `tools/longhorn-bench/fio-loadtest.yaml`).
2. Measure gateway inter-VLAN throughput with IDS/IPS in its current mode (iperf3 Main ↔ VLAN 20) to establish the real routed ceiling; IDS/IPS disables hardware offload on UniFi gateways.
3. Verify whether the gateway's FRR installs true ECMP for the LB `/32`s (`vtysh -c 'show bgp summary'` and the kernel route table).
4. Replace the missing SFPs to restore the aggregation↔lab-switch LAG to 2×10 G.
5. Confirm why all three BGP sessions re-established on 2026-08-20 before building on top.

### Phase 1 — retire VLAN 40 (window ~30 min)

1. Delete the legacy `admin`/`services` pools (`kubernetes/apps/kube-system/cilium/app/networks.yaml`), set `l2announcements.enabled: false` and `devices: eno+` in the Cilium HelmRelease; reconcile; verify all three VIPs from Main.
2. Per node, one at a time with full recovery between: remove the VLAN 40 subinterface from `talos/patches/k8s-prod-N/network-extras.yaml` and `talos/talconfig.yaml`, apply, verify BGP re-established and Longhorn healthy.
3. Remove the VLAN 40 tag from the k8s node switch ports; delete the UniFi network.
4. Rollback at every step is `git revert` + reconcile. Gate: continuous VIP reachability and 3/3 established BGP sessions throughout.

### Phase 2 — create VLAN 21 + apply the firewall for real

The network, DHCP scope (`.200-.239`), zone, and PVE containment slice are live. Complete the remaining matrix above, including the long-documented `bgp-lb-restricted` IoT/Guest rules and service-specific Workloads/Spark exceptions. The observability pull exceptions require a dedicated collector egress identity rather than the three node-SNAT addresses; TCP 22 reaches only the Sparks' forwarding-only monitoring principal and does not broaden operator SSH. The push exceptions permit only the exact PVE, Synology, and Spark source addresses to their source-class `admin-prod` listener VIPs and ports, ordered above the broad Mgmt/Workloads denies. Negative-test from IoT and Guest: `curl` to `10.32.130.1` and `10.32.140.1` must fail.

### Phase 3 — DGX Sparks

Execution state, exact host configuration, benchmarks, and remaining gates are
tracked in the [DGX Spark bring-up runbook](../runbooks/dgx-spark-bringup.md).

1. Connect each Spark's 10 GbE to the aggregation switch on `spark-trunk`; static `10.32.21.31/.32` plus storage legs `10.32.25.31/.32`.
2. Disable EEE on the RTL8127 ports preemptively ([known instability report](https://forums.developer.nvidia.com/t/defective-onboard-rtl8127-nic-on-dgx-spark/378356)).
3. Scope the Synology NFS exports the Sparks need to `.25.31-.32`.
4. Cable the QSFP DAC using the same port number on both ends ([NVIDIA clustering guide](https://docs.nvidia.com/dgx/dgx-spark/spark-clustering.html), [connect-two-sparks playbook](https://github.com/NVIDIA/dgx-spark-playbooks/blob/main/nvidia/connect-two-sparks/README.md)); address both logical `/24` paths; MTU 9000; use an exact-match `NCCL_SOCKET_IFNAME` selector for the 10 GbE interface.
5. Tests: iperf3 Spark→NAS over the VLAN 25 leg ≥9 Gbit/s with `traceroute` proving one hop; iperf3 Spark→Main documenting the routed ceiling for contrast; `ib_write_bw`/NCCL all_gather expecting ~22-24 GB/s on current firmware (pre-2026-02 firmware caps near 100 Gb/s); `ip route` on each Spark shows the fabric as connected-only; the gateway has no path to `198.19.240.0/20`.

### Phase 4 — PVE

The core `pve-sbx` cluster, wiring, dual Corosync links, shared storage, migration, backup, restore drill, and PVE containment rules are live. The zero-AER storage gate remains failed pending diagnosis, and physical cold-power recovery plus identity/certificate/notification work remains open. Follow the [PVE cluster plan](20260814-pve-cluster.md) for the acceptance record and remaining phases. Added gates:

- Corosync under load: saturate the 2.5 GbE with iperf3 plus a vzdump run while watching `corosync-cfgtool -s` link stats and sub-ms ping on link 0; no retransmit/jitter events.
- Pull the 1 GbE on one node: quorum retained via link 1, no reboot (watchdog disarmed without HA resources). Restore and verify fallback.

### Phase 5 — deferred: second Kubernetes cluster

Fills VLAN 31, pools `131/141`, ASN 65021, storage `.41-.43` (+`.144/28` if Longhorn) exactly as reserved. Before creating VMs, extend every PVE host bridge's allowed-tag set to 31 and apply the matching switch-profile change. Then run one Talos VM per host: vNIC 0 tagged 31 (nodes `10.32.31.41-.43`), vNIC 1 tagged 25 (`10.32.25.41-.43`), VIP `10.32.31.8` via vipController, new pod/service CIDRs (e.g. `10.44.0.0/16`/`10.45.0.0/16`), no PVE HA on node VMs, per-vNIC PVE MAC/IP filtering off (GARP VIP), deterministic MACs in OpenTofu. The same cluster can later migrate VM-by-VM to bare metal without touching any address, BGP session, or firewall rule.

## Repo-alignment checklist

Edits land with their phases, not before:

- `docs/architecture.md`, `docs/plans/20260814-pve-cluster.md`, and
  `docs/roadmap.md` — aligned with the PVE guest bridge on 2.5 GbE, guest
  VLAN 21, and the reserved VLAN 31 second-cluster identity.
- `network/unifi/README.md` — add PVE rules and switch state only when applied;
  Spark/VLAN 21 state is already recorded.
- `talos/talconfig.yaml` + `talos/patches/k8s-prod-{1,2,3}/network-extras.yaml` — remove VLAN 40.
- `kubernetes/apps/kube-system/cilium/app/helmrelease.yaml` + `networks.yaml` — devices, l2announcements, legacy pools.

Contradictions this plan resolves: an earlier PVE draft consumed the second Kubernetes cluster's VLAN and storage identity; its guest/Corosync NIC sharing also contradicted its link-priority rationale. The integrated plan reserves VLAN 31, puts guests on VLAN 21, and keeps primary Corosync on the 1 GbE management link. Firewall documentation distinguishes the three applied PVE rules from the remaining intent. The G3 drive inventory is complete, and its observed correctable AER events now block storage acceptance.

## Assumptions and unresolved decisions

- The gateway model is not recorded anywhere; BGP support, IDS/IPS ceiling, and routed throughput depend on it. Phase 0 resolves it; nothing here assumes a specific model.
- Core switch model, NAS SFP+ physical landing, and current DHCP scopes exist only in the controller; inventoried in phase 0.
- Sparks are assumed to connect via 10GBase-T SFP+ transceivers in the aggregation switch; verify thermals/compatibility or use the lab switch's SFP+ ports.
- One DAC is installed between physical port 0 on both Sparks; it exposes both logical-interface pairs.
- Direct client access to Spark inference (as designed) vs. fronting through the services Traefik gateway is a reversible taste decision.
- Whether PVE HA is ever enabled changes the Corosync risk calculus (disarmed watchdog vs. fleet-wide self-fencing on a lab-switch outage); the wiring is safe under both.
- Jumbo frames on VLAN 25 were considered and rejected: mixed 1G/2.5G/10G endpoints plus the whereabouts pod range make silent-blackhole risk that isn't worth single-digit gains at 2.5 G line rate. MTU 9000 applies to the Spark fabric only.

## References

- [Proxmox cluster requirements (pvecm)](https://pve.proxmox.com/pve-docs/chapter-pvecm.html) — <5 ms latency, PPS over bandwidth, dedicated-NIC recommendation, knet link priorities.
- [Proxmox HA manager](https://pve.proxmox.com/pve-docs/chapter-ha-manager.html) — watchdog disarmed without HA resources.
- [Proxmox SDN](https://pve.proxmox.com/wiki/Software-Defined_Network) — cluster-wide VLAN zones over VLAN-aware bridges.
- [NVIDIA DGX Spark clustering](https://docs.nvidia.com/dgx/dgx-spark/spark-clustering.html) and [dgx-spark-playbooks](https://github.com/NVIDIA/dgx-spark-playbooks) — dual-system cabling, two-subnet addressing, keep CX-7 off management traffic.
- [ServeTheHome on GB10 ConnectX-7](https://www.servethehome.com/the-nvidia-gb10-connectx-7-200gbe-networking-is-really-different/) — two ~100 G MACs per QSFP cage.
- [RFC 2544](https://datatracker.ietf.org/doc/html/rfc2544) — benchmarking address block used for the isolated machine-fabric allocation.
- [Cilium L2 announcements](https://docs.cilium.io/en/stable/network/l2-announcements/) — single-announcer model retired here in favor of BGP ECMP.
- [UniFi BGP](https://help.ui.com/hc/en-us/articles/16271338193559-UniFi-Border-Gateway-Protocol-BGP) — FRR config upload, supported gateways.
- ShiftCTRL on [IDS/IPS throughput](https://shiftctrl.net/articles/unifi-ids-ips-throughput-ceiling) and [inter-VLAN hairpin/zone behavior](https://shiftctrl.net/articles/unifi-vlan-mistakes).
