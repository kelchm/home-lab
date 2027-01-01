# Lending memory while serving inference

Evaluated 2026-12-31 against the two checked-in serving recipes and [upstream TensorFold at 1bf22282](https://github.com/ashhart/TensorFold/tree/1bf22282197a021e742bfff0961b8f60d9ddabe2), with passive seven-day `Muse-Glimmer-1.5` VictoriaMetrics observations recorded on 2027-01-01. This record covers source compatibility, historical qualification results and observational memory measurements. It gives no permission to interrupt either service.

## What to preserve

Keep the current paired GLM deployment together. Both the [deployed GLM policy](https://github.com/kelchm/TensorFold/blob/2ddf8ee96198fc3309a8f1d02faf6c674b998cef/zig/src/server/idle_unload_policy.zig#L4-L10) and [upstream policy](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/server/idle_unload_policy.zig#L4-L10) refuse CUDA idle unload across ranks. Closing the leader also ends the followers. A request-triggered reopen on rank zero alone cannot put them back.

Keep Glimmer's idle unload available while its wake capacity is protected. An idle unload can return shared memory and still leave the pod holding its GPU slot. The [Glimmer startup guard](../../sparks/inference/k8s/glimmer15-mia.yaml) runs at container start. It cannot guarantee headroom for a later in-process wake. A safe loan needs a way to inhibit that wake or a separately authorized, verified stop.

| Input | GLM | Glimmer |
| --- | --- | --- |
| Pinned server | [2ddf8ee9](https://github.com/kelchm/TensorFold/tree/2ddf8ee96198fc3309a8f1d02faf6c674b998cef) | [7e6f0c1a](https://github.com/kelchm/TensorFold/tree/7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096) |
| Configured layout | [Two ranks, one per worker](../../sparks/inference/k8s/glm53-native-tp2.yaml) | [One rank on the second worker](../../sparks/inference/k8s/glimmer15-mia.yaml) |
| Engine limits | 78 GiB CUDA ceiling per process, 8 GiB reserve, 6 GiB prompt cache, 10 lanes | 29 GiB CUDA ceiling, 8 GiB reserve, 2 GiB prompt cache, 2 lanes |
| Model recovery | Coordinated restart with both ranks and a persistent digest cache | 300 s idle unload with demand-triggered reopen |
| Conversation evidence | [Earlier qualification](../../sparks/inference/deployments/glm53-mia-2026.12.18-25bpw-tp2/README.md) used an in-memory warm prefix. Its cache settings predate the current configuration. | [Disk restores were exercised](../../sparks/inference/deployments/glimmer15-mia-2026.12.24-512k/README.md#notes). A restored and a fresh response differed. The template date can also change the input. |

The original GLM qualification measured a 36.2 s load, a 53.7 s cold first token at roughly 165K input tokens and a 0.99 s warm median on similar lengths. The [later manifest](../../sparks/inference/k8s/glm53-native-tp2.yaml) records about 26.5–27 s with persisted checkpoint digests. These timings describe different operations and settings. A faster process restart can still lose expensive prefix reuse. Re-measure before claiming a gain and report the first **correct** reply separately from readiness.

## Interpreting shared memory

The [December 21 Glimmer record](../../sparks/inference/deployments/glimmer15-mia-2026.12.21-512k/README.md) measured 12.13 GiB available loaded, 39.63 GiB after idle unload and 12.79 s to first token on wake with shortened idle timers. The [December 24 test build](../../sparks/inference/deployments/glimmer15-mia-2026.12.24-512k/README.md) recorded 37 GiB free after unload. Neither observation is a bound for a later load.

To measure transitions passively without probing the engine or changing its idle timer, join the recorded `tensorfold:engine_parked` marker, `tensorfold:process_start_time_seconds`, and `node_memory_MemAvailable_bytes` on the target worker. For a marker change at time T, compare median `MemAvailable` from T−150 s to T−30 s with the median from T+30 s to T+150 s, keeping signed byte deltas grouped by recipe, pod and process start time. A valid transition requires one model series, one matching process series with no restart, no overlapping transitions, continuous 1 s engine samples and 30 s host samples (maximum gap 1.5× period), and at least three `MemAvailable` samples on each side.

### Observed 7-day Glimmer park/wake measurements (2026-12-25 to 2027-01-01)

A read-only VictoriaMetrics query over `2026-12-25T18:31:08Z` to `2027-01-01T18:29:38Z` on `k8s-prod-spark-2` for `Muse-Glimmer-1.5` (`glimmer15-mia-2026.12.24-512k`, single uninterrupted process) yielded **10 accepted transitions**, **0 rejected transitions**, and **1 UTC day gap** (`2026-12-30`, outside any observed transition):

| Direction | Accepted transitions | Min `MemAvailable` delta | Median `MemAvailable` delta | Max `MemAvailable` delta | Unexpected sign |
| --- | ---: | ---: | ---: | ---: | ---: |
| Park (`0 → 1`) | 5 | +27.00 GiB | +27.35 GiB | +27.67 GiB | 0 |
| Wake (`1 → 0`) | 5 | −29.70 GiB | −27.26 GiB | −26.89 GiB | 0 |

These observational numbers confirm that Glimmer consistently returns ~27.3 GiB of `MemAvailable` on park and re-consumes 26.89–29.70 GiB on wake during quiet periods. They intentionally leave `wakeBudgetBytes` unqualified until an active borrower + wake test verifies safe reuse and recovery.

The [park gauge](https://github.com/kelchm/TensorFold/blob/7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096/docs/api.md#L1697-L1703) can remain zero while the engine is closing. A rise to one marks a reloadable state. Neither edge measures the start of a request, full release time or first token. The host signal includes the other rank, unrelated processes and kernel activity. Thirty-second samples can miss transient peaks.

On these unified-memory nodes, adding host and device usage double-counts part of the same physical memory. Compare node headroom against process, engine and allocator data to explain changes. A free block inside a KV pool can be reused by the engine while remaining unavailable to a second process. The kernel's [per-CPU page accounting](https://github.com/kelchm/TensorFold/blob/7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096/zig/src/native/parked_pages.zig#L1-L45) can make raw `MemAvailable` understate available memory and a release that leaves pages on those lists. The observational method above does not add the adjustment used by MemGuard.

The sample favors longer, well-observed idle periods. A quick re-wake or a missed scrape under pressure can exclude precisely the case that matters for a loan. Even a small spread within each window cannot distinguish a concurrent allocation at the marker from an engine allocation.

## Contribution assessment

| Candidate | Evidence and disposition |
| --- | --- |
| Faster restart through checkpoint validation | The deployment already persists the digest cache. Separate clean shutdown, rank rendezvous, file reads and validation before attributing a remaining delay to the loader. Never bypass content validation. |
| Restore long CUDA GLM conversations | **Evaluate existing work first.** The [deployed API](https://github.com/kelchm/TensorFold/blob/2ddf8ee96198fc3309a8f1d02faf6c674b998cef/docs/api.md#L1352-L1359) omits CUDA GLM from disk-capable families. [Upstream documents all-rank restore via rank zero](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/docs/api.md#L1965-L1985), including write staging and a shutdown drain. Verify two-host transport, shared KV and drafter compatibility independently. |
| Adopt upstream for the deployed GLM checkpoint | **Blocked on compatibility.** The [CUDA loader](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/families/glm/cuda_exl3.zig#L48-L63) rejects the `mul1` configuration even though some expert kernels handle that codebook. [FITQ admission work](https://github.com/ashhart/TensorFold/pull/12903) targets another format. Do not bypass this check or substitute different weights in a speed comparison. |
| Return idle session memory | [Session auto-park](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/docs/api.md#L2429-L2450) is opt-in upstream and depends on a session identifier and supported state storage. Verify what each gateway format preserves and distinguish restores from recomputation. [HorizonKV](https://github.com/ashhart/TensorFold/pull/12429) is a separate draft storage proposal at review time. Neither capability establishes that model weights or a GPU slot were returned. |
| Stage a different model on the same device | The newer [switch path](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/docs/api.md#L1857-L1895) already has admission, drain, timeout reversal and an ownership check. It refuses unsupported and multi-rank placements. A switch proceeds to another model. It does not provide an indefinite external hold for a build. |
| Improve visibility of wake and release | **Strongest small candidate.** The [Glimmer manager](https://github.com/kelchm/TensorFold/blob/7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096/zig/src/server/idle_unload.zig#L100-L111) already exposes internal lifecycle state and counters. The [documented scrape](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/docs/api.md#L1707-L1737) leaves ordinary unload, wake and release difficult to distinguish. Reuse that state to report bounded phase and outcome metrics. No allocator or scheduler change is needed to test their utility. |

Use [llama.cpp sleep](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md#sleeping-on-idle) as an independent lifecycle control. The [pinned rollback](../../sparks/inference/k8s/glimmer15-llamacpp.yaml) uses a different checkpoint format. It can test whether the caller sees the right state during a wake. Its raw performance is not a paired comparison with TensorFold.

## A minimal lifecycle regression case

Start a disposable, supported one-rank engine with a short idle timeout. Record its existing read-only metrics and a deterministic baseline answer. Allow idle unload, then issue two simultaneous short generations. Disconnect one waiter while loading. Repeat with a failed reopen and with the last waiter disconnecting. Collect no prompts, client IDs or session IDs in metric labels.

A useful scrape distinguishes resident, closing, parked, opening and failed, with one process identity, a count and duration per reopen attempt, and a separate release outcome of verified, failed or unavailable. The [existing load metrics](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/server/load_metrics.zig#L12-L58) cover request and park state. The [optional tier health attachment](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/server/tier_residency_health.zig#L1-L23) is a separate interface. [A missing allocation baseline can permit progress](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/server/idle_unload.zig#L256-L272). In that case reporting a verified release would overstate the evidence. A successful engine ledger check still does not prove host headroom.

Count one open for joined callers and one terminal outcome per attempt. Confirm a failed or rolled-back wake does not report ready or double-count work. Scrapes must never trigger a wake. Test the transition order and concurrent reads with the engine's existing [lifecycle wiring tests](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/zig/src/server/sleep_wake_wiring_test.zig). Keep the reservation, permission to wake, timeout policy and multi-node recovery in the compute controller. [The gateway evaluation](inference-handoff.md) covers client retries and connection drain.

For measured qualification, compare normal service, park, controlled restart and a bounded second workload in both start orders. Obtain a separate window first. Keep the [serving guards and recovery procedure](../../sparks/inference/k8s/README.md#co-residency-guardrails). Stop the borrower on unexpected activity, placement change, falling headroom or service degradation. Verify process exit, memory return, both model placements and a correct real reply before releasing any hold. A failed verification must block the next loan.

For a performance proposal, hold checkpoint, tokenizer, template date, token IDs, seed, driver, settings and peer layout fixed. Separate first load, warm start, write cost, restored rows, first correct token and sustained decode. Compare drafting on and off. Use expected token IDs and logits, a known cache miss and an interrupted save as controls. Follow [upstream coordination, exactness and performance receipts](https://github.com/ashhart/TensorFold/blob/1bf22282197a021e742bfff0961b8f60d9ddabe2/CONTRIBUTING.md) before proposing a patch. [The engine investigation](https://github.com/kelchm/home-lab/issues/2132) tracks hardware evidence and upstream decisions.
