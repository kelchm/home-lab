#!/usr/bin/env bash
# Render the repository inputs without decrypting production secrets or contacting nodes.

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TALOS_DIR_ARG="${1:-${SCRIPT_DIR}/../../talos}"
TALOS_DIR="$(cd "${TALOS_DIR_ARG}" && pwd)"
readonly SCRIPT_DIR TALOS_DIR

umask 077
FIXTURE_DIR="$(mktemp -d)"
readonly FIXTURE_DIR
trap 'rm -rf "${FIXTURE_DIR}"' EXIT

cd "${TALOS_DIR}"
WITH_KUBERNETES="$(yq 'if has("withKubernetes") then .withKubernetes else true end' cluster.yaml)"
readonly WITH_KUBERNETES

if [[ "${WITH_KUBERNETES}" == true ]]; then
    talosctl gen secrets --output-file "${FIXTURE_DIR}/talsecret.yaml" >/dev/null
else
    talosctl gen secrets --with-kubernetes=false --output-file "${FIXTURE_DIR}/talsecret.yaml" >/dev/null
fi

"${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TALOS_DIR}" \
    --out-dir "${FIXTURE_DIR}/clusterconfig" \
    --secret-file "${FIXTURE_DIR}/talsecret.yaml"

TALOS_VERSION="$(yq --exit-status '.talosVersion' talenv.yaml)"
KUBERNETES_VERSION="$(yq '.kubernetesVersion // ""' talenv.yaml)"
EXPECTED_NODES="$(yq --exit-status '.nodes | length' cluster.yaml)"
readonly TALOS_VERSION KUBERNETES_VERSION EXPECTED_NODES

SCHEMATIC_ID=""
if [[ -r "${TALOS_DIR}/schematic.yaml" ]]; then
    if command -v sha256sum >/dev/null 2>&1; then
        SCHEMATIC_ID="$(sha256sum "${TALOS_DIR}/schematic.yaml" | awk '{print $1}')"
    else
        SCHEMATIC_ID="$(shasum -a 256 "${TALOS_DIR}/schematic.yaml" | awk '{print $1}')"
    fi
fi
readonly SCHEMATIC_ID

