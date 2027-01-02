# compute-controller

`compute-controller` is a zero-dependency Go controller and embedded pre-dispatch Transition Holder / Refusal Responder for `ComputeReservation` (`compute.home.kelch.io/v1alpha1`) capacity leases over the DGX Spark (`k8s-prod-spark-1` and `k8s-prod-spark-2`) workers.

## Responsibilities

- Reconciles `ComputeReservation` objects in `compute` through a deterministic five-gate state machine (finalizer + TTL admission, gateway notice, in-flight drain and scale-down, physical memory release verification via `spark-memguard` before Kueue queue switches, and guaranteed automatic restoration with real-token smoke verification).
- Enforces mutual exclusion across overlapping Spark targets, a fail-closed `RestorationBlocked` lock whenever a post-restoration smoke test fails, and an explicit qualification gate blocking `mode=glm-shrink` unless `--allow-glm-shrink=true` is set.
- Serves an embedded pre-dispatch Transition Holder / Refusal Responder on `:8081` (`PassThrough`, bounded `Hold` with immediate client-disconnect cancellation, and `Refuse` returning HTTP `503` + `Retry-After: 30` with OpenAI/Anthropic error JSON), Prometheus metrics on `:9465`, and `/healthz` + `/readyz` probes on `:8082`.
- Defaults to `--dry-run=true`, performing zero Kubernetes or gateway state mutations while logging planned transitions and exporting Prometheus telemetry.

## Local testing

```sh
cd tools/compute-controller
go vet ./...
go test -count=1 -race ./...
```
