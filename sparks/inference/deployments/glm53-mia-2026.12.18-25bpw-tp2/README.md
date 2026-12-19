# GLM-5.3-Flash EXL3 v2 2.5bpw TP2 Qualification (`glm53-mia-2026.12.18`)

**Verdict:** `qualified` on `2026-12-18` against live `k8s-prod` Talos Linux DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`).

## Release identity

- **Image:** `ghcr.io/kelchm/spark-inference/glm53-mia@sha256:b83619e9dc604126a59c4379ceee3a2a470cff1a9555ad41fa8737535c7d4145`
- **Engine:** `kelchm/TensorFold@2ddf8ee96198fc3309a8f1d02faf6c674b998cef` (upstream `ashhart/TensorFold@81de26f649677aa72ae0034d4af6e010cd947038` + 96 patches from `MiaAI-Lab/GLM-5.3-Flash-1210-DGX-Spark@ccfc2be6681f76d3dcd9bc1e83865cccc8ec5a00`, `patches_sha256` `59710a55aa7f362d9e0a816ae0d2250741a5d420a156b93eb7dab10550400e1a`, Zig `0.17.0` `cortex_a725+aes-mte-perfmon+sha2+sha3+sm4-spe`, `sm_121`)
- **Weights & drafter:** `Mia-AiLab/GLM-5.3-Flash-EXL3-2.5bpw@f286c77acef9b5bfe7db601b137a4c496afd6bd8` (`mul1`, `dense: native-exl3`) + `incoai/GLM-5.3-Flash-DFlash2@bf582e4eacc1810f76656d1811693ff6c6737d2a` (4-bit)
- **Manifest:** [`sparks/inference/k8s/glm53-native-tp2.yaml`](https://github.com/kelchm/home-lab/blob/ae7d5686/sparks/inference/k8s/glm53-native-tp2.yaml) (`inference.recipe: glm53-mia-2026.12.18-25bpw-tp2`, `TENSORFOLD_MEMORY_RESERVE_GIB=36`, `PROMPT_CACHE_GIB=10`, `GLM_LEARN_ENABLED=0`, `TF_TP_LAUNCH_STYLE=legacy`). Later tuning is in the [serving log](../README.md).

The earlier eval binary's `BUILD-INFO` matched the exact same 96 patches (`ccfc2be6`, `patches_sha256` `59710a55aa7f362d9e0a816ae0d2250741a5d420a156b93eb7dab10550400e1a`, including `0096-glm-tp2-pair-respect-all-interior-marks.patch`), differing only in `zig_cpu` (`baseline` vs `cortex_a725+aes-mte-perfmon+sha2+sha3+sm4-spe`).

## Operational and functional gates

| Gate | Result | Evidence |
| --- | --- | --- |
| Leader/worker readiness & probes | Pass | Both ranks `1/1 Running` (`0` restarts after 14 h soak), `tensorfold-health` leader (`ready`/`live`) and worker (`worker`/`worker-live`) pass, `memguard` active (`MEMGUARD_FLOOR_GIB=2.5`) |
| Boot & capacity | Pass | Loaded in `36.2 s`; `3,127` KV pages (`10.38 GiB` / `1,601,024` tokens), `10.0 GiB` prompt cache, `1M` context, `6` streams, dual-rail 2-HCA RoCE (`mlx5_2,mlx5_0`) + NCCL `NET/IB` |
| Free RAM & stability | Pass | Post-boot `36.15 GiB` (`spark-1`) + `36.57 GiB` (`spark-2`) = `72.72 GiB`; post-14 h soak `35.56 GiB` + `37.31 GiB` = `72.87 GiB`; `0` GPU Xids, `0` OOMs |
| `/metrics` auth & ingress | Pass | `/metrics` `401` unauth / `403` inference key / `200` `vmagent[read]`; `https://ai.home.kelch.io/v1/models` advertises `input_types: ["text", "image"]`; text and PNG vision smoke pass without `LD_LIBRARY_PATH` |
| Reasoning-effort matrix | Pass | `thinking_off` (`0` reasoning tokens), `low` (`3`), `high` (`8`), `xhigh` (`9`) all answered `391` cleanly |
| Divergent image-fork | Pass | Two rotated 4-quadrant 128×128 PNGs with identical prompt text decoded accurately with zero aliasing |
| `pi` tool-call replay | Pass | Emitted `read_ledger` tool call and answered accurately after exact `reasoning_content` + `tool_call_id` replay |
| Learn / imprint / restart-restore / video | N/A | `GLM_LEARN_ENABLED=0` (no GLM-CUDA conversation disk store on `81de26f6` + Mia `1210` kit); `libtfvideo.so` intentionally omitted |

## Benchmark comparison

| Metric | Prior Prod `4bpw` TP2 | Eval Binary `2.5bpw` (`baseline`) | **Immutable `glm53-mia-2026.12.18` (`cortex_a725`)** |
| --- | ---: | ---: | ---: |
| Cold boot load | 99.6 s | 35.9 s | **36.2 s** |
| 164–166K cold TTFT (prefill tok/s) | 85.6 s (1,915) | 55.0 s (2,981) | **53.7 s (3,090)** |
| 165–170K warm TTFT median | 1.12 s | 1.21 s | **0.99 s** |
| 165–170K warm decode median | 80.9 tok/s | 106.1 tok/s | **114.4 tok/s** (`98.95%` cache hit, `5/5`) |
| Hermes 4-stream burst | 75.4 tok/s (`12/12`) | 109.6 tok/s (`12/12`) | **108.2 tok/s (`12/12`)** |
| Terminal-Bench 2.1 (16 tasks, `pi 1.10.0`) | 11/16 (`68.8%`) | 12/16 (`75.0%`) | **12/16 (`75.0%`, `0` infra errors)** |
| SlopCodeBench (3 specs, `pi 1.10.0`) | 63.7% strict / 39.9% core | 76.0% strict / 56.2% core | **79.5% strict / 66.7% core** (`96.8%` cache hit over `21.68M` tokens) |
| Usable free RAM (`spark-1` / `spark-2`) | ~10.5 / ~10.5 GiB | 36.2 / 38.0 GiB | **36.2 / 36.6 GiB** (`72.7 GiB` combined) |

Machine-readable evidence is recorded in [`qualification.json`](qualification.json).
