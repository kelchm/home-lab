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

function cleanup() {
    if [[ -n "${staging_dir}" ]]; then
        rm -rf "${staging_dir}"
    fi
}

trap cleanup EXIT

function usage() {
    echo "Usage: $0 <kubernetes-version> <cache-dir>" >&2
}

function schemas_present() {
    local dir="$1"
    [[ -f "${dir}/namespace-v1.json" && -f "${dir}/deployment-apps-v1.json" ]]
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

    if [[ ! "${retry_delay}" =~ ^[0-9]+$ ]]; then
        echo "Invalid KUBECONFORM_SCHEMA_RETRY_DELAY: ${retry_delay}" >&2
        return 1
    fi

    local schema_subdir="v${version}-standalone-strict"
    local target_dir="${cache_dir}/${schema_subdir}"

    if schemas_present "${target_dir}"; then
        chmod a+rx "${cache_dir}"
        echo "Using cached kubeconform schemas for Kubernetes v${version} at ${target_dir}."
        return 0
    fi

    mkdir -p "${cache_dir}"
    chmod a+rx "${cache_dir}"
    staging_dir="$(mktemp -d "${cache_dir}/.fetch.XXXXXX")"

    local attempt
    local repo_dir="${staging_dir}/repo"
    local log_file="${staging_dir}/git.log"

    for ((attempt = 1; attempt <= max_attempts; attempt++)); do
        rm -rf "${repo_dir}" "${log_file}"

        if GIT_TERMINAL_PROMPT=0 git clone --quiet --depth 1 --filter=blob:none --no-checkout \
                "${repo_url}" "${repo_dir}" >"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" sparse-checkout init --cone --sparse-index >>"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" sparse-checkout set "${schema_subdir}" >>"${log_file}" 2>&1 \
            && GIT_TERMINAL_PROMPT=0 git -C "${repo_dir}" checkout --quiet >>"${log_file}" 2>&1; then
            if ! schemas_present "${repo_dir}/${schema_subdir}"; then
                echo "Schema directory ${schema_subdir} was not found or is incomplete in ${repo_url}." >&2
                return 1
            fi

            chmod -R a+rX "${repo_dir}/${schema_subdir}"
            rm -rf "${target_dir}"
            mv "${repo_dir}/${schema_subdir}" "${target_dir}"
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
