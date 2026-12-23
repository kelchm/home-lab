# `glimmer15-mia-2026.12.23-512k` Qualification Record

`glimmer15-mia-2026.12.23` replaces [`glimmer15-mia-2026.12.21`](../glimmer15-mia-2026.12.21-512k/README.md) for `Muse-Glimmer-1.5` on `k8s-prod-spark-2`. Only the engine changed. Weights, drafter and settings are the same.

## Why it was needed

On 2026-12-23 at 19:15:34 UTC, two overlapping requests failed together with `cuMemcpyDtoH: CUDA_ERROR_INVALID_VALUE`. The planner allowed 128 rows in a shared decode round, but this model's kernels and flag buffer hold 64. A wider round read past the buffer and failed. A wider round that included a temperature-0 request could skip that read and return garbled text instead.

[kelchm/TensorFold#1](https://github.com/kelchm/TensorFold/pull/1) caps the round at 64 rows and refuses to run anything wider.

## Pinned artifact

- **Manifest:** [glimmer15-mia.yaml](../../k8s/glimmer15-mia.yaml)
- **Image:** `ghcr.io/kelchm/spark-inference/glimmer15-mia@sha256:0e8958822525e1cada178dacd8d6013241a27286cd85b73e1170e54ea7b4054c`
- **Engine:** `kelchm/TensorFold@4c0a92e9bbf4a8bb1767afe83d8a319c9b9e8427`
- **Rollback:** `sha256:28b2a515cb56c842747219435d9ac75be6ad1e0506f3b344ea32855b31e0a3a2` (`glimmer15-mia-2026.12.21`). It can still crash on overlapping requests, so keep it to one request at a time.

## Results (2026-12-23, `k8s-prod`)

The published image ran on `k8s-prod-spark-2` with the production settings plus `TF_SHARED_PRICE_LOG=1`, which logs the rows in each shared round. Requests went through `agentgateway`. Prompts were up to 20K tokens and mostly repetitive or copy-heavy, to make drafting deep.

| Gate | Result | Evidence |
| --- | --- | --- |
| Overlapping requests | PASS | 96 requests joined another mid-reply: 31 with both sampled, 32 mixed, 33 with both at temperature 0. 40 of them ran beside a four-stream GLM load. No failures |
| Round size | PASS | 4,046 shared rounds logged: 1,338 at exactly 64 rows, none above |
| Engine errors | PASS | No `CUDA_ERROR_INVALID_VALUE`, `CudaFailed`, `RoundTooWide`, `SwizzledWeightLane` or `NonFiniteLogits`, and no restarts |
| Correct text | PASS with note 1 | All 44 code copies checked against their source were exact. 69 of 70 overlapped temperature-0 replies matched the same request run alone |
| Tool calls | PASS with note 2 | 68 overlapped requests in a row each returned four valid parallel calls |
| Speed, one stream | PASS | Old and new, tok/s: JSON 188 and 183 (187 in a later run), YAML 149 and 147, code copy 480 and 478, prose 27.3 and 27.1 |
| Speed, two streams | PASS | Old and new, combined tok/s: JSON with YAML 261 and 263, prose pair 53 and 53, JSON with prose 53 and 53 |
| Memory and heat | PASS with note 3 | At least 9.85 GiB free on `spark-2`; 82 °C GPU and 88.8 °C board peaks; no thermal throttling |

Long context, vision and idle unload were not retested. Their results are in the [`2026.12.21` record](../glimmer15-mia-2026.12.21-512k/README.md).

After the switch at 23:44 UTC, the live digest and Deployment matched the committed manifest, and eight more mid-reply overlaps completed without errors.

## Notes

1. **One temperature-0 reply differed.** It chose a different, valid test case in a "write 14 tests" prompt, 616 characters in. That prompt also varies without overlap on both images, between fresh and cached runs and between drafted and undrafted ones. This exact variant did not appear in 12 more runs on the old image, so its cause is not proven. Do not rely on temperature 0 giving identical replies on this engine.
2. **One tool reply ran away.** It repeated a stray closing tag in its reasoning, made one of four calls, then ran to its 1,500-token limit. It did not recur in the 68 overlapped requests above or in 14 run alone. The cause is unknown.
3. **Muse's non-GPU memory grows with use.** It went from 0.42 to 1.24 GiB over about 310 requests in 22 minutes. The previous release grows too, and an idle unload does not release it. This release does not address it. A restart resets it.
