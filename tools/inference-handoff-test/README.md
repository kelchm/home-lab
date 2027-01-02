# inference-handoff-test

`inference-handoff-test` is a zero-dependency Go harness (`#2151`) for verifying OpenAI (`/v1/chat/completions`) and Anthropic (`/v1/messages`) streaming, retry, refusal, cancellation, and transition-hold behavior across model handoffs and outages. Every scenario runs deterministically 100% offline against a loopback HTTP/SSE mock server in milliseconds (`--mode offline` and `go test -race ./...`), and the same CLI can probe a live gateway during hardware qualification windows (`--mode live`).

## Scenarios

| Scenario | Format / Profile | What it verifies |
| --- | --- | --- |
| `healthy-stream-openai` | OpenAI SSE (`pi`) | Complete SSE payload ending with `[DONE]`, `engine_acceptances == 1`, `leaked_generations == 0`, `duplicate_starts == 0`. |
| `healthy-stream-anthropic` | Anthropic SSE (`claude-code`) | Complete SSE payload ending with `message_stop`, `engine_acceptances == 1`, `leaked_generations == 0`, `duplicate_starts == 0`. |
| `brief-503-retry-after` | OpenAI SSE (`pi`) | Transient `HTTP 503` + `Retry-After: 1` recovers cleanly on retry with `retry_after_honored == true` and `engine_acceptances == 1`. |
| `extended-refusal-503` | OpenAI SSE (`pi`) | Exclusive reservation refusal (`HTTP 503` + `Retry-After: 30` + JSON `model_reserved`) fails fast on attempt 1 with `engine_acceptances == 0` and preserves the actionable error message. |
| `pre-header-drop` | OpenAI SSE (`pi`) | Upstream accepts POST and drops TCP before headers; verifies retry behavior and explicitly flags `engine_acceptances == 2` (`duplicate_starts == 1`, `duplicate_start_detected == true`). |
| `mid-sse-cut` | OpenAI SSE (`pi`) | Upstream sends `HTTP 200` and the first delta then drops TCP without `[DONE]`; verifies incomplete-stream detection (`stream_complete == false`, never treated as success). |
| `client-cancel-during-hold` | OpenAI SSE (`pi`) | Caller disconnects while held in the pre-dispatch Transition Holder; verifies `engine_acceptances == 0` and `leaked_generations == 0`. |
| `transition-hold-wake` | OpenAI SSE (`pi`) | Pre-dispatch hold simulating Glimmer `0 -> 1` wake (`--wake-hold`, default `150ms` offline vs `~15 s` real) releases once Ready with `engine_acceptances == 1` and `0` aborted sessions. |
| `transition-hold-shrink` | OpenAI SSE (`pi`) | Pre-dispatch hold simulating GLM `TP2 <-> 1-Spark` shrink (`--shrink-hold`, default `250ms` offline vs `~40 s` real) releases once Ready with `engine_acceptances == 1` and `0` aborted sessions. |
| `in-flight-drain-barrier` | OpenAI SSE (`pi`) | Active SSE stream finishes uninterrupted while a concurrent arrival waits behind the drain barrier (`max_concurrent_engine_streams == 1`, `leaked_generations == 0`, `duplicate_starts == 0`). |

## Offline CI verification

Run all tests under the race detector and emit a machine-readable JSON report without touching the cluster:

```sh
cd tools/inference-handoff-test
mise x go@1.27.5 -- go vet ./...
mise x go@1.27.5 -- go test -count=1 -v -race ./...
mise x go@1.27.5 -- go run ./cmd/inference-handoff-test --mode offline --json
```

Pass `--scenario <name>` (or a comma-separated list) and `--client pi|claude-code|codex|hermes` to target individual scenarios or client retry profiles from [`docs/evaluations/inference-handoff.md`](../../docs/evaluations/inference-handoff.md).

## Live gateway qualification

During an authorized hardware qualification window, pass `--mode live` and supply the gateway API key strictly through an environment variable (`INFERENCE_API_KEY` by default, configurable via `--api-key-env`). The tool injects `Authorization: Bearer` (OpenAI) or `x-api-key` (Anthropic) directly on outbound requests and never prints, logs, or serializes API keys or URL credentials.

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

Fault-injection scenarios that require cutting local TCP sockets (`pre-header-drop`, `mid-sse-cut`, `in-flight-drain-barrier`) are automatically marked `skip` in `--mode live` and remain verified in `--mode offline`. See [`docs/compute/inference-elasticity.md`](../../docs/compute/inference-elasticity.md) for the transition-hold architecture and hardware qualification gates.
