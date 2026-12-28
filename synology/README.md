# Synology-hosted workloads

Compose projects that run directly on the Synology NAS (`Athena`), outside Kubernetes. [doco-cd](platform/doco-cd/) runs on Athena, polls `main`, and deploys the projects declared in [`.doco-cd.yml`](.doco-cd.yml). Flux does not reconcile anything here.

| Project | Purpose | Deployment |
|---|---|---|
| [`platform/doco-cd`](platform/doco-cd/) | Git-driven deployer for the projects in `.doco-cd.yml` | Manual bootstrap/migration, then native self-update |
| [`doco-cd-canary`](doco-cd-canary/) | Disposable canary for the deployer's acceptance checks | doco-cd |
| [`netbootxyz`](netbootxyz/) | PXE menus and local boot assets for lab hosts | doco-cd |
| [`offsite-backup`](offsite-backup/) | Daily Kopia snapshot of the backup shares to an Object Lock bucket | doco-cd |
| [`monitoring`](monitoring/) | Host, disk, RAID and UPS metrics pushed to the cluster's metrics store, and the journal sent to VictoriaLogs | doco-cd |
| [`s3-storage`](s3-storage/) | The lab's S3 object store; holds the CloudNativePG backups | doco-cd |

ModelKeep is deprecated and removed from managed deployments. Its [retirement note](modelkeep/) covers the manual container shutdown and retained archive at `/volume1/models/modelkeep`.

SparkNest is retired in favour of [Hangar](../docs/runbooks/hangar.md). Its [retirement note](sparknest/) covers the manual shutdown and what has to be decided before its files are deleted.

