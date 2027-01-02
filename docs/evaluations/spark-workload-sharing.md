# Sharing the DGX Sparks between workloads

Evaluated 2026-12-28 (updated 2027-01-01 to preserve supporting measurements from the original research worktree and cross-link the 2026-12-31 gateway and residency evaluations). **Status: evaluation and reference; scheduling prototype not deployed.** Scheduling behaviour was tested on a local cluster of fake Sparks; claims requiring real hardware are marked.

## Recommendation

Let the ordinary Kubernetes scheduler be the arbiter, with honest numbers, and put one small command in front of it—optionally backed by opt-in Kueue for batch jobs and builds while keeping inference outside Kueue.

1. **Every workload books its real peak memory, GPU memory included.** Today GLM books 8 GiB per Spark and holds about 82, so the scheduler admits work that does not fit.
2. **Every promise is a pod that ends by itself.** Borrowing a Spark, marking it busy and moving GLM are each a small Job with a deadline. A laptop that dies mid-way leaves nothing to clean up.
3. **GPU time is managed separately from memory.** Batch GPU work should give way whenever GLM is answering. In simulation this mattered more than the choice of memory scheme.

## What people want from the Sparks

Metrics alone mislead here, because work that sharing prevented leaves no trace. Threads, issues and run logs showed 28 kinds of workload, of which 6 run without trouble today. At least 30 incidents needed someone to wait, stop something or move work elsewhere.

| Need | Evidence |
|---|---|
| Build, then test on the GPU, without babysitting | A TensorFold change takes 3–5 builds and then a GPU session on spark-1. They run in series because together they do not fit |
| See who is using a Spark, across projects | Agents coordinate through a folder on one Mac. A forgotten container once held 55.6 GiB for about four days |
| Borrow a Spark for a while, with automatic return | The main model has been displaced 14 times, by hand |
| Benchmarks nobody disturbs | GLM traffic spoiled two runs. In simulation, about one GPU session in eight is disturbed under every policy |
| Fill idle time with batch work | GLM was answering 3.5% of the time from 2026-12-19 to 2026-12-28, a holiday period |

## Prototype explored

`spark` was prototyped as one Python file of about 200 lines that creates Kubernetes Jobs.

| Command | What it does |
|---|---|
| `spark status` | Shows who is on each Spark, until when, and what each waiting job is waiting for |
| `spark busy spark-1 --for 45m --why "..."` | Reserves quiet. Waits for current work or refuses; only lower-priority background work steps aside |
| `spark run --gib 21 --for 1h -- IMAGE CMD` | Queues a GPU job with an honest booking and a time limit |
| `spark build -- docker buildx build ...` | Starts a throwaway builder on a kept cache, with its own memory limit |
| `spark check spark-1 --from ... --to ...` | Reports from existing metrics whether a window was quiet |

`busy` and `run` accept `--glm keep`, `off` or `shrink`.

**How the busy mark works.** It is a tiny pod with a rule: do not share this Spark with anything noisy. The scheduler applies such rules in both directions, so builds, experiments and unlabelled pods stay out until it ends. The same kind of rule allows only one builder per cache.

**How GLM moves.** GLM needs the only InfiniBand slot on spark-1. A tiny higher-priority pod takes that slot, so GLM leaves both Sparks and returns when the pod ends. With `shrink`, a standby one-Spark GLM is allowed to run on spark-2 meanwhile. Priorities alone bring back the two-Spark GLM.

### Tested on fake Sparks

Kubernetes 1.36.4 with the production scheduler version, 1.36.8, the real LeaderWorkerSet controller, and stand-ins for the models with their clocks sped up ten times.

