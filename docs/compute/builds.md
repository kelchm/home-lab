# Scale-to-Zero Spark Builds (BuildKit and Nix)

This guide covers the Kueue-queued, scale-to-zero replacement for the persistent `build/spark-builder-0` StatefulSet on `k8s-prod-spark-1`. As of `2027-01-02`, the batched GLM/Glimmer rollout ([#2187](https://github.com/kelchm/home-lab/pull/2187)), Spark Talos `OOMConfig` disable + `vm.compaction_proactiveness=0` + XFS `prjquota` + `lab.kelch.io/*` capability labels ([#2186](https://github.com/kelchm/home-lab/pull/2186), [#2189](https://github.com/kelchm/home-lab/pull/2189)), Kueue `v0.21.2` (`core-general` and `spark-residual` Active, `spark-exclusive` `stopPolicy: Hold`, `build-jobs/LocalQueue/spark` active, [#2214](https://github.com/kelchm/home-lab/pull/2214)), `spark-memguard` (`0.1.0`, `--dry-run=true` soak, scraped by VictoriaMetrics), `scylladb/local-csi-driver` (`spark-nvme-scratch`, `512Gi` `build-jobs` quota, [#2215](https://github.com/kelchm/home-lab/pull/2215)), and VLAN 25 direct S3 opt-in ([#2191](https://github.com/kelchm/home-lab/pull/2191)) are live. The templates and wrapper script under `sparks/build/` and `scripts/build/` remain staged alongside the live `kubernetes/apps/build/spark-builder/` deployment pending cutover to `build-jobs`, `spark-memguard` `--dry-run=false` arming, and `compute-pod-guardrails` / `compute-job-guardrails` promotion from `[Warn, Audit]` to `Deny` ([#2128](https://github.com/kelchm/home-lab/issues/2128), [#2131](https://github.com/kelchm/home-lab/issues/2131), [#2138](https://github.com/kelchm/home-lab/issues/2138), [#2139](https://github.com/kelchm/home-lab/issues/2139)).

## Why Persistent `spark-builder-0` Collided With Ritornel Atlas

Today's [`spark-builder`](../../kubernetes/apps/build/spark-builder/app/statefulset.yaml) runs 24/7 on `k8s-prod-spark-1` with pod-level `requests: { cpu: 100m, memory: 64Mi }` and `limits: { cpu: "14", memory: 24Gi }`, packing both rootless `buildkit` and `privileged: true` `nix` into one pod. The `64Mi` request was originally kept artificially small so kubelet would not compute a lower `oom_score_adj` than GLM-5.3-Flash's legacy `950`, but that workaround creates three hazards under shared scheduling:

- **Invisible 24 GiB build bursts collide with Ritornel Atlas:** Because `kube-scheduler` and Kueue see only `64Mi` booked on `spark-1`, a `28Gi` Ritornel Atlas run can schedule onto `k8s-prod-spark-1` at the same time as an `18Gi` Talos kernel build or a `23.1Gi` Zig/CUDA link ([`sparks/README.md`](../../sparks/README.md#limits)). Together with GLM's `~78Gi` unified-memory footprint, combined demand hits `~124–129Gi` against `~123Gi` usable RAM, forcing MemGuard evictions or kernel OOM kills.
- **Persistent booking would starve Atlas while idle:** Simply raising `spark-builder-0` to an honest `24Gi` request while leaving `replicas: 1` permanently on would block `28Gi` Ritornel Atlas jobs on `spark-1` even during the vast majority of the day when nothing is building.
- **Coupled privilege boundary and footprint mismatch:** Putting `privileged: true` Nix (`~2Gi` peak for a NixOS system build) inside the same pod as rootless BuildKit (`18–23.1Gi` peak) leaves a privileged container resident 24/7 and couples tiny Nix builds to heavy BuildKit capacity, while running BuildKit directly in `compute` would require weakening `compute`'s `pod-security.kubernetes.io/enforce: baseline` boundary.

## Unified Budget Against the `28Gi` `spark-residual` Kueue Pool

With the batched GLM-5.3-Flash rollout ([#2187](https://github.com/kelchm/home-lab/pull/2187)) live using honest `requests.memory: 84Gi` (Burstable, no `limits.memory`) and `MEMGUARD_OOM_SCORE_ADJ: "400"` (`MEMGUARD_OOM_SCORE_STRICT: "1"`; [`glm53-native-tp2.yaml`](../../sparks/inference/k8s/glm53-native-tp2.yaml), [sharing evaluation](../evaluations/spark-workload-sharing.md)), and Kueue `v0.21.2` active ([#2195](https://github.com/kelchm/home-lab/pull/2195), [#2214](https://github.com/kelchm/home-lab/pull/2214)), the dedicated `build-jobs` namespace (`pod-security.kubernetes.io/enforce: privileged`, `kueue.x-k8s.io/managed: "true"`, `LocalQueue/spark` targeting `ClusterQueue/spark-residual`, and `512Gi` `spark-nvme-scratch` quota in [`build-jobs/resourcequota.yaml`](../../kubernetes/apps/build-jobs/resourcequota.yaml)) keeps `compute` strictly `baseline` PSA and keeps legacy `build/spark-builder-0` outside Kueue. `ClusterQueue/spark-residual` parks `spark-2` quota at `0` until Phase 3 Glimmer `0↔1`, guaranteeing strict `spark-1` serialization between Ritornel Atlas and BuildKit against `k8s-prod-spark-1`'s `28Gi` residual pool. Both build templates submit to `build-jobs/LocalQueue/spark` (`kueue.x-k8s.io/queue-name: spark`) with `priorityClassName: compute-interactive`, honest Burstable memory bookings, and **no `limits.cpu`** so kubelet never assigns `Guaranteed` QoS (`oom_score_adj: -997`, which would outrank GLM at `+400`):

| Workload | Namespace | CPU Req | Memory Req / Lim | QoS (`oom_score_adj` on ~124.8 GiB Spark) | Idle Footprint |
|---|---|---|---|---|---|
| Queued BuildKit (`buildkit-job` / `spark-buildkit-session`) | `build-jobs` | `8` | `24Gi` / `24Gi` | Burstable (`~808`, strictly above GLM `400`) | `0Gi` |
| Separated `spark-nix` (`spark-nix-session`) | `build-jobs` | `2` | `4Gi` / `4Gi` | Burstable (`~968`, strictly above GLM `400`) | `0Gi` |
| Ritornel Atlas (batch) | `compute` | `12–16` | `28Gi` / `28Gi` | Burstable (`~776`, strictly above GLM `400`) | `0Gi` |

Against the `28Gi` `spark-residual` pool (with `spark-2` quota parked at `0` in `#2195`), Kueue enforces clean serialization on `k8s-prod-spark-1` automatically:

- **Ritornel Atlas (`28Gi`) + BuildKit (`24Gi`) = `52Gi > 28Gi`:** Never co-admitted; Kueue queues the second submission cleanly until the first releases memory.
- **BuildKit (`24Gi`) + `spark-nix` (`4Gi`) = `28Gi <= 28Gi`:** Can run concurrently when Atlas is idle without exceeding the pool.
- **Ritornel Atlas (`28Gi`) + `spark-nix` (`4Gi`) = `32Gi > 28Gi`:** Serialized safely instead of spilling over into GLM's headroom.
- **Nothing building = `0Gi`:** Both BuildKit and `spark-nix` exit automatically via in-pod pure POSIX `/proc` idle watchdogs (`IDLE_TIMEOUT_SECONDS=900`, zero `pgrep` dependency), `activeDeadlineSeconds: 7200`, and `ttlSecondsAfterFinished: 1800`.

## Artifacts and Design Guarantees

| File | Purpose |
|---|---|
| [`sparks/build/buildkit-job-template.yaml`](../../sparks/build/buildkit-job-template.yaml) | Reusable Kueue-queued `batch/v1` `Job` in `namespace: build-jobs` running rootless `moby/buildkit:v0.35.2-rootless` via `buildctl-daemonless.sh` against a parameterized Git context (`BUILD_CONTEXT_URL` / `BUILD_DOCKERFILE`) with the `#2174` 3-tier `buildkitd.toml` GC policy (`1440h` / `150GB`). |
| [`sparks/build/spark-buildkit-session-template.yaml`](../../sparks/build/spark-buildkit-session-template.yaml) | Scale-to-zero interactive `buildkitd` session `Job` in `namespace: build-jobs` listening on loopback `127.0.0.1:1234` and unix socket with a 15-minute idle watchdog (`IDLE_TIMEOUT_SECONDS`) checking established TCP sessions on `127.0.0.1:1234` and exact `/proc/[0-9]*/comm` (`buildkit-runc` / `runc`) so the unix-socket readiness probe never resets the idle timer. |
| [`sparks/build/spark-nix-session-template.yaml`](../../sparks/build/spark-nix-session-template.yaml) | Separated `4Gi` NixOS remote-build `Job` in `namespace: build-jobs` (`privileged: true` isolated in its own pod away from rootless BuildKit and `baseline`-PSA `compute`) with `sshd -i` over `kubectl exec` and a pure POSIX `/proc` + `/proc/net/tcp` idle watchdog (zero `pgrep` dependency). |
| [`scripts/build/spark-buildkit-session.sh`](../../scripts/build/spark-buildkit-session.sh) | Shell wrapper targeting `build-jobs` by default that validates local port availability upfront, applies the shared `ConfigMap` idempotently while creating the `Job` via `kubectl create` with a per-invocation `build.home.kelch.io/session-owner` label, fails fast on UID-scoped `FailedCreate`/admission or container startup errors, forwards `127.0.0.1:<port> -> pod:1234`, and deletes the `Job` with `--cascade=background` on exit/`SIGINT` only after verifying `session-owner` matches (supports `--dry-run`, `--s3-direct`, and one-shot `-- <cmd>` mode). |
| [`scripts/ci/test-spark-build-templates.sh`](../../scripts/ci/test-spark-build-templates.sh) | Offline CI check verifying `kubeconform -strict` (Kubernetes `1.36.0`), `compute` `LimitRange` bounds (`64Mi`–`112Gi` memory, `<= 100Gi` ephemeral-storage), `namespace: build-jobs`, `--cascade=background`, non-empty `BUILD_CONTEXT_URL`, zero `pgrep` usage, Burstable QoS, image/GC parity with `spark-builder`, and `--dry-run` rendering. |

Every template enforces three additional safety invariants:

- **Single-writer cache locking:** BuildKit's BoltDB (`/var/mnt/spark-data/buildkit`) and Nix's SQLite store DB (`/var/mnt/spark-data/nix`) corrupt under concurrent writers. Each template sets `podAntiAffinity` on `kubernetes.io/hostname` against both its own `build.home.kelch.io/cache-lock` label across all namespaces and legacy `app.kubernetes.io/name: spark-builder` in `build`.
- **Preserved 3-tier BuildKit GC policy (`#2174`):** Both BuildKit manifests embed the exact [`buildkitd.toml`](../../kubernetes/apps/build/spark-builder/app/buildkitd.toml) rules (`keepDuration = "1440h"` at `150GB`, non-all `150GB`, `all = true` `150GB`) so ThinLTO and Zig cache mounts survive multi-day gaps instead of hitting BuildKit's default 48-hour / 512 MB prune rule.
- **Optional Athena S3 direct cache (`#2191`, live):** Cilium VLAN 25 `storage.home.kelch.io/s3-direct: "true"` CCNPs and eBPF SNAT (`10.32.25.14`/`.15`) are live on both Sparks as of `2027-01-02`. Neither BuildKit template opts in to VLAN 25 by default; pass `--s3-direct` to `spark-buildkit-session.sh` or uncomment `storage.home.kelch.io/s3-direct: "true"` in `buildkit-job-template.yaml` when pushing or pulling remote S3 build caches at `https://s3-storage.home.kelch.io:9000`.

## Using the Interactive BuildKit Session Wrapper

Inspect the rendered manifest offline without touching the cluster:

```sh
scripts/build/spark-buildkit-session.sh --dry-run
```

Kueue and `build-jobs` are live as of `2027-01-02` ([#2195](https://github.com/kelchm/home-lab/pull/2195), [#2214](https://github.com/kelchm/home-lab/pull/2214)). Once cutover from `build/spark-builder-0` is complete, configure a one-time `remote` buildx driver pointing at the forwarded loopback port:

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

Do not retire or suspend `build/spark-builder` until all prerequisites below are satisfied (items 1 and 2 are verified live as of `2027-01-02`; item 3 and `spark-memguard` `--dry-run=false` arming remain in soak):

1. **Batched GLM restart complete (live `2027-01-02`, [#2186](https://github.com/kelchm/home-lab/pull/2186), [#2187](https://github.com/kelchm/home-lab/pull/2187), [#2189](https://github.com/kelchm/home-lab/pull/2189)):** `glm53-native-tp2` is running with `requests.memory: 84Gi` (no `limits.memory`), `priorityClassName: inference-primary`, `podTerminationPolicy: Parallel`, and `MEMGUARD_OOM_SCORE_ADJ: "400"` (`MEMGUARD_OOM_SCORE_STRICT: "1"`); `glimmer15-mia` carries `priorityClassName: inference-secondary`; and Spark-only Talos `OOMConfig` is disabled (`triggerExpression: "false"`) alongside `vm.compaction_proactiveness=0` and XFS `prjquota`.
2. **Kueue, `build-jobs`, and `spark-nvme-scratch` active (live `2027-01-02`, [#2195](https://github.com/kelchm/home-lab/pull/2195), [#2214](https://github.com/kelchm/home-lab/pull/2214), [#2215](https://github.com/kelchm/home-lab/pull/2215)):** Kueue `v0.21.2` (`ClusterQueue/core-general` and `ClusterQueue/spark-residual` Active, `ClusterQueue/spark-exclusive` `stopPolicy: Hold`), `scylladb/local-csi-driver` (`spark-nvme-scratch`), and the dedicated `build-jobs` namespace (`pod-security.kubernetes.io/enforce: privileged`, `kueue.x-k8s.io/managed: "true"`, `build-jobs/LocalQueue/spark`, `512Gi` `spark-nvme-scratch` quota) are active, with `spark-2` quota parked at `0` until Phase 3 Glimmer `0↔1`, keeping `compute` strictly `baseline` PSA and keeping legacy `build/spark-builder-0` outside Kueue.
3. **`build-jobs` submitter RBAC verified and guardrails/MemGuard soak completed (still soaking):** The narrow `build-jobs` allowlist in [`validating-admission-policies.yaml`](../../kubernetes/apps/compute/guardrails/app/validating-admission-policies.yaml) (`compute-pod-guardrails` Rules 5b and 5c, currently in `[Warn, Audit]` soak alongside `compute-job-guardrails`) landed in [#2203](https://github.com/kelchm/home-lab/pull/2203), permitting only the separated `spark-nix` `nix` container's `privileged: true` and the `/var/mnt/spark-data/{buildkit,nix}` `hostPath` mounts; other privileged containers and `hostPath` volumes are flagged during `[Warn, Audit]` soak and rejected once promoted to `Deny`. Because `build-jobs` holds this narrow allowlist alongside `pod-security.kubernetes.io/enforce: privileged`, keep `build-jobs` restricted to trusted submitters before promoting the VAP bindings from `[Warn, Audit]` to `Deny`. In parallel, `spark-memguard` (`0.1.0`, scraped by VictoriaMetrics) is soaking in `--dry-run=true` before `--dry-run=false` arming.

## Step-by-Step Cutover From `spark-builder-0`

Perform cutover only when no `docker buildx` or `nixos-rebuild` job is running on `spark-builder-0`:

1. Verify offline template validation passes on the current revision: `scripts/ci/test-spark-build-templates.sh`.
2. Confirm the remaining cutover checks above are satisfied (prerequisites 1 and 2 are live as of `2027-01-02`; confirm `build-jobs` submitter RBAC and verify no active `buildkit` or `nix` child processes are running inside `build/spark-builder-0`).
3. Suspend or scale `spark-builder` to zero **via Git** (do not rely on a standalone `kubectl scale`, which Flux reconciles back to `replicas: 1` from [`kubernetes/apps/build/spark-builder/ks.yaml`](../../kubernetes/apps/build/spark-builder/ks.yaml)). Commit either `spec.replicas: 0` in [`kubernetes/apps/build/spark-builder/app/statefulset.yaml`](../../kubernetes/apps/build/spark-builder/app/statefulset.yaml) or `spec.suspend: true` in [`kubernetes/apps/build/spark-builder/ks.yaml`](../../kubernetes/apps/build/spark-builder/ks.yaml) (and if suspending `ks.yaml`, scale the suspended StatefulSet to `0` once Flux reports suspended), then wait for full pod deletion so BoltDB and the Nix SQLite DB have zero open writers:

```sh
# After merging spec.replicas: 0 (or suspending ks.yaml in Git and scaling to 0):
kubectl -n build wait --for=delete pod/spark-builder-0 --timeout=120s
```

4. Launch a test BuildKit session with `scripts/build/spark-buildkit-session.sh`, run a warm repeat build against `/var/mnt/spark-data/buildkit`, confirm cache hits and truthful `24Gi` booking in `kubectl describe node k8s-prod-spark-1`, then press Ctrl-C and verify the pod terminates cleanly and returns `24Gi` to Kueue.
5. Submit [`sparks/build/spark-nix-session-template.yaml`](../../sparks/build/spark-nix-session-template.yaml), wait for `Ready`, test `kubectl -n build-jobs exec -i <pod> -- /root/.nix-profile/bin/sshd -i -e -f /etc/builder/sshd_config` against a warm NixOS evaluation, and verify the pod exits cleanly after `IDLE_TIMEOUT_SECONDS`.
6. Verify contention handling by confirming a queued `24Gi` BuildKit session in `build-jobs` waits cleanly (`spec.suspend: true`) while a `28Gi` Ritornel Atlas job holds `spark-residual` on `k8s-prod-spark-1`, then starts immediately when the slot frees.
7. Update `kelchm/dotfiles` (`spark` buildx remote builder and `spark-nix` SSH `ProxyCommand`) and retire `kubernetes/apps/build/spark-builder/` in a separate follow-up PR (`#2131`, `#2139`).

## Rollback

Because `/var/mnt/spark-data/buildkit` and `/var/mnt/spark-data/nix` are preserved in place and `kubernetes/apps/build/spark-builder/` remains in Git during qualification, rolling back requires only stopping active `build-jobs` session Jobs and reverting the Git change to [`kubernetes/apps/build/spark-builder/ks.yaml`](../../kubernetes/apps/build/spark-builder/ks.yaml) (or [`statefulset.yaml`](../../kubernetes/apps/build/spark-builder/app/statefulset.yaml)) so Flux reconciles `build/spark-builder-0` back to `replicas: 1`:

```sh
kubectl -n build-jobs delete job -l app.kubernetes.io/part-of=spark-build --ignore-not-found
# Revert the Git commit that set replicas: 0 or spec.suspend: true on spark-builder, then wait:
kubectl -n build wait --for=condition=Ready pod/spark-builder-0 --timeout=120s
```
