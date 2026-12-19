# `glimmer15-llamacpp-2026.12.19-512k` Qualification Record

Qualification evidence for running `meta-models/Muse-Glimmer-1.5-30B-GGUF` (`Q4_K` + DFlash-2 draft + `mmproj` ViT-G/14) co-resident on `k8s-prod-spark-2` alongside `GLM-5.3-Flash` TP=2 (`glm53-mia-2026.12.18-25bpw-tp2`) behind `agentgateway` at `https://ai.home.kelch.io/v1`.

## Pinned artifact & runtime

- **Manifest:** [glimmer15-llamacpp.yaml](../../k8s/glimmer15-llamacpp.yaml)
- **Container image:** `ghcr.io/ggml-org/llama.cpp@sha256:48b1b70584dddab6823b23d9cb7c1dc6ecf4559ba44d30ae6fc623bf6009e4f3` (`server-cuda13-b13499`, `linux/arm64`, CUDA 13.5.0 with native `sm_121a-real` GB10 kernels)
- **Model snapshot:** `meta-models/Muse-Glimmer-1.5-30B-GGUF@916bf4e6737f6e99751310a7d4c569f21da516aa` (`Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf`, `dflash-Muse-Glimmer-1.5-30B-INT4-Q4_K.gguf`, `mmproj-Muse-Glimmer-1.5-30B-INT4.gguf`)
- **Profile:** `524,288` (`512K`) unified context (`-c 524288 -np 2 --kv-unified`), `-ctk q8_0 -ctv q8_0`, `-ub 1024`, `-n 32768`, `--spec-type draft-dflash --spec-draft-n-max 15`, `--sleep-idle-seconds 300`, `BestEffort` QoS + `6.0 GiB / 2.0 s` userspace `MemGuard` wrapper.

## Qualification gates (2026-12-19, `k8s-prod`)

| Gate | Result | Measured evidence |
| --- | --- | --- |
| Cold boot (native `sm_121a-real`) | PASS | `4.3 s` container Running → Ready (`0` PTX JIT stalls; `13.24 GiB` free loaded on `spark-2`) |
| Idle sleep & on-demand wake | PASS | Reclaims `~22–31 GiB` on idle (`35.2–36.75 GiB` free on `spark-2`); `/v1/models` stays asleep; live chat wakes to first token in `4.86 s` |
| Throughput & long context | PASS | `28.9–35.3 tok/s` solo, `48.1 tok/s` 2× agg, `32.0 tok/s` PR review; `19.7K` (`1,104 tok/s`, `0.42 s` cached), `78.4K` (`996 tok/s`, `0.58 s` cached), `156.7K` (`879 tok/s`, `54.5 tok/s` decode, `needle=True`, `0.73 s` cached); `8.36 GiB` 10 Hz min free across full sweep |
| Multimodal vision & peak RAM | PASS | `256 px` `0.68 s` / `88.3 tok/s`, `1024 px` `2.98 s` / `79.9 tok/s`, `8× 1024 px` batch in `33.4 s` + `60K`+`2× 1024 px` in `75.4 s` alongside 4× GLM (`10.64 GiB` 10 Hz min free) |
| Agentic tool calling & review quality | PASS | `5/5` multi-turn streaming tool loops (`5/5` parallel turn-1 calls, `forced tool_choice = ok`, `0` bad JSON, `0` leaked markup); `10/10` homelab bug-finding diff benchmark (`33.0 tok/s` med) |
| Real `MemGuard` shed race (`<2.5 GiB`) | PASS | Step-drop to `1.14 GiB` triggered `SIGTERM` at `2.0 s`; `llama-server` exited cleanly (`exitCode=73`, no `SIGKILL`) in `0.72 s`; total `<2.5 GiB` dwell `1.61 s` (vs GLM `4.0 s` guard); GLM `78/78` HTTP 200, `0` restarts |
| Forced restarts under 4× GLM load | PASS | `3/3` restarts ready in `11–12 s` with `40/40` GLM HTTP 200 (`29.0 tok/s`/st E2E), `13.92 GiB` 10 Hz min free, `0` RoCE errors |
| Empty-`spark-2` boot-order invariance | PASS | Glimmer booted first (`26.0 GiB` used); GLM booted behind it with bit-for-bit `4,814` KV pages (`15.98 GiB`) and `13.94 GiB` free |
| 18-minute mixed `181K` GLM soak | PASS | `83/83` GLM turns (`N=4` & `N=6`) + `13/13` Glimmer reviews (incl. `53.6K` prompt): `0` errors, `0` restarts, `0` readiness flaps, `0` Xids, `0` thermal throttling (`79 °C` `spark-1`, `81 °C` `spark-2`, `8.27 GiB` min free on `spark-2`) |

## Why `llama.cpp` CUDA 13 (`512K`) over alternatives

- **vs `1M` `Q8_0` KV (`llama.cpp`):** `1M` booted in `4 s` but dipped to `3.81 GiB` 10 Hz min free under load, below the `6.0 GiB` `MemGuard` floor; revisit `1M` once upstream `llama.cpp` supports 4-bit global KV with `F16` SWA layers (`ggml-org/llama.cpp#35154`).
- **vs SGLang NVFP4 (`flashinfer_cutlass` + `trtllm_mha` draft ring):** SGLang doubled text prefill (`1,742–2,284 tok/s`) and hit `32–49 tok/s` decode (`10/10` diffs, `5/5` tools, boot-order invariant at `393K` / `mem=0.63`), but lacks unified-memory idle unload (`~32.6 GiB` resident even idle), ran `1.76×` slower on `8× 1024 px` image batches (`58.7 s`), and dipped to `5.79 GiB` 10 Hz min at `mem=0.66`. `llama.cpp` CUDA 13 gives GLM 100% of its solo speed and `~36.8 GiB` free whenever Glimmer is idle, while matching review and tool-calling quality.
