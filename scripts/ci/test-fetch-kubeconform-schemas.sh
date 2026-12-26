#!/usr/bin/env bash
# Offline tests for scripts/ci/fetch-kubeconform-schemas.sh using a local bare
# git repository configured for partial clones.

set -o errexit
set -o nounset
set -o pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly SCRIPT="${ROOT_DIR}/scripts/ci/fetch-kubeconform-schemas.sh"

tmp_dir=""

function cleanup() {
    if [[ -n "${tmp_dir}" ]]; then
        rm -rf "${tmp_dir}"
    fi
}

trap cleanup EXIT

function fail() {
    echo "FAIL: $*" >&2
    exit 1
}

function build_fixture_repo() {
    local work_dir="${tmp_dir}/work"
    local bare_dir="${tmp_dir}/schemas.git"

    git init --quiet --bare -b master "${bare_dir}"
    git -C "${bare_dir}" config uploadpack.allowFilter true

    git init --quiet "${work_dir}"
    git -C "${work_dir}" config user.email "ci-test@example.invalid"
    git -C "${work_dir}" config user.name "CI Test"

    mkdir -p "${work_dir}/v1.36.0-standalone-strict" "${work_dir}/v1.35.0-standalone-strict"
    echo '{"type":"object"}' > "${work_dir}/v1.36.0-standalone-strict/namespace-v1.json"
    echo '{"type":"object"}' > "${work_dir}/v1.36.0-standalone-strict/deployment-apps-v1.json"
    echo '{"type":"object"}' > "${work_dir}/v1.35.0-standalone-strict/namespace-v1.json"

    git -C "${work_dir}" add .
    git -C "${work_dir}" commit --quiet -m "fixture schemas"
    git -C "${work_dir}" remote add origin "${bare_dir}"
    git -C "${work_dir}" push --quiet origin HEAD:master

    echo "file://${bare_dir}"
}

function main() {
    tmp_dir="$(mktemp -d)"
    local repo_url
    repo_url="$(build_fixture_repo)"
    local cache_dir="${tmp_dir}/cache"

    # 1. Cold fetch populates only the requested version and leaves no .git or staging dir.
    KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=2 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${cache_dir}"

    [[ -f "${cache_dir}/v1.36.0-standalone-strict/namespace-v1.json" ]] || fail "missing namespace-v1.json"
    [[ -f "${cache_dir}/v1.36.0-standalone-strict/deployment-apps-v1.json" ]] || fail "missing deployment-apps-v1.json"
    [[ ! -e "${cache_dir}/v1.35.0-standalone-strict" ]] || fail "unexpected sibling version checked out"
    [[ ! -e "${cache_dir}/.git" ]] || fail "unexpected .git in cache dir"
    if compgen -G "${cache_dir}/.fetch.*" >/dev/null; then
        fail "staging directory left behind"
    fi

    # 2. Warm cache hit succeeds without touching the remote repository.
    KUBECONFORM_SCHEMA_REPO="file://${tmp_dir}/does-not-exist.git" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${cache_dir}"

    # 3. Leading 'v' prefix is accepted and hits the same cache.
    KUBECONFORM_SCHEMA_REPO="file://${tmp_dir}/does-not-exist.git" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" v1.36.0 "${cache_dir}"

    # 4. Partial/empty cached directory is treated as a miss and repaired.
    local repair_cache="${tmp_dir}/repair-cache"
    mkdir -p "${repair_cache}/v1.36.0-standalone-strict"
    KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${repair_cache}"
    [[ -f "${repair_cache}/v1.36.0-standalone-strict/deployment-apps-v1.json" ]] || fail "incomplete cache was not repaired"

    # 5. Missing version in repository fails cleanly without creating target dir.
    if KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.99.0 "${cache_dir}" 2>/dev/null; then
        fail "expected failure for missing schema version"
    fi
    [[ ! -e "${cache_dir}/v1.99.0-standalone-strict" ]] || fail "missing version created target dir"

    # 6. Invalid version format is rejected.
    if "${SCRIPT}" "../1.36.0" "${cache_dir}" 2>/dev/null; then
        fail "expected failure for invalid version string"
    fi

    # 7. Unreachable repository fails cleanly after exhausting attempts.
    local fail_cache="${tmp_dir}/fail-cache"
    if KUBECONFORM_SCHEMA_REPO="file://${tmp_dir}/does-not-exist.git" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=2 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${fail_cache}" 2>/dev/null; then
        fail "expected failure for unreachable repository"
    fi
    [[ ! -e "${fail_cache}/v1.36.0-standalone-strict" ]] || fail "unreachable repo created target dir"

    echo "All fetch-kubeconform-schemas tests passed."
}

main "$@"