function check_image_version() {
    local config="$1" field="$2" expected="$3" label="${4:-$2}"
    local image="" tag=""
    image="$(yq --exit-status "${field}" "${config}")" || return 1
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

function is_spark_gpu_worker() {
    local config="$1"
    local hostname="" gpu_label=""
    hostname="$(yq -r 'select(.kind == "HostnameConfig") | .hostname // ""' "${config}")" || return 1
    gpu_label="$(yq -r 'select(.kind == "KubeNodeConfig") | .labels["nvidia.com/gpu.present"] // ""' "${config}")" || return 1
    [[ "${hostname}" == k8s-prod-spark-* || "${gpu_label}" == "true" ]]
}

function check_install_image_version() {
    local config="$1" expected="$2"
    local image="" name_part="" last_seg="" repo="" tag="" digest="" expected_minor="" spark_ver="" spark_dig="" img_schematic=""
    image="$(yq --exit-status 'select(.kind == "UnattendedInstallConfig") | .installer.image' "${config}")" || return 1

    # Enrolled Spark GPU workers must use the Kindling arm64 64K installer rather
    # than silently inheriting the x86 Image Factory default.
    if is_spark_gpu_worker "${config}"; then
        if [[ "${image}" != ghcr.io/kindlingai/talos-dgx-kernel/installer[@:]* ]]; then
            echo "${config##*/}: Spark GPU worker must use ghcr.io/kindlingai/talos-dgx-kernel/installer (got ${image})" >&2
            return 1
        fi
    fi

    # Talos v1.14 strips the tag when storing a combined repo:tag@sha256:... ref
    # in containerd, then fails looking up the original combined string during
    # install/upgrade. Digest-only repo@sha256:... is accepted only for the Kindling installer; all other refs require repo:tag.
    if [[ "${image}" == *@* ]]; then
        name_part="${image%@*}"
        digest="${image#*@}"
        last_seg="${name_part##*/}"
        if [[ "${last_seg}" == *:* ]]; then
            echo "${config##*/}: UnattendedInstallConfig.installer.image (${image}) cannot combine both a tag and a digest (Talos v1.14 containerd lookup fails); use digest-only repo@sha256:... or repo:tag" >&2
            return 1
        fi
        expected_minor="${expected%.*}"
        if [[ "${name_part}" == "ghcr.io/kindlingai/talos-dgx-kernel/installer" ]]; then
            if [[ ! "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
                echo "${config##*/}: UnattendedInstallConfig.installer.image (${image}) has an invalid sha256 digest" >&2
                return 1
            fi
            spark_ver="$(yq '.sparkTalosVersion // ""' talenv.yaml)"
            spark_dig="$(yq '.sparkTalosDigest // ""' talenv.yaml)"
            if [[ -z "${spark_ver}" || -z "${spark_dig}" ]]; then
                echo "${config##*/}: digest-pinned Kindling UnattendedInstallConfig.installer.image requires sparkTalosVersion and sparkTalosDigest in talenv.yaml" >&2
                return 1
            fi
            if [[ ! "${spark_ver}" =~ ^${expected_minor//./\\.}\.[0-9]+-dgx[0-9]+\.[0-9]+-open-64k$ ]]; then
                echo "${config##*/}: sparkTalosVersion (${spark_ver}) does not match talenv.yaml minor (${expected})" >&2
                return 1
            fi
            if [[ "${digest}" != "${spark_dig}" ]]; then
                echo "${config##*/}: UnattendedInstallConfig.installer.image digest (${digest}) does not match talenv.yaml sparkTalosDigest (${spark_dig})" >&2
                return 1
            fi
            return 0
        fi
        echo "${config##*/}: UnattendedInstallConfig.installer.image (${image}) is missing a version tag" >&2
        return 1
    fi

    last_seg="${image##*/}"
    if [[ "${last_seg}" != *:* ]]; then
        echo "${config##*/}: UnattendedInstallConfig.installer.image (${image}) is missing a version tag" >&2
        return 1
    fi
    repo="${image%:*}"
    tag="${image##*:}"
    # Custom Kindling DGX Spark builds must always carry a DGX open-64k tag
    # within the same Talos minor, never a stock Talos tag.
    expected_minor="${expected%.*}"
    if [[ "${repo}" == "ghcr.io/kindlingai/talos-dgx-kernel/installer" ]]; then
        if [[ "${tag}" =~ ^${expected_minor//./\\.}\.[0-9]+-dgx[0-9]+\.[0-9]+-open-64k$ ]]; then
            return 0
        fi
        echo "${config##*/}: UnattendedInstallConfig.installer.image version ${tag} does not match talenv.yaml (${expected})" >&2
        return 1
    fi
    if [[ "${tag}" == "${expected}" ]]; then
        if [[ "${repo}" == factory.talos.dev/installer || "${repo}" == factory.talos.dev/installer/* || "${repo}" == factory.talos.dev/metal-installer || "${repo}" == factory.talos.dev/metal-installer/* ]]; then
            if [[ -z "${SCHEMATIC_ID}" ]]; then
                echo "${config##*/}: missing talos/schematic.yaml for Factory installer (${image})" >&2
                return 1
            fi
            if [[ "${repo}" =~ ^factory\.talos\.dev/(metal-)?installer/([0-9a-f]{64})$ ]]; then
                img_schematic="${BASH_REMATCH[2]}"
                if [[ "${img_schematic}" != "${SCHEMATIC_ID}" ]]; then
                    echo "${config##*/}: UnattendedInstallConfig.installer.image schematic ID (${img_schematic}) does not match talos/schematic.yaml (${SCHEMATIC_ID})" >&2
                    return 1
                fi
            else
                echo "${config##*/}: UnattendedInstallConfig.installer.image (${image}) must include a 64-hex schematic ID matching talos/schematic.yaml (${SCHEMATIC_ID})" >&2
                return 1
            fi
        fi
        return 0
    fi
    echo "${config##*/}: UnattendedInstallConfig.installer.image version ${tag} does not match talenv.yaml (${expected})" >&2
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
    if [[ "${WITH_KUBERNETES}" == true ]]; then
        check_image_version "${config}" 'select(.kind == "KubeletConfig") | .image' "${KUBERNETES_VERSION}" 'KubeletConfig.image'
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
    fi
    forbidden_kinds="$(yq 'select(.kind == "FilesystemTrimConfig" or .kind == "SecurityProfileConfig") | .kind' "${config}")"
    if [[ -n "${forbidden_kinds}" ]]; then
        echo "${config##*/}: trim and workload isolation must remain disabled for this rollout" >&2
        exit 1
    fi
done

echo "Validated ${#node_configs[@]} Talos node configs and their Talos/Kubernetes versions using ephemeral secrets."
