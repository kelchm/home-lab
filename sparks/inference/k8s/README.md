# Kubernetes Inference Workloads

Manually applied GPU inference manifests (`LeaderWorkerSet` and `Deployment`) for the DGX Spark workers in `k8s-prod` (namespace `inference`). These live outside `kubernetes/apps/` so Flux never auto-restarts an active inference deployment. External clients reach all served models through the unified `agentgateway` deployment behind `https://ai.home.kelch.io/v1` (`kubernetes/apps/inference/agentgateway/`).

## Chat template ConfigMap (`inference/tensorfold-chat-template`)

Create the ConfigMap directly from the frozen recipe template before launching the `LeaderWorkerSet`:

```bash
kubectl -n inference create configmap tensorfold-chat-template \
  --from-file=chat_template.jinja=sparks/inference/k8s/chat_template.jinja \
  --dry-run=client -o yaml | kubectl apply -f -
```

## API keys Secret (`inference/tensorfold-api-keys`)

TensorFold's `--api-key-file` accepts one scoped entry per line (`label[inference|read|inference,read|admin]: <key>`), using `Authorization: Bearer <key>` or `x-api-key: <key>`. Include a read-only `vmagent[read]: <token>` line in `keys.txt` and pass the same raw token in `vmagent-token` so `PodMonitor/spark-inference` scrapes `/metrics` without `--metrics-open` (which would also un-gate `/v1/metrics` and `/v1/load`).

Pipe the generated Secret directly through `sops` (never writing plaintext keys into the repository tree):

```bash
kubectl -n inference create secret generic tensorfold-api-keys \
  --from-file=keys=/path/to/keys.txt \
  --from-file=vmagent-token=/path/to/vmagent-token.txt \
  --dry-run=client -o yaml \
  | sops --filename-override kubernetes/apps/inference/ingress/app/secret-api-keys.sops.yaml --encrypt /dev/stdin \
  > kubernetes/apps/inference/ingress/app/secret-api-keys.sops.yaml
```

When committing the encrypted `secret-api-keys.sops.yaml`, uncomment both `./secret-api-keys.sops.yaml` and `./podmonitor.yaml` together in [kustomization.yaml](../../../kubernetes/apps/inference/ingress/app/kustomization.yaml); if applying `Secret/tensorfold-api-keys` out-of-band without committing that file, uncomment only `./podmonitor.yaml` so Kustomize does not reference a missing file. Rank 0 mounts `keys` via `subPath: keys` with `defaultMode: 0400` so TensorFold's `O_NOFOLLOW` and mode check pass; key rotation on TensorFold itself requires restarting the `LeaderWorkerSet` until symlink-safe `SIGHUP` reload is added in `kelchm/spark-inference`.

External client keys (`PI_KEY`, `HERMES_KEY`, `ADMIN_KEY`) are enforced at `agentgateway` from `kubernetes/apps/inference/agentgateway/app/secret.sops.yaml` (accepting both `Authorization: Bearer` and `x-api-key`, with Reloader rolling `agentgateway` automatically on Secret updates). Rotating `HERMES_KEY` or `ADMIN_KEY` only requires updating `agentgateway/app/secret.sops.yaml` (and `/srv/hermes/.env` for Hermes). Note that `TENSORFOLD_UPSTREAM_KEY` in `agentgateway/app/secret.sops.yaml` currently reuses the `pi[inference]` key from `tensorfold-api-keys` so no LWS restart was required for gateway cutover: rotating Pi's external client key only requires updating `PI_KEY` in `agentgateway/app/secret.sops.yaml` (plus Pi clients), whereas revoking or changing the underlying `pi[inference]` entry in `tensorfold-api-keys` must update `TENSORFOLD_UPSTREAM_KEY` in `agentgateway/app/secret.sops.yaml` in step with restarting the TensorFold `LeaderWorkerSet` (or add a dedicated gateway entry to `tensorfold-api-keys` first).

## Launch and clean stop

Stage the pinned Hugging Face snapshots (`f286c77acef9b5bfe7db601b137a4c496afd6bd8` for `Mia-AiLab/GLM-5.3-Flash-EXL3-2.5bpw` and `bf582e4eacc1810f76656d1811693ff6c6737d2a` for `incoai/GLM-5.3-Flash-DFlash2`) under `/var/mnt/spark-data/huggingface/` on both Sparks (mounted read-only; `glm53-mia-2026.12.18` runs with `GLM_LEARN_ENABLED=0` and leaves any prior `/var/mnt/spark-data/learn` data untouched; `/var/mnt/spark-data/tf-home` persists `HOME` on each node so checkpoint digest caches survive pod restarts and cut cold boot time from ~36.6 s to ~27 s), confirm `/sys/class/net/<if>/device/infiniband` still maps `enP2p1s0f0np0` -> `mlx5_2` and `enp1s0f0np0` -> `mlx5_0` on each node to match `TF_ROCE_HCA`, then apply:

```bash
kubectl apply -f sparks/inference/k8s/glm53-native-tp2.yaml
```

