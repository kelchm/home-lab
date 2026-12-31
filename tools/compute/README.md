# Detached compute pilot

A run starts with a named Kubernetes Job and ends with a verified bundle. The submitting machine may disconnect. The CLI and its local drill are outside Flux. Installing these files neither starts a workload nor changes inference.

The local fixture exercises the real rootless BuildKit worker with a small input and a simulated device slot. It does **not** test CUDA, TensorFold compilation, the NVIDIA runtime or the safety of sharing memory with inference. [The first hardware check](https://github.com/kelchm/home-lab/issues/2140) needs a separately agreed window.

## Test locally

From the repository root, with Python 3.11 or newer and the repository's mise tools available, run the contract tests and render the hardware Job offline.

```sh
python3 -m unittest discover -s tools/compute/tests -v
tools/compute/lab render tools/compute/examples/tensorfold.json
```

For the full drill, use a local Docker daemon. The drill owns a new kind cluster and a temporary kubeconfig. It pulls the pinned images, adds a synthetic extended resource to its worker and removes its cluster on exit. Run one drill at a time on a small Colima VM.

```sh
mise x aqua:kubernetes-sigs/kind@0.33.0 -- python3 -u tools/compute/drill.py
```

The drill uses separate CLI processes for submission and collection. It retries a lost acknowledgement, rejects a conflicting ID, removes the first completed pod before collecting, tries a different input and a warm repeat, damages an artifact and tests a failed build and cancellation. The fixture uses a tiny Dockerfile that exports a script containing its input revision. A successful check must match that revision exactly.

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

| Operation | Effect |
| --- | --- |
| `render REQUEST.json` | Emit the Job without contacting a cluster. |
| `submit REQUEST.json` | Create the Job or recover the same request after a lost response. A conflicting request with the same ID fails. |
| `list`, `status ID` | Read retained Jobs, owned pods and, for queued work, Kueue state. |
| `wait ID --seconds 300` | Wait locally. Exit 0 for success, 1 for a stopped or unverified outcome, 2 on timeout or command error. A client timeout leaves work running. |
| `cancel ID` | Suspend a plain Job or deactivate its Kueue Workload. Check for the final state before reusing capacity. |
| `collect ID --out NEW_DIR` | Start a short-lived reader on the same worker, check every file against the receipt and publish the bundle by local directory rename. The reader mounts only this run's output, read-only. |

A Job owns scheduling and the execution deadline. An init container builds before the main container starts. A single pod holds the device reservation during compilation. This keeps handoff local and costs an otherwise usable slot. Measure that cost before deciding whether to split the phases. A job-level deadline can reset across suspension. The worker checks the absolute cutoff again at startup and before each phase. Neither elapsed time nor a canceled client proves physical release.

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
