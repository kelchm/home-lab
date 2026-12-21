# `glimmer15-mia-2026.12.21-512k` Qualification Record

Qualification evidence for running `meta-models/Muse-Glimmer-1.5-30B-NVFP4` + `W4A16_NVFP4` DFlash-2 (`kelchm/spark-inference` release `glimmer15-mia-2026.12.21`, MiaAI-Lab GB10 NVFP4 kit on native Zig TensorFold) co-resident on `k8s-prod-spark-2` alongside `GLM-5.3-Flash` TP=2 (`glm53-mia-2026.12.18-25bpw-tp2`) behind `agentgateway` at `https://ai.home.kelch.io/v1`.

## Pinned artifact & runtime

- **Manifest:** [glimmer15-mia.yaml](../../k8s/glimmer15-mia.yaml)
- **Container image:** `ghcr.io/kelchm/spark-inference/glimmer15-mia@sha256:28b2a515cb56c842747219435d9ac75be6ad1e0506f3b344ea32855b31e0a3a2` (`glimmer15-mia-2026.12.21`, `kelchm/TensorFold` `deploy/glimmer15-mia@3c452a6144b9`, `MiaAI-Lab/Muse-Glimmer-1.5-DGX-Spark@85b03b3d` on `ashhart/TensorFold@7436b454`, CUDA 13.3 `sm_121`, pinned `libjpeg-turbo 3.1.4.1` and `libwebp 1.6.0`)
- **Model snapshots:** `meta-models/Muse-Glimmer-1.5-30B-NVFP4@10be8b0abc62ea899ac715f7d9ad29517b203604` + `meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant@29586efd3008f8df8f0c6fd573ec283e3cd85e43`
- **Profile:** `524,288` (`512K`) per-request context (`PARALLEL=2`, `1,610` FP8 E4M3 paged KV pages = `824,320` total tokens across 2 streams, `5.43 GiB` KV + `2.0 GiB` RAM prompt cache, `TENSORFOLD_CUDA_MEMORY_LIMIT_GB=29`, `TENSORFOLD_MEMORY_RESERVE_GIB=8`, `TF_MEMPOOL_WARM_MIB=0`, `KV_CACHE=bf16` + baked `TF_MG_KV_FP8=1`, `IDLE_UNLOAD=300`, NVMe `HOME` at `/var/mnt/spark-data/tf-home-glimmer`), `BestEffort` QoS (`oom_score_adj=1000`) + `6.0 GiB / 2.0 s` `MemGuard` + `wait-for-memory` (`>= 34 GiB`).

## Qualification gates (2026-12-21, `k8s-prod`)

Core throughput, long-context, vision, tool-calling, diff-quality, mixed-soak, and `SIGTERM` shed gates were measured against the exact `7436b454` + `85b03b3d` binary on `k8s-prod-spark-2` alongside live `GLM-5.3-Flash`; container entrypoint, scoped `--api-key-file`, `KV_CACHE=bf16` + `TF_MG_KV_FP8=1`, and `tensorfold-health` idle-unload probes were then verified live against the published CI digest `sha256:28b2a515cb56...`.

