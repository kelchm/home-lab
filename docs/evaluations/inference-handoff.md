# Inference requests during compute handoffs

Evaluated 2026-12-31 with the [standalone agentgateway image](../../kubernetes/apps/inference/agentgateway/app/helmrelease.yaml) pinned at 1.9.0. This is a local compatibility and failure rehearsal. No inference deployment was changed.

## Recommendation

Keep the gateway responsible for client identity, routing, format translation, overload responses and bounded admission before dispatch. Keep the engine responsible for accepting, canceling and draining generation. The compute coordinator owns reservations, the resource budget for wake-up and recovery after interruption. The last component able to prevent a model from taking new work must acknowledge a drain.

Use the existing Glimmer wake path while its memory stays reserved. Keep generation retries disabled. Give callers a bounded, understandable refusal during an extended absence. A late request that could have started generation has an unknown outcome. Replaying it could perform the work twice.

## Evidence

The permanent [gateway regression check](../../scripts/ci/check-agentgateway.py) copies the checked-in model catalog, supported formats, aliases and routing rules into local gateway replicas on a Docker-internal network with synthetic credentials and mock HTTP engines. No ports are published. The static checks inspect the [HTTPRoute](../../kubernetes/apps/inference/ingress/app/httproute.yaml) path and timeout rules separately. Requests go straight to the replicas; this does not exercise Traefik, TLS, Kubernetes networking or real engine startup latency. The caller-disconnect, admission-callout, allowlist-reload and real-client measurements below were recorded during the one-off 2026-12-31 evaluation and are not run in CI.

