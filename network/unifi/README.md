# UniFi network config

Versioned artifacts for UniFi-side configuration that pairs with this repo's
Kubernetes manifests. UniFi is not GitOps-managed; these files are the source
of truth and changes are applied manually.

## Files

- `frr.conf` — BGP peering with the Cilium BGP control plane on the prod Talos
  cluster. AS 65000 (UniFi) ↔ AS 65020 (k8s-prod). See file header for details.
- `bgp-test.yaml` — disposable echo Service for the BGP migration synthetic
  test. Applied via `kubectl`, not Flux. See "Synthetic test" below.

The "Firewall zones applied state", "Controller operations", and "IDS/IPS signature suppression" sections below distinguish applied state from intent for configuration that lives only in the UniFi UI; no exportable artifact lives in this repo.

The [local NTP runbook](../../docs/runbooks/local-ntp.md) covers the applied Pi NTP firewall exception and DHCP option 42 advertisements on seven networks. All three Talos nodes on VLAN 30 have demonstrated fresh Pi synchronization; DHCP-client adoption after natural renewal, client failover and WAN-outage acceptance remain pending in [#1031](https://github.com/kelchm/home-lab/issues/1031).

## DNS and fixed-IP assignments

The active `home.kelch.io` delegation points to k8s-gateway at `10.32.130.2`. The obsolete `prod.home.kelch.io` delegation to the retired `10.32.30.31` address was removed on 2026-11-15 under [#353](https://github.com/kelchm/home-lab/issues/353). Fresh A and NS queries for that unused child name now return NXDOMAIN with k8s-gateway’s SOA through the Main, Infra Mgmt and K8s Prod gateway resolvers instead of timing out. The other 14 static DNS records were unchanged, and existing Grafana, Jellyfin, controller, Athena and recovery-console names still resolve.

Athena's management interface has a fixed DHCP assignment at `10.32.20.5`, outside the Infra Mgmt pool of `10.32.20.100–10.32.20.254`. The assignment and live client address were verified on 2026-11-15, together with trusted DSM HTTPS at that address. The retired ADS-B Pi's `10.32.20.121` assignment and the owner-approved unused Ragnar assignment at `10.32.10.99` were disabled that day; their client records and history remain. The other 26 fixed-IP assignments, including the Thingino cameras, were preserved.

On 2026-12-04 in UniFi Network 11.1.61, the Main VLAN (`10.32.10.0/24`, dynamic pool `.100–.254`) fleet DHCP reservations and client `local_dns_record` entries were organized by device class below the dynamic pool: Macs in `.10–.19` (`10.32.10.10` Hyperion, `10.32.10.11` Persephone), laptops in `.20–.29` (`10.32.10.20` Talaria, `10.32.10.21` ThinkPad, `10.32.10.22` Motile), and handhelds/cyberdecks in `.30–.39` (`10.32.10.30` Hackberry, `10.32.10.31` uConsole), each resolving `<host>.home.kelch.io` through `10.32.10.1`. Since 2026-12-28 Hyperion and Persephone are reserved by hardware MAC, so Private Wi-Fi Address must stay off on both for `Kelch` and `Kelch 6`. They were first pinned to Fixed private MACs, but macOS uses a different private MAC for each SSID, and Persephone lost its reservation when it moved from `Kelch` to `Kelch 6` on 2026-12-23. Motile, Hackberry, and uConsole were switched from the Guest PPSK to the Main PPSK, and live Main leases were verified on all seven hosts.

The DNS-filter compatibility entries live in `dns_filters` on the legacy `ips` setting, read through `/proxy/network/api/s/default/rest/setting`. The newer `/proxy/network/v2/api/site/default/content-filtering` collection alone does not inventory them. On 2026-11-15, all six legacy entries referenced existing networks and had `filter: none`; no orphan entries remained and no filtering setting was changed. Compare their network IDs with the current network inventory before removing a supposedly orphaned entry.

## Remote Admin applied state

The Tailscale router rollout created an isolated VLAN and replaced the PVE trunk's repeated per-port overrides with one reusable port profile in UniFi Network 10.6.101:

| Item | Applied value |
|---|---|
| Network | `Remote Admin`, VLAN 19, `10.32.19.1/24` |
| Addressing | DHCP disabled; IPv6 disabled; NetBird routing peers `10.32.19.103` and `10.32.19.104`; `.101` and `.102` unused since the Tailscale routers were destroyed |
| Zone | Dedicated `Remote Admin` zone |
| Default zone policy | Allow to Gateway and External; block to Internal, VPN, Hotspot, DMZ, and Remote Admin |
| `pve-guest-trunk` native network | None |
| `pve-guest-trunk` tagged networks | Main (10), Remote Admin (19), Workloads (21), Storage (25), IoT (90) only |
| `pve-guest-trunk` applied ports | Lab Switch 13 `pve-sbx-1-trunk`, 14 `pve-sbx-2-trunk`, 15 `pve-sbx-3-trunk` |
| Port features | Infrastructure mode, PoE off, autonegotiation on |

The profile deliberately excludes Default, Cameras, Infra Mgmt, Guest, K8s Prod, and K8s Sandbox (and previously excluded Services before VLAN 40 was retired on 2026-12-19). All three links remained up at 2.5 GbE after assignment. The matching PVE `vmbr0` allowlist is `10 19 21 25 90` on every node.

Two custom forward policies cross the boundary:

| Policy | Source zone and match | Destination zone and match | Action |
|---|---|---|---|
| `NetBird to Services Ingress` | `Remote Admin`; list `NetBird Routers` | `Internal`; list `Services Ingress`, port 443 | Allow; IPv4; TCP |
| `NetBird to Admin Ingress` | `Remote Admin`; list `NetBird Routers` | `Internal`; list `Admin Ingress`, port 443 | Allow; IPv4; TCP |

On 2026-10-29, `Allow Main to Tailscale Routers` and `Allow Tailscale Routers to Routed LAN` were deleted with their owned generated returns under [#1069](https://github.com/kelchm/home-lab/issues/1069). Fresh reloads in Network 10.6.109 showed policy counts 114 → 112 → 110. Both NetBird forwards and their established/related returns, VLAN 19 and the Remote Admin zone were preserved. Generated return IDs can renumber or be reused; verification matched fresh parent relationships, names and policy semantics rather than historical ID absence. This was console readback, with no traffic test or complete configuration export. Main → Remote Admin is now blocked, and the two NetBird policies above are the only Remote Admin → Internal initiation exceptions.

The NetBird policies carry the remote access that #625 qualified; it closed by owner decision, with the remaining checks left to normal use. Matt selected NetBird to replace Tailscale entirely. VMs 103 and 104 are the only routed remote path, so do not remove both of them or these policies without a replacement. `10.32.19.104` was added to the `NetBird Routers` list on 2026-11-08 (#1097); a full before/after policy snapshot showed only the list change and the two regenerated returns, whose destinations are now `.103` and `.104`. The admin HTTPS extension was applied on October 19, 2026. The October 19 checks from `10.32.19.103` showed that Grafana's `/api/health` on `10.32.130.1:443` returned HTTP 200 with `database: ok`, and Jellyfin's `/health` on `10.32.140.1:443` returned HTTP 200. Connections to `10.32.130.1:80`, `10.32.140.1:80`, `10.32.20.21:8006`, and k8s-gateway at `10.32.130.2:53` timed out; the last endpoint answered TCP DNS from Main. These probes verified the router-to-LAN path. Owner acceptance recorded October 27: Matt confirmed that Grafana login and dashboards work on the iPhone over NetBird away from home. This accepts the admin HTTPS extension. Its DNS resource `10.32.30.1` needs no policy because gateway interface addresses fall in the Gateway zone. The [NetBird runbook](../../docs/runbooks/netbird-remote-access.md) records the resource policy, remote acceptance checks and rollback.

Two Policy-Based Routes were added on 2026-11-27 to pin the NetBird routing peers to a single WAN under the gateway's 50/50 T-Mobile/Starlink load balancing, which had been splitting a single peer's STUN and ICE flows across both WANs and triggering 5-minute `sr_watcher` resets:

| Policy-Based Route | Devices | Target | Interface | Fallback |
|---|---|---|---|---|
| `NetBird Router 1 and GLKVM to T-Mobile` | `netbird-router-1` (`10.32.19.103`, `bc:24:11:4e:7e:4a`), `glkvm` (`10.32.20.10`, `94:83:c4:c4:99:d7`) | Internet | T-Mobile (WAN1) | On (`kill_switch_enabled: false`) |
| `NetBird Router 2 to Starlink` | `netbird-router-2` (`10.32.19.104`, `bc:24:11:18:54:dd`) | Internet | Starlink (WAN2) | On (`kill_switch_enabled: false`) |

Verified immediately after applying (starting with `netbird-router-2` alone to confirm BGP-routed VIPs were unaffected): both PVE routers still reached `https://jellyfin.home.kelch.io/health` (HTTP 200) and `https://grafana.home.kelch.io/api/health` (HTTP 200, `database: ok`), blocked probes to `10.32.140.1:80`, `10.32.130.1:80` and `10.32.20.21:8006` stayed blocked, multi-server STUN probes from one UDP socket pinned cleanly to T-Mobile (WAN1) on `netbird-router-1` and Starlink (WAN2) on `netbird-router-2` with consistent Cone NAT port mapping, and `glkvm` exited via T-Mobile (WAN1). All three pre-existing Policy-Based Routes (`Starlink Management`, `Prefer T-Mobile (WAN1)` disabled, `Prefer Starlink (WAN2)`) were unchanged.

While they ran, the Tailscale routers advertised `10.32.0.0/16`; that routing aggregate was deliberately broader than their six-prefix authorization rule, preserved in the [historical design](../../docs/plans/20260902-tailscale-remote-admin.md#aggregate-route-and-enforcement-set). A client could therefore install one stable lab route while UniFi continued to decide which destination networks traffic from `.101/.102` could actually enter. Positive tests through the aggregate reached every allowlisted class, while actual hosts in Workloads (`10.32.21.31`) and Storage (`10.32.25.5`) remained blocked. Although the policy table described the Cilium BGP pools as External for ordinary Internal sources, probes from the custom Remote Admin zone timed out until `10.32.130.0/24` and `10.32.140.0/24` were included in that former Internal destination rule; both returned HTTP 404 immediately afterward. Revalidate this zone behavior after UniFi upgrades. UniFi classifies traffic addressed to any of its own VLAN interface IPs in the Gateway zone, so those interface addresses remain reachable under the zone's gateway allow even when their attached networks are absent from the Internal allowlist.

On 2026-09-02, positive validation from both router VMs reached the Default and Main gateways, PVE at `10.32.20.21:8006` (HTTP 200), the Kubernetes API at `10.32.30.8:6443` (HTTP 401 without credentials), and the two Traefik VIPs at `10.32.130.1:443` and `10.32.140.1:443` (HTTP 404 without a host match). Before this allow existed, both routers were unable to ping PVE management or connect to its UI.

### Compute rack console

The 2026-11-27 route and WAN checks above describe the original unit. The [replacement](../../devices/kvm-compute-rack/README.md) came online on 2026-12-31 with its own hardware identity. The static address and DNS record stayed the same. Device-specific UniFi changes are pending verification.

Before changing anything, save a private readback of the fixed assignment and route selectors. Identify the active client by its physical port and device inventory. Keep `10.32.20.10` out of the DHCP pool or reserved throughout the transfer. Check the local DNS record for `kvm-compute-rack.home.kelch.io`. Transfer the fixed assignment and the KVM member of the T-Mobile route if they still select the offline unit. Preserve router 1, WAN fallback and the Starlink route. Do not clone the old device address.

Read back the client, assignment and route. Check egress on WAN1, both routers' existing paths, LAN HTTPS and an away NetBird session after reconnect. For a physical swap back, isolate the replacement first and restore the original client selectors from the private readback.

## Control-plane Ethernet flow control

On December 30, 2026, Lab Switch ports 4–6 changed from the shared `Access - Lab Prod (30)` profile to per-port settings with **802.3x flow control disabled**. Keep native VLAN 30, tagged VLANs blocked, PoE off and gigabit autonegotiation. The earlier VLAN 40 retirement describes the profile at that time. Reapplying it unchanged would restore PAUSE.

After editing these ports, verify the switch's per-port operational state and both RX and TX PAUSE on each host. A cached list of partner capabilities can predate renegotiation. The [incident analysis](../../docs/evaluations/realtek-pause.md) explains why this exception is limited to the three main links. Storage ports and uplinks have separate requirements.

## DGX Spark applied state

Both DGX Sparks cut over from standalone DGX OS (`spark-1`/`spark-2` on VLAN 21 via `spark-trunk`) to Talos Kubernetes workers (`k8s-prod-spark-1` and `k8s-prod-spark-2`) on 2026-12-16 ([#1722](https://github.com/kelchm/home-lab/issues/1722)). Core Aggregation ports 7 and 8 now use per-port all-tagged overrides (leaving the legacy `spark-trunk` profile unused and inert):

| Item | Applied value |
|---|---|
| Workloads gateway | `10.32.21.1/24` (retains `hermes-1`, `music-mirror`, and PVE guests) |
| Workloads DHCP | `10.32.21.200-.239` |
| Port 7 (`k8s-prod-spark-1`, 10GbE) | Native `None`; tagged VLANs `30` (K8s Prod), `25` (Storage), `242` (unused/reserved); flow control on, EEE off |
| Port 8 (`k8s-prod-spark-2`, 10GbE) | Native `None`; tagged VLANs `30` (K8s Prod), `25` (Storage), `242` (unused/reserved); flow control on, EEE off |

The original Spark commissioning phase did not create Workloads firewall rules. The PVE commissioning session added the three applied containment rules documented below on 2026-08-27, and the Hermes commissioning session added the narrow MetaMCP exception on 2026-08-28; the rest of the topology matrix remains deferred. See the [DGX Spark bring-up runbook](../../docs/runbooks/dgx-spark-bringup.md) for the physical port map and hardware reference, and [`sparks/inference/k8s/README.md`](../../sparks/inference/k8s/README.md) for live Kubernetes serving.

UniFi local DNS contains static Host (A) records for `k8s-prod-spark-1.home.kelch.io` (`10.32.30.14`), `k8s-prod-spark-1-storage.home.kelch.io` (`10.32.25.14`), `k8s-prod-spark-2.home.kelch.io` (`10.32.30.15`), and `k8s-prod-spark-2-storage.home.kelch.io` (`10.32.25.15`) (replacing the retired `spark-{1,2}` VLAN 21/25 records on 2026-12-16), plus `hermes.home.kelch.io` at `10.32.21.100` (added 2026-08-27), and `music-mirror.home.kelch.io` (`10.32.21.33`) and `music-mirror-storage.home.kelch.io` (`10.32.25.33`, added 2026-12-13 under [#1842](https://github.com/kelchm/home-lab/issues/1842)), and `musicbrainz.home.kelch.io` at `10.32.21.101` (added 2026-12-23).

## Workloads containment applied state

The following policies remain live in UniFi Network 10.6.101 and ordered above the default `Allow Return Traffic` and `Allow All Traffic` policies:

| Policy | Source zone and match | Destination zone and match | Action |
|---|---|---|---|
| `Hermes to MCPHub` | `Internal`; list `Hermes` | `External`; list `Admin Ingress` | Allow; TCP 443 |
| `Workloads to Protected Networks` | `Internal`; network `Workloads` | `Internal`; networks `Infra Mgmt`, `K8s Prod`, `Storage` | Block; all protocols |
| `Workloads to Admin Prod` | `Internal`; network `Workloads` | `External`; list `Admin Prod Pool` | Block; all protocols |
| `K8s Prod to Workloads` | `Internal`; network `K8s Prod` | `Internal`; network `Workloads` | Block; all protocols |

`Hermes to MCPHub` (formerly `Allow Hermes to MetaMCP`) carries MCPHub and `ai.home.kelch.io` inference traffic through the admin ingress (`10.32.130.1:443`). It is ordered immediately above `Workloads to Admin Prod`; all other Workloads clients remain denied from `admin-prod`. An unauthenticated HTTPS probe from Hermes reached MetaMCP and returned HTTP 401, while the earlier disposable-guest test remained blocked.

`admin-prod` is a Cilium BGP-routed prefix, not a UniFi network. A live negative test proved that UniFi classifies this routed destination through the `External` zone: an `Internal` destination rule did not block Traefik at `10.32.130.1`, while the otherwise identical `External` rule did. This classification is controller behavior, not a statement that the service is Internet-hosted. Retest it after controller upgrades or routing changes.

Validation from disposable PVE guest `10.32.21.201` produced the following matrix before the guest was destroyed:

| Probe | Result |
|---|---|
| PVE management `10.32.20.21` TCP 22/8006 | Blocked |
| PVE storage `10.32.25.21` TCP 22 | Blocked |
| Athena `10.32.25.5` TCP 2049 | Blocked |
| Talos API `10.32.30.11` TCP 50000 | Blocked |
| `admin-prod` Traefik `10.32.130.1` TCP 443 | Blocked |
| `services-prod` Traefik `10.32.140.1` TCP 443 | Open |
| Local DNS for `jellyfin.home.kelch.io` | Resolved to `10.32.140.1` |
| Internet HTTP | HTTP 200 |
| `k8s-prod` pod to guest TCP 22 | Blocked |
| Main admin workstation to guest TCP 22 | Open |

These rules were the PVE-specific slice of the superseded [network-topology plan's](../../docs/plans/20260821-network-topology.md) matrix; the target model is now the [zone design](../../docs/architecture.md#firewall-zones) tracked in [#348](https://github.com/kelchm/home-lab/issues/348). The Untrusted zone and Guest containment are documented under [Firewall zones applied state](#firewall-zones-applied-state); the Main admin-device restriction and the Infrastructure/Workloads zone changes remain to be implemented. Inference source reachability to `10.32.130.1:443` is enforced by UniFi (`Workloads to Admin Prod` block plus the `Hermes to MCPHub` exception and Main/NetBird admin access), Traefik routes `https://ai.home.kelch.io/v1`, and TensorFold's `--api-key-file` enforces API authentication (replacing the retired DGX OS port 8888 host policy).

## Applying `frr.conf`

The config targets FRR, which UniFi gateways (UDM Pro / UDM SE / UXG-series)
ship with. Two paths to apply:

1. **UniFi Network UI (preferred where supported)** — Settings → Routing → BGP.
   Paste the FRR config; the controller reconciles it onto the gateway.
2. **Direct on the gateway** — SSH to the gateway, edit `/etc/frr/frr.conf`,
   `vtysh -c 'configure terminal' -c 'copy running-config startup-config'`.
   Note that UniFi may overwrite manual edits during controller pushes; (1) is
   strongly preferred.

Before pasting, replace `${BGP_PASSWORD}` with the plaintext MD5 password.
Retrieve it with:

```sh
sops --decrypt \
  kubernetes/apps/kube-system/cilium-bgp/app/bgp-secret.sops.yaml \
  | yq '.stringData.password'
```

After applying, validate:

```
show ip bgp summary
show ip bgp neighbors 10.32.30.11
show ip route bgp
```

Sessions should reach `Established` once Cilium is reconciled with matching
peer/auth config. No prefixes are advertised until a `CiliumLoadBalancerIPPool`
matching `admin-prod`, `services-prod`, or `shared-prod` exists and a Service
allocates from it.

## Firewall zones applied state

Rules are configured manually in the UniFi UI; this section records the applied state because there is no readable firewall export. A Control Plane backup is the recovery baseline. The target model and naming conventions are in [`docs/architecture.md`](../../docs/architecture.md#firewall-zones). Progress is tracked in [#348](https://github.com/kelchm/home-lab/issues/348).

Zone membership (initially applied on 2026-11-07 in UniFi Network 10.6.109; updated on 2026-12-19 in Network 11.1.61 when `Services` retired):

| Zone | Networks |
|---|---|
| Internal | Default, Main, Infra Mgmt, Workloads, Storage, K8s Prod, K8s Sandbox, W1700K Temp (28), Guest |
| Untrusted (custom) | Cameras, IoT |
| DMZ | *(empty — Services (40) retired on 2026-12-19 under [#662](https://github.com/kelchm/home-lab/issues/662))* |
| Remote Admin (custom) | Remote Admin |

Internal-to-Internal still ends in Allow All. Untrusted blocks routed traffic to Internal, between its own members, and to every other local zone by default; Internet access stays allowed except for Cameras. The zone was created as `IoT` and renamed `Untrusted`.

On 2026-11-08 every rule was renamed to the `<Source> to <Purpose>` convention, and every specific address or app port moved into a Network List. A field-by-field comparison with the pre-change snapshot showed no change in what any rule matches, except the two deliberate changes noted under [Gateway access](#gateway-access) and the Visionect test display. Probes from temporary Cameras, IoT and Guest interfaces passed all 64 checks afterwards.

Blocks match new connections only and log. In UniFi Network 10.6, blocked flows carry the rule name; allowed flows show only `CONNTRACK`. The console shows the current name of a rule that still exists, while VictoriaLogs keeps the name captured at collection time, so searches across 2026-11-08 need the old names below.

### Network Lists

Settings → Networks → Network Lists. Each list's description records what the members are and how each address stays fixed, or what each port is for. Every address in a list is statically configured, a DHCP reservation, or pinned by Cilium.

| List | Type | Members |
|---|---|---|
| Home Assistant | IPv4 | `10.32.1.244` |
| Hyperion | IPv4 | `10.32.10.10` |
| Visionect Test Display | IPv4 | `10.32.90.179` |
| Hermes | IPv4 | `10.32.21.100` |
| Time Servers | IPv4 | `10.32.20.111`, `10.32.20.112` |
| Talos Nodes | IPv4 | `10.32.30.11-10.32.30.13` |
| NetBird Routers | IPv4 | `10.32.19.103`, `10.32.19.104` |
| Thermostats | IPv4 | `10.32.90.30-10.32.90.33` |
| Bambu Printers | IPv4 | `10.32.90.50`, `10.32.90.51` |
| Ritornel Streamers | IPv4 | `10.32.90.60` |
| Thingino Cameras | IPv4 | `10.32.5.30`, `10.32.5.31` |
| Visionect | IPv4 | `10.32.150.30` |
| Admin Ingress | IPv4 | `10.32.130.1` |
| Services Ingress | IPv4 | `10.32.140.1` |
| Admin Prod Pool | IPv4 | `10.32.130.0/24` |
| Service Pools | IPv4 | `10.32.130.0/24`, `10.32.140.0/24`, `10.32.150.0/24` |
| Gateway Services | Port | 53, 67, 123, 5353 |
| mDNS | Port | 5353 |
| Protect Camera Services | Port | 6666, 7442, 7444, 7550 |
| Home Assistant Web | Port | 8123 |
| Visionect Device Protocol | Port | 11113 |
| Bambu LAN Mode | Port | 8883, 990, 322, 6000, 2024-2026, 50000-50100 |
| Ritornel Hub | Port | 4747 |
| Thingino Update Hosts | Domain | `github.com`, `raw.githubusercontent.com`, `release-assets.githubusercontent.com` |

The Home Assistant, Hyperion and Visionect Test Display reservations were added on 2026-11-08 at their existing addresses; on 2026-12-04 Hyperion moved to `10.32.10.10` below the Main dynamic pool and the `Hyperion` Network List was updated to match. A Network backup and before/after JSON snapshots verified that only the seven fleet client records, the `Hyperion` list and its two generated return policies (`Visionect Test Display to Lab Server (Return)` and `Ritornel Streamers to Hub (Return)`) changed. Hyperion's reservation moved to its hardware MAC on 2026-12-28 at the same address, so the `Hyperion` list and the rules that use it did not change; Private Wi-Fi Address must stay off on Hyperion. The `Ritornel Streamers` reservation at `10.32.90.60` was added on 2026-11-28 below the IoT dynamic pool (`.100–.254`). No client groups are used; the five unused ones were deleted.

### Untrusted zone

| Rule | Source | Destination | Port | Action |
|---|---|---|---|---|
| `Main to Untrusted` | Internal; network Main | Untrusted; any | any | Allow; generated return |
| `Home Assistant to Thermostats` | Internal; list Home Assistant | Untrusted; list Thermostats | HTTP | Allow; generated return |
| `Bambuddy to Printers` | Internal; list Talos Nodes | Untrusted; list Bambu Printers | Bambu LAN Mode | Allow; generated return |
| `Untrusted to Time Servers` | Untrusted; any | Internal; list Time Servers | NTP | Allow; generated return |
| `IoT to Home Assistant` | Untrusted; network IoT | Internal; list Home Assistant | Home Assistant Web | Allow; generated return |
| `IoT to Visionect` | Untrusted; network IoT | Internal; list Visionect | Visionect Device Protocol | Allow; generated return |
| `Visionect Test Display to Lab Server` | Untrusted; list Visionect Test Display | Internal; list Hyperion | Visionect Device Protocol | Allow; generated return |
| `Ritornel Streamers to Hub` | Untrusted; list Ritornel Streamers | Internal; list Hyperion | Ritornel Hub | Allow; generated return |
| `IoT to Visionect Routed` | Untrusted; network IoT | External; list Visionect | Visionect Device Protocol | Allow |
| `Untrusted to Service Pools` | Untrusted; any | External; list Service Pools | any | Block; new only; logged |
| `Thingino Cameras to Updates` | Untrusted; list Thingino Cameras | External; list Thingino Update Hosts | HTTPS | Allow; logged |

Visionect is permitted in both the Internal and External destination cells because the routed address has matched both, depending on the path. Cilium still restricts Bambuddy's pod-level access; the gateway sees the node addresses.

`Visionect Test Display to Lab Server` is temporary. It lets a reverse-engineering test display reach the capture proxy and lab Visionect server on Hyperion; it lost the unused TCP 11199 on 2026-11-08. How devices reach development workstations is an open question in #348.

`Ritornel Streamers to Hub` was added on 2026-11-28 in UniFi Network 11.0.104 so IoT audio streamers can pull FLAC streams and cover art from the Ritornel hub on Hyperion over TCP 4747. A Network backup and before/after JSON snapshots verified that only the new lists, the Hyperion list description, the rule and its generated return changed. When the hub moves off Hyperion, update the rule's destination to a dedicated hub list outside Infra Mgmt and Storage.

### Gateway access

Untrusted and Guest reach the gateway through the same four rules, in order:

| Rule | Port | Action |
|---|---|---|
| `Untrusted to Gateway Services` / `Guest to Gateway Services` | Gateway Services, TCP/UDP | Allow |
| `Untrusted to Gateway Ping` / `Guest to Gateway Ping` | ICMP | Allow |
| `Untrusted to mDNS Proxy Replies` / `Guest to mDNS Proxy Replies` | source port mDNS, any destination port, UDP | Allow |
| `Untrusted to Gateway` / `Guest to Gateway` | any | Block; new only; logged |

`Cameras to Protect` (network Cameras, Protect Camera Services, TCP) sits above the Untrusted block. The mDNS reply permit is needed because the gateway's mDNS proxy queries by multicast, so device answers sent by unicast to the proxy's port do not match connection tracking as replies.

On 2026-11-08 the separate DNS and DHCP/NTP/mDNS permits were merged into one TCP/UDP rule per source. The merge also allows TCP on 67, 123 and 5353 to the gateway, which does not listen on them.

### Cameras

Cameras (VLAN 5, `10.32.5.0/24`) is in Untrusted with `Allow Internet Access` off, `Isolate Network` on, and IPv6 disabled. UniFi regenerated the Internet block in the Untrusted-to-External cell when the network moved. `Thingino Cameras to Updates` is the only Internet exception. It permits any HTTPS content on those GitHub hosts, matched through the gateway's DNS. Pause it to withdraw the exception. The legacy `Camera Out Test` rule, which would have restored blanket Internet access if resumed, was deleted on 2026-11-08.

Main reaches the cameras through `Main to Untrusted`; ordinary IoT devices cannot reach them, because the zone blocks traffic between its members. After the 2026-11-07 move both UniFi cameras stayed connected to Protect through `10.32.5.1` and kept recording. Earlier acceptance results are in [#349](https://github.com/kelchm/home-lab/issues/349).

### Guest containment

Guest is still in Internal, because household devices on it depend on local services until they move to IoT.

| Rule | Source | Destination | Action |
|---|---|---|---|
| `Guest to Lab Networks` | Internal; network Guest | Internal; networks Infra Mgmt, Workloads, Storage, K8s Prod, K8s Sandbox | Block; new only; logged |
| `Guest to Admin Prod` | Internal; network Guest | External; list Admin Prod Pool | Block; new only; logged |

On 2026-12-19 (`Gateway DMP`, Network `11.1.61`), VLAN 40 (`Services`, `10.32.40.0/24`) was retired under [#662](https://github.com/kelchm/home-lab/issues/662) after a pre-change Network backup and JSON snapshot verified zero active clients, reservations, WLAN/PPSK bindings, static DNS entries, or content filters, and no firewall policies other than `Guest to Legacy Services`, depended on it. Lab Switch ports 4–6 (`k8s-prod-1`–`k8s-prod-3`) moved one port at a time from `Trunk - Lab Prod (30+40)` to the new `Access - Lab Prod (30)` profile (`native: K8s Prod (30)`, `tagged_vlan_mgmt: block_all`, `poe_mode: off`), `Trunk - Lab Prod (30+40)` was deleted, `Guest to Legacy Services` was deleted, and the `Services` network was deleted (emptying the `DMZ` zone and auto-pruning its residual IPS/port-profile references). Post-change readback confirmed zero semantic changes to the remaining 31 custom firewall policies, continuous 3/3 BGP sessions, healthy etcd/Longhorn, and uninterrupted Main reachability to all BGP load-balancer VIPs.

Guest still reaches Main, Default (including Home Assistant) and `services-prod`. Closing those paths waits for the household devices to move off Guest.

### Local NTP

`Workloads to Time Servers` (network Workloads → list Time Servers, NTP) sits above `Workloads to Protected Networks`; `Untrusted to Time Servers` covers Cameras and IoT. Other Internal networks reach the Pis through Allow All. Storage was removed from the Workloads rule's sources on 2026-11-08: no Storage host had used it in the previous week. See the [local NTP runbook](../../docs/runbooks/local-ntp.md).

### Other Internal rules

| Rule | Source | Destination | Port | Action |
|---|---|---|---|---|
| `Main to Visionect Admin` | Internal; network Main | Internal; list Visionect | HTTPS | Allow; generated return |
| `Internal to Visionect` | Internal; any | Internal; list Visionect | any | Block |

The Workloads containment rules are listed [above](#workloads-containment-applied-state).

### BGP load-balancer pools

The pools are routed prefixes, not UniFi networks. From Internal and Untrusted sources UniFi classifies them as External, so pool denies go in the External destination cell ahead of the Internet allow.

| Source | Destination | Rule |
|---|---|---|
| Workloads | Admin Prod Pool, except `Hermes to MCPHub` | `Workloads to Admin Prod` |
| Untrusted | Service Pools, except Visionect | `Untrusted to Service Pools` |
| Guest | Admin Prod Pool | `Guest to Admin Prod` |

Main reaches every pool, and Guest reaches `services-prod`, until the admin-device restriction and the Guest move are applied. Per-pool intent is in [`docs/architecture.md`](../../docs/architecture.md#firewall-posture-per-pool).

#### shared-prod tenant rules

Visionect at `10.32.150.30` accepts its device protocol from IoT and its management UI (HTTPS) from Main. `Internal to Visionect` blocks every other Internal source. The Cilium policy on the destination pod repeats the same boundary; the UniFi rules stop disallowed traffic before it reaches the cluster.

### Names before 2026-11-08

Only blocks carry names in the flow logs, and only rules with logging enabled produce them. These earlier names appear in VictoriaLogs:

| Current | Earlier names recorded |
|---|---|
| `Guest to Gateway` | `Block Guest Gateway Access`, `Block IoT and Guest Gateway Access` (shared with IoT) |
| `Untrusted to Gateway` | `Block Other IoT Gateway Access`, `Block IoT Gateway Access`, `Block IoT and Guest Gateway Access` |
| `Guest to Lab Networks` | `Block Guest to Lab Networks`, `Block IoT and Guest to Lab Networks`, `Block Guest to Infra Mgmt` |
| `Guest to Legacy Services` *(deleted 2026-12-19)* | `Block Guest to Legacy Services`, `Block IoT and Guest to Legacy Services` |
| `Guest to Admin Prod` | `Block Guest to Admin Services`, `Block IoT and Guest to Admin Services` |
| `Untrusted to Service Pools` | `Block IoT to Other Service Pools` |

The Workloads, K8s Prod and Visionect blocks do not log.

## VPN

Site Magic is disabled (`magic_site_to_site_vpn.enabled: false`) for this single-site deployment. No UniFi VPN servers or Site-to-Site VPNs are configured; remote management remains enabled.

Network 10.6.106 redirects the SD-WAN UI to Site Manager. To change the local enable flag, use the authenticated controller API: read `GET /proxy/network/api/s/default/rest/setting`, select `key: magic_site_to_site_vpn`, and post that complete object with only `enabled` changed to `POST /proxy/network/api/s/default/set/setting/magic_site_to_site_vpn`. Use the `x-csrf-token` response header from `GET /api/users/self`, preserve all other fields, and read the flag back after saving. The object contains private key material; do not log or commit it.

## Controller operations

Verified live on 2026-12-19 on `Gateway DMP` (UniFi OS `6.0.19`, Network `11.1.61`, Protect `7.4.119`, InnerSpace `1.4.3`) under [#352](https://github.com/kelchm/home-lab/issues/352):

- **Backups:** Control Plane Automatic Backups are enabled weekly (scheduled Sunday 21:00 `America/New_York`, running with jitter in the 21:00–22:00 window) to both local console storage (10-backup retention limit; 6 local backups verified through 2026-12-14, ~798 KB) and Ubiquiti Cloud (`account.ui.com/backups`; 21 encrypted `v2.tar.crypted` backups verified through 2026-12-14), covering UniFi OS, Network, Protect, InnerSpace, and Users. Legacy `unpoller_controller_autobackup_enabled == 0` is expected because Control Plane System Backups replaced Network-app auto-backups. Manual offline `.unifi` exports are taken via **Settings → Control Plane → Backups → Download Backup** before major changes; no automated NAS pull is configured.
- **Auto-updates:** Intentionally left enabled on the `Official` release channel at 03:00 daily for UniFi OS, Network, Protect, InnerSpace, and adopted device firmware (`auto_upgrade: true`, `auto_upgrade_hour: 3`).
- **Admin and service accounts:** Five active accounts are intentionally retained: the Owner account, one household `Protect (View Only)` account, and three `View Only` service accounts (including `unpoller-sa`, shared by `unpoller` and `unifi-flows`).
- **Protect stream encryption:** Enabled on 2026-12-19 (`streamEncryptionEnabled: true`) under **Protect → Settings → General → Stream Encryption**. Both compatible UniFi cameras (`UVC G5 Turret Ultra` and `UVC G4 Instant`) remained `CONNECTED` and recording; third-party ONVIF test cameras are unaffected.
- **Threat Management:** Confirmed in **Notify** (`ids`) mode and intentionally kept there rather than prevention mode (see [IDS/IPS signature suppression](#idsips-signature-suppression)).

## IDS/IPS signature suppression

Threat Management runs in **Notify** mode, so a suppression costs alerting only.

The gateway's routed inter-VLAN throughput in this mode has not been measured. The 1.09 Gb/s Spark-to-Main Wi-Fi result in the [Spark validation record](../../docs/runbooks/dgx-spark-bringup.md#validation-record) is a client baseline, not the gateway's ceiling. Measure it with `iperf3` between two wired hosts on different VLANs before a design depends on routed bandwidth, or before switching Threat Management to prevention ([#352](https://github.com/kelchm/home-lab/issues/352)).

Routine Git over SSH can trip `ET SCAN Potential SSH Scan OUTBOUND` (SID 2003068), which looks for five TCP SYNs to port 22 in 120 seconds. The gateway applies the signature suppression to outbound traffic to these [published GitHub Git ranges](https://api.github.com/meta).

| Applied | Outgoing destination subnets |
|---|---|
| 2026-08-16 | `140.82.112.0/20` |
| 2026-12-17 | `40.121.125.32/28`, `40.121.125.128/28`, `40.121.125.144/28`, `40.121.125.160/28`, `40.121.125.176/28`, `40.121.125.192/28`, `40.121.125.208/28`, `48.202.248.40/32` |

On 2026-12-17, VictoriaLogs showed 777 outbound detections in 48 hours for this signature. The gateway had allowed SSH to eight destinations, each in one of the added Git ranges. After saving in UniFi OS 6.0.19 / Network 11.1.61, `GET .../rest/setting` returned all nine scopes for SID 2003068, an empty global exclusion list, and `ips_mode: ids`. The live logs showed 42 matching detections in the 31 minutes before saving and zero in the next three hours, including two bursts of five distinct SSH connections from a single client to a scoped destination within 120 seconds.

For another recurrence, verify the destination against the Meta API's `git` list and check that the event is allowed SSH with SID 2003068 before extending the scope. In Network 11.1, open **Settings → CyberSecure → Threat Management**, then click the entry under **Suppressed Signatures**. Add each verified CIDR with **Target → Specific**, **Traffic Direction → Outgoing**, and **Type → Subnet**. Apply changes in the signature panel and again on the settings page. A first suppression can be created from the matching event's action menu under **System Log → Security Detections**.

Read back `ips_suppression` and verify the CIDRs are saved as `mode: subnet` and `direction: dest`. For a traffic check, use recent matching detections as the baseline. In the [UniFi Flows dashboard](https://grafana.home.kelch.io/d/unifi-flows), look for at least five new TCP/22 connections from one client to one scoped destination within 120 seconds after saving. Count distinct source ports to avoid counting multiple records for the same connection. Check VictoriaLogs for any SID 2003068 detections for that destination during the burst. If using the controller API, preserve the complete suppression object because `POST .../set/setting/ips_suppression` replaces it.

## Synthetic test (`bgp-test.yaml`)

Step 6 of the BGP migration. Applied manually, not via Flux, so teardown is
trivial. Pins a Service to `10.32.130.99` from the `admin-prod` pool and
exercises the full BGP advertisement / firewall / failover path before any
production cutover.

Apply:

```sh
kubectl apply -f network/unifi/bgp-test.yaml
```

Validate (each step gates the next):

1. **IPAM allocation** — `kubectl -n bgp-test get svc echo` shows
   `EXTERNAL-IP=10.32.130.99`.
2. **BGP advertisement** — on the gateway:
   `vtysh -c 'show ip route 10.32.130.99'` lists 3 ECMP next-hops
   (`10.32.30.11`, `.12`, `.13`).
3. **Allowed-VLAN reachability** — from VLAN 10 (Main):
   `curl -s http://10.32.130.99/` returns the echo JSON.
4. **Denied-VLAN blocking** — from VLAN 90 (IoT) / VLAN 99 (Guest):
   `curl --max-time 2 http://10.32.130.99/` should fail (timeout / refused).
   The pool denies in [BGP load-balancer pools](#bgp-load-balancer-pools) cover both networks.
5. **Failover** — never with a bare `talosctl reboot`. The [Talos rollout procedure](../../.agents/skills/talos-rollout/SKILL.md) has no guarded plain reboot yet, so run this test during a node roll with `task talos:upgrade-node`, which gates on etcd, storage and network health. From VLAN 10, probe about once a second with a bounded, timestamped request, such as `while :; do printf '%s %s\n' "$(date +%T)" "$(curl -fs -o /dev/null --max-time 2 http://10.32.130.99/ && echo ok || echo fail)"; sleep 1; done`. `vtysh -c 'show ip route 10.32.130.99'` should show 2 next-hops while the node is down and 3 again after it returns. With BGP graceful restart off (see `kubernetes/apps/kube-system/cilium-bgp/app/bgp.yaml`), the gateway should drop the node as soon as its session closes, or once the 9-second hold time expires if it dies first. The test passes when no run of failures lasts longer than the hold time, either on the way down or when the node rejoins. Cilium can advertise a load-balancer IP before that node's datapath serves it, so the rejoin is not assumed clean. Neither is measured yet; with graceful restart on, a client hashed to the rebooting node lost 82–85 seconds ([#222](https://github.com/kelchm/home-lab/issues/222#issuecomment-6007919796)).

Tear down only when all five pass:

```sh
kubectl delete -f network/unifi/bgp-test.yaml
```
