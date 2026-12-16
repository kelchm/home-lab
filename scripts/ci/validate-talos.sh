#!/usr/bin/env bash
# Render the repository inputs without decrypting production secrets or contacting nodes.

set -o errexit
set -o nounset
set -o pipefail

readonly TALOS_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../talos" && pwd)}"
readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

umask 077
readonly FIXTURE_DIR="$(mktemp -d)"
trap 'rm -rf "${FIXTURE_DIR}"' EXIT

# Explicit input files replace talhelper's defaults, including *.sops.yaml.
cd "${TALOS_DIR}"
talhelper validate talconfig talconfig.yaml --env-file talenv.yaml
talhelper gensecret > "${FIXTURE_DIR}/talsecret.yaml"
talhelper genconfig \
    --config-file talconfig.yaml \
    --env-file talenv.yaml \
    --secret-file "${FIXTURE_DIR}/talsecret.yaml" \
    --out-dir "${FIXTURE_DIR}/clusterconfig" \
    --offline-mode
"${SCRIPT_DIR}/../talos/preserve-encryption.sh" "${FIXTURE_DIR}"/clusterconfig/*.yaml

readonly TALOS_VERSION="$(yq --exit-status '.talosVersion' talenv.yaml)"
readonly KUBERNETES_VERSION="$(yq --exit-status '.kubernetesVersion' talenv.yaml)"
readonly EXPECTED_NODES="$(yq --exit-status '.nodes | length' talconfig.yaml)"

function check_image_version() {
    local config="$1" field="$2" expected="$3" label="${4:-$2}" image tag
    image="$(yq --exit-status "${field}" "${config}")"
    # A digest can follow the tag; an image with only a digest has no matching version.
    image="${image%@*}"
    if [[ "${image}" != *:* ]]; then
        echo "${config##*/}: ${label} (${image}) is missing a version tag" >&2
        return 1
    fi
    tag="${image##*:}"
    if [[ "${tag}" != "${expected}" ]]; then
        echo "${config##*/}: ${label} version ${tag} does not match talenv.yaml (${expected})" >&2
        return 1
    fi
}