| Case | Observed behavior | Consequence |
| --- | --- | --- |
| No mock engine listening | Gateway readiness and the ordered model catalog still succeeded. | Verify backend state and an actual client response on recovery. Preserve the default and alias during downtime. |
| Native and translated Responses | GLM received Responses, including through the compatibility alias. Glimmer received Chat Completions. | Test the wire format and the actual upstream operation. A catalog entry cannot establish tool or context compatibility. |
| Stream cut after its first text delta | The client received HTTP 200 but no valid final event. | Check the final protocol marker and transport completion. Never restart an interrupted answer at the gateway. |
| Backend accepted the POST and dropped the connection before headers | The current configuration dispatched once. A test-only policy with one retry and an empty list of HTTP codes succeeded after **two acceptances**. | Keep retries unset. [Transport errors follow a separate decision](https://github.com/agentgateway/agentgateway/blob/v1.9.0/crates/agentgateway/src/proxy/httpproxy.rs#L4143-L4152). |
| Caller left after the engine accepted, then the connection to the engine broke *(one-off evaluation)* | Each of the ordinary and retry-enabled probes saw one dispatch through two seconds after disconnect. | The number of starts is observable in the fixture. Whether real GPU work stopped is unknown. |
| Simulated admission check *(one-off evaluation)* | An HTTP `extAuthz` callout could send just the model name, return a refusal with retry guidance, delay a call and drop an abandoned waiter before backend dispatch. | A short wait is feasible. Its value and cost under real load still need measurement. |
| Admission endpoint stopped *(one-off evaluation)* | The test route configured to require a decision became unavailable. An independent route still worked. | A compulsory call to a central coordinator on every healthy request couples their availability. |
| One replica reloaded a narrower allowlist *(one-off evaluation)* | The changed peer rejected the alias while the unmodified one accepted it. | Replica agreement alone cannot fence direct engine access. |
| SIGTERM during a stream | An active request on the terminating peer finished after the ten-second minimum drain interval while the surviving replica served new work. | Verifies graceful connection drain on the pinned binary. Abrupt loss, a 300-second overrun and Kubernetes endpoint removal remain separate cases. |

The checked-in HTTPRoute has zero request and backend timeouts and no retry policy. It includes Chat, legacy Completions, Messages, Responses and the catalog. The exact Messages match excludes `/v1/messages/count_tokens`. Legacy Completions, token counting, image content, streaming tools and an actual multi-minute prefill remain untested end to end.

## Client behavior *(one-off evaluation, 2026-12-31)*

One Linux arm64 invocation per case, using the ordinary gateway with retries disabled. Pi used Chat Completions, Codex native Responses, Claude Code Messages and Hermes Chat Completions through the `spark` alias. All four started in streaming mode. A healthy generation and a 700 ms prefill pause each produced one acceptance, one completed response and a successful exit per client.

| Client | First call refused, then ready | Lost response after acceptance | Cut after text | Persistent 429 | Persistent 503 |
| --- | --- | --- | --- | --- | --- |
| Pi 1.12.0 | 2 POSTs | 2 starts | 2 starts | 4 POSTs, reason shown | 4 POSTs, reason shown |
| Codex 0.180.0 | 2 POSTs | 2 starts | 2 starts | 6 POSTs, reason absent | 13 POSTs by cutoff |
| Claude Code 2.1.358 | 2 POSTs | 2 starts | 2 starts | 6 POSTs by cutoff | 6 POSTs by cutoff |
| Hermes 1.1.2 | 2 POSTs | 2 starts | 2 starts, exit 1 | 3 POSTs, reason shown | 14 POSTs by cutoff |

The temporary refusal was a 503 with `Retry-After: 1`. All four recovered with one acceptance. Persistent refusals included `Retry-After: 2` and started no work. Pi backed off for roughly two, four and eight seconds. Codex retried at roughly two-second intervals. Claude Code's delays grew. Hermes retried the temporary refusal without waiting a second. Treat these headers as guidance.

After either ambiguous failure, each client caused two mock engine starts and one completed write. Pi, Codex and Claude Code repeated the same normalized request body and exited successfully. Hermes changed to a non-streaming request with the same test identifier. After the cut, its output contained the final answer marker despite a failing exit code. These observations establish duplicate generation attempts; they do not show that an external tool ran twice.

## Choosing a boundary

| Option | Ordinary calls | Handoff and recovery | Cost of another backend |
| --- | --- | --- | --- |
| Keep engine wake and static gateway routes | No coordination round trip. Preserve the deployed aliases, client allowlists and formats. | Appropriate while wake capacity remains protected. Allows a late wake. Cannot grant exclusive use. | Register the concrete backend, catalog and capabilities. Test each native and translated path and the fixed default. |
| Require a synchronous gateway decision per call | Can refuse before dispatch. Adds latency and a new failure dependency on the healthy path. | Fails closed in the experiment. A stale replica or a direct caller can still bypass the decision. | Every route needs the same model identity mapping, error behavior, deadline and load test. |
| Durable compute coordinator plus engine acknowledgement | Keep ordinary dispatch local. The gateway can expose demand and a bounded pre-dispatch refusal when a service is known to be unavailable. | **Recommended for lending capacity.** Require a durable reservation, an acknowledged barrier on every producer and actual release. Restore desired state from that record and verify the backend before reopening. | Implement a lifecycle adapter with explicit capabilities. A backend without a proven drain needs a controlled stop or must decline the reservation. |

The third option is an architectural recommendation. The experiment validates only the gateway pieces. It does not exercise a coordinator or establish an engine-side drain guarantee. Changing the gateway alone would leave the same direct-call and physical-release questions open.

## Reproduce

Run from the repository root with Python 3.11+, `yq` and local Docker. The pinned gateway and helper images are pulled by digest as needed.

```sh
python3 scripts/ci/test-check-agentgateway.py
python3 scripts/ci/check-agentgateway.py --config-only
python3 scripts/ci/check-agentgateway.py
```

The automated regression check validates static `ConfigMap`/`HelmRelease`/`HTTPRoute` invariants, catalog and alias order without running backends, streaming and non-streaming format dispatch for every configured model, truncated-stream detection, single dispatch on pre-header drops (with a retry-enabled negative control), and graceful `SIGTERM` drain across `CONNECTION_MIN_TERMINATION_DEADLINE`.

## Operating boundaries

- A request can reach the same physical engine through different names. Count all aliases together. A per-replica limit cannot establish global capacity. Measure mixed calls sharing a machine identity before changing limits.
- During a reservation, wait for active work and prevent new admissions at a boundary shared by all relevant paths. A config reload on one gateway, a quiet metrics interval or removing a model from discovery cannot establish isolation. If the engine cannot fence new work, a controlled stop and proof of release may be necessary.
- Keep healthy inference available when the coordinator fails. A missing acknowledgement prevents a new exclusive grant. An existing grant needs durable state, an expiry and recovery that checks for remaining work before reopening.
- Do not add a standby destination that changes the model, context, available tools or locality without explicit selection and independent qualification. A second serving layout must handle ongoing conversations that cached capabilities earlier.
- Exercise an actual rollout, prolonged prefill, concurrency and cancellation on supported clients before adopting a holding policy. The [gateway workstream](https://github.com/kelchm/home-lab/issues/2150) tracks these checks.
