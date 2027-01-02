# compute-controller

`compute-controller` is a zero-dependency Go controller and embedded pre-dispatch Transition Holder / Refusal Responder for `ComputeReservation` (`compute.home.kelch.io/v1alpha1`) capacity leases over the DGX Spark (`k8s-prod-spark-1` and `k8s-prod-spark-2`) workers.

## Responsibilities

- Reconciles `ComputeReservation` objects in `compute` through a deterministic five-gate state machine (finalizer + TTL admission, gateway notice, in-flight drain with `spark-memguard` readiness/freshness pre-check and `savedReplicas` persistence prior to scale-down, physical memory and `spark-residual` drain verification before Kueue queue switches with bounded release timeout, and guaranteed automatic restoration via `HoldAndDrain` with real-token smoke verification).
- Enforces mutual exclusion across overlapping Spark targets, a per-model fail-closed `RestorationBlocked` lock whenever a post-restoration smoke test fails, active-phase Kueue drift re-assertion, and unconditional rejection of `mode=glm-shrink` until 1-Spark standby GLM transition is implemented and hardware-qualified.
- Serves an embedded pre-dispatch Transition Holder / Refusal Responder on `:8081` (`PassThrough`, bounded `Hold` with immediate client-disconnect cancellation plus 64 MiB aggregate buffer and 16-request concurrency caps, and zero-allocation `Refuse` returning HTTP `503` + `Retry-After: 30` with OpenAI/Anthropic error JSON), Prometheus metrics on `:9465`, and `/healthz` + `/readyz` probes on `:8082`.
- Defaults to `--dry-run=true`, performing zero Kubernetes, gateway, or smoke-probe mutations while running read-only preflight checks and exporting Prometheus telemetry.

## Local testing

```sh
cd tools/compute-controller
go vet ./...
go test -count=1 -race ./...
```
