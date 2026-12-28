# 🏠 home-lab

My home lab, managed as code. At the center is `k8s-prod`, a bare-metal [Talos Linux](https://www.talos.dev/) Kubernetes cluster reconciled by [Flux](https://fluxcd.io/) with secrets encrypted in Git via [SOPS](https://github.com/getsops/sops). Around it, the same repo tracks an independent Proxmox virtualization cluster (`pve-sbx`), Docker Compose workloads on the Synology NAS (Athena), UniFi networking config, standalone appliances, and external dead-man monitors.

It's public because there's no reason not to, but it's **100% specific to my setup** — hostnames, VLANs, IP scheme, and hardware are all real. It started life as a fork of [onedr0p/cluster-template](https://github.com/onedr0p/cluster-template) and has diverged substantially since. Borrow freely; nothing here is meant to be a drop-in template.

Public visibility is also a runtime dependency: Flux on `k8s-prod` and the `doco-cd` deployers on Athena and `pve-sbx` all pull `main` anonymously over HTTPS, so making the repository private would pause reconciliation until each is given a read credential.

## 🧰 What it runs on

| Role | Hardware | Specs |
|---|---|---|
| `k8s-prod` control plane + storage (3×) | HP EliteDesk 705 G4 mini | Ryzen 5 2400GE · 64 GB RAM · 1 TB NVMe (WD_BLACK SN770) · 1 GbE + 2.5 GbE |
| `k8s-prod` GPU workers (2×) | NVIDIA DGX Spark | GB10 · 128 GB unified memory · 4 TB NVMe · 10 GbE + ConnectX-7 direct fabric |
| `pve-sbx` virtualization nodes (3×) | HP EliteDesk 800 G3 mini | Intel i5-6500T · 32 GB RAM · 1 TB NVMe (WD_BLACK SN770) · 1 GbE + PCIe 2.5 GbE |
| NAS / bulk storage (Athena) | Synology DS1821+ | Ryzen V1500B · 8× 14 TB Exos X16 · 32 GB RAM · 2× SFP+ + 4× 1 GbE |

`k8s-prod` is a five-node Talos cluster: three x86_64 control-plane + worker/storage nodes (HA etcd, control-plane taint removed via `KubeNodeConfig`) plus two tainted arm64 DGX Spark GPU workers linked over a direct ConnectX-7 RoCE fabric. Separate from Kubernetes, `pve-sbx` is a three-node Proxmox VE cluster kept independently operable for VMs like the NetBird remote-access routers and Hermes Agent; see [`proxmox/README.md`](proxmox/README.md). Raspberry Pis handle local UPS monitoring and NTP, and a GL.iNet IP-KVM (`kvm-compute-rack`) provides out-of-band console access.

## 🧱 The stack

| Layer | Choice |
|---|---|
| OS | Talos Linux (immutable, API-driven; x86_64 control plane + arm64 DGX Spark workers) |
| GitOps | Flux (`k8s-prod`, reconciled live via GitHub webhook) + `doco-cd` (Athena & PVE host monitoring Compose) |
| CNI | Cilium with kube-proxy replacement + **BGP control plane** (peers UniFi FRR; no MetalLB) + Multus/Whereabouts on the storage VLAN |
| Ingress | Traefik (Gateway API) — split `admin` / `services` / `public` gateways, with Cloudflare Tunnel backing `public` |
| Remote access | NetBird (two redundant routing-peer VMs on `pve-sbx` in an isolated VLAN) |
| DNS | `k8s-gateway` (split-horizon for `home.kelch.io`) + Cloudflare (`external-dns` for `kelch.io`) |
| Certificates | cert-manager, Let's Encrypt DNS-01 wildcards (`home.kelch.io`, `kelch.io`) |
| Block storage | Longhorn on NVMe, replica traffic isolated on a dedicated 2.5 GbE storage VLAN |
| Bulk & object storage | Synology (Athena) NFS via `csi-driver-nfs`, plus self-hosted S3 (`versitygw`) and daily Kopia off-site backups to Backblaze B2 (Object Lock) |
| Databases | CloudNativePG (two-instance HA with continuous WAL archiving and daily base backups to Athena S3) |
| Observability | Grafana over VictoriaMetrics, VictoriaLogs, and Fluent Bit; alerts via Pushover, dead-man checks on Healthchecks.io |
| Identity / SSO | Kanidm (three-replica OIDC provider) managed by the kaniop operator |
| Secrets | SOPS + age (separate keys for cluster/Talos and NAS) |
| Dependency updates | Renovate |

## 📦 What I use it for

Kubernetes workloads are organized one namespace per concern under [`kubernetes/apps/`](kubernetes/apps):

- **`inference`** (with GPU manifests in [`sparks/inference/k8s/`](sparks/inference/k8s/README.md)) — local LLM serving on the two DGX Sparks behind `agentgateway` at `ai.home.kelch.io`: `GLM-5.3-Flash` across both GPUs via `LeaderWorkerSet` over ConnectX-7 RoCE, plus co-resident `Muse-Glimmer-1.5` (`TensorFold` NVFP4) via GPU time-slicing.
- **`ai`** — MCPHub as a file-backed MCP gateway with capability groups and workload-scoped bearer keys, fronting nine backend MCP servers in six groups (homelab read, automotive/electronics reference, weather, public research, and DigiKey lists), plus `scrobl` for nightly Last.fm history sync. See the [MCPHub guide](kubernetes/apps/ai/mcphub/README.md).
- **`media`** — the *arr suite (Sonarr, Radarr, Lidarr, Bazarr, Prowlarr), Seerr for requests, download clients (qBittorrent, SABnzbd), helpers (Unpackerr, Recyclarr, Flaresolverr), Jellyfin, Navidrome for music with AudioMuse for similar songs, and exporters, all fed off Athena over NFS with per-app NAS identities and NFSv4 ACL isolation.
- **`personal`** — Dawarich for a private location-history archive, paired with a self-hosted Photon reverse geocoder (US index, with no internet egress from Dawarich); Hangar for datasets and model weights; and Lurker, an always-on IRC client.
- **`iot`** (and **`trmnl-trials`**) — Visionect Software Suite and Broadsheet (newspaper front-page mirror) driving wall-mounted e-ink displays, alongside temporary self-hosted TRMNL server evaluations.
- **`printing`** — Bambuddy for LAN-mode Bambu Lab 3D printer management and print archiving.
- **`lemon-manuals`** — self-hosted LEMON/CHARM car-repair-manual archive on read-only NFS (also exposed to agents through `lemon-manuals-mcp` in `ai`).
- **`build`** — a BuildKit and Nix worker on `k8s-prod-spark-1` for Talos kernel, CUDA image and NixOS builds. See the [build worker guide](sparks/README.md#build-worker).
- **`homepage`** — [Homepage](https://gethomepage.dev) at `home.kelch.io`, the OIDC-protected operator start page whose tiles are discovered from route annotations. See the [Homepage guide](kubernetes/apps/homepage/README.md).
- **`identity`** — three-replica Kanidm OIDC provider and directory, managed by the kaniop operator.
- **`observability`** — Grafana over VictoriaMetrics (`vmalert` and `VMAlertmanager` routing alerts to Pushover) and VictoriaLogs (Kubernetes, Talos, UniFi, and host logs via Fluent Bit), plus exporters and push ingestion covering Proxmox, Synology, UniFi, WAN devices, UPS Pis, GPUs, and SMART.
- **`network`**, **`cert-manager`**, **`longhorn-system`**, **`cnpg-system`**, **`flux-system`**, **`kube-system`** — the platform plumbing the above sits on.

Outside Kubernetes:

- **Proxmox (`pve-sbx`)** — two redundant NetBird remote-access routing peers (`netbird-router-1` and `netbird-router-2`), `hermes-1` (Hermes Agent gateway and dashboard), `music-mirror` (a rebuildable PostgreSQL MusicBrainz + Discogs metadata mirror), `musicbrainz` (a MusicBrainz server with its web service and search), and `printer-watch` (monitoring scripts for an IoT printer).
- **Synology NAS (Athena)** — `doco-cd`-deployed Compose services for S3 object storage (`versitygw`, holding CloudNativePG backups), daily off-site Kopia snapshots to Backblaze B2, `netboot.xyz` PXE menus, and host/RAID/UPS monitoring, plus manually managed `sparknest` for archived model weights.

## 🗺️ Repository layout

```text
home-lab/
├── talos/          # Talos machine config (cluster.yaml inventory + native global/controller/worker/per-node patches)
├── kubernetes/
│   ├── flux/       # Flux bootstrap / cluster entrypoint
│   ├── apps/       # workloads + cluster infra, one dir per namespace
│   └── components/ # shared Kustomize components (e.g. pod quota)
├── bootstrap/      # Helmfile to bring up Multus, Cilium, CoreDNS, cert-manager, and Flux before GitOps takes over
├── sparks/         # manually applied DGX Spark GPU inference manifests and serving log (outside Flux)
├── proxmox/        # pve-sbx operator docs, guest configs, host monitoring, and manually applied host baseline
├── synology/       # Compose workloads on Athena (Synology NAS), mostly deployed from Git by doco-cd
├── network/unifi/  # versioned UniFi-side artifacts (FRR/BGP, firewall zones, applied controller state)
├── devices/        # manually applied config for physical appliances outside Kubernetes (e.g. GL.iNet IP-KVM)
├── healthchecks/   # declarative Healthchecks.io dead-man monitor definitions
├── scripts/        # CI checks, bootstrap, Grafana dashboard generators, and operator helpers
├── tools/          # benchmarks, smoke tests, and hardware qualification harnesses
└── docs/           # architecture reference, runbooks, evaluations, roadmap, and historical plans
```

## 📚 Documentation

Start with the [**docs index**](docs/README.md); unfinished work and open questions live in [GitHub Issues](https://github.com/kelchm/home-lab/issues). Highlights:

- [Infrastructure architecture](docs/architecture.md) — VLAN and firewall-zone design, IP-addressing convention, BGP, storage, and observability. The reference for *why* things are laid out the way they are.
- [DGX Spark inference](sparks/inference/k8s/README.md) — Kubernetes GPU serving (`LeaderWorkerSet`, GPU time-slicing, `agentgateway`) and the [serving log](sparks/inference/deployments/README.md).
- [Proxmox operations](proxmox/README.md) — the independent `pve-sbx` cluster, persistent and lab guests, shared storage, backups, and node maintenance.
- [Synology workloads](synology/README.md) — `doco-cd` deployment contract, Compose projects on Athena, and break-glass apply.
- [UniFi network config](network/unifi/README.md) — BGP/FRR peering, firewall zones, Network Lists, and applied controller state.
- [Runbooks](docs/runbooks/) — operational procedures (Longhorn and CloudNativePG restore, logging, alerting, NetBird remote access, host monitoring, dependency updates, …).
- [Roadmap](docs/roadmap.md) — deferred decisions and the reserved second Kubernetes cluster.
- [Evaluations & benchmarks](docs/README.md#decision-records--benchmarks) — [storage benchmarks](docs/storage-benchmarks.md), [observability bake-off](docs/observability-bakeoff.md), and hardware/collector qualifications.

## 🛠️ Operations

Tooling is pinned with [mise](https://mise.jdx.dev/); common tasks run through [`Taskfile.yaml`](Taskfile.yaml). A few I reach for often:

```sh
task reconcile                          # force Flux to pull the latest git state
task talos:apply-node IP=10.32.30.11    # regenerate Talos config, diff against a node, confirm, apply
task talos:upgrade-node IP=10.32.30.11  # preflight the cluster, then power-cycle upgrade Talos on a node
task talos:upgrade-k8s                  # upgrade Kubernetes
task healthchecks:preview               # diff local Healthchecks.io definitions against live checks
```

Day-to-day Flux/Kubernetes debugging:

```sh
flux get ks -A && flux get hr -A        # are reconciliations healthy?
kubectl -n <namespace> get pods -o wide
kubectl -n <namespace> logs <pod> -f
```

## 🙏 Credits

Built on the shoulders of [onedr0p/cluster-template](https://github.com/onedr0p/cluster-template) and the wider [Home Operations](https://discord.gg/home-operations) community. Licensed under [MIT](LICENSE).
