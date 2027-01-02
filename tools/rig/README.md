# rig

`rig` is a stateless, zero-external-database Go CLI that compiles human and AI-agent compute intent into transparent, guardrail-compliant Kubernetes objects for `k8s-prod`. Every command renders or submits standard `batch/v1` `Job` or `v1` `Pod` manifests with zero private state so `kubectl`, Flux, Kueue, and `rig` always see the same cluster truth.

## Design principles

- **Zero private state:** All live state lives in the Kubernetes API (`Nodes`, `Jobs`, `Pods`, and optional Kueue `LocalQueue`/`ClusterQueue`/`Workload` objects).
- **Zero-dependency Go stdlib:** Built cleanly with the Go standard library and a mockable `kubectl` adapter (`internal/runner`) so every verb is 100% unit-testable offline without touching the cluster.
- **Guardrail-compliant by construction:** Enforces every `kubernetes/apps/compute/guardrails/app/` invariant locally before submission: Burstable QoS (`requests.memory >= 64Mi`, `limits.memory <= 112Gi`, never setting `limits.cpu`), explicit `activeDeadlineSeconds`, `ttlSecondsAfterFinished`, allowed PriorityClasses (`compute-interactive`, `workload-default`, `compute-batch`), Kueue queue alignment (`core` default on non-Spark pools, `spark` residual bounds `<= 28Gi` / `<= 16` CPU / `<= 1` GPU with explicit `--queue spark-exclusive` opt-in for larger Spark runs), Spark `nvidia.com/gpu` + `runtimeClassName: nvidia` pairing, Kata microVM isolation on x86 core nodes, Spark NVMe scratch Generic Ephemeral Volumes (`spark-nvme-scratch`), and zero privileged containers or `hostPath` mounts in `compute` (`rig build` defaults to the privileged Kueue-managed `build-jobs` namespace).
- **Dual human and AI-agent ergonomics:** Sends canonical JSON to `kubectl create -f -` on live submission, supports `--dry-run=yaml` (and `--dry-run=json`) to inspect exact rendered Kubernetes manifests, produces deterministic `--json` output, and uses reconnecting event-driven watch waits (`rig wait` / `rig run --wait`) with no sleep polling.

## Commands

| Command | Purpose |
|---|---|
| `rig run [flags] [-- CMD...]` | Compile and submit any arbitrary OCI workload as a `batch/v1` `Job` in `compute` (or `-n <ns>`). Also accepts `-f rig.yaml` for concise 10-line declarative specs. |
| `rig shell [flags] [-- CMD...]` | Start an ephemeral, interactive, TTL-bounded `v1` `Pod` (`restartPolicy: Never`, default `--for 2h`), attach via `kubectl attach -it`, propagate the remote container exit code, and delete the Pod cleanly on exit. |
| `rig build [flags] [-- CMD...]` | Compile and submit a Kueue-queued rootless BuildKit `batch/v1` `Job` in `build-jobs` (`24Gi` Burstable, `compute-interactive`, `queue: spark`, `Unconfined` seccomp/AppArmor, self-contained 3-tier `buildkitd.toml` GC policy matching `#2174`/`#2196`, `build.home.kelch.io/cache-lock: spark-1-buildkit` + legacy `build/spark-builder` pod anti-affinity, `k8s-prod-spark-1` pin and `buildkit-cache-owner` `chown` init container for the Spark `/var/mnt/spark-data/buildkit` hostPath cache or CSI cache with `fsGroup: 1000`, remote Git `--context`, and optional `--registry-secret`). |
| `rig status [-n compute] [--json]` | Display Fleet nodes, `inference` Pods (GLM/Glimmer, counting only Ready Running pods), active `ComputeReservation` leases (tolerating missing CRDs cleanly), Kueue queues, and active/queued compute workloads with exact wait reasons including init containers. |
| `rig models [-n compute] [--json]` | Display live `inference` engine `LeaderWorkerSet`s (`GLM-5.3-Flash`) and model `Deployment`s (`Muse-Glimmer-1.5`) while excluding non-model infrastructure workloads such as `agentgateway`, showing desired/ready pods, target nodes, `priorityClassName`, `MEMGUARD_OOM_SCORE_ADJ` (inline, resolved, or `envFrom:<configmap>`), serving state (`Serving`, `ScaledToZero`, `Draining`, `Degraded`), active occupying `ComputeReservation`s (`Draining`/`VerifyingRelease`/`Active`/`Restoring`), and queued `Pending` leases separately. |
| `rig reserve <create\|list\|release\|wait>` | Manage `compute.home.kelch.io/v1alpha1` `ComputeReservation` leases (`quiet`, `glimmer-off`, `glm-off`, or opt-in `glm-shrink`) with client-side CEL/OpenAPI-aligned validation, create-only submission, `--dry-run`, non-blocking `--cascade=background --wait=false` release (returns immediately while `compute-controller` holds its restoration finalizer), and event-driven `--output-watch-events` waits. |
| `rig logs <job\|pod> [-f] [--since 10m]` | Stream logs from a compute Job or Pod. |
| `rig cancel <job\|pod> [--json]` | Delete a compute Job or Pod cleanly with `--cascade=background`. |
| `rig wait <job> [--timeout 30m] [--json]` | Event-driven streaming watch (with automatic reconnect on watch EOF / `410 Gone`) returning the Job's terminal status, container or init container exit code (`124` on deadline/timeout), and structured JSON summary. |

