# rig

`rig` is a stateless, zero-external-database Go CLI that compiles human and AI-agent compute intent into transparent, guardrail-compliant Kubernetes objects for `k8s-prod`. Every command renders or submits standard `batch/v1` `Job` or `v1` `Pod` manifests with zero private state so `kubectl`, Flux, Kueue, and `rig` always see the same cluster truth.

## Design principles

- **Zero private state:** All live state lives in the Kubernetes API (`Nodes`, `Jobs`, `Pods`, and optional Kueue `LocalQueue`/`ClusterQueue`/`Workload` objects).
- **Zero-dependency Go stdlib:** Built cleanly with the Go standard library and a mockable `kubectl` adapter (`internal/runner`) so every verb is 100% unit-testable offline without touching the cluster.
- **Guardrail-compliant by construction:** Enforces every `kubernetes/apps/compute/guardrails/app/` invariant locally before submission: Burstable QoS (`requests.memory >= 64Mi`, `limits.memory <= 112Gi`, never setting `limits.cpu`), explicit `activeDeadlineSeconds`, `ttlSecondsAfterFinished`, allowed PriorityClasses (`compute-interactive`, `workload-default`, `compute-batch`), Spark `nvidia.com/gpu` + `runtimeClassName: nvidia` pairing, Kata microVM isolation on x86 core nodes, Spark NVMe scratch Generic Ephemeral Volumes (`spark-nvme-scratch`), and zero privileged containers or `hostPath` mounts.
- **Dual human and AI-agent ergonomics:** Supports `--dry-run=yaml` (and `--dry-run=json`) to inspect exact rendered Kubernetes manifests, deterministic `--json` output, and event-driven watch waits (`rig wait` / `rig run --wait`) with no sleep polling.

## Commands

| Command | Purpose |
|---|---|
| `rig run [flags] [-- CMD...]` | Compile and submit any arbitrary OCI workload as a `batch/v1` `Job` in `compute` (or `-n <ns>`). Also accepts `-f rig.yaml` for concise 10-line declarative specs. |
| `rig shell [flags] [-- CMD...]` | Start an ephemeral, interactive, TTL-bounded `v1` `Pod` (`restartPolicy: Never`, default `--for 2h`), attach via `kubectl attach -it`, and delete the Pod cleanly on exit. |
| `rig build [flags] [-- CMD...]` | Compile and submit a Kueue-queued rootless BuildKit `batch/v1` `Job` (`24Gi` Burstable, `compute-interactive`, `queue: spark`, cache-lock `podAntiAffinity`, `spark-nvme-scratch` cache volume). |
| `rig status [-n compute] [--json]` | Display Fleet nodes, `inference` Pods (GLM/Glimmer), Kueue queues (tolerating missing CRDs cleanly), and active/queued compute workloads with exact wait reasons. |
| `rig logs <job\|pod> [-f] [--since 10m]` | Stream logs from a compute Job or Pod. |
| `rig cancel <job\|pod> [--json]` | Delete a compute Job or Pod cleanly with `--propagation=Background`. |
| `rig wait <job> [--timeout 30m] [--json]` | Event-driven streaming watch returning the Job's terminal status, container exit code (`124` on deadline/timeout), and structured JSON summary. |

## Examples

Run a Ritornel Atlas batch job on a DGX Spark with 12 vCPU, 28 GiB RAM, 200 GiB NVMe scratch, VLAN 25 direct S3 access, and a 6-hour deadline:

```sh
rig run \
  --name atlas-rebuild \
  --image ghcr.io/kelchm/ritornel/atlas:v1 \
  --cpu 12 --mem 28Gi --scratch 200Gi --for 6h \
  --vlan25 --pool spark \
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

Run a lightweight x86 batch job or Kata microVM sandbox on the core pool:

```sh
rig run --name nightly-index --image alpine:3.21 --priority batch --pool core -- sh -c "echo ok"
rig run --name untrusted-eval --image python:3.13-slim --kata -- python3 -c "print(42)"
```

Queue a rootless BuildKit build on Spark with cache-lock anti-affinity:

```sh
rig build --name build-demo --context https://github.com/kelchm/home-lab.git#main --tag ghcr.io/kelchm/demo:v1 --dry-run=yaml
```

Inspect cluster status or wait on a running Job for scripts and AI agents:

```sh
rig status
rig status --json
rig wait atlas-rebuild --json
```

## Local verification

```sh
cd tools/rig
go vet ./...
go test -count=1 -v -race ./...
go build -o /tmp/rig ./cmd/rig
/tmp/rig run --name atlas-rebuild --image ghcr.io/kelchm/ritornel/atlas:v1 --cpu 12 --mem 28Gi --scratch 200Gi --for 6h --vlan25 --pool spark --dry-run=yaml | kubeconform -strict -kubernetes-version 1.36.0 -summary
```
