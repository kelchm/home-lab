#!/usr/bin/env bash
# Only the main publisher calls this, after both native linux/amd64 and
# linux/arm64 builds have been pushed by digest and qualified.
set -euo pipefail

image=${1:?image repository}
release=${2:?release tag (e.g. 5.2.1)}
immutable_tag=${3:?immutable build tag}
amd64_digest=${4:?qualified linux/amd64 root digest}
arm64_digest=${5:?qualified linux/arm64 root digest}

[[ $release =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
[[ $amd64_digest =~ ^sha256:[a-f0-9]{64}$ ]]
[[ $arm64_digest =~ ^sha256:[a-f0-9]{64}$ ]]
[[ ${GITHUB_EVENT_NAME:-} == push || ${GITHUB_EVENT_NAME:-} == workflow_dispatch ]]
[[ ${GITHUB_REF:-} == refs/heads/main ]]

# GitHub job ordering is not dispatch ordering. Compare only publish inputs;
# workflow/qualification edits do not obsolete an equivalent binary.
git fetch --no-tags origin main
mapfile -t paths < <(python3 scripts/ci/fluent-bit-inputs.py paths --publish)
diff_status=0
git diff --quiet HEAD FETCH_HEAD -- "${paths[@]}" || diff_status=$?
if (( diff_status > 1 )); then
    echo '::error::git diff failed while comparing Fluent Bit publish inputs.' >&2
    exit "$diff_status"
fi
if (( diff_status == 1 )); then
    echo '::warning::Fluent Bit image inputs changed on main; this build was not promoted. If no newer build completes, dispatch Fluent Bit Image from main.'
    if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
        printf '%s\n' 'Fluent Bit image inputs changed on main; tags were left unchanged. If no newer publisher completes, run **Fluent Bit Image** with **Run workflow** on **main** to repair it.' >> "$GITHUB_STEP_SUMMARY"
    fi
    exit 0
fi

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

# Inspect each per-arch root digest and preflight the merged multi-arch index
# via --dry-run before publishing or mutating any tag.
docker buildx imagetools inspect --raw "$image@$amd64_digest" > "$scratch/amd64.json"
docker buildx imagetools inspect --raw "$image@$arm64_digest" > "$scratch/arm64.json"
docker buildx imagetools create --dry-run \
    "$image@$amd64_digest" \
    "$image@$arm64_digest" > "$scratch/dry-run.json"

verify_index() {
    python3 - "$scratch/amd64.json" "$scratch/arm64.json" "$1" "$amd64_digest" "$arm64_digest" <<'PY'
import json, sys

def platform_digest(raw_path, root_digest, arch):
    doc = json.loads(open(raw_path).read())
    if "manifests" not in doc:
        return root_digest
    matches = [
        m["digest"]
        for m in doc["manifests"]
        if m.get("platform", {}).get("os") == "linux"
        and m.get("platform", {}).get("architecture") == arch
        and m.get("annotations", {}).get("vnd.docker.reference.type") != "attestation-manifest"
    ]
    assert len(matches) == 1, f"expected 1 linux/{arch} manifest in {raw_path}, got {matches}"
    return matches[0]

want_amd64 = platform_digest(sys.argv[1], sys.argv[4], "amd64")
want_arm64 = platform_digest(sys.argv[2], sys.argv[5], "arm64")
index = json.loads(open(sys.argv[3]).read())
got = {
    m["platform"]["architecture"]: m["digest"]
    for m in index.get("manifests", [])
    if m.get("platform", {}).get("os") == "linux"
    and m.get("annotations", {}).get("vnd.docker.reference.type") != "attestation-manifest"
}
assert got.get("amd64") == want_amd64, f"amd64 digest mismatch: {got.get('amd64')} != {want_amd64}"
assert got.get("arm64") == want_arm64, f"arm64 digest mismatch: {got.get('arm64')} != {want_arm64}"
PY
}

# Validate dry-run composition first, then publish the immutable build tag,
# verify it on the registry, and only then advance the public release tag.
verify_index "$scratch/dry-run.json"

docker buildx imagetools create \
    --tag "$image:$immutable_tag" \
    "$image@$amd64_digest" \
    "$image@$arm64_digest"

docker buildx imagetools inspect --raw "$image:$immutable_tag" > "$scratch/immutable.json"
verify_index "$scratch/immutable.json"
index_digest="sha256:$(sha256sum "$scratch/immutable.json" | cut -d ' ' -f 1)"

docker buildx imagetools create \
    --tag "$image:$release" \
    "$image@$index_digest"

docker buildx imagetools inspect --raw "$image:$release" > "$scratch/index.json"
cmp "$scratch/immutable.json" "$scratch/index.json"

echo "Published multi-arch index: ${image}:${release}@${index_digest}"
if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
    # shellcheck disable=SC2016 # Literal Markdown backticks.
    printf 'Published `%s:%s@%s` (immutable tag `%s`)\n' "$image" "$release" "$index_digest" "$immutable_tag" >> "$GITHUB_STEP_SUMMARY"
fi
