# DGX Spark workloads

Both DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`) run Talos Linux as tainted arm64 GPU worker nodes in `k8s-prod` as of 2026-12-16 ([#1722](https://github.com/kelchm/home-lab/issues/1722)). Kubernetes `LeaderWorkerSet` inference behind `https://ai.home.kelch.io` is the active operating path; see [`inference/k8s/README.md`](inference/k8s/README.md) for deployment, model weights, API keys, and lifecycle commands. Cluster observability (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) replaces the former host-pushed monitoring stack. Hardware bring-up and physical cabling reference remain in the [bring-up runbook](../docs/runbooks/dgx-spark-bringup.md).

## SparkRun operation

SparkRun, `.taskfiles/sparks/`, and the host-pushed Docker Compose monitoring stack (`sparks/monitoring/`, `sparks/platform/doco-cd/`) were retired and removed from Git following the 2026-12-16 Talos cutover ([#1722](https://github.com/kelchm/home-lab/issues/1722)); historical configurations remain in Git history. Use [`inference/k8s/README.md`](inference/k8s/README.md) for current Kubernetes inference operations and [measured thermal and memory limits](../docs/dgx-spark-thermal.md) for hardware headroom reference.

## Monitoring

Cluster observability on Talos (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) collects host, GPU, log, and inference telemetry for `k8s-prod-spark-1` and `k8s-prod-spark-2`. The former host-pushed monitoring project (`sparks/monitoring/`, deployed by `doco-cd`, including `sparkDash` on `spark-1`) has been retired and removed.

## Retired Qwen Compose path

The standalone Qwen3.6 Compose recipe and `task sparks:deploy` are retired in favor of SparkRun. The old generic `sparks:down` and `sparks:logs` commands are also removed; use the workload's own lifecycle commands. Retirement removes the repository launch path, not host files, containers, images, model weights or caches. Copies staged under `/opt/spark-stack` may remain and are no longer maintained by this repository.

The [retirement investigation](https://github.com/kelchm/home-lab/issues/605) records the version drift and unqualified NVFP4 kernel assumptions that made the dormant recipe unsuitable as a maintained fallback. The old configuration and measurements remain in [Git history](https://github.com/kelchm/home-lab/tree/c9441c8727987f267928f9c22b31a1e6e6477c80/sparks). A future Qwen deployment should be a separately qualified SparkRun recipe with explicit runtime/model pins and current kernel settings.

Host cleanup is a separate operation. Establish which recipes and experiments own each path before removing anything; model files and caches can be shared or hardlinked. This retirement does not authorize deleting `/opt/spark-models`, `/opt/spark-cache` or other retained working data.

## Legacy DeepSeek guide

The [DeepSeek-V4-Flash-0731 guide and site overrides](inference/deepseek/) remain as historical operating material for the externally built DSpark runtime. Its build, launch and patch requirements belong to that guide. The `sparks:deepseek:logs` and `sparks:deepseek:down` helpers were removed in the stale-artifact retirement ([#666](https://github.com/kelchm/home-lab/issues/666)); manage the guide's `dspark-guide` containers with the guide's own stop/logs/status scripts, and stop or inspect SparkRun workloads with the recipe that launched them.