## Examples

Run a Ritornel Atlas job on a DGX Spark with 12 vCPU, 28 GiB RAM, 200 GiB NVMe scratch, VLAN 25 direct S3 access, interactive priority, and a 6-hour deadline:

```sh
rig run \
  --name atlas-rebuild \
  --image ghcr.io/kelchm/ritornel/atlas:v1 \
  --cpu 12 --mem 28Gi --scratch 200Gi --for 6h \
  --priority interactive --vlan25 --pool spark \
  -- atlas-worker --shard all
```

Run from a declarative `rig.yaml` file (or inspect the compiled Kubernetes YAML with `--dry-run=yaml`):

```yaml
apiVersion: rig/v1
kind: Task
name: atlas-rebuild
image: ghcr.io/kelchm/ritornel/atlas:v1
resources: { cpu: 12, mem: 28Gi, scratch: 200Gi }
timeout: 6h
priority: interactive
network: storage-vlan25
pool: spark
command: [atlas-worker, --shard, all]
```

```sh
rig run -f rig.yaml --dry-run=yaml
```

Start an ephemeral interactive CUDA shell on a Spark (24 GiB RAM, 2-hour deadline, deleted automatically on exit):

```sh
rig shell --gpu 1 --mem 24Gi --for 2h --image ghcr.io/kelchm/cuda-dev:12.8
```

Run a lightweight x86 batch job or Kata microVM sandbox on the core pool (`queue: core`):

```sh
rig run --name nightly-index --image alpine:3.21 --priority batch --pool core -- sh -c "echo ok"
rig run --name untrusted-eval --image python:3.13-slim --kata -- python3 -c "print(42)"
```

Queue a rootless BuildKit build in `build-jobs` on Spark from a remote Git URL (for local `docker buildx` contexts, use `scripts/build/spark-buildkit-session.sh`):

```sh
rig build --name build-demo --context https://github.com/kelchm/home-lab.git#main --tag ghcr.io/kelchm/demo:v1 --registry-secret ghcr-push --push --dry-run=yaml
```

Inspect cluster status, live inference serving state, or wait on a running Job for scripts and AI agents:

```sh
rig status
rig status --json
rig models
rig models --json
rig wait atlas-rebuild --json
```

Preview, create, watch, list, and request non-blocking release of a `ComputeReservation` lease (`rig reserve release` passes `--cascade=background --wait=false` so it returns immediately while `compute-controller` holds its restoration finalizer; follow with `rig reserve wait <name> --for restored` to wait for verified inference restoration):

```sh
rig reserve create --mode glimmer-off --ttl 2h --reason "spark-2 headroom" --dry-run
rig reserve create --mode glm-off --ttl 4h --reason "2-spark exclusive eval" --wait --json
rig reserve list
rig reserve list --json
rig reserve release res-glm-off-20270102-060000-abcd
rig reserve wait res-glm-off-20270102-060000-abcd --for restored --timeout 10m --json
```

## Local verification

```sh
cd tools/rig
go vet ./...
go test -count=1 -v -race ./...
go build -o /tmp/rig ./cmd/rig
/tmp/rig run --name atlas-rebuild --image ghcr.io/kelchm/ritornel/atlas:v1 --cpu 12 --mem 28Gi --scratch 200Gi --for 6h --priority interactive --vlan25 --pool spark --dry-run=yaml | kubeconform -strict -kubernetes-version 1.36.0 -summary
```