| Gate | Result | Measured evidence |
| --- | --- | --- |
| Published CI image cold boot & memory (`512K`, `p=2`, `2 GiB` cache) | PASS | `13.5 s` load (`14 s` to `tensorfold-health --mode ready` 200); `21.40 GiB` model + `5.43 GiB` FP8 E4M3 paged KV (`1,610` pages) + `2.0 GiB` prompt cache; `12.13 GiB` `MemAvailable` loaded on `spark-2` |
| Idle unload & `tensorfold-health` sleep probe (`IDLE_UNLOAD=45` / `180`) | PASS | Unloads back to `39.63 GiB` free on `spark-2` (reclaiming `~27.5–31.8 GiB`); `tensorfold-health` confirms `/health` `503` via authenticated `/v1/load` (`parked: true`) + `/v1/models` (`200`) and exits `0` (`sleeping: true`) without waking (`39.59 GiB` post-probe); live wake TTFT `12.79 s` (`13.64 s` total) |
| Throughput & concurrency (`1M` / `p=4` sweep) | PASS | Solo `59.5 tok/s` prose / `73.5 tok/s` code / `39.8 tok/s` review; `82.6 tok/s` `2×` agg (`41.3`/stream); `159.7 tok/s` `4×` agg (`39.9`/stream, `0.267 s` med TTFT) |
| Long context, needle recall & prefix cache | PASS | `29.1K` (`4,173 tok/s`, `71.7 tok/s` decode), `115.8K` (`3,195 tok/s`, `63.9 tok/s`), `231.3K` (`2,193 tok/s`, `48.5 tok/s`), `375.8K` (`1,303 tok/s`, `42.7 tok/s`) — `4/4` `needle=True`, flat `7.73–7.94 GiB` 10 Hz min free; with `PROMPT_CACHE_GIB=2` (`512K`, `p=2`), `115.7K` cold `2,996 tok/s` -> cached replay **`0.523 s` TTFT** (`56.3 tok/s` decode, `10.47 GiB` free) |
| Multimodal vision & peak RAM | PASS | `256 px` `0.87 s` (`107.8 tok/s`, PASS), `1024 px` `4.15 s` (`95.5 tok/s`, PASS), `8× 1024 px` batch in `26.57 s` (`7.30 GiB` min free), `89.4K` (`60K`+`2× 1024 px`) in `33.82 s` (`7.56 GiB` min free) |
| Agentic tool calling & API parity | PASS (with note) | `5/5` multi-turn streaming tool loops (`5/5` parallel turn-1 calls, `118–146 tok/s`, `0` bad JSON, `0` leaked markup); `tool_choice: "none"` `200 OK`, `enable_thinking: false` `200 OK`, Anthropic `/v1/messages` `200 OK`; `tool_choice: "required"`, named `tool_choice`, and `response_format: json_schema` return `HTTP 400` (see tradeoff below) |
| Homelab bug-finding diff benchmark | PASS | `10/10` homelab diffs at `45.6 tok/s` median (`reasoning_effort=medium`, `max_tokens=2048`) |
| 5-minute mixed `GLM-5.3-Flash` (`4×`) + Glimmer soak | PASS | `72/72` GLM turns (`15.2 tok/s`/stream med) + `13/13` Glimmer turns incl. `52K` prompts (`16.6 tok/s` med): `0` errors, `0` restarts, `0` thermal throttling (`51 °C` `spark-1`, `64 °C` `spark-2`), `6.60 GiB` 10 Hz min free even at `1M`/`p=4` with container-local spill |
| `SIGTERM` shed latency | PASS | Clean `SIGTERM` exit in `1.31 s` (`10.47 → 39.85 GiB` free within `0.5 s`); manifest pins `MEMGUARD_STOP_GRACE_SECONDS=2` so even a stalled exit escalates to `SIGKILL` inside GLM's `4.0 s` guard |

## Tradeoffs vs `glimmer15-llamacpp-2026.12.19-512k`

- **Gains:** `1.4–2.0×` faster solo decode (`40–74` vs `29–35 tok/s`), `1.72×` faster `2×` concurrency (`82.6` vs `48.1 tok/s`), `2.5–3.8×` faster long-context prefill (`3,195` vs `996 tok/s` around `100K`), faster `8× 1024 px` vision (`26.6 s` vs `33.4 s`) and `2.2×` faster `60K`+vision (`33.8 s` vs `75.4 s`), working `tool_choice: "none"` and `enable_thinking: false`, native Anthropic `/v1/messages`, and unified TensorFold runtime/observability with `GLM-5.3-Flash`.
- **Tradeoffs:** `muse_glimmer_nvfp4` does not wire constrained decoding (`xgrammar`) yet, so `tool_choice: "required"`, named `tool_choice`, and `response_format: json_schema` return `HTTP 400`; idle wake takes `~12.8 s` vs `4.9 s` on `llama.cpp`. Keep [glimmer15-llamacpp.yaml](../../k8s/glimmer15-llamacpp.yaml) as a rollback manifest if a workload requires strict constrained decoding before upstream adds grammar support.
- **Why `512K` (`29 GiB` cap) over `1M` (`31 GiB` cap) by default:** `512K` with `PARALLEL=2` and `PROMPT_CACHE_GIB=2` keeps `12.1 GiB` free loaded (`10.5 GiB` with `115.7K` cached) and delivers `0.523 s` cached prefix replay while matching `agentgateway`'s `524,288` context setting; `1M` (`TENSORFOLD_CUDA_MEMORY_LIMIT_GB=31`, `PARALLEL=2`, `PROMPT_CACHE_GIB=2`) also fits (`~9.5–10 GiB` free) if a `1M` window is later needed.