| Scenario | Result |
|---|---|
| Mark a Spark in use | Waits, says for what, and evicts nothing. `--no-wait` refuses and names the occupant |
| New pod, build or batch run during a mark | All stay out; the mark's own job runs |
| 16 marks competing for one or both Sparks | No overlap and no deadlock |
| Borrow spark-1 while GLM shrinks | A 100 GiB job gets spark-1; GLM returns to both Sparks unaided |
| The command is killed after marking | GLM still returns on time |
| The build client is killed mid-build | The builder and its booking are gone in about 2 s; the next build still hits the cache |
| A Spark reboots during a mark | GLM and Glimmer return. The mark is lost |
| A steady stream of small jobs | Kept a waiting mark out until `spark` learned to let waiting marks go first. Pods created without `spark` can still do this |

### Known gaps

- **GLM requests still disturb a benchmark** with `--glm keep`. `spark check` reports it afterwards. Pausing GLM while it stays loaded needs gateway and engine coordination; see [inference-handoff.md](inference-handoff.md) for why blanket gateway retries are unsafe and how clients behave on interruptions.
- **`docker buildx` was not exercised** against the throwaway builder, only BuildKit's own client. Production's rootless setup and NixOS builds were not covered in the initial prototype.
- **A two-Spark job that needs InfiniBand** must take the slot itself, which `spark run` could not do yet.
- **Kubernetes 1.36.0–1.36.5 would break the busy mark.** Their scheduler ignores "every namespace except" rules. The bug was observed on 1.36.4 and is in the source of every earlier 1.36 release checked. It is fixed from 1.36.6 (cluster runs 1.36.8).

## Settings underneath it