function check_install_image_version() {
    local config="$1" expected="$2" image name_part last_seg repo tag digest expected_minor spark_ver spark_dig
    image="$(yq --exit-status 'select(has("machine")) | .machine.install.image' "${config}")"

    # Talos v1.14 strips the tag when storing a combined repo:tag@sha256:... ref
    # in containerd, then fails looking up the original combined string during
    # install/upgrade. Digest-only repo@sha256:... is accepted only for the Kindling installer; all other refs require repo:tag.
    if [[ "${image}" == *@* ]]; then
        name_part="${image%@*}"
        digest="${image#*@}"
        last_seg="${name_part##*/}"
        if [[ "${last_seg}" == *:* ]]; then
            echo "${config##*/}: .machine.install.image (${image}) cannot combine both a tag and a digest (Talos v1.14 containerd lookup fails); use digest-only repo@sha256:... or repo:tag" >&2
            return 1
        fi
        expected_minor="${expected%.*}"
        if [[ "${name_part}" == "ghcr.io/kindlingai/talos-dgx-kernel/installer" ]]; then
            if [[ ! "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
                echo "${config##*/}: .machine.install.image (${image}) has an invalid sha256 digest" >&2
                return 1
            fi
            spark_ver="$(yq '.sparkTalosVersion // ""' talenv.yaml)"
            spark_dig="$(yq '.sparkTalosDigest // ""' talenv.yaml)"
            if [[ -z "${spark_ver}" || -z "${spark_dig}" ]]; then
                echo "${config##*/}: digest-pinned Kindling .machine.install.image requires sparkTalosVersion and sparkTalosDigest in talenv.yaml" >&2
                return 1
            fi
            if [[ ! "${spark_ver}" =~ ^${expected_minor//./\\.}\.[0-9]+-dgx[0-9]+\.[0-9]+-open-64k$ ]]; then
                echo "${config##*/}: sparkTalosVersion (${spark_ver}) does not match talenv.yaml minor (${expected})" >&2
                return 1
            fi
            if [[ "${digest}" != "${spark_dig}" ]]; then
                echo "${config##*/}: .machine.install.image digest (${digest}) does not match talenv.yaml sparkTalosDigest (${spark_dig})" >&2
                return 1
            fi
            return 0
        fi
        echo "${config##*/}: .machine.install.image (${image}) is missing a version tag" >&2
        return 1
    fi

    last_seg="${image##*/}"
    if [[ "${last_seg}" != *:* ]]; then
        echo "${config##*/}: .machine.install.image (${image}) is missing a version tag" >&2
        return 1
    fi
    repo="${image%:*}"
    tag="${image##*:}"
    if [[ "${tag}" == "${expected}" ]]; then
        return 0
    fi
    # Custom Kindling DGX Spark builds track their own patch cadence within the
    # same Talos minor (e.g. v1.14.8-dgx1022.13-open-64k alongside v1.14.8 x86),
    # while stock Factory nodes must match talenv.yaml exactly.
    expected_minor="${expected%.*}"
    if [[ "${repo}" == "ghcr.io/kindlingai/talos-dgx-kernel/installer" \
        && "${tag}" =~ ^${expected_minor//./\\.}\.[0-9]+-dgx[0-9]+\.[0-9]+-open-64k$ ]]; then
        return 0
    fi
    echo "${config##*/}: .machine.install.image version ${tag} does not match talenv.yaml (${expected})" >&2
    return 1
}

shopt -s nullglob
node_configs=("${FIXTURE_DIR}"/clusterconfig/*.yaml)
if ((EXPECTED_NODES == 0 || ${#node_configs[@]} != EXPECTED_NODES)); then
    echo "Expected ${EXPECTED_NODES} node configs, rendered ${#node_configs[@]}" >&2
    exit 1
fi

for config in "${node_configs[@]}"; do
    talosctl validate --config "${config}" --mode metal
    check_install_image_version "${config}" "${TALOS_VERSION}"
    check_image_version "${config}" 'select(has("machine")) | .machine.kubelet.image' "${KUBERNETES_VERSION}" '.machine.kubelet.image'
    if [[ "$(yq --exit-status 'select(has("machine")) | .machine.type' "${config}")" == controlplane ]]; then
        for component in KubeAPIServerConfig KubeControllerManagerConfig KubeSchedulerConfig; do
            check_image_version "${config}" "select(.kind == \"${component}\") | .image" "${KUBERNETES_VERSION}" "${component}.image"
        done
        if ! yq -o=json 'select(.kind == "KubeEtcdEncryptionConfig")' "${config}" | jq --exit-status '.config.resources |
            length == 1 and .[0].resources == ["secrets"] and
            (.[0].providers | length == 2) and
            (.[0].providers[0].secretbox.keys | length == 1) and
            .[0].providers[0].secretbox.keys[0].name == "key2" and
            .[0].providers[1] == {"identity": {}}' >/dev/null; then
            echo "${config##*/}: encryption must preserve secretbox key2 and the identity fallback" >&2
            exit 1
        fi
        if [[ "$(yq --exit-status '.secrets.secretboxencryptionsecret' "${FIXTURE_DIR}/talsecret.yaml")" != \
            "$(yq --exit-status 'select(.kind == "KubeEtcdEncryptionConfig") | .config.resources[0].providers[0].secretbox.keys[0].secret' "${config}")" ]]; then
            echo "${config##*/}: encryption key material changed during rendering" >&2
            exit 1
        fi
        for san in 127.0.0.1 10.32.30.8 k8s-prod.home.kelch.io; do
            if ! SAN="${san}" yq --exit-status 'select(.kind == "KubeAPIServerConfig") | .certExtraSANs[] | select(. == strenv(SAN))' "${config}" >/dev/null; then
                echo "${config##*/}: missing API certificate SAN ${san}" >&2
                exit 1
            fi
        done
    fi
    forbidden_kinds="$(yq 'select(.kind == "FilesystemTrimConfig" or .kind == "SecurityProfileConfig") | .kind' "${config}")"
    if [[ -n "${forbidden_kinds}" ]]; then
        echo "${config##*/}: trim and workload isolation must remain disabled for this rollout" >&2
        exit 1
    fi
done

echo "Validated ${#node_configs[@]} Talos node configs and their Talos/Kubernetes versions using ephemeral secrets."
