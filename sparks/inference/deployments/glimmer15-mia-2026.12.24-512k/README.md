# `glimmer15-mia-2026.12.24-512k` Qualification Record

`glimmer15-mia-2026.12.24` replaces [`glimmer15-mia-2026.12.23`](../glimmer15-mia-2026.12.23-512k/README.md) for `Muse-Glimmer-1.5` on `k8s-prod-spark-2`. Only the engine changed. Weights, drafter and settings are the same.

## Why it was needed

When the 2 GiB prompt cache fills up, the engine saves the evicted conversation state to disk. Each save leaked about 8 MiB of host memory until the process restarted; an idle unload did not free it. This is most of the memory growth noted in the `2026.12.23` record.

The engine writes at most 32 GiB of saved states a day, and the leak stops once that is spent. Many small saves could still leak several GiB in a day.

[kelchm/TensorFold#2](https://github.com/kelchm/TensorFold/pull/2) frees the memory after each save.

## Pinned artifact

- **Manifest:** [glimmer15-mia.yaml](../../k8s/glimmer15-mia.yaml)
- **Image:** `ghcr.io/kelchm/spark-inference/glimmer15-mia@sha256:d5106f15213575fa22eddb0ead1bb7724bdf196be11cdc57f86fe968101d42af`
- **Engine:** `kelchm/TensorFold@7e6f0c1ab509b2be32f2c524eb4eafb2e46f9096`
- **Rollback:** `sha256:0e8958822525e1cada178dacd8d6013241a27286cd85b73e1170e54ea7b4054c` (`glimmer15-mia-2026.12.23`). It still leaks; restarting it clears the memory.

## Results (2026-12-24 UTC, `k8s-prod`)

The published image ran on `k8s-prod-spark-2` with the production settings, plus a separate `HOME` to keep test saves out of the real cache and `TF_SHARED_PRICE_LOG=1` to log the rows in each shared round. Requests went through `agentgateway`.

| Gate | Result | Evidence |
| --- | --- | --- |
| Memory over 64 saves | PASS | Loaded at 438.2 MiB, 463.9 MiB after 64 saves. `2026.12.23` reached 984.6 MiB on the same workload |
| Memory over a longer run | PASS | A test build from the same source grew 0.11 MiB per save over saves 88 to 162. `2026.12.23` grew 8.23 MiB per save |
| Restores from disk | PASS with note 1 | Four conversations read back from disk; all four copied the requested lines exactly |
| Overlapping requests | PASS | 36 requests joined another mid-reply, 9 of them beside a GLM load. No failures |
| Round size | PASS | 1,156 shared rounds logged: 344 at exactly 64 rows, none above |
| Engine errors | PASS | No `CUDA_ERROR_INVALID_VALUE`, `CudaFailed`, `RoundTooWide`, `SwizzledWeightLane` or `NonFiniteLogits`, and no restarts |
| Correct text | PASS with note 2 | All 20 code copies checked against their source were exact |
| Tool calls | PASS with note 3 | Four overlapping pairs with a specific prompt all made valid calls |
| Speed, one stream | PASS | tok/s: JSON 183, YAML 145, prose 29.3. `2026.12.23` measured 183, 147 and 27.1 |
| Speed, two streams | PASS | Combined tok/s: JSON with YAML 258, prose pair 57, JSON with prose 57. `2026.12.23` measured 263, 53 and 53 |
| GLM alongside | PASS | All 71 short requests to GLM during the tests were answered, the slowest in 1.15 s |

The test build also went through a real idle unload: its host memory fell to 540 MiB and `spark-2` had 37 GiB free. Long context, vision and temperatures were not retested. The [`2026.12.21`](../glimmer15-mia-2026.12.21-512k/README.md) and [`2026.12.23`](../glimmer15-mia-2026.12.23-512k/README.md) records cover them.

After the switch at 04:27 UTC, the live digest and Deployment matched the committed manifest, and six more overlapping requests completed without errors.

## Notes

1. **Restored and fresh replies can differ.** One of the four restored replies copied two more lines than the fresh one. `2026.12.23` also gives different replies for some prompts after a restore.
2. **Replies can change with the date.** The chat template puts the current date in the prompt. Two code-copy prompts dropped their opening code fence compared with the day before, and `2026.12.23` did the same when rerun that day. Compare temperature-0 replies only within one UTC day.
3. **A vague tool prompt can run out of tokens.** In three of four pairs, a request that left the constructor arguments open spent all 3,000 tokens reasoning and made no call. `2026.12.23` hit the same limit in four of eight. With the arguments spelled out, all four calls were made in 539 to 605 tokens.
