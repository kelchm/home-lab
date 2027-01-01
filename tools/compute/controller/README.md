# Run controller

**Opt-in, outside Flux.** `LabRun` is the provisional Kubernetes kind. The [original Job interface](../README.md) stays readable and usable. The controller reconciles separate build and check Jobs on the same worker through the existing heavy queue. The hardware renderer emits **zero replicas**, with no human role bindings.

## Who owns each transition

1. **Acceptance.** The [namespaced API](definition.yaml) separates request identity and the desired state from the controller-owned status subresource. The authenticated submitter and latest operator are separate from the user-supplied owner label. A generation newer than `observedGeneration` means the command is still pending. The history keeps the last 32 observed transitions. Use Kubernetes audit records for a complete account of writes between reconciliation passes.
2. **Planning.** The controller accepts only its configured profile. For hardware this includes one operator-approved source revision. It validates prerequisites and pins the worker's name and UID. The controller commits the digest in status before saving the exact worker templates and scripts in a run-owned immutable ConfigMap. A missing initial snapshot can be reconstructed only from byte-identical inputs. Restore the compatible release or cancel if the digest differs. New code and image pins apply to new plans. Replacing a plan or worker cannot authorize different bytes.
3. **Admission.** The controller creates a suspended Job. Kueue orders it in `heavy`. The build uses rootless BuildKit on the selected worker with no device resource or NVIDIA runtime. Its publisher verifies the manifest and writes a receipt into the termination message. Only a complete Job with one matching, successful, authorized attempt can publish.
4. **Launch.** Once Kueue has admitted the Job and a pod is bound, the controller records that pod UID with a conditional status write against the parent UID and resource version. An init gate reads the run before setup. Its read-only API token is projected solely into that container. A stale decision cannot overwrite an earlier cancel. A cancellation that follows a committed grant is an in-flight stop. A replacement pod cannot reuse the grant.
5. **Handoff.** The parent records the build Job UID, pod UID, request fingerprint and artifact digests before a separate check Job can exist. That Job alone requests a device. It mounts the selected producer attempt read-only, copies regular files into its own fresh directory and verifies the private copy against the parent's receipt before invoking it. It has no compiler cache mount. This is a consistency check on a trusted worker. It is not remote attestation.
6. **Completion.** The checked result must name the check attempt, match the build hashes and add the smoke log. The controller commits one authoritative result before retiring successful children. The build-only goal uses the publisher's receipt directly. Collectors must verify the recorded chain and every downloaded digest before publishing a local bundle.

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

To review the hardware objects offline, generate a controller bundle with zero replicas. This command never contacts Kubernetes.

```sh
python3 tools/compute/controller_manifest.py --hardware-revision "$REVIEWED_TENSORFOLD_SHA"
```

For any future installation, first review the CRD and actor policy, confirm server-side validation and the status subresource, then check the pinned controller package and role scope. Verify both Kueue webhooks, the heavy queue, the worker labels and runtime. Check that the starter can reach only the required API with its projected token. Verify the actor policy rejects mismatched identities before binding any submitter. Test the deployment on regular nodes. Keep the hardware replicas at zero outside a separately authorized window. The approved revision governs new plans. Review pending and held records before switching revisions or enabling a previously stopped controller.

The hardware path keeps the [pilot's manual isolation and capacity checks](../README.md#hardware-window). Verify that the pinned CUDA runtime is present on the worker before a hardware window. The five-minute check deadline includes image pulls and admission startup. No combined build/check overlap, memory admission, model drain, Nix or independent builder exclusion is implied. Keep the one-pod heavy quota and existing placement restrictions until [resource admission](https://github.com/kelchm/home-lab/issues/2141) is qualified.

For a controller upgrade, preserve the CRD, namespace, stage contracts, plans and receipt format. Apply the new immutable code bundle and use the Recreate rollout. Keep the old code ConfigMap for rollback. The fixture exercises an old queued run and an active build across a worker script change. For rollback, stop new submissions, hold queued runs and finish or cancel active work. Confirm exit and collect results before scaling down. Restore the previous compatible controller bundle. If reverting to the original pilot, use fresh IDs only after resolving the controller's outstanding claims. Deleting the CRD destroys the run history.