| Setting | Value | Why |
|---|---|---|
| Kubelet memory reserve, each Spark | 13 GiB | Leaves 112 GiB to book. At 117, a full Spark trips GLM's own memory guard |
| GLM request, each Spark | 76 GiB (with CUDA limit cut 78 → 70 GiB, untested) or 84 GiB (keeping 78 GiB) | Live conversations peaked at 1.09M of 2.46M tokens. Fewer cached ones are kept if trimmed |
| GLM `MEMGUARD_OOM_SCORE_ADJ` | 400, from 950 | Otherwise the kernel kills GLM before the work around it; must sit at or above kubelet's Burstable baseline (~394 at 76 GiB) |
| GLM `placementPolicy` (`ExclusiveTopology`) | A label both Sparks share | Holds rank 1 back when rank 0 is unscheduled so rank 1 does not strand on spark-2 (replaces the deprecated `exclusive-topology` annotation in LWS v1.1.0) |
| GLM `podTerminationPolicy` | `Parallel` | By default GLM took 124 s to leave in 2 of 16 tries; with this, about 4 s in all 16. Immutable, so GLM must be deleted and re-created |
| GLM toleration for an unreachable node | Longer than the default 5 minutes (no `tolerationSeconds`) | A long control-plane outage could otherwise evict a healthy GLM |
| Admission policy | Refuses Spark pods with no memory request, and jobs with no deadline | Stops mistakes, not deliberate or careless under-booking |
| Talos `OOMConfig` | Disabled on Sparks (`triggerExpression: "false"`, `sampleInterval: 10m`) | Talos CEL sees only host cgroup memory (`{memory_max, memory_current, memory_peak, path, class}`) and misses `PriorityClass`, `oom_score_adj`, and GB10 `cudaMalloc` (driver 580/595 omits `__GFP_ACCOUNT`); unified-memory shedding is shifting toward `PriorityClass`, `spark-memguard` (staged in sibling PR #2192, dry-run soak first), and admission guardrails (staged in sibling PR #2193, warn soak first), while GLM's in-process MemGuard and kernel `oom_score_adj` fallback remain the active interim safeguards (arbitrary unvetted GPU co-residency stays gated until `spark-memguard` is armed) |

## Additional measurements and configuration details

These findings from the supporting research reports underpin the immediate Phase 0 cluster fixes:

- **BuildKit cache-mount pruning:** BuildKit v0.35.2's first default GC rule prunes `type==source.local`, `type==exec.cachemount`, and `type==source.git.checkout` records unused for 48 hours down to 512 MB regardless of worker `maxUsedSpace`. Explicit `[[worker.oci.gcpolicy]]` rules are required to keep Talos ThinLTO and Zig build caches warm across multi-day gaps.
- **Measured build memory peaks and OOM kills:** The 47 OOM events observed on `spark-1` over 12 days came from `spark-builder` hitting its own 24 GiB cgroup cap (with a single `zig` link measured at 23.1 GiB alongside container overhead), with GLM unaffected. Setting `max-parallelism = 1` serializes steps across builds but does not prevent a single build from exceeding 24 GiB.
- **Talos v1.14.8 userspace OOM ranking simulation and decision update:** Replaying Talos v1.14.8's `internal/app/machined/pkg/controllers/runtime/internal/oom` code against Spark pod layouts showed default victim order on `spark-1` is `node-exporter → GLM → Cilium → nvidia-device-plugin`, and adding memory limits to GLM/builder/experiments pushes the default killer onto `node-exporter → Cilium → nvidia-device-plugin`. An earlier custom `OOMConfig` tried to work around this by skipping `< 512 MiB` pods, exempting `memory_max >= 64/80 GiB` as a proxy marker for GLM, and scoring remaining cgroups by QoS class × `memory_current`, but that approach was superseded: Talos `OOMConfig` CEL exposes only `{memory_max, memory_current, memory_peak, path, class}` and is blind to Kubernetes `PriorityClass`, `oom_score_adj`, and GB10 `cudaMalloc` (NVIDIA driver 580/595 omits `__GFP_ACCOUNT`), so a runaway GPU pod holding `< 512 MiB` host RSS + 45 GiB `cudaMalloc` would score `0.0`, while a synthetic `limits.memory` marker on GLM both breaks under cold-digest page cache and will break GLM once NVIDIA driver R615+/R620 adds `__GFP_ACCOUNT`; out-of-band `cgroup.kill` can also orphan `containerd-shim-runc-v2` (`siderolabs/talos#13622`). Instead, Spark workers cleanly disable Talos userspace OOM (`triggerExpression: "false"`, `sampleInterval: 10m`, while x86 control-plane nodes keep Talos default `OOMConfig`) and drop `limits.memory` on GLM, targeting unified-memory shedding through honest requests, `PriorityClass`, a `MemAvailable`/PriorityClass-aware `spark-memguard` DaemonSet (staged in sibling PR #2192 to qualify in dry-run soak before arming), Kubernetes admission guardrails (staged in sibling PR #2193 to qualify in warn soak first), and Linux kernel `oom_score_adj` fallback until NVIDIA R620 `__GFP_ACCOUNT` lands. During the interim before `spark-memguard` and admission guardrails activate, GLM's in-process MemGuard and the kernel `oom_score_adj` fallback remain the active safeguards, so arbitrary unvetted GPU co-residency stays gated until `spark-memguard` is armed.
- **Planned batched GLM restart checklist:** Wait until Spark-only `OOMConfig` (`triggerExpression: "false"`) is applied live on both Sparks, then batch into one planned GLM maintenance window: (1) honest memory request (`84Gi` at `78` CUDA cap, or `76Gi` after qualifying `TENSORFOLD_CUDA_MEMORY_LIMIT_GB: "70"`), (2) drop `limits.memory` on GLM (disabling Talos `OOMConfig` removes the need for a `memory_max` marker and avoids both cold-digest page-cache capping and breakage once NVIDIA driver R615+/R620 adds `__GFP_ACCOUNT`), (3) `MEMGUARD_OOM_SCORE_ADJ: "400"`, (4) `node.kubernetes.io/unreachable` and `node.kubernetes.io/not-ready` `NoExecute` tolerations without `tolerationSeconds`, (5) `spec.placementPolicy` (`ExclusiveTopology` on a shared Spark label, replacing the deprecated `exclusive-topology` annotation in LWS v1.1.0) + `podTerminationPolicy: Parallel` (immutable; delete and recreate the `LeaderWorkerSet`), and (6) keep the 60 s `RANK1_FLUSH_GRACE_SECONDS` hold for rank-0 in-flight request drain under `Parallel` termination.

## Layers that need the real hardware

| Layer | State | Question for the hardware |
|---|---|---|
| **Short GPU turns for batch jobs** | Works against a fake driver | Does the firmware honour them? Predicted GLM slowdown 1.2–1.35x, from about 2.1x today |
| **Batch jobs leave the GPU while GLM is busy** | Works against a fake driver | Does a paused CUDA job resume? The simulator ranks this unknown first |
| **A GPU memory cap per job** | 29 of 29 cases against a stub library | Does the real CUDA library behave the same way? |
| **One guard per Spark** | 7 of 7 scenarios with ordinary memory | Can it read GPU memory quickly enough? |
| **One-Spark GLM** | Dry run only | Does it keep about 10 GiB free for hours? |
| **Pod memory limits that cover CUDA** | Two-line change to the current driver, tested in an emulated kernel | Does it hold on a GB10? It needs a custom Talos image |

Until the first two are proven, avoid GPU jobs on both Sparks at once. A model predicts that would slow GLM about 3x, because its halves run in step.

## Order of work

1. **When spark-1 is free:** test GPU turns (about 3 minutes) and the memory cap (about 10). Both run beside GLM.
2. **One evening with GLM interrupted:** pause and resume a CUDA job, move GLM away and back, then try GLM on one Spark.
3. **One GLM restart:** apply the settings above after Spark-only `OOMConfig` (`triggerExpression: "false"`) is applied live on both Sparks, with any admission policy warning first.
4. **Adopt shared queueing and visibility:** see [inference-handoff.md](inference-handoff.md) and [tensorfold-residency.md](tensorfold-residency.md) for subsequent gateway and engine residency findings.
5. **Add the layers that passed.** Run any node guard in report-only mode before arming it.

## Options considered

| Option | Verdict |
|---|---|
| A permanent scheduling service | Not needed for basic single-stage queueing; reconsider for multi-stage workflows, reservations or coordinated model drain/wake |
| Unloading GLM when idle | Later. Two-rank CUDA idle unload is currently refused upstream; see [tensorfold-residency.md](tensorfold-residency.md) |
| Kueue managing everything | No. It moves GLM as a unit, but GLM stayed away while Kueue's controller was down |
| Kueue for jobs only, models outside it | Promising, and the preferred way to add a real queue (order, priorities, pause) or a third machine. On fake nodes, models restarted normally with its controller down. A queued job can't displace Glimmer by itself |
| Memory tokens | No. They can't be resized, and they ignore ordinary memory requests |
| Slurm, Nomad, Run:ai, KAI, Volcano | No. Too heavy for two nodes or a poor fit for GB10 |
| MPS, HAMi, MIG | No. MPS spreads one client's GPU fault to the others, HAMi's compute limits barely worked on GB10, and owners report MIG is unsupported |
| Long-lived builder | Replace heavy builds with disposable builders on a kept cache when queueing lands; Nix can stay long-lived and small |
| GLM permanently on one Spark | No. It ranked last in simulation |
| A third Spark | Not yet. Most conflicts are about coordination. It would help only if private two-Spark GLM and full-Spark experiments must overlap often |

## Confidence

- **Tested on fake Sparks:** eviction order, GLM leaving and returning, busy marks and throwaway builders.
- **Checked by exhaustive model:** with honest jobs, the underlying rules never exhaust memory, deadlock or strand GLM, through crashes, reboots and API outages. The prototype does not implement all of them: it has no node guard and no free-memory check before a job starts.
- **Simulated:** the value of each layer. Trust the order, not the sizes.
- **Unknown until measured:** everything in the hardware table, and how quickly GPU memory returns after a job ends.
