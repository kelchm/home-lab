# Infrastructure Architecture

> Current-state reference for how the cluster is wired and why. Forward-looking
> design (a reserved second Kubernetes cluster and deferred work) lives in
> [roadmap.md](roadmap.md).

## Overview

Container-native homelab with separate operational domains:

- **Prod**: Bare-metal Talos Kubernetes cluster on 3x HP EliteDesk 705 G4 control-plane/storage nodes and 2x NVIDIA DGX Spark arm64 GPU worker nodes (direct ConnectX-7 RoCE fabric)
- **PVE**: Independent virtualization cluster on 3x HP EliteDesk 800 G3 mini PCs
- **K8s 2** (reserved): A future second Kubernetes cluster, on PVE or bare metal

Goals: container-native workloads, GitOps-driven Kubernetes IaC, explicit
ownership boundaries, and shared storage and network infrastructure without
coupling every control plane.

## Hardware

| Role | Hardware | Specs |
|---|---|---|
| Prod cluster nodes (3x) | HP EliteDesk 705 G4 | Ryzen 5 2400GE, 64GB RAM, 1TB NVMe (WD_BLACK SN770, M.2 heatsink), 1GbE + 2.5GbE |
| PVE cluster nodes (3x) | HP EliteDesk 800 G3 | Intel i5-6500T, 32GB RAM, 1TB WD_BLACK SN770 (M.2 heatsink), 1GbE + PCIe 2.5GbE |
| AI compute (2x) | NVIDIA DGX Spark | GB10, 128GB unified memory, 4TB NVMe, 10GbE + ConnectX-7 direct fabric |
| NAS | Synology DS1821+ | Ryzen V1500B, 8x 14TB Exos X16, 32GB RAM, 2x SFP+ + 4x 1GbE |

## Cluster Architecture

**Prod Talos cluster:**

- 3 control-plane + storage nodes (`k8s-prod-1`–`3`, control-plane taint removed via `KubeNodeConfig`) and 2 tainted arm64 GPU worker nodes (`k8s-prod-spark-1`–`2`, `nvidia.com/gpu:NoSchedule`)
- HA etcd across all three nodes
- Cilium CNI with kube-proxy replacement; **BGP control plane** advertises Service LB IPs as /32s to UniFi (no MetalLB; L2 announcements retired)
- Longhorn for replicated block storage on NVMe
- NFS from Synology for bulk storage
- Flux for GitOps
- PodDisruptionBudgets with `maxUnavailable: 1` on the multi-replica login and ingress path: kanidm (3 replicas), each Traefik instance (2) and CoreDNS (2). A drain evicts one replica of each at a time. Single-replica workloads have no budget, because one would only block drains; the `talos-rollout` skill plans those moves, and CloudNativePG adds its own primary budgets.

**DGX Spark GPU workers:** two NVIDIA DGX Spark nodes (`k8s-prod-spark-1` and `k8s-prod-spark-2`) joined to `k8s-prod` on Talos Linux (`10.32.30.14`/`.15` and `10.32.25.14`/`.15`, all-tagged 10GbE trunks on Core Aggregation ports 7–8) with two logical, non-routed 200G ConnectX-7 RoCE paths over their shared QSFP DAC (`198.19.240.11`/`.12` and `198.19.241.11`/`.12`). Primary inference runs as a Kubernetes `LeaderWorkerSet` across both nodes with a co-resident `Muse-Glimmer-1.5` `Deployment` sharing `k8s-prod-spark-2` via GPU time-slicing, both routed through a two-replica `agentgateway` deployment (`kubernetes/apps/inference/agentgateway/`) behind `https://ai.home.kelch.io` on the admin gateway (`sparks/inference/k8s/README.md`). Historical standalone DGX OS bring-up and hardware reference remain in the [bring-up runbook](runbooks/dgx-spark-bringup.md).

**PVE environment:** an independent three-node virtualization cluster using Infra Mgmt for host control, Storage for migration/NFS, and Workloads for general-purpose guests. Its 2.5 GbE guest trunk also carries the isolated Remote Admin VLAN for the NetBird routing peer. See the [operator reference](../proxmox/README.md) and the superseded [PVE cluster plan](plans/20260814-pve-cluster.md) for the original rationale.

**K8s 2 (reserved):** VLAN 31, storage identities, LB pools, and BGP ASN remain
reserved for a future second Kubernetes cluster. It may run as one Talos VM per
PVE host or on later bare metal; no implementation is selected.

### Inter-node pod encryption

