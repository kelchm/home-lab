#!/usr/bin/env bash
# Populate a local directory with strict standalone Kubernetes JSON schemas for
# kubeconform using a single sparse git checkout instead of per-resource HTTP
# fetches from raw.githubusercontent.com.

set -o errexit
set -o nounset
set -o pipefail

readonly DEFAULT_SCHEMA_REPO="https://github.com/yannh/kubernetes-json-schema.git"
readonly DEFAULT_FETCH_ATTEMPTS=3
readonly DEFAULT_RETRY_DELAY=5

staging_dir=""
verify_file=""

function cleanup() {
    if [[ -n "${staging_dir}" ]]; then
        rm -rf "${staging_dir}"
    fi
    if [[ -n "${verify_file}" ]]; then
        rm -f "${verify_file}"
    fi
}

trap cleanup EXIT

function usage() {
    echo "Usage: $0 <kubernetes-version> <cache-dir>" >&2
}

function schemas_present() {
    local dir="$1"
    [[ -f "${dir}/namespace-v1.json" && ! -L "${dir}/namespace-v1.json" \
        && -f "${dir}/deployment-apps-v1.json" && ! -L "${dir}/deployment-apps-v1.json" ]]
}

function directory_entries_valid() {
    local dir="$1"
    local disallowed
    disallowed="$(find "${dir}" -mindepth 1 ! -type f ! -type d)" || return 1
    [[ -z "${disallowed}" ]]
}

function generate_manifest() {
    local dir="$1"
    local output_file="$2"

    [[ -d "${dir}" && ! -L "${dir}" ]] || return 1
    directory_entries_valid "${dir}" || return 1
    schemas_present "${dir}" || return 1

    local -a sha256_cmd
    if command -v sha256sum >/dev/null 2>&1; then
        sha256_cmd=(sha256sum)
    elif command -v shasum >/dev/null 2>&1; then
        sha256_cmd=(shasum -a 256)
    else
        echo "Neither sha256sum nor shasum is available." >&2
        return 1
    fi

    (
        cd "${dir}" || exit 1
        find . -type f -print0 | LC_ALL=C sort -z | xargs -0 "${sha256_cmd[@]}"
    ) > "${output_file}" || return 1

    [[ -s "${output_file}" ]]
}

function verify_cached_schemas() {
    local target_dir="$1"
    local manifest_file="$2"

    [[ -d "${target_dir}" && ! -L "${target_dir}" ]] || return 1
    [[ -f "${manifest_file}" && ! -L "${manifest_file}" && -s "${manifest_file}" ]] || return 1

    verify_file="$(mktemp)" || return 1
    generate_manifest "${target_dir}" "${verify_file}" || return 1
    cmp -s "${manifest_file}" "${verify_file}"
}

function main() {
    if (($# != 2)); then
        usage
        return 1
    fi

    local raw_version="$1"
    local cache_dir="$2"
    local version="${raw_version#v}"

    if [[ ! "${version}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        echo "Invalid Kubernetes version: ${raw_version} (expected X.Y.Z)" >&2
        return 1
    fi

    if [[ -z "${cache_dir}" ]]; then
        echo "Cache directory must not be empty." >&2
        return 1
    fi

    local repo_url="${KUBECONFORM_SCHEMA_REPO:-${DEFAULT_SCHEMA_REPO}}"
    local max_attempts="${KUBECONFORM_SCHEMA_FETCH_ATTEMPTS:-${DEFAULT_FETCH_ATTEMPTS}}"
    local retry_delay="${KUBECONFORM_SCHEMA_RETRY_DELAY:-${DEFAULT_RETRY_DELAY}}"

    if [[ ! "${max_attempts}" =~ ^[1-9][0-9]*$ ]]; then
        echo "Invalid KUBECONFORM_SCHEMA_FETCH_ATTEMPTS: ${max_attempts}" >&2
        return 1
    fi

    if [[ ! "${retry_delay}" =~ ^(0|[1-9][0-9]*)$ ]]; then
        echo "Invalid KUBECONFORM_SCHEMA_RETRY_DELAY: ${retry_delay}" >&2
        return 1
    fi

    local schema_subdir="v${version}-standalone-strict"
    local target_dir="${cache_dir}/${schema_subdir}"
    local manifest_file="${cache_dir}/${schema_subdir}.sha256"

    if verify_cached_schemas "${target_dir}" "${manifest_file}"; then
        chmod a+rx "${cache_dir}"
        echo "Using cached kubeconform schemas for Kubernetes v${version} at ${target_dir}."
        return 0
    fi

    if [[ -e "${target_dir}" || -L "${target_dir}" || -e "${manifest_file}" || -L "${manifest_file}" ]]; then
        echo "Cached kubeconform schemas for Kubernetes v${version} at ${target_dir} failed integrity check; re-fetching." >&2
    fi

    mkdir -p "${cache_dir}"
    chmod a+rx "${cache_dir}"
    staging_dir="$(mktemp -d "${cache_dir}/.fetch.XXXXXX")"

    local attempt
    local repo_dir="${staging_dir}/repo"
    local log_file="${staging_dir}/git.log"
    local staged_manifest="${staging_dir}/${schema_subdir}.sha256"

    for ((attempt = 1; attempt <= max_attempts; attempt++)); do
        rm -rf "${repo_dir}" "${log_file}" "${staged_manifest}"

        if GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 --filter=blob:none --no-checkout \
                "${repo_url}" "${repo_dir}" >"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" sparse-checkout init --cone --sparse-index >>"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" sparse-checkout set "${schema_subdir}" >>"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" checkout --quiet >>"${log_file}" 2>&1; then
            local staged_dir="${repo_dir}/${schema_subdir}"

            if [[ ! -d "${staged_dir}" || -L "${staged_dir}" ]]; then
                echo "Schema directory ${schema_subdir} was not found in ${repo_url}." >&2
                return 1
            fi

            if ! directory_entries_valid "${staged_dir}"; then
                echo "Schema directory ${schema_subdir} in ${repo_url} contains symlinks, non-regular files, or unreadable entries." >&2
                return 1
            fi

            if ! schemas_present "${staged_dir}"; then
                echo "Schema directory ${schema_subdir} in ${repo_url} is missing required core schemas." >&2
                return 1
            fi

            if ! generate_manifest "${staged_dir}" "${staged_manifest}"; then
                echo "Failed to generate SHA-256 manifest for ${schema_subdir}." >&2
                return 1
            fi

            chmod -R a+rX "${staged_dir}"
            chmod a+r "${staged_manifest}"

            # Remove any stale manifest before replacing the schema directory and
            # publish the new manifest last so an interrupted fetch never leaves
            # a valid manifest over partial schema files.
            rm -rf "${manifest_file}" "${target_dir}"
            mv "${staged_dir}" "${target_dir}"
            mv "${staged_manifest}" "${manifest_file}"

            echo "Fetched kubeconform schemas for Kubernetes v${version} to ${target_dir}."
            return 0
        fi

        echo "Attempt ${attempt}/${max_attempts} to fetch ${schema_subdir} from ${repo_url} failed:" >&2
        cat "${log_file}" >&2

        if ((attempt < max_attempts && retry_delay > 0)); then
            sleep $((retry_delay * attempt))
        fi
    done

    echo "Failed to fetch kubeconform schemas for Kubernetes v${version} after ${max_attempts} attempt(s)." >&2
    return 1
}

main "$@"
