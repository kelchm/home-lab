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

### Per-machine Pi keys

Each machine running Pi has its own gateway key, identified in metrics as `client="pi-<host>"`. The key is created on that machine and stored only in its `~/.pi/agent/auth.json`; if it is lost, create a new one. [configmap.yaml](../../../kubernetes/apps/inference/agentgateway/app/configmap.yaml) holds only the SHA-256 hash, which is safe to publish because the keys are long random values; never commit the hash of a chosen password.

- **Add or rotate:** on the machine, create a key with `openssl rand -hex 32`. Save it in `auth.json` as `"spark": { "type": "api_key", "key": "<key>" }`, and put its hash in the machine's `keyHash: sha256:<hex>` entry. `printf %s "$KEY" | shasum -a 256 | cut -d ' ' -f 1` prints only the hex part. To rotate without an outage, add the new entry beside the old one and delete the old one after the machine has switched.
- **Revoke:** delete the machine's entry. Each gateway replica reloads its mounted ConfigMap without a restart, once Flux applies the change and the kubelet syncs the volume. The replicas reload separately, so one HTTP 401 does not prove the key is revoked: port-forward to each `agentgateway` pod on 8080 and confirm that the old key gets 401 from `/v1/models` on every one.

`PI_KEY` is the older shared key and stays only until every machine has switched. TensorFold also accepts that same value directly as `pi[inference]`, so removing `PI_KEY` from the gateway does not fully revoke it; rotate the TensorFold entry and `TENSORFOLD_UPSTREAM_KEY` as described above.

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

## Co-resident `Muse-Glimmer-1.5` (`sparks/inference/k8s/glimmer15-mia.yaml`)

`glimmer15-mia.yaml` runs `meta-models/Muse-Glimmer-1.5-30B-NVFP4` + `W4A16_NVFP4` DFlash-2 (`kelchm/spark-inference` release `glimmer15-mia-2026.12.21`) via native Zig TensorFold on `k8s-prod-spark-2` alongside GLM rank 1 via `nvidia-device-plugin` GPU time-slicing (`replicas: 2`). Stage snapshots `10be8b0abc62ea899ac715f7d9ad29517b203604` (`Muse-Glimmer-1.5-30B-NVFP4`) and `29586efd3008f8df8f0c6fd573ec283e3cd85e43` (`Muse-Glimmer-1.5-30B-NVFP4-assistant`) under `/var/mnt/spark-data/huggingface/` on `k8s-prod-spark-2` and verify Flux has reconciled `Secret/glimmer-api-keys` (with `keys-tensorfold`), `Service/glimmer`, and `CiliumNetworkPolicy/glimmer` before cutting over. Because `k8s-prod-spark-2` exposes two GPU slots total (one held by GLM rank 1) and `glimmer15-llamacpp`'s broader selector (`app.kubernetes.io/name: glimmer`, `inference.model: Muse-Glimmer-1.5`) also matches `glimmer15-mia` pods, always delete the previous Glimmer Deployment before applying the other (~15 s swap window):

```bash
kubectl delete -f sparks/inference/k8s/glimmer15-llamacpp.yaml --ignore-not-found
kubectl apply -f sparks/inference/k8s/glimmer15-mia.yaml
```

The pod runs `ghcr.io/kelchm/spark-inference/glimmer15-mia` (`524,288`-token window, `PARALLEL=2`, `824K`-token per-32 dynamic FP8 E4M3 paged KV via baked `TF_MG_KV_FP8=1` with `KV_CACHE=bf16`, `PROMPT_CACHE_GIB=2`, `IDLE_UNLOAD=300`, `TENSORFOLD_CUDA_MEMORY_LIMIT_GB=29`, `TENSORFOLD_MEMORY_RESERVE_GIB=8`, NVMe `HOME` under `/var/mnt/spark-data/tf-home-glimmer`) in `BestEffort` QoS with a `wait-for-memory` init container (holding launch until `MemAvailable >= 34 GiB`) and baked `MemGuard` (`6.0 GiB` / `2.0 s` sustain, `2 s` `SIGTERM`→`SIGKILL` grace, clean `SIGTERM` exit in `~1.31 s` ahead of Burstable GLM's `2.5 GiB` / `4.0 s` guard). On idle, `IDLE_UNLOAD=300` unloads weights and KV back to `~39.6 GiB` free on `spark-2` and wakes on the next request in `~12.8 s`; `tensorfold-health` confirms sleeping `/health` `503` responses via authenticated `/v1/load` (`parked: true`) + `/v1/models` (`200`) using `Secret/tensorfold-api-keys:vmagent-token` without waking the engine. `Service/glimmer` is internal-only; `agentgateway` routes `model: Muse-Glimmer-1.5` (OpenAI completions and Anthropic messages) to it using `GLIMMER_UPSTREAM_KEY` from `Secret/agentgateway-secrets` (`kubernetes/apps/inference/agentgateway/app/secret.sops.yaml`), paired with the `agentgateway[inference]` entry in `Secret/glimmer-api-keys:keys-tensorfold` (`keys-tensorfold` also includes `vmagent[read]` so `PodMonitor/spark-inference` scrapes `/metrics` on `:8888`, mounted via `subPath` with `defaultMode: 0400` for TensorFold's `O_NOFOLLOW` check).

To stop cleanly (or roll back to `llama.cpp`, delete `glimmer15-mia.yaml` first and then apply `glimmer15-llamacpp.yaml`):

```bash
kubectl delete -f sparks/inference/k8s/glimmer15-mia.yaml
```

The prior `llama.cpp` GGUF manifest ([glimmer15-llamacpp.yaml](glimmer15-llamacpp.yaml), using `Secret/glimmer-api-keys:keys`) is retained as an offline rollback option if a workload requires constrained decoding (`tool_choice: "required"` or `response_format: json_schema`).

## Co-residency guardrails

`glm53-native-tp2.yaml` bounds GLM's startup CUDA pool with `TENSORFOLD_CUDA_MEMORY_LIMIT_GB: "78"` and `TENSORFOLD_MEMORY_RESERVE_GIB: "8"` (`PARALLEL: "10"`, `TF_KV_SHARE: "24"`, `PROMPT_CACHE_GIB: "6"`) so both ranks admit the same `~16.0 GiB` (`2.46M`-token, `2×` 1M-window) KV pool regardless of restart order behind a co-resident workload on `k8s-prod-spark-2`, leaving `~39–40 GiB` free per Spark when GLM runs solo. GLM pods run in `Burstable` QoS (`requests.memory: 8Gi`, `MEMGUARD_OOM_SCORE_ADJ: "950"`, `MEMGUARD_FLOOR_GIB: "2.5"`, 4 s sustain); any secondary GPU pod sharing a time-sliced Spark GPU should run `BestEffort` (`oom_score_adj: 1000`) with a higher, faster-reacting memory guard (e.g., `6.0 GiB` floor, 2 s sustain) so it sheds before GLM's `LeaderWorkerSet` restarts or `NodeMemoryAvailableLow` (`2 GiB`) fires.