Cilium WireGuard transparent encryption remains disabled on `k8s-prod`, and per-workload mTLS sidecars are not adopted (concluded 2026-12-19 in [#450](https://github.com/kelchm/home-lab/issues/450) on the five-node Talos `v1.14.8` / Cilium `v1.20.6` cluster running native routing, `Host: BPF`, `endpointRoutes`, `kubeProxyReplacement`, `bpf.masquerade`, and Multus `br-storage`). Workloads that require backend confidentiality (`kanidm`, `kube-apiserver`, `etcd`, and `talosctl`) already enforce TLS natively.

Although kernel WireGuard is built in on both `amd64` and `arm64-64k`, L2 UDP 51871 is open on VLAN 30, and estimated CPU overhead is under 1%, VLAN 30 is already a closed Talos-only L2 network with no household, IoT, guest, or PVE hosts. Pod-to-pod WireGuard (`nodeEncryption: false`) defends solely against passive rack/switch eavesdropping between two uncompromised Talos nodes while leaving higher-value paths unencrypted: `hostNetwork` inference (`traefik-admin` → `glm53-native-tp2-0`), same-node pods co-located on `k8s-prod-1`, and shared VLAN 25 Multus storage. Enabling it would also lower the route MTU to `1405` bytes, cause rollout and rollback stream resets, and expose the cluster to the open Cilium `v1.20.6` DNS-proxy UDP fragmentation bug ([cilium/cilium#43431](https://github.com/cilium/cilium/issues/43431)).

Revisit this decision if non-Talos or untrusted devices join VLAN 30 or traffic crosses multi-site or untrusted transit; if a specific workload requires passive-L2 confidentiality (enabling backend TLS directly instead when `hostNetwork` or same-node confidentiality is also needed); or if [cilium/cilium#43431](https://github.com/cilium/cilium/issues/43431) is resolved upstream alongside stable `nodeEncryption` on combined control-plane/worker clusters.

## Observability

Grafana is the single operator-facing UI and uses VictoriaMetrics as its default metrics datasource. The VictoriaMetrics k8s stack owns VMSingle storage, vmagent ingestion, vmalert evaluation, VMAlertmanager delivery, kube-state-metrics, node-exporter and kubelet scrapes across all five Talos nodes, and CoreDNS, API-server, controller-manager, scheduler, and etcd scrapes on the three control-plane nodes. node-exporter's `instance` on k8s-prod is the Kubernetes node name. vmagent's default scrape class and each rule group supply `cluster=k8s-prod`, and vmalert adds `evaluator=vmalert` to the alerts it sends but not to the series it writes; VMAlertmanager alone matches that evaluator for warning and critical Pushover delivery.

The same VMSingle is the metrics store for the rest of the lab. Enrolled PVE nodes, the NAS, and the Pis push host metrics to it through the write-only `metrics-ingest` endpoint, where each host's token fixes its `instance` (node) and `platform` (type) labels, and an in-cluster exporter reads the Proxmox API. Their series carry no `cluster=k8s-prod`, and the Kubernetes rule groups are restricted to that label, so each system's rules see only its own series. On node-exporter series, `instance` is the machine name for every machine in the lab, and `platform` is `k8s`, `pve`, `synology`, or `pi` (plus historical `spark` series from the retired DGX OS hosts). The cluster's node-exporter scrape sets `platform=k8s` for both the x86 control-plane nodes and the Talos Spark workers; every other machine gets its `platform` from its ingestion token. Which hosts are enrolled, and whether the exporter is running, is tracked in the [host monitoring runbook](runbooks/host-monitoring.md).

Fluent Bit runs as a DaemonSet on every node, tails Kubernetes container logs, enriches them from the API and sends them to VictoriaLogs over OTLP, shaped by the OpenTelemetry log data model: `service.name` and `k8s.*` resource attributes, `severity_number`/`severity_text`, a readable body, HTTP semantic-convention attributes and application fields prefixed by application name. Streams use `service.name`, `k8s.namespace.name`, `k8s.pod.name`, `k8s.container.name` and `k8s.node.name`. Grafana Explore is the log browser, and the OIDC-protected VictoriaLogs VMUI is available for direct queries. The [logging runbook](runbooks/logging.md) owns the schema, capture boundaries, retained history, failure handling and durability limits; the [schema and collector evaluation](evaluations/log-schema-and-collector.md) records why.

Each Talos node's machined sends its service and kernel logs over TCP to the fixed ClusterIP `10.43.0.20:5170`, whose `internalTrafficPolicy: Local` delivers them to the same node's Fluent Bit. The records are stored with `service.namespace=talos` and one `service.name` per Talos service, minus the auditd, machined dashboard and DNS-debug floods and Talos's text copy of the kernel log ([logging runbook](runbooks/logging.md#talos-node-logs)).

Fluent Bit also receives the UniFi console's syslog/CEF export, and the syslog of its adopted switches and access points, on `10.32.130.3` UDP/514, and stores it in the same schema with one `service.name` per device. A second vmalert evaluates LogsQL rules against VictoriaLogs and sends through the same VMAlertmanager routes; the [logging runbook](runbooks/logging.md#unifi-console-logs) describes the source, its fields and its alerts.

A single-replica Fluent Bit, `fluent-bit-events`, watches the API server's events and stores them in the same schema with `service.name=kubernetes-events`, so they outlive the API server's one-hour retention ([logging runbook](runbooks/logging.md#kubernetes-events)).

The `monitoring.coreos.com` CRDs are owned independently by `prometheus-operator-crds`, and the VictoriaMetrics operator converts third-party ServiceMonitors and shared PrometheusRules with owner references. VictoriaMetrics and VictoriaLogs are the only metric and log backends; kube-prometheus-stack, Loki, and OpenObserve are removed.

### Internal telemetry trust boundary

Cilium network policy remains the internal access boundary for VMSingle and VictoriaLogs. We trust every pod in `observability`, workloads with node privileges and authorized cluster operators with both stores. Clients in `observability` use plain HTTP without per-client credentials to reach VMSingle (ClusterIP, port 8428) and VictoriaLogs (headless Service, port 9428).

- vmagent writes to VMSingle. Both vmalert instances query their respective stores, write alert state to VMSingle and notify VMAlertmanager. Only the metrics evaluator reads state back.
- Both Fluent Bit collectors write OTLP to VictoriaLogs. `unifi-flows` writes flow records and queries VictoriaLogs for checkpoints.
- Grafana proxies both stores and VMAlertmanager. `ai/grafana-mcp` uses a Grafana Viewer token.

Ordinary pods in other namespaces need explicit exceptions. Cilium limits Homepage to `GET /api/v1/query` on VMSingle and `GET /api/v2/alerts` on VMAlertmanager. Human access through `traefik-admin` uses OIDC; Cilium limits that gateway's VictoriaLogs access to GET and POST under `/select/`, while VMSingle on port 8428 is reachable from `traefik-admin` with no HTTP method or path restriction (so admin gateway traffic can call any VMSingle endpoint, including administrative APIs). VMAuth checks [per-host bearer tokens](runbooks/host-monitoring.md#change-pause-rotate-remove) at `metrics-ingest` for external writes. Fluent Bit's Talos and UniFi listeners rely on network restrictions alone.

The [namespace policy](../kubernetes/apps/observability/default-deny/app/networkpolicy.yaml) allows all traffic between peers and all ingress from nodes, including host-network pods. Additional allow rules cannot narrow that access. A compromised pod in `observability` can read or alter telemetry through Service DNS or pod IPs. Kubernetes port-forward and API proxy access also require no further backend credentials. Internal labels alone cannot prove origin.

Per-client routes could limit a compromised client's access only if direct paths were closed. Node privileges would still bypass the proxy. Rotating credentials risks [permanent log loss](runbooks/logging.md#host-delivery-and-gaps) because Fluent Bit discards OTLP batches rejected for authentication. A shared proxy outage could interrupt ingestion, [Watchdog delivery](runbooks/alerting.md) and log alerts together.

Revisit this decision if a less-trusted workload needs to join `observability`, operators or tenants need different levels of access, security investigations require stronger proof of origin, or policy enforcement repeatedly fails.

### Dashboards

A dashboard has one home, chosen by its subject: the thing whose state it shows. The subject is never the tool used to show it, and a panel showing something the subject depends on does not change its home. The first match decides:

1. **A service** goes in `Services/<service>`. A service is a capability that a person in the house, or a system on another platform, would name as something they use, wherever it runs. Its folder also holds the internals of the software that delivers it, and an operator that exists only for that service.
2. **Part of one platform** goes in `Platforms/<platform>`: its machines, its operating layer and its plumbing. Plumbing is whatever makes that platform's own workloads run or be reachable, such as the network plugin, ingress, cluster DNS, cluster storage, certificates, GitOps and general-purpose operators. Views of one platform's own logs or alerts belong there too.
3. **Anything else** goes in `Overview`: several platforms or services side by side, and views that fit any machine.

| Group | Homes in use | Not yet in use |
|---|---|---|
| Services | Observability (whether monitoring itself works), AI, Identity, 3D Printing, Media, Network (time service) | Storage, Home automation |
| Platforms | Kubernetes (the cluster, its nodes, Talos and cluster plumbing), Proxmox, Sparks, Synology, UniFi | Devices |
| Overview | Views across platforms, and the any-machine host detail | |

The home is the `grafana_folder` annotation on the dashboard's ConfigMap. Charts that ship dashboards set it through their values. The victoria-metrics-k8s-stack chart gives its whole set one folder, so the dashboards that belong elsewhere are disabled in the chart and delivered from `kubernetes/apps/observability/victoria-metrics-k8s-stack/app/dashboards/` with the JSON the chart produces. A stock dashboard that no chart ships, or that a chart ships with import-only datasource placeholders, is kept next to the app it describes under `dashboards/`, with its source revision and patches named in that app's kustomization. Grafana files a dashboard under the full path, so the folders nest (`Overview`, `Platforms/Kubernetes`, `Platforms/Proxmox`, `Platforms/Sparks`, `Platforms/Synology`, `Platforms/UniFi`, `Services/Observability`, `Services/AI`, `Services/Identity`, `Services/3D Printing`, `Services/Media`, `Services/Network`).

Stock dashboards stay even where they overlap: Home and its Go deeper links choose which one to open, and the folders keep the rest findable. A chart's dashboard is disabled only when it covers software the lab does not run, or when it is broken or misleading. Any change to the victoria-metrics-k8s-stack values also re-runs that chart's sync Job, which re-fetches its dashboards and alert rules from unpinned upstream branches.

Home, the dashboard Grafana opens on, has an Everything tab and a tab for each system: `k8s-prod`, `pve-sbx`, `spark`, `athena`, `network`, `power` and `devices`. The Everything tab gives each system one line: the worst thing that has crossed its own line, from firing alerts and from quieter rules for things worth a look before they become alerts. Tabs, the auto grid and panels shown only while they have data need Grafana's v2 dashboard format, which a provisioned file gets only as a full `dashboard.grafana.app/v2` resource. `scripts/grafana/render-home.py` therefore generates `home-dashboard.json`, and CI fails when the file differs from what the script renders. Change Home in the script; Grafana does not save edits to a provisioned dashboard. Each group of state tiles is a titled row of one-panel tiles in an auto grid, so a phone wraps them onto more lines rather than squeezing a group into one. `scripts/grafana/render-ntp.py` and `scripts/grafana/render-compute.py` generate the NTP and Sparks / Shared compute dashboards the same way, from the same schema, with the same CI check.

#### Conventions

These apply to dashboards written in this repository. A stock dashboard kept as upstream JSON, with its patches named in a kustomization comment, keeps its upstream title, uid and tags.

- **Title:** `<Subject> / <View>` in sentence case. The subject is the platform, component or service shown, never the exporter or tool that collects the data. A subject with one view is just the subject (`Hosts`).
- **uid:** an existing uid never changes; a new dashboard gets a readable slug.
- **Tags:** lowercase. The first is the home (`kubernetes`, `proxmox`, `sparks`, `synology`, `unifi`, `observability`, `ai`, `identity`, `3d-printing`, `media`, `network`, `overview`); at most two more name the subject.
- **Scope:** a query on a metric that more than one platform exports states its scope: `cluster="k8s-prod"` for the cluster, `platform` for machines. A dashboard does not rely on a metric existing on only one platform today.
- **Machines:** shown by name through `instance`, never by IP.
- **Data source:** metrics panels use a `datasource` variable; log panels use the `victorialogs` uid.
- **Variables:** named for what they select (`node`, `namespace`, `platform`), multi-select, All by default.
- **Time and refresh:** `now-6h` and `1m`, unless the data moves at a different pace; the dashboard description says why when it does.
- **Current values:** stat, gauge and table cells use instant queries. Time series leave gaps where collection stopped.
- **Thresholds:** match the alert rule for the same signal, drawn as lines on time series.
- **Links:** to another dashboard by `/d/<uid>`, keeping the time range, and the variables only when both dashboards share them.
- **Units and legends:** every panel sets a unit; legends name the machine or workload.

Removing or moving many dashboards at once can leave stale files in the Grafana pod when the sidecar misses delete events. Grafana then finds a uid twice, logs `the same UID is used more than once` and stops saving provisioned dashboards. Restarting the Grafana Deployment clears the stale files.

## VLAN Layout

| VLAN | Name | Subnet | Purpose |
|---|---|---|---|
| 1 | Default | 10.32.1.0/24 | UniFi management |
| 5 | Cameras | 10.32.5.0/24 | Cameras; no Internet access |
| 10 | Main | 10.32.10.0/24 | Trusted household devices |
| 19 | Remote Admin | 10.32.19.0/24 | Isolated remote-access routing-peer transit |
| 20 | Infra Mgmt | 10.32.20.0/24 | Classic mgmt planes for non-Talos tenants |
| 21 | Workloads | 10.32.21.0/24 | DGX Sparks and general-purpose workload servers |
| 25 | Storage | 10.32.25.0/24 | NFS/iSCSI to Synology |
| 30 | K8s Prod | 10.32.30.0/24 | Prod cluster compute (nodes + API VIP only) |
| 31 | K8s 2 | 10.32.31.0/24 | Second Kubernetes cluster compute (reserved) |
| 90 | IoT | 10.32.90.0/24 | Household appliances and media devices |
| 99 | Guest | 10.32.99.0/24 | Visitors (household devices are moving to IoT) |

VLAN 40 (`Services`) was retired on 2026-12-19 ([#662](https://github.com/kelchm/home-lab/issues/662)) — it existed only to host node subinterfaces required by Cilium L2 announcements. Under BGP, LB IPs are routed (not bridged), so no node interface on the pool subnet is needed.

**Firewall principles:**

- K8s 2 ↔ K8s Prod: deny (environments isolated)
- Main → Infra Mgmt: allow from admin devices only
- Main → Remote Admin: blocked since the Tailscale allowance was removed on 2026-10-29; manage NetBird peer `.103` through its PVE host's QEMU guest agent
- Remote Admin → routed LAN destinations: only NetBird's per-resource IP and port allows remain; the Tailscale six-prefix allow and its generated return were removed on 2026-10-29. See the [applied UniFi state](../network/unifi/README.md#remote-admin-applied-state) for the exact policies
- Main (admin devices) → K8s Prod: allow on 50000/tcp (talosctl) + 6443/tcp (Kube API) — Talos consolidates its mgmt plane onto VLAN 30; mTLS enforces isolation
- PVE guests on Workloads → Infra Mgmt, Storage, and K8s Prod: deny by default; add explicit service exceptions only
- PVE and K8s storage identities → Storage: scope to named peers and services
- K8s Prod, K8s 2, and Workloads → Internet: allow subject to normal DNS and egress controls
- Per-pool LB rules: see [LB Pool Allocation](#lb-pool-allocation)

### Firewall zones

Zones are trust levels, not one per VLAN. A network joins the zone whose baseline policy it shares, and named rules carry the exceptions. Custom zones block routed traffic between their own member networks by default, so sharing a zone grants no access between members. The migration is tracked in [#348](https://github.com/kelchm/home-lab/issues/348); [`network/unifi/README.md`](../network/unifi/README.md#firewall-zones-applied-state) records the applied state.

| Zone | Target networks | Baseline |
|---|---|---|
| Internal (built-in) | Main | Household clients. A short list of admin devices with reserved addresses gets management access; other Main clients get household services only. |
| Infrastructure | Default, Infra Mgmt, Workloads, K8s Prod | Servers and management planes. Members are blocked from each other except for named dependencies; management is reachable only from admin devices and approved remote access. |
| Untrusted | IoT, Cameras, Guest | Devices and visitors that are not managed here. Internet access (Cameras excepted) and named local services only; members are blocked from each other. |
| Remote Admin | Remote Admin | NetBird routing peer with per-resource allows. |

Storage, K8s Sandbox and the temporary SDR management VLAN are transitional and are not assigned a target zone: Storage loses its gateway once its routed dependencies are resolved, and the other two retire after dependency checks (VLAN 40 / `Services` retired on 2026-12-19 in [#662](https://github.com/kelchm/home-lab/issues/662)). Guest joins Untrusted once the household devices on it have moved to IoT and its shared key is replaced.

Home Assistant is the deliberate exception to the generic rules. Household clients reach it, and it initiates connections to devices across Untrusted, Main and the UPS servers, through its own named rule set ([#1365](https://github.com/kelchm/home-lab/issues/1365)).

**Rule conventions:**

- Name rules `<Source> to <Purpose>`, for example `Guest to Lab Networks` or `Home Assistant to Thermostats`. Leave out Allow/Block: the console's Action column and the flow logs' action field carry the verdict, and the name stays true if the action changes. The source is the zone, network or list the rule matches; the purpose is the role or service reached, never a list of what the rule contains. Put the distinctive words first and keep names to about 30 characters, because the console's Name column cannot be widened. Use plain ASCII and keep names unique.
- Give every rule a one-sentence description of why it exists.
- Match the whole zone where the rule covers it. Use a network selector only for a network that will not change zone: when a network moves zone, UniFi removes it from network selectors in other rules and pauses any rule left empty. Put anything more specific in a Network List, even if only one rule uses it, so the policy table reads as names. Only a single standard port that UniFi labels as a service (DNS, NTP, HTTP, HTTPS, SSH) stays inline.
- Blocks match new connections only and log, so replies are never caught and each blocked flow names its rule.
- Restricted zones reach the gateway through `Gateway Services` (DNS, DHCP, NTP, mDNS), ping and mDNS proxy replies, followed by a block.
- BGP pool destinations are classified as External from Internal and Untrusted sources, so pool denies go in that cell, ahead of the Internet allow.
- Access is defined only in firewall rules. Client groups and the Object Manager generate their own rules and are not used.

**Network List conventions:**

- Name lists for the role in plain words, without a type prefix: IP lists for what the members are (`Time Servers`), port lists for the listening service (`Home Assistant Web`), domain lists for what the domains serve (`Thingino Update Hosts`).
- Use the list description for what the members are and how each address stays fixed, or for what each port is for.
- Every address in a list is statically configured, a DHCP reservation, or pinned by Cilium. A plain DHCP lease eventually changes and silently breaks the rule.

**Changes:** take a Control Plane backup and a JSON snapshot before each batch, then compare every rule's effective match against the snapshot afterwards. Renaming a rule does not change past flow records, so settle names once; [`network/unifi/README.md`](../network/unifi/README.md#names-before-2026-11-08) maps earlier names.

## IP Addressing Convention

### Third-octet partitioning

```
10.32.0-99.X     VLAN subnets (third octet = VLAN ID)
10.32.100-254.X  LB pool prefixes (BGP-advertised)

Within 100-254:
  Hundreds digit  Always 1 (200+ reserved for future expansion)
  Tens digit      Policy class: 3=admin, 4=services, 5=shared, 6-9=future
  Units digit     Cluster index: 0=prod, 1=sandbox, 2-9=future clusters
```

So `10.32.130.0/24` = admin-prod, `10.32.141.0/24` = services-sandbox, `10.32.150.0/24` = shared-prod, etc. Reading any LB pool prefix tells you policy class and which cluster owns it.

### Non-routed machine fabrics

`198.19.240.0/20` is reserved from the RFC 2544 benchmarking block for closed
machine interconnects. The current DGX fabric uses logical subnets A
(`198.19.240.0/24`) and B (`198.19.241.0/24`). At each endpoint, both paths
share the same ConnectX-7 and QSFP cage; end to end, they share the single DAC.
They are not independent physical rails or failure domains. Fabric prefixes
exist only as connected routes on participating endpoints and are never routed,
advertised, published in DNS, or included in gateway firewall/address objects.
The DGX allocation is recorded in the [bring-up runbook](runbooks/dgx-spark-bringup.md#fabric-address-allocation).

### WAN-side devices

Each WAN's provider device keeps its vendor address, outside `10.32.0.0/16` and the system identity rule: the T-Mobile 5G gateway (WAN1) at `192.168.12.1`, on the subnet of WAN1's own address, and the Starlink dish (WAN2) at `192.168.100.1`, which the UniFi traffic route `Starlink Management` pins to WAN2 for all clients. Their metrics carry `instance` `tmobile-gateway` and `starlink-dish`; the [host monitoring runbook](runbooks/host-monitoring.md#wan-devices) describes the collection.

### /24 skeletons

Server VLANs (20, 21, 25, 30, 31) share one skeleton:

```
.1         Gateway      Router interface
.2-.10     Specials     Storage providers / service anchors / API VIP (.8)
.11-.99    Identity     Registered-member octets: tens digit = system, ones digit = member
.100-.199  Local        VLAN-local statics, DHCP reservations, storage-pod pools
.200-.239  DHCP         Dynamic scope where the VLAN class permits
.240-.254  Reserved
```

LB pool /24s use their own layout: `.1` primary Traefik anchor, `.2-.10` secondary infra services / mnemonic-IP slots, `.30-.99` per-service IPs.

Reserved sub-slot: `.8` = primary cluster API VIP (k8s mnemonic), used in compute VLANs.

Member numbering is 1-indexed (`k8s-prod-1` = `.11`, not `.10`); `.X0` is never a member address.

### System identity rule

> **Final octet = `<system decade><member index>`, identical on every VLAN the member touches.**

- Decades allocate to registered systems in commissioning order; the ledger is the [Storage VLAN registry](#storage-vlan-registry) below.
- A system is an addressing group — a Kubernetes cluster, a PVE host cluster, or the standalone-workload class — never a substrate. Kubernetes nodes running as PVE VMs address as Kubernetes members, so a cluster can move between PVE and bare metal without renumbering.
- A member's octet is reserved on the storage VLAN even while it has no storage leg, so adding one later never renumbers.
- Outside the rule: API VIPs (`.8`), LB pools (routed service slots; third-octet units digit = cluster, host portion = service slot), storage-pod /28s, non-routed machine-fabric addresses, and single-homed VLAN-local endpoints (guests, DHCP clients, infra appliances).

Examples:

- `k8s-prod-1` / `k8s-prod-spark-1` (system 1): `10.32.30.11` ↔ `10.32.25.11` / `10.32.30.14` ↔ `10.32.25.14`
- `pve-sbx-1` (system 2): `10.32.20.21` ↔ `10.32.25.21` — trunks guest VLANs but holds no address on them
- `music-mirror` (system 3): `10.32.21.33` ↔ `10.32.25.33` (`.31`–`.32` were the retired standalone DGX OS Sparks)
- Second-cluster node 1 (system 4, reserved): `10.32.31.41` ↔ `10.32.25.41`
- A service slot 50 in services-prod: `10.32.140.50`; same slot in services-sandbox: `10.32.141.50`

Ranges are bookkeeping, not boundaries: the storage VLAN is one L2 domain, and enforcement (firewall rules, DSM export ACLs, the Longhorn attachment's peer filter) always names explicit addresses.

### Storage VLAN registry

The storage VLAN bends the skeleton because its primary inhabitants are storage *providers*, and every system in the lab can have a presence. It is also the identity ledger: allocating a decade here is what registers a system. The /24 additionally carries pod-level endpoints for workloads that need a presence on the storage VLAN (Longhorn instance managers via Multus); those use a parallel allocation in the `.128-.191` range.

| Range | Owner |
|---|---|
| `.2-.10` | Storage providers (NAS `.5`, S3 on `.5:9000`, PBS `.7`; `.6` reserved) |
| `.11-.19` | System 1 — k8s-prod node NICs |
| `.21-.29` | System 2 — pve-sbx host NICs |
| `.31-.39` | System 3 — workload hosts and storage-attached guests (`.31`–`.32` retired DGX OS Sparks; `.33` `music-mirror`) |
| `.41-.49` | System 4 — second Kubernetes cluster node NICs (reserved) |
| `.51-.99` | Future systems, one decade each |
| `.100-.127` | Reserved |
| `.128/28` | k8s-prod storage-pod IPs (16 IPs) |
| `.144/28` | Second-cluster storage-pod IPs (reserved, 16 IPs) |
| `.160/28` | k8s-prod database-pod IPs, for backups to the NAS S3 endpoint (16 IPs) |
| `.176/28` | Next storage-pod pool |
| `.192-.254` | Reserved |

**Reading rule:** the decade decode applies to host/member IPs only. Pod-level endpoints occupy `.128/26` (`.128-.191`), sub-allocated one /28 per pool in order of need — the /28 sequence is independent of system decades, and this table is the source of truth.

**Why CIDR for pods, decimal for hosts?** Host IPs are statically configured per-node and only humans ever read them — decimal alignment pays for itself in readability. Pod IPs are pool-allocated by Whereabouts and read by ACLs (NFS export rules, future firewall rules), both of which think in CIDR. Per-cluster /28 means a single rule scopes to every storage-VLAN pod for that cluster, instead of two /29s or nine /32s. The two address classes have different audiences and earn different schemes.

**Growth:** if the /24 ever runs short, the storage VLAN widens in place — `10.32.24.0/23` contains `10.32.25.0/24`, so every existing address survives a mask change and new capacity arrives as the whole `10.32.24.x` page (a later `/22` adds `.26/.27`). VLAN IDs 24, 26, and 27 stay unassigned to keep that path open.

## Prod Cluster IP Allocation

**K8s Prod VLAN (30) — compute-only:**

```
10.32.30.1        gateway-prod             Router interface
10.32.30.8        k8s-prod                 Kubernetes API VIP (Talos vipController)
10.32.30.11-.13   k8s-prod-{1,2,3}         Control-plane + storage nodes (1GbE NIC); also BGP source IPs
10.32.30.14-.15   k8s-prod-spark-{1,2}     DGX Spark GPU worker nodes (10GbE VLAN 30 tagged)
10.32.30.16-.19   (reserved, k8s-prod expansion)
```

API VIP is managed by the Talos `vipController` (GARP-based at the machine-config layer), independent of Cilium's service-LB and of BGP convergence. Cluster API reachability does not depend on BGP being healthy.

**Storage VLAN (25):**

```
10.32.25.1         gateway-storage           Router interface
10.32.25.5         nas-storage               Synology (SFP+ interface)
10.32.25.6         (reserved; the NAS S3 endpoint is nas-storage port 9000)
10.32.25.7         pbs-storage               (reserved) PBS data interface
10.32.25.8-.10     (reserved for future storage providers)
10.32.25.11-.13    k8s-prod-{1,2,3}-storage        System 1 control-plane NICs (2.5GbE)
10.32.25.14-.15    k8s-prod-spark-{1,2}-storage    System 1 GPU worker NICs (10GbE VLAN 25 tagged)
10.32.25.16-.19    (reserved, k8s-prod expansion)
10.32.25.21-.23    pve-sbx-{1,2,3}-storage         System 2 host NICs
10.32.25.24-.29    (reserved, pve-sbx expansion)
10.32.25.31-.32    (retired 2026-12-16; former standalone DGX OS Sparks, #1722)
10.32.25.33        music-mirror-storage            System 3 storage-attached guest (pve-sbx-3 VM 310, #1842)
10.32.25.34-.39    (reserved, workload-host expansion)
10.32.25.41-.43    k8s-sbx-{1,2,3}-storage  System 4 node NICs (reserved)
10.32.25.128-.143  k8s-prod storage-pod range (/28; longhorn-im-prod-{1,2,3} float here)
10.32.25.144-.159  (reserved, second-cluster storage-pod range)
10.32.25.160-.175  k8s-prod database-pod range (/28; NAS S3 backups)
10.32.25.176-.191  (reserved, next storage-pod pool)
```

**Infra Mgmt VLAN (20):**

```
10.32.20.1        gateway-infra            Router interface
10.32.20.5        nas                      Synology admin interface
10.32.20.7        pbs                      (planned) PBS appliance, aligned with pbs-storage
10.32.20.10       kvm-compute-rack         GL-RM1PE running kvmkit, static in rack mode (devices/kvm-compute-rack/README.md)
10.32.20.20       pdm                      (reserved) Proxmox Datacenter Manager
10.32.20.21-.23   pve-sbx-{1,2,3}          PVE UI/API, SSH, Corosync link 0
10.32.20.24-.29   (reserved, pve-sbx expansion)
10.32.20.30-.99   (existing static devices — switches, APs; new static infra devices allocate from .100-.199)
10.32.20.110-.119 (UPS/NUT monitor family, 1-indexed; upsmon clients reference these IPs directly)
10.32.20.111      ups-compute-rack         NixOS Pi, compute-rack UPS monitor
10.32.20.112      ups-office               NixOS Pi 5, office UPS monitor — Starlink/T-Mobile gateways; NTP; ADS-B receiver feeding FlightAware
10.32.20.120-.129 (ADS-B receiver family, 1-indexed)
10.32.20.121      adsb-office              NixOS Pi 3B, retired 2026-11-14 (ADS-B moved to ups-office)
```

Talos nodes do NOT have IPs on Infra Mgmt. Talos has no classic management plane — `talosctl` and `kubectl` (both mTLS) are the entire management surface, and run over VLAN 30 alongside workload traffic. Network-level isolation is replaced by cryptographic isolation. Infra Mgmt exists for tenants that *do* need a classic mgmt plane.

**Workloads VLAN (21):**

```text
10.32.21.1         gateway-workloads        Router interface
10.32.21.2-.10     (reserved, network/service anchors)
10.32.21.31-.32    (retired 2026-12-16; former standalone DGX OS Sparks, #1722)
10.32.21.33        music-mirror             System 3 storage-attached guest (pve-sbx-3 VM 310, PostgreSQL 18 mirror, #1842)
10.32.21.34-.39    (reserved, workload-host expansion)
10.32.21.100-.149  fixed guests             Static platform/application guests; .100 hermes-1, .101 musicbrainz
10.32.21.150-.199  DHCP reservations        Long-lived reservations
10.32.21.200-.239  DHCP                     Dynamic scope
10.32.21.240-.254  (reserved)
```

The other identity decades stay unallocated here. The PVE hosts trunk VLAN 21 to their guests but hold no address on it. Home Assistant's stop-gap reservation at `.150` is tracked in [#1365](https://github.com/kelchm/home-lab/issues/1365).

**Remote Admin VLAN (19):**

```text
10.32.19.1        gateway-remote-admin       Router interface; DNS and Internet egress
10.32.19.101      tailscale-router-1         Retired; VM destroyed 2026-10-28, address unused (#1069)
10.32.19.102      tailscale-router-2         Retired; VM destroyed 2026-10-28, address unused (#1069)
10.32.19.103      netbird-router-1           NetBird routing peer on pve-sbx-1 (#625)
10.32.19.104      netbird-router-2           NetBird routing peer on pve-sbx-2 (#1097)
```

DHCP and IPv6 are disabled on this network. Its VMs are single-homed VLAN-local endpoints and therefore sit outside the cross-VLAN system identity rule. VLAN 19 has its own UniFi zone: it can reach the gateway and Internet for coordination, and reaches Internal only through per-source allow rules whose generated reverse rules accept only established and related traffic. UniFi evaluates the BGP-routed `10.32.130.0/24` and `10.32.140.0/24` paths through the Internal transition for this custom source zone, so an allow toward a VIP must name that exact prefix or address. The Tailscale router VMs `.101/.102` were destroyed on 2026-10-28; their two UniFi forward policies and generated returns were removed on 2026-10-29 under #1069. Main cannot reach `.103` or `.104` directly; manage each through its hosting PVE node's guest agent (`sudo qm guest exec 103 -- hostname` on `pve-sbx-1` was verified October 27, and `sudo qm guest exec 104 -- netbird status` on `pve-sbx-2` on November 8). The two routing peers `.103` and `.104` are the only routed remote path, using NetBird, Matt's selected replacement for Tailscale; #625 qualified it and closed by owner decision, leaving the remaining checks to normal use. Separate UniFi policies permit only TCP 443 to `10.32.140.1` (household services) and `10.32.130.1` (admin HTTPS). NetBird advertises those two `/32` resources, whose HTTPS policies retain the Main-network posture exclusion, plus the existing gateway resolver at `10.32.30.1/32`. See the [NetBird runbook](runbooks/netbird-remote-access.md) for the applied extension and Matt's accepted remote iPhone login and dashboard check.

**Main VLAN (10):**

```text
10.32.10.1        gateway-main               Router interface
10.32.10.5        athena                     Synology 10GbE Main interface (DHCP reservation + local DNS)
10.32.10.10-.19   Macs                       .10 hyperion, .11 persephone
10.32.10.20-.29   Fleet laptops              .20 talaria, .21 thinkpad, .22 motile
10.32.10.30-.39   Handhelds / cyberdecks     .30 hackberry, .31 uconsole
10.32.10.40-.49   Main-placed guests         Static; .40 printer-watch (pve-sbx-1 VM 201)
10.32.10.100-.254 DHCP                       Dynamic scope
```

Main uses decade blocks below its `.100–.254` DHCP pool for reserved client classes (`<host>.home.kelch.io` local DNS records live on each UniFi client record); see [`network/unifi/README.md`](../network/unifi/README.md#dns-and-fixed-ip-assignments) for applied reservation state and the `Hyperion` Network List.

## LB Pool Allocation

LB pools are **not** VLAN inhabitants — they're routed prefixes. Cilium IPAM hands out IPs from a pool; Cilium BGP advertises each allocated VIP as a /32 to UniFi with the speakers' node IPs as next-hops. A pool's main job is firewall scoping: each pool maps to a policy class.

Three policy classes:

| Class | Pool (prod) | Reachable from | Use cases |
|---|---|---|---|
| **admin** | `admin-prod` (10.32.130.0/24) | VLAN 10 admin devices; approved NetBird clients through the VLAN 19 peer, limited to explicitly allowed resource IPs and ports | Operator UIs via Traefik admin gateway, k8s-gateway DNS |
| **services** | `services-prod` (10.32.140.0/24) | VLAN 10 (Main), VLAN 21 (Workloads); approved NetBird clients through the VLAN 19 peer, limited to explicitly allowed resource IPs and ports | Household-facing apps (Traefik services gateway, per-service IPs) |
| **shared** | `shared-prod` (10.32.150.0/24) | All client VLANs (per-IP+port) | Cross-zone services with per-IP+port firewall rules (Visionect device gateway, future DNS/NTP) |

Sandbox-side pools (`admin-sandbox` 10.32.131.0/24, `services-sandbox` 10.32.141.0/24) follow the same naming under a future second cluster.

### admin-prod — 10.32.130.0/24

```
.1     traefik-admin            Operator UIs (Longhorn, Grafana, Alertmanager, …) via HTTPRoute;
                                Traefik middleware adds auth where the app lacks native.
.2     k8s-gateway              In-cluster authority for app/service records
                                conditionally forwarded by the UniFi resolver.
.3     victoria-logs-syslog     UniFi syslog/CEF into Fluent Bit on every node, UDP/514;
                                its external ingress rule admits only the gateway (10.32.30.1)
                                and adopted devices (10.32.1.0/24).
.4-.10 (reserved infra)
.30-.99 (per-service admin IPs — rare; admin gateway is the default)
```

### services-prod — 10.32.140.0/24

```
.1     traefik-services         Household apps without mature native auth via HTTPRoute.
.30-.99 per-service IPs:
  .30  lurker-bouncer           Lurker built-in IRC bouncer (irc.home.kelch.io, TCP/6697, externalTrafficPolicy: Local)
  .50  jellyfin                 Native auth, dedicated IP   (example, future)
  .51  nextcloud                Native auth, dedicated IP   (example, future)
  .52  home-assistant           Native auth, dedicated IP   (example, future)
  ...  Non-HTTP household services (MQTT brokers, game servers) also live here.
```

### shared-prod — 10.32.150.0/24

```
.30    vss                     Visionect: IoT devices TCP/11113; Main UI HTTPS/443
.31-.99 per-service shared IPs
```

Reserved for services that need port-scoped reachability across trust zones.
Add carve-out firewall rules per allocated IP+port — never pool-wide allows.

### Firewall posture per pool

Internal-to-Internal traffic is allowed by default, so this posture is enforced only where a rule or a custom zone applies. Untrusted (IoT and Cameras) is restricted from every pool except Visionect, and Guest only from `admin-prod`; Main clients still reach `admin-prod` without an admin-device restriction. Both Traefik gateways admit every source in their Cilium policies, so they don't enforce the boundary either. Applying these rules is tracked in [#348](https://github.com/kelchm/home-lab/issues/348). No committable artifact lives in this repo; [`network/unifi/README.md`](../network/unifi/README.md) records the intended rules and the applied state.

| Source | Destination | Target | Current state |
|---|---|---|---|
| VLAN 10 Main | `admin-prod` | allow, admin device group only | allowed from every Main client by the default |
| VLAN 10 Main | `services-prod` | allow | allowed by the default |
| VLAN 21 Workloads | `services-prod` | allow | allowed by the default |
| VLAN 21 Workloads | `admin-prod` | deny, except Hermes → `10.32.130.1` TCP/443 | applied (`Workloads to Admin Prod`) |
| VLANs 5 and 90 (Untrusted) | `admin-prod`, `services-prod`, `shared-prod` | deny, except Visionect below | applied (`Untrusted to Service Pools`) |
| VLAN 99 Guest | `admin-prod` | deny | applied (`Guest to Admin Prod`) |
| VLAN 99 Guest | `services-prod` | deny | not applied; household devices on Guest still use it until they move to IoT |
| VLAN 90 IoT | `10.32.150.30` TCP/11113 | allow (Visionect devices) | applied |
| VLAN 10 Main | `10.32.150.30` TCP/443 | allow (Visionect management UI) | applied |
| other clients | `10.32.150.30` any | deny | applied |

## Service categorization & exposure

Every Service falls into one of three buckets; the bucket determines exposure:

| Bucket | Exposure | Examples |
|---|---|---|
| Admin / control-plane HTTP | HTTPRoute on admin Traefik gateway, regardless of native-auth maturity | Longhorn UI, Grafana, VictoriaMetrics, Alertmanager, kubernetes-dashboard |
| Household HTTP with mature native auth | Per-service LB IP from `services-prod`, own DNS A record, TLS terminated by app or per-service ingress | Jellyfin, Nextcloud, Home Assistant |
| Non-HTTP | Per-service LB IP, port-scoped firewall rules | MQTT, NTP, game servers |

Operator surfaces stay behind admin Traefik even when they have native auth — centralizing gives consistent IP allowlisting, future SSO, and uniform security headers/middleware. Native auth alone isn't sufficient to bypass that.

## Network Interface Assignments (per 705 G4 node)

- **1GbE NIC** carries node management, the Kubernetes API, pod traffic and BGP on K8s Prod (VLAN 30). [Ethernet flow control is disabled on these three links](evaluations/realtek-pause.md).
- **2.5GbE NIC**: Storage (VLAN 25 access/native) — enslaved to `br-storage`, which owns the host address for NFS/iSCSI to Synology
- Default route via K8s Prod interface only; Storage interface is same-subnet only

## DNS Plan

**Domain:** `home.kelch.io` (owned). The UniFi gateway is the client-facing
resolver: it answers static infrastructure and host records locally, then
conditionally forwards unresolved app/service records to `k8s-gateway`
(10.32.130.2). The in-cluster authority serves records derived from
`HTTPRoute` and `Service` resources at TTL=1. Core infrastructure names
therefore continue resolving while Kubernetes is unavailable.

**Structure:** Fully flat — all hostnames directly under `home.kelch.io`. Environment/role info lives in the hostname prefix, not in DNS hierarchy. Keeps wildcard certs simple (Let's Encrypt wildcards only cover one level).

```
# Cluster identity
k8s-prod.home.kelch.io              10.32.30.8
k8s-prod-{1,2,3}.home.kelch.io          10.32.30.{11,12,13}
k8s-prod-{1,2,3}-storage.home.kelch.io  10.32.25.{11,12,13}
k8s-prod-spark-{1,2}.home.kelch.io      10.32.30.{14,15}
k8s-prod-spark-{1,2}-storage.home.kelch.io  10.32.25.{14,15}
k8s-sbx.home.kelch.io               10.32.31.8     (future)
k8s-sbx-{1,2,3}.home.kelch.io       10.32.31.{41,42,43}  (future)
k8s-sbx-{1,2,3}-storage.home.kelch.io  10.32.25.{41,42,43}  (future)

# PVE hosts (static UniFi-local records)
pve-sbx-{1,2,3}.home.kelch.io       10.32.20.{21,22,23}
pve-sbx-{1,2,3}-storage.home.kelch.io  10.32.25.{21,22,23}

# Workload hosts
music-mirror.home.kelch.io          10.32.21.33
music-mirror-storage.home.kelch.io  10.32.25.33
hermes.home.kelch.io                10.32.21.100
musicbrainz.home.kelch.io           10.32.21.101

# Shared infrastructure
nas.home.kelch.io                   10.32.20.5
nas-storage.home.kelch.io           10.32.25.5
s3-storage.home.kelch.io            10.32.25.5    (S3 object store, port 9000)
gateway.home.kelch.io               10.32.1.1

# Wildcard for Traefik-fronted household services
*.home.kelch.io                     10.32.140.1    (services-prod primary gateway)

# Admin gateway tenants (HTTPRoute)
ai.home.kelch.io                    10.32.130.1
longhorn.home.kelch.io              10.32.130.1
grafana.home.kelch.io               10.32.130.1
…etc                                10.32.130.1

# Per-service household IPs (when allocated)
irc.home.kelch.io                   10.32.140.30  (Lurker IRC bouncer, TCP/6697)
jellyfin.home.kelch.io              10.32.140.50
nextcloud.home.kelch.io             10.32.140.51

# Cross-zone per-service IPs
vss.home.kelch.io                   10.32.150.30  (TCP/11113 devices; HTTPS UI)

# Cross-cluster duplicates use -sbx suffix
jellyfin-sbx.home.kelch.io          10.32.141.50
```

**Naming rules:**

- Hostnames describe what things are, not where they live on the network. VLAN is never encoded.
- Cross-cluster duplicates: sandbox version takes a `-sbx` suffix. No suffix means prod.

**Certs:** cert-manager with DNS-01 challenge → wildcard `*.home.kelch.io`. Each cluster issues independently; both certs valid simultaneously (no coordination needed).

## Shared constants

Cluster-wide values are written as literals wherever they are used, so searching for a hostname or address finds every manifest that uses it. This table is their registry.

| Constant | Value | Notes |
|---|---|---|
| Service domain | `home.kelch.io` | LAN admin and household routes and the `*.home.kelch.io` certificate; see [DNS Plan](#dns-plan) |
| Public apex | `kelch.io` | ClusterIssuer and k8s-gateway zone, Cloudflare DNS and tunnel, and the `*.kelch.io` certificate (`kelch-io-production-tls`) |
| Timezone | `America/New_York` | Container `TZ` and CronJob `timeZone`; Longhorn RecurringJobs run in UTC ([backup runbook](runbooks/longhorn-backup-restore.md)) |
| NAS storage address | `10.32.25.5` (`nas-storage`) | NFS PVs, the Longhorn BackupTarget and the S3 object store (`s3-storage`, port 9000); see [Storage VLAN registry](#storage-vlan-registry) |
| NAS management address | `10.32.20.5` (`nas`) | DSM and container UIs |
| Talos log receiver | `10.43.0.20:5170` (`fluent-bit-talos` ClusterIP) | Talos `machine.logging` and `KmsgLogConfig` destination; changing it needs a Talos config rollout on every node |

Flux post-build substitution is not used. Reserve it for values that differ between deployments sharing the same manifests, such as the `-sbx` hostname suffix a second cluster would need. When it returns:

- Keep the values in a plaintext ConfigMap holding only what varies; SOPS hides them from PR diffs and CI.
- Set `substituteFrom` only on Kustomizations that consume a variable.
- Mark resources that embed scripts or dashboards `kustomize.toolkit.fluxcd.io/substitute: disabled`.
- Add a pre-merge check that loads the declared inputs, honors that annotation, and fails on undefined variables as the controller's strict mode does. flate leaves undefined variables as literal `${VAR}` placeholders.

The evidence behind this rule is in [#53](https://github.com/kelchm/home-lab/issues/53).

## BGP

- Prod cluster ASN: **65020**. UniFi gateway ASN: **65000**. Future sandbox ASN: **65021**.
- Each Talos node runs a Cilium BGP speaker peering with UniFi over its VLAN 30 interface (3 sessions per cluster).
- Allocated Service VIPs are advertised as exact `/32` routes; UniFi installs ECMP across the speakers currently advertising them.

**Safety controls (mandatory at peer-up):**

- Per-neighbor prefix-list filter: accept only `/32` routes covered by the cluster's own pool prefixes (FRR: `permit <pool>/24 ge 32 le 32`)
- Per-neighbor max-prefix limit sized to expected VIP count (currently 64)
- BGP MD5 password per session
- UniFi FRR config maintained as a versioned artifact in [`network/unifi/frr.conf`](../network/unifi/frr.conf)

**`externalTrafficPolicy` defaults:**

- Default `Cluster` for Traefik gateways and most Services — operationally simple, stable across pod rescheduling.
- Override to `Local` only when source-IP preservation matters (per-source rate limiting, geo-IP, log analytics tracking real client IPs). Pin replica placement when using `Local`.

> **Two-cluster topology** — the addressing, BGP, and storage schemes above are
> deliberately designed to accommodate a future second cluster. How that lands
> (per-cluster ASNs, prefix-list failure isolation, shared storage VLAN) is
> documented in [roadmap.md](roadmap.md#two-cluster-topology).

## Storage Strategy

- **Longhorn on NVMe**: dedicated user volume per node mounted at `/var/mnt/longhorn` (~829 GiB on the 1 TB SN770, xfs); 2-replica default (`longhorn`), including new CNPG instance volumes in the two-instance HA configuration. The opt-in 3-replica class (`longhorn-3replica`) remains available for recovery and existing claims. Choose replica counts per workload rather than assigning every database or stateful app a mandatory 3-replica tier. Replica engine ↔ replica engine traffic rides VLAN 25 (2.5GbE storage NIC) via Multus + bridge CNI. Each node carries a Linux bridge `br-storage` (configured per-node in Talos `machine.network`) with the MAC-selected storage NIC bound by `bridgePort.master: br-storage` (currently `enp6s0`) as its sole physical member; the host's `10.32.25.X/24` IP lives on the bridge. The configuration was applied and accepted without reboot on all three nodes on 2026-10-30 under [#731](https://github.com/kelchm/home-lab/issues/731), with unchanged effective link specifications, storage addresses/routes and instance-managers. Boot-time MAC binding remains for the next planned node reboot. Longhorn's `storage-network` setting points at a NetworkAttachmentDefinition that attaches an `lhnet1` veth from each instance-manager pod into `br-storage`, with the pod IP coming from the Whereabouts pool `.128/28` (see [Storage VLAN registry](#storage-vlan-registry)). Bridge sits host and pods on one L2 broadcast domain, which is required so the host's `iscsiadm` can reach the same-node engine's iSCSI target — macvlan and ipvlan L2 both break this with kernel-level host-to-same-host-pod isolation. The 2026-10-29 tenant probe reached Longhorn control listeners over IPv4 and IPv6; Cilium does not filter this secondary interface. The [NAD](../kubernetes/apps/longhorn-system/longhorn/app/networkattachmentdefinition.yaml) limits incoming IPv4 to the Longhorn pool, the three node storage addresses and the NAS, and disables storage-interface IPv6. This filter was activated and verified in all three managers and instance-managers on 2026-10-29 under completed [#1120](https://github.com/kelchm/home-lab/issues/1120): all eight tenant checks timed out, storage remained healthy and an NFS backup completed. Trusted hosts and forged source addresses on the shared VLAN remain outside this boundary. Cutover runbook at [`docs/runbooks/longhorn-storage-network-cutover.md`](runbooks/longhorn-storage-network-cutover.md).
- **NFS from Synology**: bulk storage via `csi-driver-nfs` (media libraries, *arr content, Nextcloud data, anything large and sequential)
- **CSI snapshot API**: `kube-system/snapshot-controller` installs the `snapshot.storage.k8s.io` and `groupsnapshot.storage.k8s.io` CRDs that the Longhorn and NFS `csi-snapshotter` sidecars watch, and reconciles snapshot objects. No `VolumeSnapshotClass` is defined; Longhorn backups use Longhorn's own snapshots and recurring jobs, not CSI VolumeSnapshots.
- **Rule of thumb**: Longhorn for default Helm chart PVCs (Postgres, Redis, Grafana); NFS for bulk sequential data

The accepted database topology is two CNPG instances per database on distinct nodes, with asynchronous PostgreSQL streaming replication and two synchronous Longhorn replicas under each instance. `primaryUpdateMethod: switchover` promotes a streaming standby before Pod-spec changes replace the primary; PDBs remain enabled for maintenance. This provides four storage copies per database across three physical nodes, not four independent failure domains. Abrupt primary loss can lose transactions not yet streamed, and both databases still share NAS/network/power dependencies. Slot-retained WAL is bounded at checkpoints by `max_slot_wal_keep_size` (10 GB for Visionect, 2 GB for Bambuddy); an exhausted standby slot may require a re-clone, and unarchived WAL can still fill the volume independently of that cap.

The 2026-10-30 pre-rollout baseline had one Ready primary and three storage replicas per database, following the earlier [#474](https://github.com/kelchm/home-lab/issues/474) choice. Visionect uses a 30 GiB `longhorn-3replica` claim; Bambuddy's 20 GiB claim retains `storageClassName: longhorn`. Changing the Cluster storage class affects new claims, not immutable existing PVC classes or actual Longhorn replica counts. The [HA rollout procedure](runbooks/cnpg-backup-restore.md#two-instance-ha-rollout) keeps the original volumes at three replicas until both standbys, backups and applications pass, then lowers the two old volumes one at a time without recreating PVCs. Peak scheduled capacity is 250 GiB for all database copies before that reduction, 200 GiB afterwards. The rollout was accepted on 2026-10-30 in [#782](https://github.com/kelchm/home-lab/pull/782): each database has two Ready instances on separate nodes and a caught-up streaming standby, both standby backups completed, and the original volumes were reduced to two healthy replicas one at a time. Both applications passed health checks. Abrupt failover remains untested. Rebuilding after a lost replication slot was [drilled on disposable infrastructure](runbooks/cnpg-backup-restore.md#lost-slot-drill-2026-10-31) only.

Replica count is independent of backup policy. The CNPG backup layer configures continuous WAL archiving and daily base backups to the NAS through the Barman Cloud plugin, plus a daily off-site source for that store. The NAS foundation and both live database backup paths are accepted as of 2026-10-29 UTC: Visionect 17.11 and Bambuddy 18.6 have completed base backups and advancing WAL on Athena, as recorded in the [CloudNativePG backup runbook](runbooks/cnpg-backup-restore.md). Kopia’s first normal object-storage snapshot completed on 2026-10-29 at 10:32:48 UTC with selected base/WAL catalog entries verified; the [dated acceptance record](runbooks/cnpg-backup-restore.md#first-normal-object-storage-snapshot-2026-10-29) preserves the limits. Snapshot payload readability/checksums, complete required WAL continuity and B2 recovery remain unverified. Later that day, sequential real-data restores from the live Athena archive passed the inclusive 02:30 UTC recovery target, schema/cohort checks and single-worker amcheck for both databases, followed by complete cleanup and healthy production checks; see the [dated restore result and limits](runbooks/cnpg-backup-restore.md#real-data-alongside-restores-2026-10-29). Both databases already receive Longhorn's daily and weekly volume backups as an independent copy, and Bambuddy has a manual portable export/restore procedure. The database-restore milestone is complete; broader full-cluster/B2 recovery and production RPO/RTO remain tracked in [#224](https://github.com/kelchm/home-lab/issues/224).

### Disk layout (per node)

The 1 TB NVMe is partitioned by Talos into the standard system partitions plus a dedicated Longhorn user volume (Talos `UserVolumeConfig`):

```
nvme0n1p1   2.2 GB    EFI         (Talos default)
nvme0n1p2   1 MB      META        (Talos default)
nvme0n1p3   105 MB    STATE       (Talos default, holds machine config)
nvme0n1p4   100 GiB   EPHEMERAL   (/var, capped via VolumeConfig)
nvme0n1p5   ~829 GiB  u-longhorn  (/var/mnt/longhorn, xfs, Longhorn defaultDataPath)
```

Capping EPHEMERAL prevents container-image churn and pod logs from competing with Longhorn for space; the dedicated `u-longhorn` partition makes capacity planning explicit. Patches live in `talos/patches/controller/volume-ephemeral.yaml` and `user-volume-longhorn.yaml`.

The [Talos ephemeral storage runbook](runbooks/talos-ephemeral-storage.md) records the image-GC headroom policy, measured usage and the separately approved manual rollout. Flux deploys its filesystem warning, but does not apply the Talos kubelet settings.

## GitOps / Tooling Stack

- **talosctl** — Native Talos machine config generation (`scripts/talos/genconfig.sh`) and node operations (`scripts/talos/run-command.sh`)
- **sops + age** — Secrets encryption in git
- **Flux** — GitOps reconciliation
- **Helm + Kustomize** — Workload packaging
- **Cilium** — CNI with kube-proxy replacement, BGP control plane, Gateway API support
- **Traefik** — Gateway API implementation (admin / services / public instances)
- **cert-manager** — Automated TLS via Let's Encrypt DNS-01
- **Longhorn** — Replicated block storage
- **VictoriaMetrics + VictoriaLogs** — Metrics, alerting, and log backends behind Grafana

## Repository Structure

```
home-lab/
├── talos/
│   ├── cluster.yaml            # cluster metadata, node inventory, and ordered patch list
│   ├── talenv.yaml             # pinned Talos, Kubernetes, and Spark installer versions
│   ├── talsecret.sops.yaml     # encrypted cluster secrets (`talosctl gen secrets` schema)
│   └── patches/                # native Talos multi-document patches
├── kubernetes/
│   ├── flux/                   # flux bootstrap config
│   ├── apps/                   # workloads + cluster infra (cilium, cert-manager, etc.)
│   └── components/             # shared kustomize components
├── network/
│   └── unifi/                  # versioned UniFi-side artifacts (FRR config, firewall intent)
└── docs/
    ├── architecture.md         # this file
    ├── roadmap.md              # forward-looking design (PVE, K8s 2, deferred work)
    ├── runbooks/              # operational procedures
    └── plans/                 # design docs written ahead of changes
```

The full repo layout is in the [README](../README.md). The bootstrap sequence is documented below under [Bootstrap Sequence](#bootstrap-sequence) rather than a separate file. `talos/clusterconfig/` (generated by `scripts/talos/genconfig.sh`) is gitignored.

## Bootstrap Sequence

1. **Prepare the network** by reserving DHCP addresses for all six NICs across the three nodes. Use [per-port VLAN 30 settings with 802.3x flow control disabled](../network/unifi/README.md#control-plane-ethernet-flow-control) for each 1GbE port. Apply the `Access - Lab Storage (25)` profile to each 2.5GbE port. Verify Synology has an interface on VLAN 25 and configure [UniFi BGP](../network/unifi/).
2. **Repo + tooling**: Install `talosctl`, `kubectl`, `flux`, `sops`, `age`, `helm`, `kustomize`, `yq`, `jq` locally (via `mise`). Create git repo, generate age key, set up `.sops.yaml`.
3. **Talos config**: Write `cluster.yaml` and native patches under `talos/patches/`, generate secrets with `talosctl gen secrets -o -`, encrypt with sops, commit.
4. **Boot nodes**: Flash the Talos ISO for the [Image Factory](https://factory.talos.dev) schematic in [`talos/schematic.yaml`](../talos/schematic.yaml) (`amd-ucode`, `amdgpu`, `iscsi-tools` and `util-linux-tools` for Longhorn, `realtek-firmware`) from `https://factory.talos.dev/image/<schematic-id>/<talos-version>/metal-amd64.iso`. Boot all three nodes from USB. The schematic ID is content-derived: the file is the factory's canonical form, so its SHA-256 (`shasum -a 256 talos/schematic.yaml` / `sha256sum talos/schematic.yaml`) is the schematic ID, and CI checks that it matches `defaultInstallImage` in `talos/cluster.yaml`. After changing extensions, register the new schematic with `curl -X POST --data-binary @talos/schematic.yaml https://factory.talos.dev/schematics`, update `defaultInstallImage` in `talos/cluster.yaml`, and roll the nodes with the `talos-rollout` skill.
5. **Bootstrap the cluster**: `task bootstrap:talos` — `scripts/talos/genconfig.sh` generates the node configs with `talosctl gen config` + `talosctl machineconfig patch` using the committed, sops-encrypted `talsecret.sops.yaml` (generating it with `talosctl gen secrets` only if absent), then `scripts/talos/run-command.sh` applies machine configs, bootstraps etcd, and writes kubeconfig to the repo root.
6. **Bootstrap apps**: `task bootstrap:apps` — `scripts/bootstrap-apps.sh` waits for every node to register, applies namespaces and the SOPS age secret to `flux-system`, applies the CRD set from `bootstrap/helmfile.d/00-crds.yaml`, then helmfile-syncs `bootstrap/helmfile.d/01-apps.yaml` in dependency order: Multus and its `cni-ready-untaint` DaemonSet applied from `kubernetes/apps/kube-system/multus/app` by a Helmfile hook (its pods create the directory Cilium writes its CNI config to, and containerd has no CNI config until Multus publishes one, so this is what lets nodes go `Ready` and clears the `node.multus.io/not-ready` taint), Cilium (kube-proxy replacement + BGP control plane), CoreDNS, Spegel, cert-manager, and the Flux operator and instance. Talos is configured with its bundled CoreDNS and kube-proxy disabled, so the cluster has no DNS until this step installs CoreDNS — a from-scratch recovery must not skip it; Flux adopts the same releases and the Multus objects afterwards.
7. **Deploy infra**: from this point everything is GitOps-managed — the installed Flux instance reconciles `kubernetes/flux/cluster`, bringing up Gateway API CRDs, Longhorn, the Cilium BGP peer configuration and LB pools (BGP sessions establish here), and the rest of `kubernetes/apps/`.
8. **Deploy first app** end-to-end to validate the full loop.

## Key Design Decisions (and why)

- **Bare-metal Talos for production; separate PVE for general virtualization**:
  Kubernetes keeps its immutable declarative host model while PVE remains an
  independently recoverable VM/LXC environment. Neither control plane hosts or
  applies the other.
- **3-node combined CP+worker**: Best hardware utilization at homelab scale; etcd HA with 3 nodes; removing the control-plane taint via `KubeNodeConfig` allows workload scheduling directly on the control-plane nodes.
- **PVE on the EliteDesk 800 G3 nodes**: Host updates stay deliberate and node-by-node, and PVE stays operable with Kubernetes unavailable. Guests are provisioned manually; adopting guest IaC is undecided ([#1511](https://github.com/kelchm/home-lab/issues/1511)). See the [operator reference](../proxmox/README.md#design-decisions-and-deferrals).
- **Second Kubernetes cluster remains a reservation, not a hardware assignment**:
  VLAN 31 and its BGP/storage identities can support Talos VMs on PVE or future
  bare metal without renumbering the cluster.
- **BGP for LB delivery, Traefik for HTTP+auth aggregation**: Different layers. BGP handles packet delivery and ECMP; Traefik aggregates TLS + auth for apps that lack native versions. Cilium 1.20 implements the HTTPRoute `ExternalAuth` filter (GEP-1494), but the filter is still experimental in Gateway API, and replacing Traefik is undecided; see the [roadmap](roadmap.md#out-of-scope-future-considerations) for the revisit trigger.
- **Three pool classes (admin / services / shared)**: pool == firewall policy class. Shared exists specifically to let cluster-wide services like DNS take per-IP+port carve-outs from untrusted VLANs without diluting the admin/services posture.
- **Per-service IPs for native-auth household apps**: BGP makes IPs cheap; offloading from Traefik reduces middleware sprawl and lets each app own its own TLS path via cert-manager.
- **Admin gateway is the default for operator surfaces regardless of native auth**: native auth solves the login screen but not consistent IP allowlisting, future SSO, or uniform security headers. Centralize that policy in Traefik admin.
- **One Workloads VLAN rather than per-device VLANs**: the Sparks and general-purpose PVE guests share VLAN 21. A dedicated Spark VLAN would have the same policy profile, and the Sparks' unique east-west need is already a separate physical fabric. VLAN IDs read as families: 1–19 client and edge, 20–29 shared server planes, 30–39 Kubernetes compute (units digit = cluster index), 90–99 untrusted. 21 avoids `50`, which the `150` shared pool would falsely suggest.
- **Bulk storage stays switched at L2 on VLAN 25**: switch-local L3 routing would bypass the gateway firewall and split routing, so bulk flows stay on the storage VLAN instead. VLAN 25 keeps MTU 1500: mixed 1/2.5/10 GbE endpoints and the Whereabouts pod ranges make silent jumbo blackholes likelier than the gain at 2.5 GbE. MTU 9000 applies only to the closed Spark fabric.
- **VLAN 30 retained as compute-only**: pod egress identity and management-surface blast radius still justify a dedicated Kubernetes compute VLAN even when it holds only nodes + API VIP.
- **API VIPs managed by Talos `vipController`, not Cilium service-LB**: Talos handles VIP failover via GARP at the machine-config layer. Cluster API reachability is therefore independent of Cilium's service-LB and BGP convergence — important during BGP outages.
- **Flat DNS namespace**: Hostname prefixes encode role/environment; DNS hierarchy would duplicate that info and complicate wildcard certs.
- **`.8` for Kubernetes API VIP**: Mnemonic for k8s; consistent across environments (k8s-prod at 10.32.30.8, future k8s-sbx at 10.32.31.8).
- **One final octet per system member, mirrored across VLANs**: firewall rules, DSM export ACLs, and packet captures correlate to a host without an offset table; decade allocation keeps each system's members contiguous for range-based rules.
- **Pool slot convention starts at `.1`**: vestigial `.30` boundary from the L2-announcements era has no meaning under BGP.

Deferred and forward-looking design decisions are tracked in [roadmap.md](roadmap.md).