doco-cd has run on Athena since 2026-09-26; the remaining workload acceptance checks are tracked in [home-lab#379](https://github.com/kelchm/home-lab/issues/379). Its current version, native self-update migration status, and handover checks are maintained in the [self-update runbook](../docs/runbooks/doco-cd-self-update.md). A project that doco-cd does not deploy must still have its running Compose definition match its directory, and any out-of-band DSM edit must be brought back to Git.

## How deployment works

- Merging to `main` is the deploy action. doco-cd polls the public repository every 3 minutes and applies each declared project whose files changed. Commits that touch nothing in a project leave it alone.
- Only declared projects are managed. Auto-discovery and `destroy` are disabled and CI rejects them, so removing a target from `.doco-cd.yml` or deleting its directory leaves its containers running; removing a project is a manual `docker compose -p <name> down`.
- doco-cd acts only through deployments. Event-driven reconciliation is off, and Docker restart policies keep services running and bring them back after a NAS reboot. When doco-cd is down, workloads keep running and merged changes wait until it returns.
- On each poll, doco-cd also redeploys a declared project whose long-running services are stopped or missing. Stop doco-cd before intervening by hand; see [break-glass](#break-glass-apply-over-ssh).
- After migration, doco-cd deploys its own `platform/doco-cd` project using a temporary applier that checks health and restores a failed replacement. Manual apply remains the bootstrap and recovery path; see [self-update](../docs/runbooks/doco-cd-self-update.md).
- `prune_images: false` keeps previous images on the NAS, so a revert does not download image layers again.

DSM Container Manager remains the inspection interface. It is not a second source of truth.

The native [Athena ACME/DSM certificate runbook](../docs/runbooks/athena-acme.md) describes the separately installed Lego 5.6.0 certificate path, activated on 2026-10-31 through [#1213](https://github.com/kelchm/home-lab/pull/1213). Fresh DNS-01 issuance, same-ID DSM import, trusted HTTPS, unchanged unrelated assignments/S3 and one native scheduler dispatch passed. The existing daily root task reads its Cloudflare token from the protected file and uses a small local import hook; it needs no DSM login credentials. Central Grafana/Pushover monitoring remains in place. Later clock-triggered execution and natural due renewal have not yet been observed. This is outside Compose; merging its scripts does not install a task or change DSM's certificate.

## Project contract

[`scripts/ci/validate-synology.sh`](../scripts/ci/validate-synology.sh) renders every project with `docker compose config` and enforces:

- A `compose.yaml` with a top-level `name`. A target's `.doco-cd.yml` name must match it, so a break-glass apply from the same file addresses the same project.
- Every image pinned by tag and digest, and no `build:`. Renovate proposes updates; merging one deploys it.
- Targets are `synology/<project>` directories outside `platform/`, with the sole platform exception `synology/platform/doco-cd` named `doco-cd`. `destroy` and `auto_discovery` remain forbidden.
- In declared targets, repository paths are mounted only read-only, and only into one-shot services: `restart: "no"` plus the label `cd.doco.deployment.one_shot: "true"`.

The last rule exists because doco-cd deploys from a read-only export of each commit. Data written under a relative path lands in that export and is lost with the next revision, and every deployment gives the export a new path, which recreates any container that mounts it ([kimdre/doco-cd#1911](https://github.com/kimdre/doco-cd/issues/1911)). Therefore:

- Runtime data uses absolute host paths: `/volume1/docker/<project>/` for small state, or a dedicated shared folder for bulk data.
- Git-owned files such as configuration or menus reach a long-running service through a one-shot `publish` service that copies them into the runtime path after the service is healthy. No service depends on the publisher, so doco-cd needs the one-shot label to accept its exit instead of failing the deployment. The [canary](doco-cd-canary/compose.yaml) is the reference.

Also check in review: bind published ports to a specific Athena address, as `netbootxyz` does. Secrets are dotenv files named `*.sops.env`, encrypted to the NAS-scoped age recipient in [`.sops.yaml`](../.sops.yaml) and referenced with `env_file`; doco-cd decrypts them at deploy time with the [key it holds](platform/doco-cd/README.md#nas-age-key). The cluster key never goes to the NAS, and the NAS key cannot read cluster or Talos secrets.

## Add a project

1. Create `synology/<project>/compose.yaml` following the contract. Before the first deploy, create every bind-mount source on Athena, owned by the user each service runs as. DSM's Docker refuses to start a container whose bind source is missing.
2. Declare it in `.doco-cd.yml`:

   ```yaml
   ---
   name: <project>
   working_dir: synology/<project>
   prune_images: false
   reconciliation: false
   ```

   Add `timeout: <seconds>` when a first start or health gate takes longer than doco-cd's 180-second default.
3. Run `scripts/ci/validate-synology.sh`.
4. Merge, then [verify the deployment](platform/doco-cd/README.md#observe-deployments).

To adopt a project that was applied manually, keep its Compose project name. DSM's Compose 2.20.1 and doco-cd's embedded Compose compute different configuration hashes, so the first doco-cd deployment recreates each container once.

## Update and roll back

Before merging an image update, read the upstream release notes for configuration or data migrations. A revert restores the previous definition, not the previous data. If an update migrates state irreversibly, copy the project's runtime directory aside on the NAS before merging.

To roll back, `git revert` the change and merge; doco-cd redeploys the previous definition on its next poll.

## Break-glass: apply over SSH

Use this when doco-cd is unavailable or a fix cannot wait for a merge. Compose cannot read the encrypted `*.sops.env` files: run as they are in Git, containers would start with ciphertext for credentials. [`break-glass-apply.sh`](../scripts/synology/break-glass-apply.sh) decrypts them with the [NAS age key](platform/doco-cd/README.md#nas-age-key) into a private local staging directory and refuses to continue while any staged file still carries SOPS ciphertext or metadata. Only then does it copy the project to `/volume1/docker/break-glass/<project>`, readable only by its owner, stop doco-cd and run Compose. Otherwise its next poll would redeploy the project from `main`.

```sh
SOPS_AGE_KEY="$(op read 'op://Private/athena-doco-cd-sops-age-key/password')" \
  scripts/synology/break-glass-apply.sh <project>
```

On exit, whether or not the apply succeeded, the script deletes the local copy and the decrypted files on Athena; it warns if it cannot reach Athena to do so, and then they must be removed by hand. Compose has read them by then, so a later Compose command in that directory needs another run of the script. `scripts/ci/test-synology-break-glass.sh` exercises the staging, the leftover-ciphertext refusal and the cleanup offline with a throwaway key and stubbed `ssh` and `rsync`; it has not been run against Athena. doco-cd itself has its own [manual apply](platform/doco-cd/README.md).

The project name comes from `compose.yaml`, so this applies the local definition to the doco-cd-managed project. Because the two Compose versions compute different configuration hashes, expect every container to be recreated, both here and when doco-cd next deploys. `up -d` still waits for health dependencies before starting a publisher. The script prints `docker-compose ps -a`; check that long-running services are running and healthy and that one-shot services exited `0`. Do not use `--wait`: Compose 2.20.1 treats a completed publisher without dependents as a failure.

Land the same change on `main`, then run `sudo /usr/local/bin/docker start doco-cd`. Its first poll redeploys `main`, because the break-glass containers carry no doco-cd labels and it treats the project as undeployed. After that deployment, remove `/volume1/docker/break-glass/<project>`.
