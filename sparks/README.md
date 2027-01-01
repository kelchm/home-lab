# DGX Spark workloads

Both DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`) run Talos Linux as tainted arm64 GPU worker nodes in `k8s-prod` as of 2026-12-16 ([#1722](https://github.com/kelchm/home-lab/issues/1722)). Kubernetes `LeaderWorkerSet` inference behind `https://ai.home.kelch.io` is the active operating path; see [`inference/k8s/README.md`](inference/k8s/README.md) for deployment, model weights, API keys, and lifecycle commands. Cluster observability (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) replaces the former host-pushed monitoring stack. Hardware bring-up and physical cabling reference remain in the [bring-up runbook](../docs/runbooks/dgx-spark-bringup.md).

## SparkRun operation

SparkRun, `.taskfiles/sparks/`, and the host-pushed Docker Compose monitoring stack (`sparks/monitoring/`, `sparks/platform/doco-cd/`) were retired and removed from Git following the 2026-12-16 Talos cutover ([#1722](https://github.com/kelchm/home-lab/issues/1722)); historical configurations remain in Git history. Use [`inference/k8s/README.md`](inference/k8s/README.md) for current Kubernetes inference operations and [measured thermal and memory limits](../docs/dgx-spark-thermal.md) for hardware headroom reference.

## Monitoring

Cluster observability on Talos (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) collects host, GPU, log, and inference telemetry for `k8s-prod-spark-1` and `k8s-prod-spark-2`. The former host-pushed monitoring project (`sparks/monitoring/`, deployed by `doco-cd`, including `sparkDash` on `spark-1`) has been retired and removed.

## AudioMuse worker

`media/audiomuse-worker` analyzes music on two of spark-1's CPU cores, without the GPU. It uses about 300 MiB when idle and up to 3 GiB during an analysis, and stops itself when the node has less than 4 GiB free. Cancel a running analysis before benchmarking on spark-1; see [the AudioMuse runbook](../docs/runbooks/audiomuse.md#how-long-an-analysis-takes).

## Build worker

`spark-builder` is one pod on `k8s-prod-spark-1` with a BuildKit container and a Nix container. It takes Talos kernel, CUDA image and NixOS builds off the Mac while GLM keeps serving. Flux deploys it from [`kubernetes/apps/build/`](../kubernetes/apps/build/spark-builder/app/statefulset.yaml). Nothing listens on the network: both containers are reached through `kubectl exec`.

[kelchm/dotfiles](https://github.com/kelchm/dotfiles) sets up the `spark` buildx builder and the `spark-nix` SSH host on any machine that has this repo's `kubeconfig` at `~/Development/Personal/home-lab/kubeconfig`. If they are missing, put the file there and run `chezmoi apply`.

### Docker builds

Set `KUBECONFIG` for each build. Without it the builder appears offline.

```sh
export KUBECONFIG=~/Development/Personal/home-lab/kubeconfig
docker buildx build --builder spark ...
```

- **Kernel repository:** add `BUILDER=spark REQUIRE_EXISTING_BUILDER=true` to `make`. The `installer` and `iso` steps still run in local Docker, so keep the checkout under your home folder, where the VM can mount it.
- **spark-inference:** `tools/dev_build.sh` uses `spark` by default and loads the finished image into the current Docker context.

A build can keep running on the worker for a few minutes after its client is killed.

### NixOS builds

Add `--build-host spark-nix` to the usual `nixos-rebuild` command; the SSH host sets its own `KUBECONFIG`. The login needs no key because `kubectl exec` already grants root in the container. `kubectl` prints `command terminated with exit code 255` whenever a connection closes; that is harmless, and the remote command's own exit status still comes through.

### Limits

Both containers share 24 GiB of memory and 14 CPUs' worth of time. A kernel build plus an ordinary Nix build fits. A kernel build plus a CUDA image build—or a CUDA image build near its peak alongside a Nix build—can go over, so run one heavy build at a time.

Linking the TensorFold engine needs more memory mappings than the kernel's default limit of 65,530, so both Sparks set `vm.max_map_count` to 1,048,576 in [a shared Talos patch](../talos/patches/worker/machine-sysctls-build.yaml).

| Build | Peak memory, not counting file cache |
|---|---|
| Talos kernel | 17–18 GiB for about a minute near the end, under 5 GiB otherwise |
| CUDA image (`glm53-mia`, `TOOLS=1`) | Up to ~23 GiB during Zig linking (measured 23.1 GiB against the 24 GiB pod cap; lower `ZIG_JOBS` in the `spark-inference` build when headroom is tight) |
| One NixOS system | about 2 GiB |

Going over the limit kills one whole container, not just the offending step. It restarts by itself with its cache intact, but the build has to be run again. `NodeOOMKillDetected` also fires, because it counts every OOM kill on a Spark.

### Caches

Both caches are on spark-1's data disk and survive restarts. Nothing is pruned from BuildKit below 150 GiB; above it, entries unused for 60 days go first, then ordinary cache, then internal/shared records by age and use (replacing BuildKit's default 48-hour cache-mount prune rule). A daily pass trims the Nix store to about 100 GB. To clear them by hand while nothing is building:

```sh
export KUBECONFIG=~/Development/Personal/home-lab/kubeconfig
docker buildx prune --builder spark --all
ssh spark-nix nix store gc
```

## Retired Qwen Compose path

The standalone Qwen3.6 Compose recipe and `task sparks:deploy` were originally retired in favor of SparkRun (which was itself retired in favor of Kubernetes `LeaderWorkerSet` manifests under [`inference/k8s/`](inference/k8s/README.md) on 2026-12-16). The old generic `sparks:down` and `sparks:logs` commands are also removed; use the workload's own lifecycle commands. Retirement removes the repository launch path, not host files, containers, images, model weights or caches.

The [retirement investigation](https://github.com/kelchm/home-lab/issues/605) records the version drift and unqualified NVFP4 kernel assumptions that made the dormant recipe unsuitable as a maintained fallback. The old configuration and measurements remain in [Git history](https://github.com/kelchm/home-lab/tree/c9441c8727987f267928f9c22b31a1e6e6477c80/sparks). A future Qwen deployment should be a separately qualified Kubernetes `LeaderWorkerSet` manifest under `sparks/inference/k8s/` with explicit runtime/model pins.

Host cleanup is a separate operation. Establish which recipes and experiments own each path before removing anything; model files and caches can be shared or hardlinked. This retirement does not authorize deleting `/opt/spark-models`, `/opt/spark-cache` or other retained working data.

## Legacy DeepSeek guide

The [DeepSeek-V4-Flash-0731 guide and site overrides](inference/deepseek/) remain as historical operating material for the externally built DSpark runtime. Its build, launch and patch requirements belong to that guide. The `sparks:deepseek:logs` and `sparks:deepseek:down` helpers were removed in the stale-artifact retirement ([#666](https://github.com/kelchm/home-lab/issues/666)).
