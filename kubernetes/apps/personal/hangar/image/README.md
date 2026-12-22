# Hangar image

Upstream's Hangar 1.4.2 image with its binary rebuilt from the same source plus two patches. `.github/workflows/hangar-image.yaml` builds it for `linux/amd64`, tries it, and publishes `ghcr.io/kelchm/home-lab/hangar` from `main`.

| Patch | Why |
|---|---|
| `0001-hash-shared-cache-files-on-import` | `hangar import --from-hf-cache` took names in Hugging Face's newest cache for SHA-256 hashes, so it skipped those files. Only the CLI needs it. |
| `0002-search-descriptions-tags-and-card-titles` | Search matched only `namespace/name`. |

Neither has been offered upstream.

Hangar is licensed under the Elastic License 2.0, which allows this but requires its licence and notices, and a notice of the changes, to travel with it. They are in `/usr/share/doc/hangar`, with the licences of the third-party data its `NOTICE` names. `licences/SecLists.txt` is from SecLists itself, because the copy in Hangar 1.4.2 is cut short.

## Update

1. Put the new release's commit, version and image digest in `Dockerfile` and `MODIFICATIONS.md`, with the Go and Node versions that release uses.
2. Build it: `docker build --build-arg VERSION=test kubernetes/apps/personal/hangar/image`. A patch that no longer applies, or whose test fails, stops the build. Rebase it on a checkout of the release, or delete it if upstream has fixed the problem.
3. Raise the tag in the workflow and `helmrelease.yaml`, then follow [Upgrades](../../../../../docs/runbooks/hangar.md#upgrades).

## If upstream disappears

The build downloads the source from GitHub. A Git bundle of the full history and the original image, for both architectures, were saved on 2026-12-22 to the owner's Mac under `~/Backups/hangar-upstream-2026-12-22`, with checksums. Clone the bundle and use it in place of the `ADD` line.
