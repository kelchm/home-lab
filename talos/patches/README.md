# Talos Patching

This directory contains native Talos multi-document strategic-merge patches applied in order by `scripts/talos/genconfig.sh` (via `talosctl machineconfig patch`) from the manifest in [`talos/cluster.yaml`](../cluster.yaml).

<https://www.talos.dev/latest/talos-guides/configuration/patching/>

## Patch Directories

Patches are plain native Talos YAML files (no template substitution or custom DSL) organized by scope:

- `global/`: patches applied to every node (control-plane and worker)
- `controller/`: patches applied to control-plane nodes
- `worker/`: patches applied to worker nodes (DGX Spark GPU nodes)
- `<node-hostname>/`: per-node identity, install disk selector, and network patches (`HostnameConfig`, `UnattendedInstallConfig`, `LinkAliasConfig`, `Layer2VIPConfig`, `LinkConfig`, `VLANConfig`, and storage-bridge extras)
