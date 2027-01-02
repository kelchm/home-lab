# inference-handoff-test

`inference-handoff-test` is a zero-dependency Go harness (`#2151`) for verifying OpenAI (`/v1/chat/completions`) and Anthropic (`/v1/messages`) streaming, retry, refusal, cancellation, and transition-hold behavior across model handoffs and outages. Every scenario runs deterministically 100% offline against a loopback HTTP/SSE mock server (`--mode offline` and `go test -race ./...`), and the same CLI can probe a live gateway during hardware qualification windows (`--mode live`).

## Client profiles: measured baseline vs synthetic fast-fail

Client presets in [`internal/harness/profiles.go`](internal/harness/profiles.go) separate the **measured baseline behaviors** recorded in [`docs/evaluations/inference-handoff.md`](../../docs/evaluations/inference-handoff.md) from an explicit **synthetic fast-fail check** (`--fast-fail-on-reserved`):

- **Measured baseline presets (`--client pi|claude-code|codex|hermes`):** All four measured clients retried both pre-header TCP drops and mid-SSE cuts into two engine starts (`RetryOnPreHeader: true`, `RetryOnMidStream: true`). Persistent `503` retry counts match the evaluation: `pi` (`3` retries / `4` POSTs, exponential `~2 s / 4 s / 8 s`), `claude-code` (`5` retries / `6` POSTs, Anthropic `/v1/messages`), `codex` (`12` retries / `13` POSTs, `~2 s` fixed cadence — note live Codex `0.180.0` speaks OpenAI native Responses `/v1/responses`, whereas this harness emulates its retry cadence synthetically over Chat Completions `/v1/chat/completions`), and `hermes` (`13` retries / `14` POSTs, `HonorRetryAfter: false` — never silently overridden to `true`).
- **Format propagation:** Passing `--client claude-code` runs all non-OpenAI-specific scenarios over Anthropic `/v1/messages` with `x-api-key` and strict Anthropic SSE validation (`event: message_stop` paired with valid JSON `data: {"type":"message_stop"}`, rejecting `event: error` frames). `healthy-stream-openai` and `healthy-stream-anthropic` always exercise their respective wire formats.
- **Synthetic fast-fail check (`--fast-fail-on-reserved`):** None of the measured real clients currently special-case a custom `model_reserved` code to abort on attempt `1`. By default, `extended-refusal-503` verifies that the *server* returns fast pre-dispatch `HTTP 503 + Retry-After: 30 + model_reserved` with `0` engine acceptances across the profile's real measured retry count. Pass `--fast-fail-on-reserved` to exercise the synthetic/ideal attempt-1 fast-fail behavior.

## Scenarios

| Scenario | Default format / profile | What it verifies offline (`--mode offline`) | Live mode (`--mode live`) |
| --- | --- | --- | --- |
| `healthy-stream-openai` | OpenAI SSE (`pi`) | Complete SSE payload ending with `[DONE]` (rejecting any in-band JSON `"error"` chunk), `engine_acceptances == 1`, `leaked_generations == 0`, `duplicate_starts == 0`. | Runs by default against `--base-url`. |
| `healthy-stream-anthropic` | Anthropic SSE (`claude-code`) | Complete SSE payload ending with `event: message_stop` + JSON `{"type":"message_stop"}` (rejecting bare `event: message_stop` + EOF or `event: error`), `engine_acceptances == 1`, `leaked_generations == 0`, `duplicate_starts == 0`. | Runs by default against `--base-url`. |
| `brief-503-retry-after` | Selected profile (`pi` default) | Transient `HTTP 503 + Retry-After: 1` recovers cleanly with `engine_acceptances == 1`; asserts wall-clock wait `>= 80%` of scaled `Retry-After` when `HonorRetryAfter` is true (and preserves `retry_after_honored == false` for `hermes`). | `skip` unless `--live-expect-transition` is passed (then requires observed `503` + `Retry-After` recovery; immediate `200` and `429` retry fail). |
| `extended-refusal-503` | Selected profile (`pi` default) | Server returns fast pre-dispatch `HTTP 503 + Retry-After: 30 + model_reserved` with `0` engine acceptances and actionable body across the profile's measured retries (or `1` attempt with `--fast-fail-on-reserved`). | `skip` unless `--live-expect-refusal` is passed (judges the first response and requires observed `503` + `Retry-After` + `model_reserved`; immediate `200` and `429` fail). |
| `pre-header-drop` | Selected profile (`pi` default) | Upstream accepts POST and drops TCP before headers; verifies retry behavior and explicitly flags `engine_acceptances == 2` (`duplicate_starts == 1`, `duplicate_start_detected == true`). | Always `skip` (requires local fault injection). |
| `mid-sse-cut` | Selected profile (`pi` default) | Upstream sends `HTTP 200` and the first delta then drops TCP without its terminal marker; verifies incomplete-stream detection (`mid_stream_cuts == 1`, never accepted as complete) and flags the measured client retry into `engine_acceptances == 2` (`duplicate_starts == 1`). | Always `skip` (requires local fault injection). |
| `client-cancel-during-hold` | Selected profile (`pi` default) | Caller disconnects while held in the pre-dispatch Transition Holder; verifies `engine_acceptances == 0` and `leaked_generations == 0` (unit tests also inject `IgnoreCancel: true` to prove a leaky holder/engine increments `leaked_generations > 0` and fails the scenario). | `skip` unless `--live-expect-transition` is passed (waits at least `--live-min-hold` before canceling and requires no HTTP response before cancel; any `200`, `429`, or `503` response fails). |
| `transition-hold-wake` | Selected profile (`pi` default) | Pre-dispatch hold simulating Glimmer `0 -> 1` wake (`--wake-hold`, default `150ms` offline) releases once Ready with `engine_acceptances == 1` and `0` aborted sessions. | `skip` unless `--live-expect-transition` is passed (then requires single-attempt pre-header wait `>= --live-min-hold` with `0` retries or observed `503` + `Retry-After` recovery; immediate `200`, `429` retry, and bare `503` without `Retry-After` fail). |
| `transition-hold-shrink` | Selected profile (`pi` default) | Pre-dispatch hold simulating GLM `TP2 <-> 1-Spark` shrink (`--shrink-hold`, default `250ms` offline) releases once Ready with `engine_acceptances == 1` and `0` aborted sessions. | `skip` unless `--live-expect-transition` is passed (then requires single-attempt pre-header wait `>= --live-min-hold` with `0` retries or observed `503` + `Retry-After` recovery; immediate `200`, `429` retry, and bare `503` without `Retry-After` fail). |
| `in-flight-drain-barrier` | Selected profile (`pi` default) | Active SSE stream finishes uninterrupted while a concurrent arrival waits behind the drain barrier (`max_concurrent_engine_streams == 1`, `leaked_generations == 0`, `duplicate_starts == 0`). | Always `skip` (requires local fault injection). |

