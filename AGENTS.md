# Working in this repo

Solo-maintained homelab. Flux watches `main`; a GitHub webhook makes pushes live in seconds. Talos config (`talos/` tree) rolls manually via `talosctl` after merge — Flux doesn't touch it.

## Branch + PR vs direct-to-main

Branch + PR when the change is cross-cutting (multiple subsystems), can't be undone with `git revert` (Talos rollouts, secrets, anything mutating state outside Flux's reach), or needs a non-obvious manual step after merge.

Direct to `main` for small single-app pure-config changes — the recent "Shift Longhorn backup cron…", "Stamp cluster=k8s-prod…" commits are the shape.

Rule of thumb: would a bad version auto-deploying be embarrassing or just inconvenient? Embarrassing → branch.

## Planning, issues, and documentation

Plan and track unfinished work in GitHub issues; do not create new plan files in the repository. A small change completed in one PR can use the PR alone. Check existing issues and PRs before creating another tracker.

- Use the [Work item](.github/ISSUE_TEMPLATE/1-work-item.md) template for changes, defects, and operational tasks; use [Investigation](.github/ISSUE_TEMPLATE/2-investigation.md) for a substantial question or evaluation. Apply the same structure when creating issues through a CLI or API. Adapt the prompts to the work; a defect does not need a known solution to be filed.
- Label every issue except the Renovate Dashboard with an `area/*` for each system the work changes and exactly one `priority/*`. Add at most one `kind/*`, only for a bug, an investigation, or a new deployment. PRs get areas from [labeler.yaml](.github/labeler.yaml); add a system area by hand when the paths hide it, such as a docs-only NAS evaluation. `hold` marks an issue or PR parked on a named blocker or revisit trigger. Renovate owns `type/*` and `renovate/*`.
- Define labels only in [labels.yaml](.github/labels.yaml): label-sync deletes any live label missing from it, along with its associations. Rename or merge a label through `aliases` so issues and PRs keep it.
- Give each issue a bounded outcome. An investigation ends with a supported conclusion, including keeping the current approach; create linked implementation work if the outcome calls for it. Routine choices can stay inside a work item. Parent issues link independently finishable work without duplicating its detailed checklists.
- Keep issue bodies easy to scan: brief context, actionable work, and a clear completion condition. Link detailed research and procedures instead of copying whole proposals; keep the decision criteria and constraints needed to act safely in the issue. Avoid duplicating the work checklist under completion criteria or pre-writing a follow-on rollout in an investigation.
- Keep the current next step or blocker and completion criteria accurate in the issue body. Deferred work names a revisit trigger. Close with the outcome and verification evidence; merging a PR does not complete an unperformed manual rollout or acceptance check.
- Update current-state docs and runbooks with implementation. Write procedures before risky operations, clearly distinguishing intended behavior from verified state. Keep durable decisions and useful evaluation results in the relevant documentation, progress in issues, and session handoffs in conversations.
- Retire existing plans incrementally: move remaining work to issues, preserve current behavior and operations in maintained docs, and retain useful rationale or evidence before archiving or removing a plan. Completed plans stay historical; later improvements get new issues.

## Dependency locks

Hold a dependency back with the narrowest mechanism that fits: a version constraint, review approval, or an exact-content lock with its reason recorded. Never exclude paths on a guess about what is frozen, and never add a tag just to silence a Renovate lookup warning. [Dependency updates](docs/runbooks/dependency-updates.md) covers the reference forms and what a lock records.

## Markdown style

Do not hard-wrap prose in Markdown. Keep each paragraph on one source line and rely on soft wrapping. Wrap only when Markdown syntax or readability requires it. Do not reflow existing prose merely to satisfy a column limit.

## Talos operations

Before any Talos upgrade or node reboot, load and follow the repository's `talos-rollout` skill. Run the guarded `task talos:upgrade-node IP=<node-ip>` task for upgrades. It runs the skill's preflight for that node, and refuses to upgrade if any gate fails; it deliberately uses `--reboot-mode=powercycle` because these nodes have hung during the default kexec reboot path.

Apply configuration with `task talos:apply-node IP=<node-ip>`. It regenerates `talos/clusterconfig/` from the current sources, shows the dry-run diff against the node, and asks before applying. It does not check cluster health; run preflight before the apply. On Talos 1.14.4, `auto` uses `no-reboot`, so the dry-run summary does not detect whether a change needs a reboot. Confirm from upstream documentation or source whether the change applies without a reboot, and verify the resulting state; any necessary reboot follows the rollout procedure.

Operate on one node at a time. Do not continue until etcd has quorum, every Kubernetes node is Ready, every in-use Longhorn volume is attached and healthy with none degraded or faulted, and every Longhorn instance-manager is Running and Ready with its `longhorn-system/storage-network` attachment on `lhnet1`.

## Local Docker and Colima

Use the default `colima` (or active local Docker) context for general `home-lab` tests and drills instead of creating ad-hoc one-off `colima start --profile ...` VMs or piggybacking on `colima-tf-build`.

If a disposable Colima profile is genuinely required, tear it down with `colima delete -p <profile> --data`. Running `colima delete` without `--data` leaves the Lima `datadisk` orphaned under `~/.colima/_lima/_disks/`.

`colima-tf-build` (`DOCKER_CONTEXT=colima-tf-build`) is reserved for heavy TensorFold `linux/arm64` builds. Keep it bounded: remove ad-hoc experimental tags and stopped containers when done, configure `docker.builder.gc` with an explicit `maxUsedSpace` policy in `~/.colima/tf-build/colima.yaml` so BuildKit cache stays capped, and run `colima ssh -p tf-build -- sudo fstrim -v /mnt/lima-colima-tf-build` after pruning because the Lima ext4 data volume mounts without `discard`.
