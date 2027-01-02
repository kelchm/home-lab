# spark-memguard

`spark-memguard` is a small, zero-dependency Go DaemonSet for the NVIDIA DGX Spark (GB10) workers. It senses true unified-memory headroom every 250 ms and sheds lower-priority pods ahead of silent UMA driver wedges and GLM's last-resort self-immolation fuse.

## How it works

1. **Unified-memory sensing:** Reads `/proc/meminfo` (`MemTotal`, `MemAvailable`), sums all per-CPU parked pages from `/proc/zoneinfo` across Linux 6.18 `pagesets` fields including `high_min:` and `high_max:` (`EffectiveAvail = min(MemTotal, MemAvailable + parkedBytes)`), and parses `/proc/pressure/memory` (`some` and `full` PSI).
2. **Local process and cgroup inspection:** Skips full `/proc` and per-pod cgroup walks while `EffectiveAvail >= 16 GiB` so idle ticks stay under 1 ms. Under pressure, maps container PIDs to pod UIDs via `/proc/<pid>/cgroup`, excludes genuine pause sandboxes (`comm == "pause"`, `/pause` cmdline, no GPU FDs, RSS < 32 MiB) and containerd shims, detects active GPU holders via `/proc/<pid>/fd` (`/dev/nvidia0`, `/dev/nvidia-uvm`), computes per-pod host WorkingSet (`memory.current - inactive_file`), and signals via Linux `pidfd_open` + cgroup re-verification + `pidfd_send_signal` to eliminate PID reuse races.
3. **Partition-resilient Pod cache:** Watches local node Pods (`spec.nodeName=<NODE_NAME>`) via the in-cluster Kubernetes API with `timeoutSeconds=300` and a client-side watch body deadline, caching metadata and labels in memory so the 250 ms loop never blocks on the control plane.
4. **Tiered shedding policy:** Never touches `system-node-critical`, `system-cluster-critical`, platform namespaces (`kube-system`, `observability`, `flux-system`, `longhorn-system`, `cert-manager`, `cnpg-system`, `network`), `inference-primary` (`500000`), `inference.model: GLM-5.3-Flash`, any pod in namespace `inference` unless explicitly classified as `inference-secondary`, or itself, and refuses enforcement if a `GLM-5.3-Flash` pod lacks `inference-primary`. Skips non-GPU pods below `256 MiB` WorkingSet. Tier 1 (`--soft-threshold-gib=10`, sustained `1s`) sends `SIGTERM` to pods with priority `< 200000` (`compute-batch: -100`, `workload-default: 0`, `compute-interactive: 50000`) and advances past unresponsive pods after `5s`. Tier 2 (`--hard-threshold-gib=6`, sustained `500ms`) escalates to `SIGKILL`, waits across both tiers for signaled PIDs to exit while resetting sustain timers, and may shed `inference-secondary` (`200000`) once lower-priority pods are gone.
5. **Hardening and observability:** Locks current pages with `mlockall(MCL_CURRENT)` (without `MCL_FUTURE`), pins the guard loop goroutine via `runtime.LockOSThread()` before applying best-effort `SCHED_FIFO`, defaults to `--dry-run=true`, and serves Prometheus `/metrics`, liveness `/healthz` (503 on stale tick > 5s or read error), and readiness `/readyz` (503 until initial Pod cache sync) on `:9464`.

## Local verification

```sh
cd tools/spark-memguard
go test -v -race ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...
```
