# Repository Validation

The `Repository Validation` workflow uses an **affected-on-PR,
complete-on-main** model. Path filtering is a pull-request optimization; it is
not part of the correctness model for the deployed `main` branch.

## Event semantics

| Event | Validation scope | Concurrency behavior |
|---|---|---|
| Pull request | Repository configuration checks always run; other surfaces run when affected by the complete PR diff. A workflow or toolchain change deliberately selects every related surface. | A newer run for the same PR cancels the older run because it covers the complete, updated PR diff. |
| Push to `main` | Every validation surface runs against the complete repository state. Flux diffs remain PR-only because there is no review comment to produce after merge. | A newer `main` run cancels the older run because the newer commit contains the resulting repository state and validates it in full. |

This is deliberately different from validating only the files changed by each
individual push. GitHub keeps at most one pending run in a concurrency group by
default; a newer pending run can replace an older one. If main-push validation
were delta-based, the replaced run's surface could go unvalidated. Full-state
validation makes replacement safe: the newest run revalidates all inherited
changes without cross-run dependencies or ordering requirements.

The workflow encodes this by running `changed-files` only for pull requests.
On `main`, the absent changed-file outputs default to `true`, selecting every
surface. This fail-open-for-coverage default is intentional and must be
preserved when outputs are added or refactored.

## Repository configuration checks

The Repository Configuration Validation job runs on every pull request and push to `main`, independently of changed-file filtering. It uses actionlint and ShellCheck pinned in `.mise.toml` to check all GitHub workflows, then invokes `renovate-config-validator --no-global .renovaterc.json5` and `scripts/ci/test-renovate-workflow-images.mjs` from the same digest-pinned Renovate image. The image tests use Renovate's real extraction, grouping and replacement APIs on the current workflow and multiline fixtures. They require coverage for all three inline image references, identical Flate render/diff pins, and one reviewed Flate branch that replaces both references for digest, patch, minor and major updates. They also verify kubeconform/FRR replacements without changing their surrounding commands. Any failure fails the job and the aggregate `Validation Success` check. The test uses internal Renovate APIs, so a Renovate upgrade that changes them requires adapting the test before it can pass.

Run the same image test locally with `docker run --rm -v "$PWD:/workspace:ro" -w /workspace --entrypoint node IMAGE scripts/ci/test-renovate-workflow-images.mjs`, using the Renovate image reference from the workflow. For an existing npm installation, pass its Renovate package directory as the script's first argument. Image origins and update streams are recorded in [Dependency updates](runbooks/dependency-updates.md#ci-workflow-images).

