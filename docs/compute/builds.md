# Scale-to-Zero Spark Builds (BuildKit and Nix)

This guide covers the Kueue-queued, scale-to-zero replacement for the persistent `build/spark-builder-0` StatefulSet on `k8s-prod-spark-1`. The templates and wrapper script live under `sparks/build/` and `scripts/build/` without modifying the live `kubernetes/apps/build/spark-builder/` deployment until Kueue and its prerequisites are active ([#2128](https://github.com/kelchm/home-lab/issues/2128), [#2131](https://github.com/kelchm/home-lab/issues/2131), [#2138](https://github.com/kelchm/home-lab/issues/2138), [#2139](https://github.com/kelchm/home-lab/issues/2139)).

## Why Persistent `spark-builder-0` Collided With Ritornel Atlas

Today's [`spark-builder`](../../kubernetes/apps/build/spark-builder/app/statefulset.yaml) runs 24/7 on `k8s-prod-spark-1` with pod-level `requests: { cpu: 100m, memory: 64Mi }` and `limits: { cpu: "14", memory: 24Gi }`, packing both rootless `buildkit` and `privileged: true` `nix` into one pod. The `64Mi` request was originally kept artificially small so kubelet would not compute a lower `oom_score_adj` than GLM-5.3-Flash's legacy `950`, but that workaround creates three hazards under shared scheduling:

- **Invisible 24 GiB build bursts collide with Ritornel Atlas:** Because `kube-scheduler` and Kueue see only `64Mi` booked on `spark-1`, a `28Gi` Ritornel Atlas run can schedule onto `k8s-prod-spark-1` at the same time as an `18Gi` Talos kernel build or a `23.1Gi` Zig/CUDA link ([`sparks/README.md`](../../sparks/README.md#limits)). Together with GLM's `~78Gi` unified-memory footprint, combined demand hits `~124–129Gi` against `~123Gi` usable RAM, forcing MemGuard evictions or kernel OOM kills.
- **Persistent booking would starve Atlas while idle:** Simply raising `spark-builder-0` to an honest `24Gi` request while leaving `replicas: 1` permanently on would block `28Gi` Ritornel Atlas jobs on `spark-1` even during the vast majority of the day when nothing is building.
- **Coupled privilege boundary and footprint mismatch:** Putting `privileged: true` Nix (`~2Gi` peak for a NixOS system build) inside the same pod as rootless BuildKit (`18–23.1Gi` peak) forces the whole `build` namespace to `pod-security.kubernetes.io/enforce: privileged`, leaves a privileged container resident 24/7, and couples tiny Nix builds to heavy BuildKit capacity.

## Unified Budget Against the `28Gi` `spark-residual` Kueue Pool

After the batched GLM-5.3-Flash restart applies honest `requests.memory: 84Gi` (Burstable, no `limits.memory`) and lowers `MEMGUARD_OOM_SCORE_ADJ` to `400` ([`glm53-native-tp2.yaml`](../../sparks/inference/k8s/glm53-native-tp2.yaml), [sharing evaluation](../evaluations/spark-workload-sharing.md)), `k8s-prod-spark-1` exposes a `28Gi` `spark-residual` Kueue pool for secondary non-GLM work. Both build templates submit to `kueue.x-k8s.io/queue-name: spark` with `priorityClassName: compute-interactive`, honest Burstable memory bookings, and **no `limits.cpu`** so kubelet never assigns `Guaranteed` QoS (`oom_score_adj: -997`, which would outrank GLM at `+400`):

| Workload | Namespace | CPU Req | Memory Req / Lim | QoS (`oom_score_adj` on ~124.8 GiB Spark) | Idle Footprint |
|---|---|---|---|---|---|
| Queued BuildKit (`buildkit-job` / `spark-buildkit-session`) | `compute` | `8` | `24Gi` / `24Gi` | Burstable (`~808`, strictly above GLM `400`) | `0Gi` |
| Separated `spark-nix` (`spark-nix-session`) | `build` | `2` | `4Gi` / `4Gi` | Burstable (`~968`, strictly above GLM `400`) | `0Gi` |
| Ritornel Atlas (batch) | `compute` | `12–16` | `28Gi` / `28Gi` | Burstable (`~776`, strictly above GLM `400`) | `0Gi` |

Against the `28Gi` `spark-residual` pool, Kueue enforces clean serialization automatically:

- **Ritornel Atlas (`28Gi`) + BuildKit (`24Gi`) = `52Gi > 28Gi`:** Never co-admitted; Kueue queues the second submission cleanly until the first releases memory.
- **BuildKit (`24Gi`) + `spark-nix` (`4Gi`) = `28Gi <= 28Gi`:** Can run concurrently when Atlas is idle without exceeding the pool.
- **Ritornel Atlas (`28Gi`) + `spark-nix` (`4Gi`) = `32Gi > 28Gi`:** Serialized safely instead of spilling over into GLM's headroom.
- **Nothing building = `0Gi`:** Both BuildKit and `spark-nix` exit automatically via in-pod idle watchdogs (`IDLE_TIMEOUT_SECONDS=900`), `activeDeadlineSeconds: 7200`, and `ttlSecondsAfterFinished: 1800`.

## Artifacts and Design Guarantees

| File | Purpose |
|---|---|
| [`sparks/build/buildkit-job-template.yaml`](../../sparks/build/buildkit-job-template.yaml) | Reusable Kueue-queued `batch/v1` `Job` running rootless `moby/buildkit:v0.35.2-rootless` via `buildctl-daemonless.sh` with the `#2174` 3-tier `buildkitd.toml` GC policy (`1440h` / `150GB`). |
| [`sparks/build/spark-buildkit-session-template.yaml`](../../sparks/build/spark-buildkit-session-template.yaml) | Scale-to-zero interactive `buildkitd` session `Job` listening on loopback `127.0.0.1:1234` and unix socket with a 15-minute idle watchdog (`IDLE_TIMEOUT_SECONDS`) so abandoned macOS sessions flush BoltDB cleanly and release `24Gi`. |
| [`sparks/build/spark-nix-session-template.yaml`](../../sparks/build/spark-nix-session-template.yaml) | Separated `4Gi` NixOS remote-build `Job` in `namespace: build` (`privileged: true` isolated from `compute` and rootless BuildKit) with `sshd -i` over `kubectl exec` and an idle watchdog. |
| [`scripts/build/spark-buildkit-session.sh`](../../scripts/build/spark-buildkit-session.sh) | Shell wrapper that renders and submits the interactive BuildKit session `Job`, reports Kueue queueing, waits for `Ready`, forwards `127.0.0.1:1234`, and deletes the `Job` on exit/`SIGINT` (supports `--dry-run`, `--s3-direct`, and one-shot `-- <cmd>` mode). |
| [`scripts/ci/test-spark-build-templates.sh`](../../scripts/ci/test-spark-build-templates.sh) | Offline CI check verifying `kubeconform -strict` (Kubernetes `1.36.0`), `compute` `LimitRange` bounds (`64Mi`–`112Gi` memory, `<= 100Gi` ephemeral-storage), Burstable QoS, image/GC parity with `spark-builder`, and `--dry-run` rendering. |

Every template enforces three additional safety invariants:

- **Single-writer cache locking:** BuildKit's BoltDB (`/var/mnt/spark-data/buildkit`) and Nix's SQLite store DB (`/var/mnt/spark-data/nix`) corrupt under concurrent writers. Each template sets `podAntiAffinity` on `kubernetes.io/hostname` against both its own `build.home.kelch.io/cache-lock` label across all namespaces and legacy `app.kubernetes.io/name: spark-builder` in `build`.
- **Preserved 3-tier BuildKit GC policy (`#2174`):** Both BuildKit manifests embed the exact [`buildkitd.toml`](../../kubernetes/apps/build/spark-builder/app/buildkitd.toml) rules (`keepDuration = "1440h"` at `150GB`, non-all `150GB`, `all = true` `150GB`) so ThinLTO and Zig cache mounts survive multi-day gaps instead of hitting BuildKit's default 48-hour / 512 MB prune rule.
- **Optional Athena S3 direct cache (`#2191`):** Neither BuildKit template opts in to VLAN 25 by default; pass `--s3-direct` to `spark-buildkit-session.sh` or uncomment `storage.home.kelch.io/s3-direct: "true"` in `buildkit-job-template.yaml` when pushing or pulling remote S3 build caches at `https://s3-storage.home.kelch.io:9000`.

## Using the Interactive BuildKit Session Wrapper

Inspect the rendered manifest offline without touching the cluster:

```sh
scripts/build/spark-buildkit-session.sh --dry-run
```

Once Kueue is active and cutover is complete, configure a one-time `remote` buildx driver pointing at the forwarded loopback port:

```sh
docker buildx create --name spark-ephemeral --driver remote tcp://127.0.0.1:1234
```

Start an interactive session (Ctrl-C tears down the `Job` and returns `24Gi` immediately; an abandoned terminal exits automatically after `--idle-timeout`, default `900s`):

```sh
export KUBECONFIG=~/Development/Personal/home-lab/kubeconfig
scripts/build/spark-buildkit-session.sh
```

Or run a single build in one-shot wrapper mode so the `Job` starts, builds, and cleans up in one command:

```sh
export KUBECONFIG=~/Development/Personal/home-lab/kubeconfig
scripts/build/spark-buildkit-session.sh -- docker buildx build --builder spark-ephemeral .
```

## Prerequisites Before Cutover

Do not scale down `build/spark-builder` or submit these templates live until all three prerequisites are satisfied:

1. **Batched GLM restart complete:** `glm53-native-tp2` is running with `requests.memory: 84Gi` (no `limits.memory`), `MEMGUARD_OOM_SCORE_ADJ: "400"`, and Spark-only Talos `OOMConfig` disabled (`triggerExpression: "false"`).
2. **Kueue unsuspended (`#2130`):** The `spark-residual` `ClusterQueue` (`28Gi` on `k8s-prod-spark-1`) is active, with a `LocalQueue` named `spark` in `compute` (for BuildKit) and a `LocalQueue` named `spark` in `build` (for separated `spark-nix`).
3. **PSA and `compute-pod-guardrails` alignment:** [`kubernetes/apps/compute/namespace.yaml`](../../kubernetes/apps/compute/namespace.yaml) currently enforces `pod-security.kubernetes.io/enforce: baseline`, which rejects `hostPath` volumes and `Unconfined` seccomp/AppArmor profiles, and [`validating-admission-policies.yaml`](../../kubernetes/apps/compute/guardrails/app/validating-admission-policies.yaml) (`compute-pod-guardrails` Rules 5b/5c, currently in `[Warn, Audit]` soak) only allowlists `build/spark-builder`. Before live cutover, choose one of two clean paths:
   - **Path A (keep `compute` strictly `baseline`):** Replace the `hostPath` cache volume on BuildKit with a static `local` `PersistentVolume`/`PVC` bound to `/var/mnt/spark-data/buildkit` plus a node-installed `Localhost` seccomp profile for `rootlesskit`, keeping privileged `spark-nix` in `build` with an allowlist update in `compute-pod-guardrails` before promoting VAPs to `Deny`.
   - **Path B (zero-PV immediate cutover):** Pass `--namespace build` to `spark-buildkit-session.sh` (which already carries `pod-security.kubernetes.io/enforce: privileged` in [`kubernetes/apps/build/namespace.yaml`](../../kubernetes/apps/build/namespace.yaml)) while still queueing both separated BuildKit (`24Gi`) and `spark-nix` (`4Gi`) pods through `build/LocalQueue/spark` into the same `28Gi` `spark-residual` `ClusterQueue`, and update `compute-pod-guardrails` to allowlist `build/spark-buildkit` and `build/spark-nix` alongside `build/spark-builder`.

## Step-by-Step Cutover From `spark-builder-0`

Perform cutover only when no `docker buildx` or `nixos-rebuild` job is running on `spark-builder-0`:

1. Verify offline template validation passes on the current revision: `scripts/ci/test-spark-build-templates.sh`.
2. Confirm all three prerequisites above are live and verify no active `buildkit` or `nix` child processes are running inside `build/spark-builder-0`.
3. Scale the legacy StatefulSet to zero and wait for full pod termination so BoltDB and the Nix SQLite DB have zero open writers:

```sh
kubectl -n build scale statefulset spark-builder --replicas=0
kubectl -n build wait --for=delete pod/spark-builder-0 --timeout=120s
```

4. Launch a test BuildKit session with `scripts/build/spark-buildkit-session.sh` (or `--namespace build` under Path B), run a warm repeat build against `/var/mnt/spark-data/buildkit`, confirm cache hits and truthful `24Gi` booking in `kubectl describe node k8s-prod-spark-1`, then press Ctrl-C and verify the pod terminates cleanly and returns `24Gi` to Kueue.
5. Submit [`sparks/build/spark-nix-session-template.yaml`](../../sparks/build/spark-nix-session-template.yaml), wait for `Ready`, test `kubectl -n build exec -i <pod> -- /usr/sbin/sshd -i -e -f /etc/builder/sshd_config` against a warm NixOS evaluation, and verify the pod exits cleanly after `IDLE_TIMEOUT_SECONDS`.
6. Verify contention handling by confirming a queued `24Gi` BuildKit session waits cleanly (`spec.suspend: true`) while a `28Gi` job holds `spark-residual`, then starts immediately when the slot frees.
7. Update `kelchm/dotfiles` (`spark` buildx remote builder and `spark-nix` SSH `ProxyCommand`) and retire `kubernetes/apps/build/spark-builder/` in a separate follow-up PR (`#2131`, `#2139`).

## Rollback

Because `/var/mnt/spark-data/buildkit` and `/var/mnt/spark-data/nix` are preserved in place and `kubernetes/apps/build/spark-builder/` remains untouched during qualification, rolling back requires only stopping active session Jobs and scaling `spark-builder` back up:

```sh
kubectl -n compute delete job -l app.kubernetes.io/part-of=spark-build --ignore-not-found
kubectl -n build delete job -l app.kubernetes.io/part-of=spark-build --ignore-not-found
kubectl -n build scale statefulset spark-builder --replicas=1
kubectl -n build wait --for=condition=Ready pod/spark-builder-0 --timeout=120s
```
