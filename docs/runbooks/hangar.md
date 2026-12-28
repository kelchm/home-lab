# Hangar

[Hangar](https://github.com/hangar-hub/hangar) keeps the datasets that agents produce, and model weights, in one place at `https://hangar.home.kelch.io`. It speaks the Hugging Face API, so standard tools work against it. This is a pilot: no dataset may live only here until [the pilot's checks](#what-the-pilot-has-to-prove) pass and datasets have an off-site copy. Model weights stay on Athena and are never sent off-site, by choice, so that we do not pay to store them.

It is private. The household gateway serves it at home, and NetBird's existing permit to that gateway serves it away.

## What runs

| Part | Detail |
|---|---|
| App | One pod in `personal`, running Hangar 1.4.2 with [small changes from our fork](../../kubernetes/apps/personal/hangar/image/README.md). Downloads pass through it, so readers never need the S3 endpoint, unless they use [the address for the Sparks](#faster-downloads-on-the-sparks). While `HANGAR_STORAGE_S3_UPLOAD_MODE` is `direct`, large files sent with the `hangar` CLI or Git LFS go straight to that endpoint, so the machine that sends them must reach it. `hf upload` normally still goes through the pod. Large uploads from the web page fail in this mode, because the bucket has no CORS rules. |
| Database | `hangar-db`, two instances, with WAL archiving and daily base backups to `k8s-prod-hangar-db`. It holds every name, version and card. See the [CloudNativePG runbook](cnpg-backup-restore.md). |
| Files | Bucket `k8s-prod-hangar` on [Athena's S3 store](../../synology/s3-storage/README.md). Large files are stored whole, once each, named by SHA-256; everything else is in ordinary Git packs. |
| Sign-in | People use Kanidm (`ops-admins`, who are Hangar admins). Machines use local accounts and tokens. |

The [off-site job](../../synology/offsite-backup/README.md) sends the database backups but skips the files.

## Projects, names and cards

A dataset gets in when it is finished, hard to make again or needed on several machines, likely to be used again, and has no better home. Small text belongs in Git, app and database backups in the backup system, and live data with its service. Agents may add to an existing dataset. **A new dataset or project needs the owner's yes** on its name and card; Hangar does not enforce this.

One project, one Hangar organisation. Data that somebody else published, such as a public database dump, goes in `reference`, because several projects use it.

A dataset is `<project>/<what>`, such as `birdsong/dawn-recordings`. Put together what somebody would fetch together, under the same privacy and licence. Write the name in full, with words that make sense to someone who has not read the study, and without a date. It can be changed later, and the old name redirects, but only until something else takes it.

- **A correction or an addition** is a new commit to the same dataset.
- **A fresh copy of something that keeps changing**, such as a database capture or an API's replies, goes in its own folder, named for the day it was taken: `2026-12-13/`, later `2027-02-01/` beside it. A new capture committed over the old one would look like a correction and hide it. The card says what each folder is and what used it. Something published once needs no dated folder.
- **To cite a dataset** from a repository, give the commit, and the dated folder if there is one: `datasets/<project>/<what>@<commit>`, folder `2026-12-13/`. Never cite a tag or branch, which a machine can delete.

Mirrored models keep their upstream names. A model that no longer exists upstream gets a new commit ID, so record the old one as a tag, `upstream-<first 12 characters>`.

Every dataset has a `README.md`, its card. The Models and Datasets lists and collections show its `pretty_name` and `description`, and search matches those, the tags and the name, but not the text below. Put the words someone would search for in the description.

```markdown
---
pretty_name: Dawn chorus field recordings
description: One or two sentences on what it is and when to use it.
tags: [licensed]
---
# Dawn chorus field recordings

**What it is.** …
**Where it came from.** Tool, repository and commit, device, dates.
**Can it be made again?** No, yes, or at what cost.
**Rights and privacy.** Licence, and whose private details it holds.
**Made from.** datasets/birdsong/raw-audio@1a2b3c4

## How to read it
Layout, columns, units, and one command or query that works.
```

Use only these tags, because lists cannot filter by tag:

| Tag | Meaning |
|---|---|
| `private:friends` | Holds other people's private messages or details |
| `private:personal` | Holds personal details, the owner's or strangers' |
| `licensed` | Somebody else's work, with terms to respect |
| `superseded` | Replaced. The card says by what |

**Name the tables for the Viewer tab.** Otherwise Hangar guesses from the file names, and can join different tables into one or leave some out. It reads Parquet where it is stored. It converts CSV and JSON on the cluster node's own disk, up to about 5 GiB of data for each table, so when those files are large, name samples of up to 1,000 rows instead:

```yaml
configs:
- config_name: recordings
  data_files: preview/recordings.parquet
```

Write samples with pyarrow. Hangar cannot read some Parquet files that DuckDB writes, and then the Viewer tab shows an error; the files themselves are fine.

## Save, find and fetch

Install the [`hangar` CLI](https://github.com/hangar-hub/hangar/releases/tag/v1.4.2), then give the machine its token with `hangar login --url https://hangar.home.kelch.io --token - < <file>`. Agents can set `HANGAR_CLI_URL` and `HANGAR_CLI_TOKEN` instead.

```sh
hangar push ./dawn datasets/birdsong/dawn-recordings --create --json
hangar search "dawn chorus" --type dataset --json
hangar pull datasets/birdsong/dawn-recordings --revision <commit> --to ./dawn
```

A push adds and replaces files, and never removes any. To add a dated folder, push the directory that contains it, along with an updated card, or its files land at the top level:

```sh
# ./new holds README.md and 2027-02-01/
hangar push ./new datasets/birdsong/station-api --json
hangar pull datasets/birdsong/station-api --revision <commit> --include '2027-02-01/*' --to ./station
```

That pattern also reaches files in deeper folders.

The files of an interrupted push are never listed; run it again and it continues. If it was the first push, the dataset can exist empty until then. A pull checks every file's hash. Pack very many small files into one archive first. Files over 50 GB need `hangar pull`, because `hf download` refuses them. Prefer `hangar push` to `hf upload`: Hangar keeps a second copy of what `hf upload` sends for 28 days.

### Faster downloads on the Sparks

On a Spark, use `https://hangar-direct.home.kelch.io` as `HF_ENDPOINT` or `HANGAR_CLI_URL`. It is the same Hangar with the same tokens, but the `hangar` CLI keeps its login per address, so run `hangar login --url https://hangar-direct.home.kelch.io` once or set `HANGAR_CLI_TOKEN`. It answers a download of a large file with a link to Athena's S3 endpoint that works for an hour. Files that pass through Hangar share its node's 1GbE port.

| Downloading on a Spark, 2026-12-28 | Whole model | One large file |
|---|---|---|
| Through Hangar | 114 MB/s | – |
| Direct, `hf download` | 204 MB/s | – |
| Direct, `hangar pull` before 1.4.2-kelchm.6 | 179 MB/s | 137 MB/s |
| Direct, `hangar pull` from 1.4.2-kelchm.6 | 543 MB/s | 162 MB/s |

Use `hangar pull` for large models. Each figure for a direct download is the median of five 15-second samples of files that Athena had to read from its drives. `hangar pull` now fetches eight files at once, each over a connection of its own, which keeps the drives about 93% busy. `hf` is held back by Python, which mostly runs one thread at a time. A single file stays slow because Athena reads only 4 MB ahead and each drive takes about 22 ms to answer.

The faster `hangar pull` is only in our image, not in the official 1.4.2 client. The image is also built for the Sparks, so a pod there can run it directly; its tag and digest are in [`helmrelease.yaml`](../../kubernetes/apps/personal/hangar/app/helmrelease.yaml). Elsewhere the official client is fine, because the network is the limit.

- **Pods need the host's network.** Ordinary pods cannot reach the S3 endpoint, on any node. Give a pod that downloads `hostNetwork: true` and `dnsPolicy: ClusterFirstWithHostNet`; without the second it cannot look up our names.
- **Use it only where the S3 endpoint is reachable.** Elsewhere, such as over NetBird, small files arrive and large ones time out. Use `https://hangar.home.kelch.io` there.
- **Only `hf`, `hangar pull` and other Hugging Face clients go direct.** Git LFS and Ollama still pass through Hangar. llama.cpp's own downloader fails on this address; fetch the file first.

## Add a project or a machine

Create an admin-scope token under **Settings**, **Tokens**, and pass it in the environment.

```sh
export HANGAR_ADMIN_TOKEN="$(op read '<reference>')"
scripts/hangar/access.py project birdsong
scripts/hangar/access.py machine thinkpad   # writes .private/hangar-thinkpad.token
scripts/hangar/access.py cancel thinkpad    # shuts it out at once
```

Running `machine` again replaces the token. A cancelled machine can still finish sending an upload it had already started, for up to a day, but cannot save it as a dataset. A direct download link it already has works until the link is an hour old.

A machine can read, add and update in every project. It cannot delete a project's datasets or rewrite the history of `main`, so an overwritten version stays there. It can delete tags and other branches, and repositories it creates outside the projects, under its own name. An admin can restore any deleted repository for 35 days.

## Turn it on

For a rebuild, or after Hangar has been off. Add `suspend: true` to `ks.yaml` until steps 1 to 4 are done. The buckets and accounts were created on 2026-12-22, and their secrets are in 1Password.

1. **Image.** Wait for the Hangar Image workflow on `main`, then pin the digest it prints in `helmrelease.yaml`. Make the `home-lab/hangar` package public if the cluster cannot pull it.
2. **Off-site job allowlist.** `synology/offsite-backup/compose.yaml` only mounts explicitly listed `object-storage` buckets, so `k8s-prod-hangar` stays on Athena by default. `k8s-prod-hangar-db` is already in that allowlist, guarded by a nonempty `base/*/backup.info` check in `check_sources` and enforced by `scripts/ci/test-offsite-backup.py`:
   - **Disaster recovery (existing archive):** Restore the `k8s-prod-hangar-db` `data` and `meta` trees from B2 before starting `offsite-backup`, so both the bind mounts and the `backup.info` guard pass immediately.
   - **Fresh activation (no base backup yet):** Empty directories let `offsite-backup` start, but the `hangar-db` guard rejects every scheduled off-site run until a base backup exists. Temporarily remove the `k8s-prod-hangar-db` mounts from `synology/offsite-backup/compose.yaml`, its `require_marker hangar-db` line from `check_sources`, and both its `MARKERS` and `EXPECTED_OBJECT_BUCKETS` entries in `scripts/ci/test-offsite-backup.py` together in one PR, then restore all of them in step 7.
3. **Buckets.** On Athena: `sudo mkdir -p /volume1/object-storage/data/k8s-prod-hangar /volume1/object-storage/data/k8s-prod-hangar-db /volume1/object-storage/meta/k8s-prod-hangar-db`.
4. **Accounts.** Create `k8s-prod-hangar` and `k8s-prod-hangar-db` as in the [S3 README, step 5](../../synology/s3-storage/README.md#first-deployment), with the secrets already in `secret.sops.yaml` and `backup-secret.sops.yaml`. Copy both, `INSTANCE_KEY` and `ADMIN_PASSWORD` into 1Password. Check that each account is refused on the other's bucket.
5. **Resume.** The database recovers from the `hangar-db-pg18` archive on Athena when it is created. On a fresh activation there is no archive yet, so first replace `bootstrap.recovery` in `kubernetes/apps/personal/hangar/app/cluster.yaml` with `bootstrap.initdb` (`database: hangar`, `owner: hangar`). Then remove `suspend: true` from `ks.yaml` together with the digest, through a PR. Once the pods are Ready, sign in with Kanidm and run `kubectl -n personal exec deploy/hangar -- hangar admin doctor --large-read`.
6. **Database backups.** Accept them [as for the other databases](cnpg-backup-restore.md#turn-backups-on); on a fresh activation, then restore the `bootstrap.recovery` stanza.
7. **Off-site inclusion (fresh activation only).** Once the first base backup exists under `k8s-prod-hangar-db/hangar-db-pg18/base/*/backup.info`, restore the `k8s-prod-hangar-db` `data` and `meta` mounts in `synology/offsite-backup/compose.yaml`, its `require_marker hangar-db` line in `check_sources`, and both its `MARKERS` and `EXPECTED_OBJECT_BUCKETS` entries in `scripts/ci/test-offsite-backup.py` together in one PR.

To turn Hangar off, suspend the Kustomization and scale the Deployment to zero. The buckets and database stay.

## Get files out without Hangar

[`scripts/hangar/recover.py`](../../scripts/hangar/recover.py) needs only the database and the bucket's files, and checks every file's hash.

1. [Restore the database alongside the running one](cnpg-backup-restore.md#1-alongside-the-running-database), or into any PostgreSQL 18.
2. Make the bucket folder readable on the machine you are using: `/volume1/object-storage/data/k8s-prod-hangar` on Athena, or a copy. A copy made with `tar` keeps Athena's folder permissions, which can shut you out; run `chmod -R u+rwX` on it.
3. Point the usual `PG*` variables at the restored database and run it:

   ```sh
   scripts/hangar/recover.py /path/to/k8s-prod-hangar ./out 'datasets/birdsong/*'
   ```

It writes the newest version of each repository and names anything missing. Files Hangar only knows about, such as weights never fetched for a mirrored model, are listed as `not in the bucket`.

To rebuild Hangar itself, restore the database, keep the bucket and the same `INSTANCE_KEY`, and start it. Files are never changed in place, and nothing is purged for 35 days, so any database backup, kept for 30, matches the bucket. That depends on the three `840h` settings in `helmrelease.yaml`: with the default pack retention of one hour, a database restored from before a compaction could not read those repositories.

To try a restored database next to the live Hangar, start the second one with `HANGAR_SERVER_ROLE=web` and an address only its own pod can reach. That role runs no background jobs, so it cannot clean up files in the bucket they share.

**Tested on 2026-12-28.** The database came back in about a minute, with every repository, version and stored-file record equal to the live one. A second Hangar on it listed everything, and 11 datasets and 4 models downloaded from it with correct hashes. `recover.py` returned 9 repositories intact without Hangar. All 1,155 stored files the restored database names, 2.48 TB, matched their hashes. Not tested: restoring from the off-site copy, and replacing the live database.

## Import models from a Hugging Face cache

Files in Hugging Face's newest cache need our build of the CLI, which is in the image, not in upstream's download. Use an admin token, because models arrive under their upstream owner's name:

```sh
docker run --rm --platform linux/amd64 -v ~/.cache/huggingface:/cache:ro \
  -e HANGAR_CLI_URL=https://hangar.home.kelch.io -e HANGAR_CLI_TOKEN \
  <image> import --from-hf-cache /cache/hub --only '<owner>/<model>' --json
```

That cache keeps large files in a shared `hub/blobs` folder. When importing a copy of a cache, bring the hidden file `hub/blobs/.huggingface-shared-blobs` too. Without it the import skips every shared file, says `it is a symbolic link to a file outside`, and can still exit 0. So do not rely on the exit code: check for skipped files, then check in Hangar that every file of the model is present.

For a model that is gone upstream, create its owner as an organisation first, then tag the import with its old commit ID. It becomes an ordinary repository, not a mirror, so add `--offline` if you have to run its import again.

### Copy SparkNest in

SparkNest's export and the bucket are both on Athena, so run the importer there. This needs `HANGAR_STORAGE_S3_UPLOAD_MODE: direct`: the weights then go to Athena's own address and stay on the machine, and only Hangar's read-back, which checks each file's hash, crosses the network. The export is mounted read-only.

This covers the export's Hugging Face cache, which is most of it. Another 113 GB under `imports/` needs its own imports: Ollama, ComfyUI, OCR models, and our own adapters and checkpoints. The LM Studio files are already in the cache. Leave out `imports/spark-1/runtime-inputs` and `imports/spark-2/runtime-inputs`, 212 GB of per-machine halves of a model that SparkNest also holds whole.

```sh
# Use a short-lived admin token and cancel it afterwards. Standard input keeps
# it off the command line, but Docker stores it with the container until exit.
ssh kelchm@10.32.20.5 'export HANGAR_CLI_TOKEN="$(cat)" &&
  sudo --preserve-env=HANGAR_CLI_TOKEN /usr/local/bin/docker run --rm --name hangar-import \
    --network host --user 0:0 --cap-drop ALL --security-opt no-new-privileges --read-only --tmpfs /tmp -e HOME=/tmp \
    -v /volume1/models/sparknest/recovery/final-acceptance-20261108/export/hf-home/hub:/cache/hub:ro \
    -e HANGAR_CLI_URL=https://hangar.home.kelch.io -e HANGAR_CLI_TOKEN \
    <image> import --from-hf-cache /cache/hub --only "<owner>/<model>" --json' < <token file>
```

- Copy a few small models first, then work in batches. Between batches, look for [the signs of a hang](../../synology/s3-storage/README.md#if-writes-to-the-volume-hang).
- To stop, run `sudo /usr/local/bin/docker kill hangar-import` on Athena. No new file starts, but Hangar finishes joining and checking one that had fully arrived, so Athena can stay busy for a while.
- To continue, run the import again. It sends only the missing parts of a file whose upload started, or was last resumed, less than 24 hours ago. An older unfinished file starts over.
- Athena writes a large file about four times: its parts, the joined file, and both again for the final copy.
- If a cached model has two versions with the same file path but different contents, the importer mixes them up and Hangar refuses both files (`uploaded content does not match its sha256`). Show it one version at a time: mount an empty `tmpfs` over that model's `snapshots` folder, and the single version's folder inside it.
- When the copy is done, set the upload mode back to `proxy` and cancel the token.

## Monitoring

Hangar's metrics are in Grafana under names that start with `hangar_`: jobs, downloads, uploads and stored bytes. `HangarJobsLooping` shows on Home, without a notification, when one kind of job keeps running more than 1,000 times an hour for 30 minutes. A pod that is down, a database without its standby and a stale backup are covered by the cluster's usual alerts.

## Upgrades

Migrations run at start, and an older version cannot use a newer database. Take a [database backup by hand](cnpg-backup-restore.md#take-a-backup-by-hand) first. Going back means restoring that backup as well as the image. The [image README](../../kubernetes/apps/personal/hangar/image/README.md) covers moving our changes to a new release.

## Limits

- The gateway stops reading a request after 60 seconds, so an upload needs about 2 Mbit/s with `hangar push` and about 9 Mbit/s with `hf upload`, which sends larger pieces.
- Finishing a large upload takes time after the last byte: the store joins the pieces, Hangar reads the file back to check it, and the store copies it into place. It needs about three times the file's size free while it does.
- The cluster nodes' main ports are 1 Gbit/s, about 15 minutes per 100 GB.

## What the pilot has to prove

- [ ] Kanidm sign-in, one token per machine, and a cancelled token refused
- [ ] A dataset found by words in its title, description or tags
- [ ] Save, find, fetch and verify from macOS, Linux and Windows
- [ ] The ThinkPad and one Spark fetch and verify
- [ ] An interrupted large upload never looks finished or damages a file
- [x] Named files recovered from the database backup and stored files alone, and a clean instance restored
- [ ] Three awkward models imported honestly: one from the shared cache, one gone upstream, and a tokenizer-only `gpt2`
- [ ] The owner wants to use it
