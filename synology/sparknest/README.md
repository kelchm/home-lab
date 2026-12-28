# SparkNest retirement

SparkNest was the interim archive for model weights on Athena from November 2026. [Hangar](../../docs/runbooks/hangar.md) replaces it. The [last version of its files](https://github.com/kelchm/home-lab/tree/a1645bd12c85b2060bcb9e9c16c537033f64a916/synology/sparknest) has the deployment, the import and recovery procedures, and the [evaluation](https://github.com/kelchm/home-lab/blob/a1645bd12c85b2060bcb9e9c16c537033f64a916/synology/sparknest/FINDINGS.md). [#1371](https://github.com/kelchm/home-lab/issues/1371) records how it was qualified.

## What Hangar has

On 2026-12-28 every file in SparkNest was compared with Hangar by SHA-256, and Hangar passed a restore test the same day. All models are in Hangar except the MLX build of Muse Glimmer and the `tiny-gpt2` test model. The other rows are not models of their own.

| Only in SparkNest | Size | What it is |
|---|---|---|
| Ollama `muse-glimmer:30b-mlx` | 21 GB | An MLX build of Muse Glimmer. Ollama now offers a newer build under the same name, so this one may not be downloadable again. The owner decided on 2026-12-28 that it is not needed. |
| `imports/spark-1` and `imports/spark-2`, `runtime-inputs` | 212 GB | The halves of one model that each Spark prepared for itself. The whole model is in Hangar. |
| Ollama `memory-qwen3.8-27b:q6` | 25 GB | The same weights as a file in Hangar, with two metadata entries in another order. Its settings were `num_ctx 16384` and `temperature 0`. |
| Two partial downloads and a test model | 25 MB | Index files, sample images and `tiny-gpt2` |
| Cache bookkeeping, logs and an unedited model card | under 5 MB | Nothing to keep |

## Finish the live retirement

SparkNest was always deployed by hand, so merging this stops nothing.

1. Check that nothing is using it: no connections to port 8091 on Athena, and no running jobs in `sudo /usr/local/bin/docker exec sparknest-sparknest-1 nest --json jobs`.
2. Stop and remove the container. Its Compose file stays in `/volume1/docker/sparknest`.

   ```sh
   ssh kelchm@10.32.20.5 'sudo /usr/local/bin/docker compose -f /volume1/docker/sparknest/compose.yaml down'
   ```

   Do not pass `--volumes`.
3. Check that port 8091 is closed, the other containers on Athena are healthy, and `/volume1/models/sparknest` is still there.
4. Close [#1485](https://github.com/kelchm/home-lab/issues/1485), which was to give SparkNest HTTPS.

To bring it back, run the same command with `up -d` instead of `down`.

## The files

Stopping SparkNest frees no space. Its files, about 2.1 TiB, stay in `/volume1/models/sparknest` until the owner approves deleting them. The files can be read without SparkNest, as an ordinary Hugging Face cache and folders, in `recovery/final-acceptance-20261108/export`. They share their data with `state`, so never edit them in place.

Before deleting:

- Accept that Hangar then holds the only copy of the models that are gone upstream, which its `gone-upstream` collection lists. Model weights are not sent off-site, by choice.
- Compare again if anything was added to SparkNest after 2026-12-28.

Then delete `/volume1/models/sparknest` and `/volume1/docker/sparknest`, which holds its cluster secret. `/volume1/models/import-staging` (980 GiB) and `/volume1/models/modelkeep` (630 GiB) need their own decision. Nearly all of their data is shared with other folders, most likely SparkNest's, because it cloned files instead of copying them. Deleting SparkNest alone would free about 1.15 TiB, which is what only it uses (`btrfs filesystem du`, 2026-12-28).
