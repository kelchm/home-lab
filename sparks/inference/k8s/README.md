# Kubernetes Inference Workloads

Manually applied `LeaderWorkerSet` manifests for the DGX Spark GPU workers in `k8s-prod` (namespace `inference`). These live outside `kubernetes/apps/` so Flux never auto-restarts an active inference deployment.

## API keys Secret (`inference/tensorfold-api-keys`)

TensorFold's `--api-key-file` accepts one API key per line (`Authorization: Bearer <key>` or `x-api-key: <key>`). Pipe the generated Secret directly through `sops` (never writing plaintext keys into the repository tree) before launching a `LeaderWorkerSet`:

```bash
kubectl -n inference create secret generic tensorfold-api-keys \
  --from-file=keys=/path/to/keys.txt \
  --dry-run=client -o yaml \
  | sops --filename-override kubernetes/apps/inference/ingress/app/secret-api-keys.sops.yaml --encrypt /dev/stdin \
  > kubernetes/apps/inference/ingress/app/secret-api-keys.sops.yaml
```

Add `secret-api-keys.sops.yaml` to `kubernetes/apps/inference/ingress/app/kustomization.yaml` once encrypted, or apply it out-of-band during bring-up.

## Launch and clean stop

Start the 2-rank GLM-5.3-Flash group (after staging model weights on `/var/mnt/spark-data/models/` on both Sparks; add `--chat-template` if using a custom template outside the model directory):

```bash
kubectl apply -f sparks/inference/k8s/glm53-native-tp2.yaml
```

Wait for rank 0 to become Ready, then verify `https://ai.home.kelch.io/v1/models` with a client key.

To stop cleanly while preserving `--learn-conversations` disk state, wait until requests are idle and delete the `LeaderWorkerSet` so rank 0 receives `SIGTERM` first while rank 1 ignores `SIGTERM` until rank 0 completes the flush and tears down the peer channel (rank 1 is force-killed only if it exceeds the 120 s `terminationGracePeriodSeconds`):

```bash
kubectl delete -f sparks/inference/k8s/glm53-native-tp2.yaml
```

Before relaunching, confirm rank 0 logged `shutting down (SIGTERM)` and `shutting down: drained`, and verify both pods have terminated and both GPUs are idle.
