# spark-memguard

`spark-memguard` is a small, zero-dependency Go DaemonSet for the NVIDIA DGX Spark (GB10) workers. It senses true unified-memory headroom every 250 ms and sheds lower-priority pods ahead of silent UMA driver wedges and GLM's last-resort self-immolation fuse.

## How it works

1. **Unified-memory sensing:** Reads `/proc/meminfo` (`MemTotal`, `MemAvailable`), sums per-CPU parked pages from `/proc/zoneinfo` (`EffectiveAvail = min(MemTotal, MemAvailable + parkedBytes)`), and parses `/proc/pressure/memory` (`some` and `full` PSI).
2. **Local process and cgroup inspection:** Maps container PIDs to pod UIDs via `/proc/<pid>/cgroup`, excludes pause sandboxes and containerd shims (preventing orphaned shims), detects active GPU holders via `/proc/<pid>/fd` (`/dev/nvidia0`, `/dev/nvidia-uvm`) without spawning `nvidia-smi`, and computes per-pod host WorkingSet (`memory.current - inactive_file`).
3. **Partition-resilient Pod cache:** Watches local node Pods (`spec.nodeName=<NODE_NAME>`) via the in-cluster Kubernetes API and caches metadata in memory so the 250 ms hot loop never blocks on the control plane.
4. **Tiered shedding policy:** Never touches `system-node-critical`, `system-cluster-critical`, `kube-system`, `inference-primary` (GLM), or itself. Tier 1 (`--soft-threshold-gib=10`, sustained `1s`) sends `SIGTERM` to lowest-priority non-inference pods (`priority < 200000`). Tier 2 (`--hard-threshold-gib=6`, sustained `500ms`) escalates to `SIGKILL` and may shed `inference-secondary` once lower-priority pods are gone. Within the same priority tier, active GPU holders rank first when `EffectiveAvail` drops faster than `kubepods` WorkingSet rises, followed by largest WorkingSet and newest pod.
5. **Safe staging:** Defaults to `--dry-run=true`, logging structured `WOULD_SHED` JSON decisions and exporting Prometheus metrics on `:9464/metrics` and `:9464/healthz` without sending any signal.

## Local verification

```sh
cd tools/spark-memguard
go test -v -race ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...
```
