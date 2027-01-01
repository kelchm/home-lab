# Detached compute runs

The submitting machine may disconnect. By default `lab` addresses the original single-Job pilot. Use `lab --managed` for the [run controller](controller/README.md), which records an independent build, a verified handoff and an optional GPU check under one run ID. Both paths stay outside Flux. Merging this tooling does not install a controller or start a workload.

The [original hardware pilot](https://github.com/kelchm/home-lab/issues/2140) exercised one cold build and model-free CUDA check. The controller rehearsal uses real rootless BuildKit, a small input and a simulated device slot. Split execution on hardware, warm comparisons and workload overlap require separate qualification.

## Test locally

From the repository root, with Python 3.11 or newer and the repository's mise tools available, run the contract tests and render the hardware Job offline.

```sh
python3 -m unittest discover -s tools/compute/tests -v
tools/compute/lab render tools/compute/examples/tensorfold.json
```

For the full drill, use a local Docker daemon. The drill owns a new kind cluster and a temporary kubeconfig. It pulls the pinned images, adds a synthetic extended resource to its worker and removes its cluster on exit. Run one drill at a time on a small Colima VM.

```sh
mise x aqua:kubernetes-sigs/kind@0.33.0 -- python3 -u tools/compute/drill.py
mise x aqua:kubernetes-sigs/kind@0.33.0 -- python3 -u tools/compute/controller_drill.py
```

The first drill uses separate CLI processes for submission and collection. It retries a lost acknowledgement, rejects a conflicting ID, removes the first completed pod before collecting, tries a different input and a warm repeat, damages an artifact and tests a failed build and cancellation. The fixture uses a tiny Dockerfile that exports a script containing its input revision. A successful check must match that revision exactly. The second drill installs the controller and Kueue in a fresh kind cluster, exercises interruption, expiry, permissions, an upgrade and collection after child cleanup, then removes the cluster.

## Run contract

The [request examples](examples/) are deliberately expired. Choose an ID before submitting. Keep owner, project and reason suitable for display to other operators. These fields are attribution supplied by the submitter. Access to Kubernetes controls authorization. Use only trusted inputs and operator credentials. This pilot has no public submission endpoint.

| Field | Meaning |
| --- | --- |
| `apiVersion` | `compute.home.kelch.io/v1alpha1` for request and status JSON |
| `id` | Stable key within a namespace. Use a new key for another run. |
| `project`, `owner`, `reason` | Origin and purpose. Never include prompts or secrets. |
| `recipe`, `revision` | Fixed recipe and full commit SHA. The fixture treats the SHA as synthetic input. |
| `expiresAt` | UTC cutoff, e.g. `2027-01-01T14:00:00Z`. A new submission must have between 30 seconds and two hours left. |
| `priority` | `normal` by default. `interactive` and `background` require queue admission. |

Commands that contact Kubernetes require both `--kubeconfig FILE` and `--context NAME` before the subcommand. Local mode accepts a loopback kind API with a `kind-lab-*` context and the `compute-test` namespace. Only explicit `--hardware` mode selects `build` and the TensorFold recipe. The drill is the easiest way to exercise the local target.

Use the same mode throughout a run. The two paths have separate ID spaces. The table describes the default pilot. [Managed operations](controller/README.md#using-the-client) also support `--build-only`, prerequisites, per-run holds, priority changes and cancellation without granting the caller Job administration.

| Operation | Effect |
| --- | --- |
| `render REQUEST.json` | Emit the Job without contacting a cluster. |
| `submit REQUEST.json` | Create the Job or recover the same request after a lost response. A conflicting request with the same ID fails. |
| `list`, `status ID` | Read retained Jobs, owned pods and, for queued work, Kueue state. |
| `inventory [--html NEW_FILE]` | Join managed runs, worker allocations and existing metrics. Write an optional private, static view of the same JSON. |
| `residency MODEL --from UTC --to UTC` | Compare recorded park and wake transitions with node `MemAvailable` for a declared single-worker service. Read only the metrics proxy. |
| `wait ID --seconds 300` | Wait locally. Exit 0 for success, 1 for a stopped or unverified outcome, 2 on timeout or command error. A client timeout leaves work running. |
| `cancel ID` | Suspend a plain Job or deactivate its Kueue Workload. Check for the final state before reusing capacity. |
| `collect ID --out NEW_DIR` | Start a short-lived reader on the same worker, check every file against the receipt and publish the bundle by local directory rename. The reader mounts only this run's output, read-only. |

In the original pilot, an init container builds before the main container starts. The pod holds the device reservation during compilation. In managed mode only the check Job requests a slot. A job-level deadline can reset across suspension. The worker checks the absolute cutoff again at startup and before each phase. Neither elapsed time nor a canceled client proves physical release.

## Read-only workload board

The [shared compute dashboard](../../scripts/grafana/render-compute.py) uses the existing Kanidm-backed Grafana and VictoriaMetrics datasource. After provisioning, open **Platforms → Sparks → Sparks / Shared compute**, or follow the link from **GPU and host health**. The dashboard uses existing series only. It shows live pods, immediate Kubernetes controllers, Jobs, inference, shared memory, device requests, builder CPU and scrape health. It does not expose prompts, command lines, client identities or credentials. A missing value can mean that a metric has never been exported.

Use the CLI to see attribution and queue state unavailable in the metrics. With an authorized Kubernetes context, run the following from the repository root. Choose new, private output paths. Omit the time arguments to skip historical queries.

```sh
umask 077
tools/compute/lab --hardware --kubeconfig "$LAB_CONFIG" --context "$LAB_CONTEXT" inventory \
  --from "$START_UTC" --to "$END_UTC" --html "$REPORT_DIR/compute.html" > "$REPORT_DIR/compute.json"
```

This command only reads Kubernetes resources and existing metrics via the VictoriaMetrics service proxy. It never runs a command on a worker or contacts a model. It requires access to list worker nodes and their pods across namespaces, pilot Jobs and pods, controller runs where installed, queued Workloads and the LocalQueue when applicable, and GET the metrics service proxy. Inventory combines both paths. Passing `--managed` also flags a missing run API as a gap. HTML has no network dependencies, auto-refresh or actions. It includes operational names and owner metadata. Keep snapshots private and check the timestamp before relying on them.

- Workers are discovered by `nvidia.com/gpu.present=true` or the pilot pool label. The [fleet declaration](labrun/fleet.json) adds the physical memory topology and intended model placements, including both ranks. New hardware with no profile stays unknown. Regenerate the Grafana projection with `python3 scripts/grafana/render-compute.py` after changing the declaration.
- Check the observed workers, pod readiness, reported park state and active calls separately. [TensorFold can report zero during unload](https://github.com/kelchm/TensorFold/blob/7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096/docs/api.md#L1697-L1703), before a request can trigger a reload. The startup guard is the [existing Glimmer launch check](../../sparks/inference/k8s/README.md). It is **not** a measured wake budget. Never add device memory to physical RAM usage on a unified-memory node.
- The CLI uses owner references and Job UIDs for attribution. A run label alone cannot establish ownership. Pod requests include init container peaks, restartable sidecars, pod-level CPU and RAM, and overhead. They describe declared resources. Grafana's narrower slot count uses normal container requests. A running builder can serve Nix or BuildKit between observations. The CPU figures are usage estimates, not individual build records.

### Interference evidence

Use an elapsed interval of one minute to two hours in UTC, for example `2027-01-01T14:00:00Z` through `2027-01-01T14:15:00Z`. Leave at least one additional scrape after the end. The command checks a nominally quiet pool. It has no exemption for benchmark traffic.

| Verdict | Interpretation |
| --- | --- |
| `disturbed` | At least one activity signal was observed. The report also preserves any coverage gaps. |
| `inconclusive` | No positive signal was found, but at least one required series, replica, boundary sample or scrape was missing or ambiguous. |
| `clean` | Required series covered the interval and no configured threshold was crossed. This is sampled evidence only. |

The check uses raw samples bracketing the interval, so activity just outside the requested time can count. It checks gateway POST counters on both replicas, model starts and in-flight routes, park transitions, running Jobs, container restarts, CPU and GPU activity. The pilot flags GPU utilization above 5% and a sum of per-container CPU peaks above 0.25 cores per pod. These are diagnostic choices, not admission limits. CPU peaks need not coincide. A missed short Job or sub-scrape request remains possible.

The expected cadence is one second for model signals, five seconds for GPU and thirty seconds for the gateway, Kubernetes inventory and CPU counters. A gap longer than 1.5 times the expected interval makes that series incomplete. A continuously parked model need not export a generation-start counter. A fresh gateway replica can lack a POST counter entirely. Report that gap even when the scrape itself succeeds. Recheck sampling assumptions after changing monitoring.

An interval needs evidence for every declared worker and rank. The check also considers engines observed only in history. Changed placements, unmatched container counters and pod turnover can make an interval inconclusive. A retained Job is exempt from the CPU check only with continuous terminal-phase evidence. An absent or unreadable heavy queue appears as an observation gap, including before the pilot queue has been installed.

The board does not establish exclusivity, model-release safety or authorization to start a run. [Worker visibility](https://github.com/kelchm/home-lab/issues/2129) and [resource qualification](https://github.com/kelchm/home-lab/issues/2138) track the outstanding operating checks.

### Historical memory observations

For a single-worker service with a declared wake policy, select a past period longer than five minutes and no more than seven days. Use the same target options and UTC format as for inventory. This operation needs only GET access to the VictoriaMetrics proxy. It reads the existing engine and node time series in daily blocks. It cannot start, wake or park an engine.

```sh
tools/compute/lab --hardware --kubeconfig "$LAB_CONFIG" --context "$LAB_CONTEXT" \
  residency Muse-Glimmer-1.5 --from "$START_UTC" --to "$END_UTC"
```

For each transition, `deltaBytes` is median `MemAvailable` after the change minus the median before it. Expect positive deltas for parks and negative deltas for wakes. Inspect `events`, `rejected` and `gaps` along with the per-process summaries. A zero sample count means no qualifying observation for that group. Missing history can hide transitions. A failed metrics query makes the command fail. The command leaves the wake budget unknown. The [residency evaluation](../../docs/evaluations/tensorfold-residency.md) explains exclusions, configuration differences and the remaining hardware evidence needed.

## Evidence and recovery

The Job name is `lab-<id>`. The Job UID identifies that particular submission and each pod UID identifies an attempt. The worker mounts a new output directory per attempt. It checks the exported `BUILD-INFO`, test binary and build log before invoking the binary by path. The smoke check writes a receipt only after a successful exit and the expected output. No build or check container has a Kubernetes service account token.

`status` reports the phase, public request and a compact receipt. A successful pod alone is insufficient. The Job must be Complete. A missing or contradictory receipt is `unverified`. If Kubernetes already removed the pod, `collect` can recover the single completed attempt from the Job UID directory. It checks the file hashes and revision, then stores a copy of the receipt on the Job using an optimistic update. A mismatch, ambiguity or missing disk leaves the result unverified. The receipt proves consistency on a trusted worker, not independent attestation of untrusted code.

- Keep the Job while its ID must be deduplicated. Repeating a submission after deliberate deletion creates a new run. If an update conflicts, re-read status and retry with the same request.
- `collect` copies `BUILD-INFO`, `tf-cuda-test`, `build.log`, `smoke.log` and `result.json`. The downloaded executable is data and has no execute bit. A local result directory is never reused.
- Results live on one worker's disk. Export important bundles before replacing it. After verifying a copy, retain or retire the Job, its completed pod and the corresponding output directory together according to the required retention. The build namespace has a 50-pod quota. Avoid accumulating completed pods. BuildKit GC governs its own cache only.
- If the terminal is lost during collection, let the reader expire and retry into a new directory. On a failed run inspect the Job events and the `prepare`, `build` or `check` container logs. An unsuccessful build has no verified bundle.

## Hardware window

The hardware path is an operator-only experiment on spark-1. It is separate from the [normal builder](../../sparks/README.md#build-worker). Before using it, agree on permission, timing, work to exclude and recovery. Establish exclusive use of the heavy-work slot for the whole window, including the old BuildKit and Nix entry points, and confirm no protected measurements are in progress. Verify actual free memory, scratch space, serving health and the extra GPU slot. Do not start if the checks are uncertain.

The [pinned build inputs](worker/glm53-mia.json) come from [spark-inference at ed70f99](https://github.com/kelchm/spark-inference/tree/ed70f9955c93c7e8fcd560bf92ddbc481dce52ed/recipes/glm53-mia). Check the published engine commit before running it. The builder checks the recipe Dockerfile digest, uses the upstream build stage with four Zig jobs, and exports just the test and provenance. The runtime comes from the [GLM manifest](../../sparks/inference/k8s/glm53-native-tp2.yaml). The [smoke subcommand](https://github.com/kelchm/TensorFold/blob/2ddf8ee96198fc3309a8f1d02faf6c674b998cef/zig/tests/cuda/runtime_tests.zig#L10-L131) exercises device copies and kernel launches without model weights. A successful run does not qualify the engine for serving.

The worker uses a separate cache and results under `/var/mnt/spark-data/compute-pilot`. Its 32 GiB available-memory and 80 GiB free-disk launch checks are conservative pilot choices. They do not guarantee that a later allocation fits. The build limit is 24 GiB and the smoke test has a 120-second timeout. Stop on unexpected activity, memory pressure, GPU faults or serving degradation. Confirm all job processes have exited, headroom has returned and inference remains healthy before releasing the window. No step in this recipe moves a model or changes its serving configuration.

## Opt-in queue

The [Kueue controller](../../kubernetes/apps/kube-system/kueue/ks.yaml) and [compute queue](../../kubernetes/apps/build/compute-queue/ks.yaml) are separate, suspended Flux Kustomizations. They install nothing while suspended. Neither models nor the existing builder are enrolled. The chart version and OCI digest travel together. Recheck admission scope on upgrades.

```sh
python3 tools/compute/queue_policy.py
mise x aqua:kubernetes-sigs/kind@0.33.0 -- python3 -u tools/compute/queue_drill.py
```

The first command pulls the Helm chart by digest and checks its configuration, post-rendered CRDs and webhooks without a cluster. The drill installs the repository's pinned cert-manager chart in kind, then substitutes the temporary namespace, control-plane placement, worker hostname and simulated slot. It pauses admission, reapplies the declarative queue, cancels a waiter, promotes a job and verifies serial execution across two projects. With both controller replicas down it checks rejection of managed work, startup of an ordinary Job and two independent service stand-ins, and an active deadline. A queued request expires during the outage. On recovery its setup step must refuse the build before the next eligible job can use the slot.

### What the slot protects

`build/heavy` selects one worker by resource flavor. The `pods: 1` quota serializes admitted jobs regardless of their memory requests. Kueue orders eligible jobs by priority and age with no preemption. A job that cannot fit can block everything behind it. Do not add unrelated workers to this queue by default. One GPU allocation is a time-slicing slot. Neither that slot nor Kueue's memory quota establishes real headroom or excludes work submitted through other paths.

The Job deadline is at most 90 minutes. The [Kueue readiness timeout](https://kueue.sigs.k8s.io/v0.21/docs/tasks/manage/setup_wait_for_pods_ready/) is 95 minutes because the pod stays unready throughout the build. Automatic readiness requeues and topology-based failed-node replacement are disabled for the single-worker pilot. Investigate a deactivation before starting another run.

### Activation and reversal

1. Confirm the application namespace selector and opt-in Job label in the rendered chart. Inventory existing Kueue APIs and workloads before taking ownership. Review controller resources and admission availability. Activate only the controller through a reviewed change.
2. Check both manager replicas, webhook endpoints and visibility. Verify admission with a server-side dry run of the ResourceFlavor from the [queue definitions](../../kubernetes/apps/build/compute-queue/app/queue.yaml). A Ready Deployment alone can precede a working webhook. Verify workloads in unrelated namespaces remain independent.
3. Arrange an isolated window and prevent new overlapping builds. Confirm physical headroom and the serving state. Activate the queue only after those checks. Use a bounded approved canary before migrating clients. Check that only the intended worker is eligible and that a second submission waits. Exercise failure injection only in the disposable cluster.
4. With the explicit target options above, use `submit --queued REQUEST.json`, `queue show`, `priority ID interactive`, `queue hold` or `queue resume`. Hold stops new admissions and lets running work finish. The CLI uses [Flux's field manager for manual edits](https://fluxcd.io/flux/faq/#why-are-kubectl-edits-rolled-back-by-flux). Keep `stopPolicy` outside Git and verify the hold after reconciliation. Inspect pending and admitted counts alongside actual Jobs. These commands cannot guarantee a quiet benchmark.
5. To back out, hold new admission, drain running work, cancel or account for every waiter and collect results. Stop submitting queued requests. Restore the prior submission path only after confirming no conflicting worker is left. Retire canceled Jobs before removing their Workloads. A remaining suspended Job could otherwise be admitted afresh on reinstall. Remove queues before retiring the controller and confirm finalizers have cleared. The Helm post-renderer keeps CRDs on uninstall. Verify retained state and conversion webhook availability before reinstallation. Suspending Flux alone does not uninstall anything or pause admission.

## Inference compatibility

Run `python3 tools/compute/gateway_drill.py` to check the pinned gateway with two disposable replicas, fake engines, an admission experiment and a negative retry control. The [handoff evaluation](../../docs/evaluations/inference-handoff.md) describes the optional client matrix, what was measured and the limits of the result.
