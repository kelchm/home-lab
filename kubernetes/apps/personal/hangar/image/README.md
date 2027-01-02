# Hangar image

Upstream's Hangar 1.4.4 image with its binary rebuilt from [our fork](https://github.com/kelchm/hangar/tree/lab-1.4.4). `.github/workflows/hangar-image.yaml` builds it for `linux/amd64` and tries it, builds it for `linux/arm64` too, for pods on the Sparks that need the `hangar` CLI, and publishes `ghcr.io/kelchm/home-lab/hangar` from `main`.

The fork's `lab-1.4.4` branch is upstream's `v1.4.4` plus a few commits, listed in its [MODIFICATIONS.md](https://github.com/kelchm/hangar/blob/lab-1.4.4/MODIFICATIONS.md):

| Change | Why |
|---|---|
| Handle duplicate paths across cached snapshots on import | `hangar import --from-hf-cache` mixed up two cached snapshots with different versions of the same file path ([upstream #128](https://github.com/hangar-hub/hangar/issues/128), open as [upstream #154](https://github.com/hangar-hub/hangar/pull/154)). |
| Search descriptions, tags and card titles | Search matched only `namespace/name`. |
| Show card titles and descriptions in lists, collections and on pages | Lists showed only names, and a page showed its card's title and description only among the raw metadata. |
| Convert a partly pulled dataset once | Hangar rebuilt such a dataset's previews about once a second without end, which put a steady load on Athena's drives (open as [upstream #153](https://github.com/hangar-hub/hangar/pull/153)). |
| `HANGAR_STORAGE_S3_REDIRECT_HOSTS` | Lets the Sparks download straight from Athena on a second address, while everything else still passes through Hangar. |
| Download eight files at once, each on its own connection | `hangar pull` sent four files over one connection, which held a Spark to about 200 MB/s. |
| Restore the full SecLists licence | Upstream's copy is cut short. |

Upstream merged our earlier shared-blob import hashing fix in 1.4.3 ([upstream #130](https://github.com/hangar-hub/hangar/pull/130)), so that commit was dropped. The changes outside [#153](https://github.com/hangar-hub/hangar/pull/153) and [#154](https://github.com/hangar-hub/hangar/pull/154) have not been offered upstream.

Hangar is under the Elastic License 2.0, which allows this but requires its licence and notices, and a notice of the changes, to travel with it. The image carries them in `/usr/share/doc/hangar`.

The fork is also our copy of the source, in case upstream disappears. Its `main` stays as upstream left it, and GitHub Actions are off there, because upstream's release workflow would run on any `v*` tag. Name our tags `lab-*`.

## Update

1. In a clone of the fork, fetch upstream's new tag and start `lab-<version>` from it. Cherry-pick the commits above, leaving out any that upstream has fixed, and update `MODIFICATIONS.md`.
2. Run `go test ./internal/... ./cmd/hangar`, and in `ui`, `pnpm run test` and `pnpm run e2e`. Then tag it `lab-<version>-1`, and push the branch and tag. Never move a tag: it keeps the commit an image was built from.
3. Put that commit, the new upstream image digest, the Go and Node versions the release uses, and `ui/package.json`'s `pnpm` version in `Dockerfile`.
4. Raise the version in the workflow and `helmrelease.yaml`, then follow [Upgrades](../../../../../docs/runbooks/hangar.md#upgrades).
