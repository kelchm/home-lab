# Spark serving log

Chronological record of what the DGX Sparks (`k8s-prod-spark-1` and `k8s-prod-spark-2`) have served in production and how capacity or headroom changed over time.

This log complements Git history, the 30-day VictoriaMetrics and VictoriaLogs retention window, and checked-in qualification records under this directory ([#722](https://github.com/kelchm/home-lab/issues/722)). Keeping a small hand-maintained log avoids extending metrics retention or maintaining extra recording rules or exporters, while closing three gaps that Git and live metrics alone do not cover:

- `sparks/inference/k8s/glm53-native-tp2.yaml` ([GLM manifest](../k8s/glm53-native-tp2.yaml)) and `sparks/inference/k8s/glimmer15-llamacpp.yaml` ([Glimmer manifest](../k8s/glimmer15-llamacpp.yaml)) are applied manually outside Flux, so a PR merge date is not the date a configuration started serving.
- A single `inference.recipe` label can span multiple flag and lane configurations, so select time windows from the table below when querying VictoriaMetrics rather than averaging metrics by `recipe`.
- Spark host changes such as disabling transparent hugepages ([#1932](https://github.com/kelchm/home-lab/pull/1932)) change KV pool capacity without editing the inference manifest.

## Policy

- Add a row in the same PR as any change to the served image, weights, flags, or Spark host configuration that affects serving.
- Record `Live from (UTC)` as the time the configuration actually started serving, not the PR merge time.
- Omit short trial runs (such as rejected rollouts or brief tuning arms); keep detailed benchmark and gate evidence in sibling deployment directories when a release is qualified.
- Compare throughput numbers only within a single qualification record or PR because benchmark harnesses and prompt shapes differ across runs.

## Serving history

| Live from (UTC) | Configuration | Observed capacity and notes | Reference |
| --- | --- | --- | --- |
| `2026-11-28 22:20` | `glm53-kelchm-2026.11.29-agent-1m` on DGX OS | — | [Recipe](https://github.com/kelchm/home-lab/blob/4f3c7ced/sparks/inference/sparkrun/kelchm-tensorfold-glm53-native-tp2/glm53-kelchm-2026.11.29-agent-1m.yaml) |
| `2026-12-17 00:54` | Same profile on Talos and Kubernetes | `1.10M`-token KV pool | [#1722](https://github.com/kelchm/home-lab/issues/1722) |
| `2026-12-18 04:07` | `glm53-mia-2026.12.18-25bpw-tp2`, 6 lanes, 10 GiB prompt cache, 36 GiB reserve | `1.60M`-token KV pool; ~36 GiB free per Spark | [Qualification](glm53-mia-2026.12.18-25bpw-tp2/README.md), [#1925](https://github.com/kelchm/home-lab/pull/1925) |
| `2026-12-18 19:37` | Transparent hugepages disabled on both hosts | KV pool to `2.27M` tokens; throughput flat | [#1932](https://github.com/kelchm/home-lab/pull/1932) |
| `2026-12-19 17:17` | 10 lanes, shared KV (`TF_KV_SHARE=24`), 6 GiB prompt cache, `0.50` prefill share, 78 GiB CUDA limit, 8 GiB reserve | `2.46M`-token KV pool; ~39–40 GiB free per Spark; throughput not measured at these settings | [#1943](https://github.com/kelchm/home-lab/pull/1943), tuning arms in [#1936](https://github.com/kelchm/home-lab/pull/1936) |
| `2026-12-19 22:10` | Co-resident `glimmer15-llamacpp-2026.12.19-512k` (`Muse-Glimmer-1.5` `Q4_K` + DFlash-2 + `mmproj`, `512K` unified `Q8_0` KV, `--sleep-idle-seconds 300`) on `k8s-prod-spark-2` behind `agentgateway` | `13.00 GiB` free loaded on `spark-2` (`~35–37 GiB` sleeping), `4.3 s` cold / `4.9 s` wake, `29–35 tok/s` solo, `48.1 tok/s` 2×; `GLM-5.3-Flash` untouched (`2.46M`-token KV) | [Qualification](glimmer15-llamacpp-2026.12.19-512k/README.md), [#1953](https://github.com/kelchm/home-lab/pull/1953), [#1954](https://github.com/kelchm/home-lab/pull/1954) |
