# Run controller

**Opt-in, outside Flux.** `LabRun` is the provisional Kubernetes kind. The client uses `--managed` to select this API. The previous single-Job interface stays readable and usable. The local rehearsal is the supported way to exercise this controller. The hardware renderer emits **zero replicas**, with no human role bindings.

## Using the client

Use the [existing request format](../README.md#run-contract). Choose the ID before submission. The example requests have expired on purpose. The following example expects a disposable worker, installed controller and active pilot queue. The [end-to-end drill](../controller_drill.py) provisions those itself.

```sh
jq --arg end "$(python3 -c 'from datetime import UTC, datetime, timedelta
print((datetime.now(UTC) + timedelta(minutes=20)).strftime("%Y-%m-%dT%H:%M:%SZ"))')" \
  '.id="sample" | .expiresAt=$end' tools/compute/examples/fixture.json > "$RUN_DIR/sample.json"

run_client() {
    tools/compute/lab --managed --kubeconfig "$LAB_CONFIG" --context "$LAB_CONTEXT" "$@"
}
run_client submit "$RUN_DIR/sample.json" --hold
run_client priority sample interactive
run_client resume sample
run_client status sample
run_client wait sample --seconds 180
run_client collect sample --out "$RUN_DIR/result"
```

| Operation | Behavior |
| --- | --- |
| `render REQUEST --actor USERNAME` | Print a run offline. The Kubernetes actor policy checks the username on submission. Online commands use `kubectl auth whoami`. |
| `submit REQUEST [--hold] [--build-only] [--after ID]…` | Create or recover one run for the same authenticated submitter, immutable request, goal and named prerequisites. Up to eight dependencies are resolved to UIDs. A changed request under the same ID is rejected. Retry the same command after a lost response. A retry leaves current controls alone. |
| `status ID`, `list` | Read the parent record, including stage, reason, observed generation, attempts, receipts and recent history. The controller can be down. |
| `inventory --html NEW_FILE` | Expand a row to inspect the UID, submission time, observed transitions and blockers. The snapshot omits free-form request reasons, authenticated identities, logs and receipts. |
| `hold ID`, `resume ID` | A hold before authorization withdraws the queued child. An authorized stage can finish. The next stage waits. Resume preserves the input, cutoff and any accepted plan. |
| `priority ID background\|normal\|interactive` | Change pending priority. Active attempts cannot be reprioritized. The original request priority stays immutable. |
| `cancel ID` | Irreversible. Wait for `canceled` and verify actual exit and capacity before reusing a worker. |
| `wait ID --seconds N` | Wait for success, a terminal error or an operator hold. A client timeout does not cancel anything. |
| `collect ID --out NEW_DIR` | Independently verify the original worker and owner IDs, then download the three build files and, for a checked run, the smoke log. Requires separate permission to start, exec into and remove the temporary read-only reader. |
| `queue show\|hold\|resume` | The existing LocalQueue controls remain separate. Holding the queue stops new admissions, while holding a run pauses its next unstarted stage. |

`--managed` always uses Kueue. The default goal is `Check`, which includes the build. `--build-only` publishes and verifies the build without requesting a device. `--after` is an ordering dependency on successful completion. It does not import another run's bytes. Avoid switching submission paths or deleting a parent to retry an uncertain operation.

## Who owns each transition

1. **Acceptance.** The [namespaced API](definition.yaml) separates request identity and the desired state from the controller-owned status subresource. The authenticated submitter and latest operator are separate from the user-supplied owner label. A generation newer than `observedGeneration` means the command is still pending. The history keeps the last 32 observed transitions. Use Kubernetes audit records for a complete account of writes between reconciliation passes.
2. **Planning.** The controller accepts only its configured profile. For hardware this includes one operator-approved source revision. It validates prerequisites and pins the worker's name and UID. The controller commits the digest in status before saving the exact worker templates and scripts in a run-owned immutable ConfigMap. A missing initial snapshot can be reconstructed only from byte-identical inputs. Restore the compatible release or cancel if the digest differs. New code and image pins apply to new plans. Replacing a plan or worker cannot authorize different bytes.
3. **Admission.** The controller creates a suspended Job. Kueue orders it in `heavy`. The build uses rootless BuildKit on the selected worker with no device resource or NVIDIA runtime. Its publisher verifies the manifest and writes a receipt into the termination message. Only a complete Job with one matching, successful, authorized attempt can publish.
4. **Launch.** Once Kueue has admitted the Job and a pod is bound, the controller records that pod UID with a conditional status write against the parent UID and resource version. An init gate reads the run before setup. Its read-only API token is projected solely into that container. A stale decision cannot overwrite an earlier cancel. A cancellation that follows a committed grant is an in-flight stop. A replacement pod cannot reuse the grant.
5. **Handoff.** The parent records the build Job UID, pod UID, request fingerprint and artifact digests before a separate check Job can exist. That Job alone requests a device. It mounts the selected producer attempt read-only, copies regular files into its own fresh directory and verifies the private copy against the parent's receipt before invoking it. It has no compiler cache mount. This is a consistency check on a trusted worker. It is not remote attestation.
6. **Completion.** The checked result must name the check attempt, match the build hashes and add the smoke log. The controller commits one authoritative result before retiring successful children. The build-only goal uses the publisher's receipt directly. The CLI verifies the recorded chain and every downloaded digest before publishing the local bundle.

The controller uses a single Deployment with a two-second reconciliation interval. It snapshots namespace state, reads the selected worker and makes conditional updates. The event history can omit fast intermediate phases. The run UID stays stable across stage Jobs. The submitted request fingerprint includes the owner and cutoff and is unsuitable as a reusable compiler cache key.

## Recovery and retention

| Observation | Operator response |
| --- | --- |
| `waiting` or `queued` | Inspect the reason, requested intent and observed generation. Check the queue, Workload, prerequisites and worker availability. A bound pod may still be waiting for launch permission. |
| Controller unavailable | Keep existing run objects. An authorized stage can finish independently. A gate without permission exits after at most 120 s or the earlier absolute cutoff. Only the specific gate timeout with no recorded grant permits automatic withdrawal and a fresh child before expiry. The worker checks the cutoff again at phase boundaries. |
| `holding` or `canceling` | Let foreground deletion finish and check the matching Job, pod and workload. Do not remove finalizers to force a release. `held` retains the run and its deadline. |
| `expired`, `failed` or `unverified` | Stop. Inspect child status, events, logs, recorded IDs, disk and available memory. A missing authorized attempt or inconsistent receipt cannot become a successful result. Resolve uncertain execution before assigning any retry a new ID. |
| Completed pod gone before its receipt was saved | The controller cannot reconstruct an authoritative attempt from arbitrary files. Investigate the unverified result before retrying. Preserve child evidence during an outage. |
| Verified run, unavailable files | The receipt outlives the Jobs, while bytes are node-local. A missing disk, replaced node or mismatch fails collection. Retain or export bundles before replacing the worker. |

The overall deadline is never extended by hold, suspension or restart. The managed hardware build has at most 90 minutes, other stage Jobs at most five minutes, and the smoke subprocess at most 120 seconds, all subject to the earlier absolute cutoff. Termination can take additional time. These bounds and a canceled run do not prove physical release.

Retain the parent for the entire deduplication and collection period. Failed attempts remain available for diagnosis. Archive evidence before deleting an inactive parent with foreground propagation. Its dependent Jobs and immutable plan are garbage collected. Kubernetes does not remove node-local run directories or BuildKit cache data. Use the recorded Job and attempt UIDs to distinguish the build and check copies. Retire only the exact directories after all readers have stopped. Deletion permits future reuse of the ID.

## Permissions and rollout boundary

The [renderer](../controller_manifest.py) creates two service accounts, a single-worker node read permission and unbound human Roles.

| Subject | Access |
| --- | --- |
| Controller | List runs and patch status, manage stage Jobs, read pods, create and read plan ConfigMaps, read queue and workload state, get the configured Node. No pod exec, Secret reads or service mutations. |
| Starter | Get run records in its namespace. No status writes. Build, publish and check containers receive no service account token mount. |
| `compute-viewer` | Read runs. |
| `compute-submitter` | Read and create runs. |
| `compute-operator` | Read, create and patch run intent and priority across the namespace. |
| Trusted cluster operator | Separately administer the queue, collect through a reader pod, inspect failures and retire records. |

Run control is namespace-wide. No role is bound to a human or external service by default. Keep ordinary users away from Job, pod, ConfigMap and status mutation. Workloads use host storage and a rootless builder that requires relaxed isolation. Restrict submitters to trusted operators and reviewed source. The CLI and board intentionally contain no embedded credentials. The static board is read-only.

To review the hardware objects offline, run the following commands. The first prints the submission shape. The second produces a separate controller bundle with zero replicas. Neither contacts Kubernetes.

```sh
tools/compute/lab --managed render tools/compute/examples/tensorfold.json --actor "$KUBE_USER"
python3 tools/compute/controller_manifest.py --hardware-revision "$REVIEWED_TENSORFOLD_SHA"
```

For any future installation, first review the CRD and actor policy, confirm server-side validation and the status subresource, then check the pinned controller package and role scope. Verify both Kueue webhooks, the heavy queue, the worker labels and runtime. Check that the starter can reach only the required API with its projected token. Verify the actor policy rejects mismatched identities before binding any submitter. Test the deployment on regular nodes. Keep the hardware replicas at zero outside a separately authorized window. The approved revision governs new plans. Review pending and held records before switching revisions or enabling a previously stopped controller.

The hardware path keeps the [pilot's manual isolation and capacity checks](../README.md#hardware-window). Verify that the pinned CUDA runtime is present on the worker before a hardware window. The five-minute check deadline includes image pulls and admission startup. No combined build/check overlap, memory admission, model drain, Nix or independent builder exclusion is implied. Keep the one-pod heavy quota and existing placement restrictions until [resource admission](https://github.com/kelchm/home-lab/issues/2141) is qualified.

For a controller upgrade, preserve the CRD, namespace, stage contracts, plans and receipt format. Apply the new immutable code bundle and use the Recreate rollout. Keep the old code ConfigMap for rollback. The fixture exercises an old queued run and an active build across a worker script change. For rollback, stop new submissions, hold queued runs and finish or cancel active work. Confirm exit and collect results before scaling down. Restore the previous compatible controller bundle. If reverting to the original pilot, use fresh IDs only after resolving the controller's outstanding claims. Deleting the CRD destroys the run history.