## Offline CI verification

Run all tests under the race detector and emit a machine-readable JSON report without touching the cluster:

```sh
cd tools/inference-handoff-test
mise x go@1.27.5 -- go vet ./...
mise x go@1.27.5 -- go test -count=1 -v -race ./...
mise x go@1.27.5 -- go run ./cmd/inference-handoff-test --mode offline --json
```

Pass `--scenario <name>` (or a comma-separated list), `--client pi|claude-code|codex|hermes`, and optionally `--fast-fail-on-reserved` to target individual scenarios or client profiles.

## Live gateway qualification

During an authorized hardware qualification window, pass `--mode live` and supply the gateway API key strictly through an environment variable (`INFERENCE_API_KEY` by default, configurable via `--api-key-env`). `--base-url` is validated with `net/url.Parse` (`http`/`https` scheme + host only; embedded credentials and query strings are rejected without echoing the raw URL), automatic HTTP redirects are disabled (`http.ErrUseLastResponse`) so `Authorization` / `x-api-key` headers can never be forwarded cross-host, and all upstream error codes/messages and transport errors are sanitized before appearing in reports.

In `--mode live`, backend-side counters (`engine_acceptances`, `leaked_generations`, `duplicate_starts`) are unavailable from the client perspective and serialize as `null` in JSON (`n/a` in text output) rather than fabricating `0`. Pair live rehearsal runs with TensorFold `/metrics` and `spark-memguard` metrics to verify backend acceptances and leak freedom.

```sh
export INFERENCE_API_KEY='<gateway-key>'
cd tools/inference-handoff-test
mise x go@1.27.5 -- go run ./cmd/inference-handoff-test \
  --mode live \
  --base-url https://ai.home.kelch.io/v1 \
  --model GLM-5.3-Flash \
  --scenario healthy-stream-openai,healthy-stream-anthropic \
  --json
```

During an active reservation or transition rehearsal, opt into strict live transition/refusal assertions with `--live-expect-refusal` (for `extended-refusal-503`) or `--live-expect-transition` (for `brief-503-retry-after`, `transition-hold-wake`, `transition-hold-shrink`, and `client-cancel-during-hold`, with `--live-min-hold` controlling both the minimum single-attempt pre-header hold threshold and the minimum pre-cancel wait). Because cold pod wakes and `TP2 <-> 1-Spark` transitions can exceed the default `30s` per-scenario timeout, pass `--timeout 90s` for live transition rehearsals:

```sh
export INFERENCE_API_KEY='<gateway-key>'
cd tools/inference-handoff-test
mise x go@1.27.5 -- go run ./cmd/inference-handoff-test \
  --mode live \
  --base-url https://ai.home.kelch.io/v1 \
  --model Muse-Glimmer-1.5 \
  --scenario transition-hold-wake,client-cancel-during-hold \
  --live-expect-transition \
  --live-min-hold 2s \
  --timeout 90s \
  --json
```

See [`docs/compute/inference-elasticity.md`](../../docs/compute/inference-elasticity.md) for the transition-hold architecture and hardware qualification gates.