The same pinned Renovate job runs `scripts/ci/test-renovate-caddy.mjs` against the real Hermes Dockerfile and configuration. It checks module extraction/replacement, paired core-release updates, and independent same-release builder/runtime digest refreshes. The separate [Hermes Caddy image workflow](../.github/workflows/hermes-caddy-image.yaml) owns the single expensive native amd64 qualification build per relevant PR or main publication; the common workflow does not build Caddy again. Its cheap scope and metadata/promotion tests run without Docker, and its [runtime checks](../proxmox/guests/hermes-1/README.md#caddy-image-lifecycle-preparation) remain review evidence, without an enforced branch-protection gate or guest rollout.

The repository configuration job also runs `scripts/ci/test-renovate-cni.mjs` with the same pinned Renovate installation. It checks release agreement and immutable image/source references in the three remote CNI/device-plugin apps, rejects manual drift and missing extraction, and exercises paired release updates plus same-release digest refreshes. The ordinary Kustomize/Flate/schema jobs validate the actual upstream artifacts and local overlays. See [CNI and device-plugin releases](runbooks/dependency-updates.md#cni-and-device-plugin-releases) for provenance, effective render changes and operational acceptance; these offline checks do not establish live CNI or IPAM health.

## Kanidm compatibility

The Kanidm Compatibility job runs on PRs changing either release pin, the checker, its tests or their workflow/toolchain, and on every push to `main`. It checks the manifests in the proposed merge against the SDK resolved in the pinned Kaniop release's upstream `Cargo.lock`. A failed fetch or an unsupported version pair fails `Validation Success`. Run `python3 scripts/ci/test-kanidm-compatibility.py` for the offline boundary tests, or `mise exec aqua:mikefarah/yq -- python3 scripts/ci/validate-kanidm-compatibility.py` to check the current pins. The [dependency updates runbook](runbooks/dependency-updates.md#kaniop-and-kanidm-compatibility) covers rollout verification.

## Label checks

Label Catalog Validation runs the pinned label-sync action in read-only dry-run mode when label configuration or its workflows change on a PR, and on every push to `main`. It parses the catalog and prints planned label changes in the job log. Errors reported by the action fail `Validation Success`; planned deletions or merges are visible but do not themselves fail the dry run. The separate Label Sync workflow applies catalog changes after merge.

Labels are coarse filters. Existing labels and mappings stay in place; the added AI, identity, observability, storage, and UniFi areas follow broad directory paths. Additional scope labels are optional when useful. Do not add individual-file exceptions to classify everything a change touches.

## SparkRun locks and contracts

The SparkRun job runs each mod's `prepare.py --check` and the recipe/runtime contract tests when `sparks/inference/**`, the workflow, or `.mise.toml` changes on a PR, and on every push to `main`. It has a successful no-op path and is required by `Validation Success`. Tests use Python 3.12 and the dependencies in [`requirements-test.txt`](../sparks/inference/sparkrun/requirements-test.txt), including SparkRun 0.4.2, which was [qualified and promoted for the current GLM durable v2 service](../sparks/inference/sparkrun/README.md#november-6-sparkrun-042-promotion) on November 6. The head's normal launcher selects the 0.4.2 venv; the 0.3.10 and 0.3.9 environments remain available for rollback. The tests use temporary fixtures without GPU weights, image builds, or access to the Sparks. The collection also runs the shared [`validate_locks.py`](../sparks/inference/sparkrun/validate_locks.py) against all current locks/recipes and tests semantic rejection fixtures: mutable/malformed declared pins, missing/unsupported lock fields, recipe contradictions, and conflicting image-reference/config-ID mappings. Some fixtures demonstrate edits that still pass the frozen checksum checker. See [Update a pinned mod](../sparks/inference/sparkrun/README.md#update-a-pinned-mod) for supported shapes and limits. The DeepSeek build tests replace the Docker and Git CLIs to prove that only a matching config digest can publish the qualified tag, including when the daemon reports a different index/manifest ID. Drift, build, inspection and export failures preserve the old tag. Run those tests alone without third-party dependencies with `python3 -m unittest discover -s sparks/inference/sparkrun/tests -p test_deepseek_image_build.py -v`.

The `sparkrun` test dependency requires Renovate dashboard approval. Review its upgrade with the host venv installation, adapter version notes, and the SparkRun and repository-validation documentation so CI tests the reviewed SDK target and the runbook distinguishes it from the installed and qualified host versions. A passing SDK job does not complete the coordinated host upgrade. Pytest and PyYAML remain ordinary tracked test dependencies.

Run the tests locally with `uv run --no-project --python 3.12 --with-requirements sparks/inference/sparkrun/requirements-test.txt python -m pytest -q sparks/inference/sparkrun/tests`. These checks verify the listed mod files, supported declared dependency pins, and recipe/lock agreement. The manifest itself remains a reviewed input; the checks do not authenticate source history or upstream content, exhaustively lock transitive Dockerfile dependencies, prove a reproducible image rebuild, or replace live qualification on the Sparks. A coordinated manifest/recipe rewrite or removal of an old tag-to-ID mapping still requires provenance review.

## Relationship to Flux

Flux remains pull-based, but its GitHub receiver triggers a pull and immediate
reconciliation after a push to `main`; periodic polling is the fallback. GitHub
Actions receives the same push independently. Workflow concurrency therefore
does not order, delay, or gate Flux reconciliation.

Most non-trivial changes go through pull requests and are validated before
merge. The full `main` run is defense in depth for merge-state interactions and
the small direct-to-main changes allowed by [AGENTS.md](../AGENTS.md). It is a
post-push detector, not a deployment gate: Flux may reconcile before validation
finishes. A separate validated promotion ref would be required if prevention
ever becomes the goal.

## Workflow invariants

Keep these properties when extending `.github/workflows/repository-validation.yaml`:

1. Pull requests may use changed-file filtering; pushes to `main` must select
   every validation surface.
2. Every conditional validation job must finish successfully in both its real
   and no-op paths so the aggregate job has a stable dependency set.
3. The aggregate job must run with `always()` and require every dependency to
   equal `success`. Failure, cancellation, and unexpected skipping must fail the
   aggregate result.
4. PR jobs must never receive the SOPS age private key. Encryption structure is
   checked on PRs; YAML decryption is required only on trusted `main` pushes.
5. Flux diffs are review artifacts and therefore remain PR-only. Flux build,
   Kubernetes schema, and policy validation run for both event types.
6. Every new validation surface must be added to the aggregate job's `needs` list. If it uses PR filtering, add scope outputs and a filter that includes this workflow and its toolchain inputs. The repository configuration job always runs and needs no scope output or filter.

This model follows the same broad pattern used by large monorepos: optimize PR
feedback using affected paths, then validate the complete trunk state. For a
public example, PostHog's backend workflow skips its path filter on pushes with
the explicit policy “Run all tests on master push.”

## SOPS files

The repository's SOPS rules use X25519 age recipients. To generate a compatible identity, use `age-keygen -pq=false -o <key-file>` with the pinned age CLI. Starting with age 1.4, the default generates a post-quantum recipient. Adopting that format requires qualifying the validator and every consumer of the affected SOPS files before changing recipients.

The SOPS job covers every tracked `*.sops.yaml`, `*.sops.yml`, and `*.sops.env` file. PR path filtering includes all three formats, the validator and its regression tests, `.sops.yaml`, and toolchain/workflow changes. `scripts/ci/test-validate-sops.sh` checks the current tree and tests plaintext, partially encrypted, wrong-recipient, plaintext-comment, empty-value, and malformed/extra-recipient age-envelope dotenv files using freshly generated throwaway age recipients; no private keys are supplied to SOPS. For YAML it encrypts a fake-valued fixture with the pinned `sops` under each path selector (`encrypted_regex`, the default `unencrypted_suffix`, `encrypted_suffix`, and `unencrypted_regex`), with comments placed at every mapping and sequence boundary, and requires the validator to accept the result, so its selection must agree with SOPS in both directions. It accepts a comment inside the metadata, then rejects a plaintext value, a plaintext comment, plaintext in a later document, a nested `sops` key, a comment on a later document's `sops` key, ciphertext outside the selector, an anchor, a selector that differs from the creation rule, a wrong recipient, and a runtime secret encrypted to the separate Talos recipient. A file whose path matches different rules under Go's and Python's `\w` checks that creation rules are matched as SOPS matches them.

All formats must pass `sops filestatus`, which checks SOPS metadata presence rather than authenticating ciphertext. The first creation rule whose `path_regex` matches applies, evaluated with Go's regexp through `yq` as SOPS does. SOPS and `yq` diagnostics are never echoed because they can quote file content; failures name the file and the reason only. Dotenv files additionally require every non-metadata assignment to have the SOPS AES256-GCM string ciphertext structure, an encrypted MAC, age encrypted-key envelopes containing exactly one X25519 stanza and a complete SOPS data-key payload per metadata recipient, and exactly the recipients in the first matching `.sops.yaml` creation rule. Duplicate assignments and unknown metadata fields are rejected. Dotenv rules currently support age-only, full-value encryption; a rule introducing other options fails explicitly until the validator supports them. Nonempty dotenv comments must also have SOPS ciphertext structure with `type:comment`; SOPS metadata is exempt from value encryption. Empty assignment values are rejected explicitly because SOPS leaves them unencrypted; remove an unused assignment rather than leaving it empty. Dotenv has no nested YAML `data`/`stringData` selection.

YAML files are checked against the tree walk of the pinned SOPS version (3.13.3) without decryption. The file's metadata, read from the first document as SOPS does, must record the same encryption selector and `mac_only_encrypted` setting as the first matching creation rule, with SOPS's default `unencrypted_suffix: _unencrypted` when the rule sets none, and exactly the rule's age recipients, each with a well-formed age envelope, plus an encrypted MAC. Every value and comment the selector covers must then be SOPS ciphertext, and nothing outside it may be. Null and empty-string values are exempt because SOPS leaves them as they are. Selection follows SOPS: the path is the chain of mapping keys (sequence indexes are not part of it), regex selectors are evaluated with Go's regexp through `yq`, and a comment belongs to the enclosing mapping when it is attached to a key or a scalar value, and to the node itself when attached to a mapping, a sequence, or a sequence item. Every top-level `sops` key is metadata and skipped with the comments inside it, but comments SOPS attaches to the enclosing document (on the key, or on a scalar `sops` value in a later document) are still checked; a nested `sops` key is ordinary data. Anchors, aliases, and merge keys are rejected because SOPS never writes them, as are non-string keys, duplicate keys, and non-mapping documents. Comment-regex selectors, key groups, and non-age keys are not supported and fail explicitly until the validator handles them. Because recipients must match the rule exactly, changing a rule's recipients (as [#296](https://github.com/kelchm/home-lab/issues/296) plans) must re-encrypt the affected files with `sops updatekeys` in the same change.

Keyless checks cannot authenticate ciphertext, verify the MAC, or prove that an age envelope can actually be opened by its declared recipient. YAML files get the keyless checks on both events and also require decryption on trusted `main` pushes. Dotenv files receive structure and recipient checks on both events and are never decrypted by this validator: the Synology file uses a separate NAS recipient, whose private key is not provided to GitHub Actions. `--require-decrypt` requires decryption of YAML files only. Run the keyless checks locally with `mise exec -- scripts/ci/test-validate-sops.sh`.

## Talos machine configs

The Talos job runs `scripts/ci/test-validate-talos.sh`, which validates the current tree and exercises rejection cases with the tools pinned in `.mise.toml`. `scripts/ci/validate-talos.sh` checks the talhelper input, generates fresh fixture secrets with `talhelper gensecret`, and renders `talconfig.yaml` plus its patches with `talhelper genconfig --offline-mode`. Each rendered node config is validated with `talosctl validate --mode metal`. The installer image tag must match `talosVersion` in `talos/talenv.yaml`; the kubelet and control-plane component image tags must match `kubernetesVersion`. With the Talos 1.14 render, control-plane images are checked in `KubeAPIServerConfig`, `KubeControllerManagerConfig`, and `KubeSchedulerConfig` documents.

CI and `task talos:generate-config` both run `scripts/talos/preserve-encryption.sh` after talhelper. It retains the existing cluster's secretbox provider name `key2` and trailing identity read fallback without changing key material; an unfamiliar provider layout stops generation. Validation compares the rendered key against the ephemeral source secret and checks the required API certificate SANs. For the 1.14 OS rollout it also rejects `FilesystemTrimConfig` and `SecurityProfileConfig`, preventing new-cluster defaults from being enabled implicitly.

Both PR and main runs use fixture secrets. Explicit `--env-file` and `--secret-file` arguments bypass talhelper's default SOPS inputs; no SOPS key is supplied. Fixture secrets, generated machine configs, and the client config live in a private temporary directory that is removed on exit. The job does not upload rendered configs or contact nodes or the image factory. Run the same validation locally with `mise exec -- scripts/ci/test-validate-talos.sh`.

This checks renderability, machine-config validity, and version consistency. It does not assert that `.nodes[].networkInterfaces` is absent: talhelper's modern network documents coexist with legacy `machine.network.interfaces` patch entries, so the patches do not atomically replace those talconfig entries. The remaining primary-NIC duplication cleanup is tracked in [#662](https://github.com/kelchm/home-lab/issues/662).

## References

- [GitHub Actions concurrency](https://docs.github.com/en/actions/concepts/workflows-and-actions/concurrency)
- [Flux webhook receivers](https://fluxcd.io/flux/components/notification/receivers/)
- [PostHog affected-on-PR, complete-on-master workflow](https://github.com/PostHog/posthog/blob/master/.github/workflows/ci-backend.yml)

## Drive health rules

`scripts/ci/validate-drive-alerts.sh` checks the shared drive recording rules and the enabled SMART chart overrides with promtool. Fixtures cover host series without a `cluster` label, healthy and failing NVMe disks, missing controllers and disappeared disks, DSM warning versus failed health, and sector errors on uninitialized NAS disks. This checks rule behavior and annotations; actual PVE/Spark device access and collector memory are post-deployment checks in the [host monitoring runbook](runbooks/host-monitoring.md#verify-drive-health).