Wait for both ranks to pass `/usr/local/bin/tensorfold-health` (a single `ERROR: init 250 result=11` line at rank startup is benign in a pod). With `--api-key-file` enabled, unauthenticated `/health` returns only `{"status": "ok"}` without memory or model fields, so read device memory from `tensorfold:device_memory_bytes` on `/metrics`. Verify `/metrics` returns `401` unauthenticated, `403` with an inference-only key, and `200` with the `vmagent[read]` token, and verify `https://ai.home.kelch.io/v1/models` with a client key.

Record any change to the served image, weights, flags, or Spark host configuration that affects serving in the [serving log](../deployments/README.md) in the same PR.

To stop cleanly, wait until requests are idle and delete the manifest. The baked `/usr/local/bin/tensorfold-entrypoint` supervisor holds rank 1 up for `RANK1_FLUSH_GRACE_SECONDS` (`60s`) on concurrent `SIGTERM` so rank 0 can drain in-flight requests cleanly (and flush pending `--learn-conversations` imprints on profiles where `GLM_LEARN_ENABLED=1`; `glm53-mia-2026.12.18` runs with `GLM_LEARN_ENABLED=0` and writes nothing to `/var/lib/tensorfold/learn`) and exit `0` within `terminationGracePeriodSeconds: 120`:

```bash
kubectl delete -f sparks/inference/k8s/glm53-native-tp2.yaml
```

Before relaunching, confirm rank 0 logged `shutting down (SIGTERM)` and `shutting down: drained`, and verify both pods have terminated and both GPUs are idle.

## Co-resident `Muse-Glimmer-1.5` (`sparks/inference/k8s/glimmer15-llamacpp.yaml`)

`glimmer15-llamacpp.yaml` runs `meta-models/Muse-Glimmer-1.5-30B-GGUF` (`Q4_K` + DFlash-2 draft + `mmproj` ViT-G/14) on `k8s-prod-spark-2` alongside GLM rank 1 via `nvidia-device-plugin` GPU time-slicing (`replicas: 2`). Stage snapshot `916bf4e6737f6e99751310a7d4c569f21da516aa` under `/var/mnt/spark-data/huggingface/` on `k8s-prod-spark-2` and verify Flux has reconciled `Secret/glimmer-api-keys`, `Service/glimmer`, and `CiliumNetworkPolicy/glimmer` before applying:

```bash
kubectl apply -f sparks/inference/k8s/glimmer15-llamacpp.yaml
```

The pod runs `ghcr.io/ggml-org/llama.cpp:server-cuda13-b13499` (native `sm_121a-real`, `524,288`-token unified `Q8_0` KV, `--sleep-idle-seconds 300`, persistent `/var/mnt/spark-data/llamacpp-cuda13-cache`) in `BestEffort` QoS with a `wait-for-memory` init container (holding launch until `MemAvailable >= 34 GiB` so a shed restart never reloads back into memory pressure) and a `6.0 GiB` / `2.0 s` userspace `MemGuard` wrapper so it sheds cleanly in `<1 s` ahead of Burstable GLM's `2.5 GiB` / `4.0 s` guard. On idle, `--sleep-idle-seconds 300` unloads weights and KV back to `~35–37 GiB` free on `spark-2` and wakes on the next request in `~4.9 s`. `Service/glimmer` is internal-only; `agentgateway` routes `model: Muse-Glimmer-1.5` to it using `GLIMMER_UPSTREAM_KEY` from `Secret/agentgateway-secrets` (`kubernetes/apps/inference/agentgateway/app/secret.sops.yaml`), paired with the matching entry in `Secret/glimmer-api-keys` (`keys` also includes the shared `vmagent-token` from `Secret/tensorfold-api-keys` so `PodMonitor/spark-inference` scrapes `/metrics` on `:8888`).

To stop cleanly:

```bash
kubectl delete -f sparks/inference/k8s/glimmer15-llamacpp.yaml
```

## Co-residency guardrails

`glm53-native-tp2.yaml` bounds GLM's startup CUDA pool with `TENSORFOLD_CUDA_MEMORY_LIMIT_GB: "78"` and `TENSORFOLD_MEMORY_RESERVE_GIB: "8"` (`PARALLEL: "10"`, `TF_KV_SHARE: "24"`, `PROMPT_CACHE_GIB: "6"`) so both ranks admit the same `~16.0 GiB` (`2.46M`-token, `2×` 1M-window) KV pool regardless of restart order behind a co-resident workload on `k8s-prod-spark-2`, leaving `~39–40 GiB` free per Spark when GLM runs solo. GLM pods run in `Burstable` QoS (`requests.memory: 8Gi`, `MEMGUARD_OOM_SCORE_ADJ: "950"`, `MEMGUARD_FLOOR_GIB: "2.5"`, 4 s sustain); any secondary GPU pod sharing a time-sliced Spark GPU should run `BestEffort` (`oom_score_adj: 1000`) with a higher, faster-reacting memory guard (e.g., `6.0 GiB` floor, 2 s sustain) so it sheds before GLM's `LeaderWorkerSet` restarts or `NodeMemoryAvailableLow` (`2 GiB`) fires.
