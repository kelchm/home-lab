# DGX Spark workloads

Both DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`) run Talos Linux as tainted arm64 GPU worker nodes in `k8s-prod` as of 2026-12-16 ([#1722](https://github.com/kelchm/home-lab/issues/1722)). Kubernetes `LeaderWorkerSet` inference behind `https://ai.home.kelch.io` is the active operating path; see [`inference/k8s/README.md`](inference/k8s/README.md) for deployment, model weights, API keys, and lifecycle commands. Cluster observability (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) replaces the former host-pushed monitoring stack. Hardware bring-up and physical cabling reference remain in the [bring-up runbook](../docs/runbooks/dgx-spark-bringup.md).

## SparkRun operation

SparkRun, `.taskfiles/sparks/`, and the host-pushed Docker Compose monitoring stack (`sparks/monitoring/`, `sparks/platform/doco-cd/`) were retired and removed from Git following the 2026-12-16 Talos cutover ([#1722](https://github.com/kelchm/home-lab/issues/1722)); historical configurations remain in Git history. Use [`inference/k8s/README.md`](inference/k8s/README.md) for current Kubernetes inference operations and [measured thermal and memory limits](../docs/dgx-spark-thermal.md) for hardware headroom reference.

## Monitoring

Cluster observability on Talos (`node-exporter`, `smartctl-exporter`, `nvidia-gpu-exporter`, Fluent Bit, and the `spark-inference` `PodMonitor`) collects host, GPU, log, and inference telemetry for `k8s-prod-spark-1` and `k8s-prod-spark-2`. The former host-pushed monitoring project (`sparks/monitoring/`, deployed by `doco-cd`, including `sparkDash` on `spark-1`) has been retired and removed.

## Build worker

`spark-builder` is one pod on `k8s-prod-spark-1` with a BuildKit container and a Nix container. It takes Talos kernel, CUDA image and NixOS builds off the Mac while GLM keeps serving. Flux deploys it from [`kubernetes/apps/build/`](../kubernetes/apps/build/spark-builder/app/statefulset.yaml). Nothing listens on the network: both containers are reached through `kubectl exec`, so every command below needs this repo's `kubeconfig` in `KUBECONFIG`.

### Docker builds

Create the builder once, then name it in each build:

```sh
export KUBECONFIG=~/Development/Personal/home-lab/kubeconfig
docker buildx create --name spark --driver remote 'kube-pod://spark-builder-0?namespace=build&container=buildkit'
docker buildx build --builder spark ...
```

In the kernel repository, use `make kernel BUILDER=spark REQUIRE_EXISTING_BUILDER=true`; its `installer` and `iso` steps still run in local Docker. For spark-inference, prefix `tools/dev_build.sh` with `BUILDX_BUILDER=spark`; the finished image loads into the Docker context named by `DOCKER_CONTEXT`, which that script defaults to `colima-tf-build`.

### NixOS builds

Add this host to `~/.ssh/config`. The login needs no key because `kubectl exec` already grants root in the container:

```text
Host spark-nix
  User root
  ProxyCommand env KUBECONFIG=$HOME/Development/Personal/home-lab/kubeconfig kubectl -n build exec -i spark-builder-0 -c nix -- /nix/var/nix/profiles/default/bin/sshd -i -e -f /etc/builder/sshd_config
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
```

Then add `--build-host spark-nix` to the usual `nixos-rebuild` command. `kubectl` prints `command terminated with exit code 255` whenever a connection closes; that is harmless, and the remote command's own exit status still comes through.

### Limits

Both containers share 24 GiB of memory and 14 CPUs' worth of time. A kernel build plus an ordinary Nix build fits. A kernel build plus a CUDA image build can go over, so run one heavy build at a time.

| Build | Peak memory, not counting file cache |
|---|---|
| Talos kernel | 17 GiB for about a minute near the end, under 5 GiB otherwise |
| CUDA image (`glm53-mia`, `TOOLS=1`) | 16 GiB |
| One NixOS system | about 2 GiB |

Going over the limit kills one whole container, not just the offending step. It restarts by itself with its cache intact, but the build has to be run again. `NodeOOMKillDetected` also fires, because it counts every OOM kill on a Spark.

### Caches

Both caches are on spark-1's data disk and survive restarts. BuildKit trims its cache to about 150 GiB, and a daily pass trims the Nix store to about 100 GB. To clear them by hand while nothing is building:

```sh
docker buildx prune --builder spark --all
ssh spark-nix nix store gc
```

## Retired Qwen Compose path

The standalone Qwen3.6 Compose recipe and `task sparks:deploy` were originally retired in favor of SparkRun (which was itself retired in favor of Kubernetes `LeaderWorkerSet` manifests under [`inference/k8s/`](inference/k8s/README.md) on 2026-12-16). The old generic `sparks:down` and `sparks:logs` commands are also removed; use the workload's own lifecycle commands. Retirement removes the repository launch path, not host files, containers, images, model weights or caches.

The [retirement investigation](https://github.com/kelchm/home-lab/issues/605) records the version drift and unqualified NVFP4 kernel assumptions that made the dormant recipe unsuitable as a maintained fallback. The old configuration and measurements remain in [Git history](https://github.com/kelchm/home-lab/tree/c9441c8727987f267928f9c22b31a1e6e6477c80/sparks). A future Qwen deployment should be a separately qualified Kubernetes `LeaderWorkerSet` manifest under `sparks/inference/k8s/` with explicit runtime/model pins.

Host cleanup is a separate operation. Establish which recipes and experiments own each path before removing anything; model files and caches can be shared or hardlinked. This retirement does not authorize deleting `/opt/spark-models`, `/opt/spark-cache` or other retained working data.

## Legacy DeepSeek guide

The [DeepSeek-V4-Flash-0731 guide and site overrides](inference/deepseek/) remain as historical operating material for the externally built DSpark runtime. Its build, launch and patch requirements belong to that guide. The `sparks:deepseek:logs` and `sparks:deepseek:down` helpers were removed in the stale-artifact retirement ([#666](https://github.com/kelchm/home-lab/issues/666)).
