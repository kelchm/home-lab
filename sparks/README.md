# DGX Spark workloads

Both DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`) run Talos Linux as tainted arm64 GPU worker nodes in `k8s-prod` as of 2026-12-16 ([#1722](https://github.com/kelchm/home-lab/issues/1722)). Kubernetes `LeaderWorkerSet` inference behind `https://ai.home.kelch.io` is the active operating path; see [`inference/k8s/README.md`](inference/k8s/README.md) for deployment, model weights, API keys, and lifecycle commands. Cluster observability (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) replaces the former host-pushed monitoring stack. Hardware bring-up and physical cabling reference remain in the [bring-up runbook](../docs/runbooks/dgx-spark-bringup.md).

## SparkRun operation

SparkRun and the host-pushed Docker Compose monitoring stack (`monitoring/`, `platform/doco-cd/`) are retired following the 2026-12-16 Talos cutover and retained temporarily pending cleanup. The notes below apply only to that historical DGX OS path.

Use the [SparkRun runbook](inference/sparkrun/README.md) for the pinned recipe, launch, status, logs, stop, validation and rollback. Keep the exact working recipe and prepared mod bundle before an upgrade, and stop a workload with the recipe that launched it.

Inspect the hosts independently of any serving recipe:

```sh
task sparks:status
```

This reports GPU utilization, host memory and running containers. Use SparkRun's recipe-specific checks to determine serving readiness; a container listing is not an API health check. Check for other GPU workloads before launching: GB10 shares its 121 GiB memory pool between CPU and GPU, and an idle GPU can still have model weights resident. Host memory, rather than the container memory limit, is the relevant capacity gate. See the [measured thermal and memory limits](../docs/dgx-spark-thermal.md).

spark-1 is SparkRun's control host, and its `~/.ssh/known_hosts` trusts both hosts' CX7 addresses (`198.19.240.11`/`.12` and `198.19.241.11`/`.12`), whose host keys are the hosts' own. SparkRun keeps a CX7 address only if it can reach it over SSH, so these entries are what give the TensorFold adapter the head's fabric address as `FABRIC_MASTER`. Without them that map stays empty. Re-add them with `ssh-keyscan -H` from spark-1 after a host key changes, checking each fingerprint against the host's management address first.

## Monitoring

Cluster observability on Talos (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) collects host, GPU, log, and inference telemetry for `k8s-prod-spark-1` and `k8s-prod-spark-2`. The former host-pushed [monitoring project](monitoring/README.md) (deployed by `doco-cd`, including `sparkDash` on `spark-1`) is retired following the 2026-12-16 cutover and kept only pending cleanup.

## Retired Qwen Compose path

The standalone Qwen3.6 Compose recipe and `task sparks:deploy` are retired in favor of SparkRun. The old generic `sparks:down` and `sparks:logs` commands are also removed; use the workload's own lifecycle commands. Retirement removes the repository launch path, not host files, containers, images, model weights or caches. Copies staged under `/opt/spark-stack` may remain and are no longer maintained by this repository.

The [retirement investigation](https://github.com/kelchm/home-lab/issues/605) records the version drift and unqualified NVFP4 kernel assumptions that made the dormant recipe unsuitable as a maintained fallback. The old configuration and measurements remain in [Git history](https://github.com/kelchm/home-lab/tree/c9441c8727987f267928f9c22b31a1e6e6477c80/sparks). A future Qwen deployment should be a separately qualified SparkRun recipe with explicit runtime/model pins and current kernel settings.

Host cleanup is a separate operation. Establish which recipes and experiments own each path before removing anything; model files and caches can be shared or hardlinked. This retirement does not authorize deleting `/opt/spark-models`, `/opt/spark-cache` or other retained working data.

## Legacy DeepSeek guide

The [DeepSeek-V4-Flash-0731 guide and site overrides](inference/deepseek/) remain as historical operating material for the externally built DSpark runtime. Its build, launch and patch requirements belong to that guide. The `sparks:deepseek:logs` and `sparks:deepseek:down` helpers were removed in the stale-artifact retirement ([#666](https://github.com/kelchm/home-lab/issues/666)); manage the guide's `dspark-guide` containers with the guide's own stop/logs/status scripts, and stop or inspect SparkRun workloads with the recipe that launched them.
