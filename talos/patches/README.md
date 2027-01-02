# Talos Patching

This directory contains native Talos multi-document strategic-merge patches applied in order by `scripts/talos/genconfig.sh` (via `talosctl machineconfig patch`) from the manifest in [`talos/cluster.yaml`](../cluster.yaml).

<https://www.talos.dev/latest/talos-guides/configuration/patching/>

## Patch Directories

Patches are plain native Talos YAML files (no template substitution or custom DSL) organized by scope:

- `global/`: patches applied to every node (control-plane and worker)
- `controller/`: patches applied to control-plane nodes
- `worker/`: patches applied to worker nodes (currently DGX Spark GPU nodes; when a non-Spark worker joins `k8s-prod`, split `worker.patches` into named hardware profiles in `talos/cluster.yaml` and `scripts/talos/genconfig.sh` so Spark-specific modules, taints, sysctls, and labels remain isolated to DGX Spark hardware)
- `<node-hostname>/`: per-node identity, install disk selector, and network patches (`HostnameConfig`, `UnattendedInstallConfig`, `LinkAliasConfig`, `Layer2VIPConfig`, `LinkConfig`, `VLANConfig`, and storage-bridge extras)

## Node Capability Labels (`lab.kelch.io/*`)

Orthogonal static capability labels are managed via Talos `KubeNodeConfig.labels` in `controller/node-labels-core.yaml` (`k8s-prod-1..3`) and `worker/node-labels-spark.yaml` (`k8s-prod-spark-1..2`). They strategic-merge alongside existing Kubernetes and `nvidia.com/gpu.present` labels without clobbering them or changing node taints, and reconcile live without a reboot when applied via `task talos:apply-node`.

| Label Key | Core (`k8s-prod-1..3`) | Compute (`k8s-prod-spark-1..2`) | Purpose |
|---|---|---|---|
| `lab.kelch.io/pool` | `core` | `compute` | Coarse scheduling pool separating general homelab nodes from dedicated compute nodes |
| `lab.kelch.io/hardware-profile` | `hp-705-g4` | `dgx-spark-gb10` | Cluster plumbing selector (NIC/alert mapping); application workloads should not select on this key |
| `lab.kelch.io/page-size` | `4k` | `64k` | Host kernel page size for workloads sensitive to 64 KiB pages |
| `lab.kelch.io/memory-model` | `host` | `unified` | Host RAM vs shared CPU+GPU unified memory pool |
| `lab.kelch.io/gpu` | `none` | `nvidia` | Accelerator vendor |
| `lab.kelch.io/gpu-class` | *(unset)* | `gb10` | Coarse GPU class |
| `lab.kelch.io/fabric` | `none` | `roce-200g-p2p` | High-speed RDMA interconnect class |
| `lab.kelch.io/fabric-domain` | *(unset)* | `spark-p2p-a` | RDMA reachability island for multi-node jobs |
| `lab.kelch.io/storage-longhorn` | `"true"` | *(unset)* | Node backs Longhorn storage on `/var/mnt/longhorn` |
| `lab.kelch.io/storage-vlan-bridge` | `"true"` | *(unset)* | Node exposes the VLAN 25 `br-storage` bridge for Multus storage networks |
| `lab.kelch.io/nfs-client` | `"true"` | *(unset)* | Node runs the NFS CSI client |
| `lab.kelch.io/virt-kvm` | `"true"` | *(unset)* | Node supports bare-metal KVM virtualization |
| `lab.kelch.io/storage-local-nvme` | *(unset)* | `"true"` | Node provides local NVMe capacity on `/var/mnt/spark-data` |

## XFS Project Quotas on `/var/mnt/spark-data`

`worker/user-volume-spark-data.yaml` sets `filesystem.projectQuotaSupport: true` on the `spark-data` XFS `UserVolumeConfig`. On existing Spark nodes, `prjquota` activates non-destructively when `/var/mnt/spark-data` is next mounted during a planned Spark reboot (without reformatting or wiping existing data), enabling hard per-PVC `EDQUOT` enforcement for `scylladb/local-csi-driver` Generic Ephemeral Volumes.
