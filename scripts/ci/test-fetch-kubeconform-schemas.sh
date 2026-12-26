#!/usr/bin/env bash
# Offline tests for scripts/ci/fetch-kubeconform-schemas.sh using local bare
# git repositories configured for partial clones.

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
    local name="$1"
    local add_symlink="${2:-false}"
    local work_dir="${tmp_dir}/work-${name}"
    local bare_dir="${tmp_dir}/${name}.git"

    git init --quiet --bare -b master "${bare_dir}"
    git -C "${bare_dir}" config uploadpack.allowFilter true

    git init --quiet "${work_dir}"
    git -C "${work_dir}" config user.email "ci-test@example.invalid"
    git -C "${work_dir}" config user.name "CI Test"

    mkdir -p "${work_dir}/v1.36.0-standalone-strict" "${work_dir}/v1.35.0-standalone-strict"
    echo '{"type":"object","title":"Namespace"}' > "${work_dir}/v1.36.0-standalone-strict/namespace-v1.json"
    echo '{"type":"object","title":"Deployment"}' > "${work_dir}/v1.36.0-standalone-strict/deployment-apps-v1.json"
    echo '{"type":"object","title":"ConfigMap"}' > "${work_dir}/v1.36.0-standalone-strict/configmap-v1.json"
    echo '{"type":"object","title":"Namespace"}' > "${work_dir}/v1.35.0-standalone-strict/namespace-v1.json"

    if [[ "${add_symlink}" == "true" ]]; then
        ln -s namespace-v1.json "${work_dir}/v1.36.0-standalone-strict/link-v1.json"
    fi

    git -C "${work_dir}" add .
    git -C "${work_dir}" commit --quiet -m "fixture schemas"
    git -C "${work_dir}" remote add origin "${bare_dir}"
    git -C "${work_dir}" push --quiet origin HEAD:master

    echo "file://${bare_dir}"
}

function expect_repair() {
    local label="$1"
    local repo_url="$2"
    local cache_dir="$3"
    local stderr_log="${tmp_dir}/repair.stderr"

    KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${cache_dir}" 2>"${stderr_log}"

    grep -Fq "failed integrity check; re-fetching" "${stderr_log}" \
        || fail "${label}: expected integrity repair message on stderr"
    [[ -f "${cache_dir}/v1.36.0-standalone-strict/configmap-v1.json" && ! -L "${cache_dir}/v1.36.0-standalone-strict/configmap-v1.json" ]] \
        || fail "${label}: configmap-v1.json was not restored as a regular file"
    grep -Fq '"title":"ConfigMap"' "${cache_dir}/v1.36.0-standalone-strict/configmap-v1.json" \
        || fail "${label}: configmap-v1.json content was not restored"
    [[ -f "${cache_dir}/v1.36.0-standalone-strict.sha256" && ! -L "${cache_dir}/v1.36.0-standalone-strict.sha256" ]] \
        || fail "${label}: manifest file missing after repair"
}

function main() {
    tmp_dir="$(mktemp -d)"
    local repo_url
    repo_url="$(build_fixture_repo schemas false)"
    local symlink_repo_url
    symlink_repo_url="$(build_fixture_repo schemas-symlink true)"
    local cache_dir="${tmp_dir}/cache"
    local target_dir="${cache_dir}/v1.36.0-standalone-strict"
    local manifest_file="${cache_dir}/v1.36.0-standalone-strict.sha256"

    # 1. Cold fetch populates only the requested version + manifest and leaves no .git or staging dir.
    KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=2 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${cache_dir}"

    [[ -f "${target_dir}/namespace-v1.json" ]] || fail "missing namespace-v1.json"
    [[ -f "${target_dir}/deployment-apps-v1.json" ]] || fail "missing deployment-apps-v1.json"
    [[ -f "${target_dir}/configmap-v1.json" ]] || fail "missing configmap-v1.json"
    [[ -f "${manifest_file}" && -s "${manifest_file}" ]] || fail "missing manifest file"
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

    # 4. Missing non-sentinel schema file triggers re-fetch/repair.
    rm "${target_dir}/configmap-v1.json"
    expect_repair "missing non-sentinel file" "${repo_url}" "${cache_dir}"

    # 5. Corrupted schema file content triggers re-fetch/repair.
    echo '{"corrupted":true}' > "${target_dir}/configmap-v1.json"
    expect_repair "corrupted schema file" "${repo_url}" "${cache_dir}"

    # 6. Unexpected extra file in schema directory triggers re-fetch/repair.
    echo '{"extra":true}' > "${target_dir}/unexpected.json"
    expect_repair "unexpected extra file" "${repo_url}" "${cache_dir}"
    [[ ! -e "${target_dir}/unexpected.json" ]] || fail "unexpected extra file survived repair"

    # 7. Missing manifest triggers re-fetch/repair.
    rm "${manifest_file}"
    expect_repair "missing manifest" "${repo_url}" "${cache_dir}"

    # 8. Tampered manifest triggers re-fetch/repair.
    sed 's/^[0-9a-f]/0/' "${manifest_file}" > "${tmp_dir}/tampered.sha256"
    if cmp -s "${manifest_file}" "${tmp_dir}/tampered.sha256"; then
        sed 's/^[0-9a-f]/1/' "${manifest_file}" > "${tmp_dir}/tampered.sha256"
    fi
    mv "${tmp_dir}/tampered.sha256" "${manifest_file}"
    expect_repair "tampered manifest" "${repo_url}" "${cache_dir}"

    # 9. Symlink inside cached schema directory triggers rejection/re-fetch.
    ln -s namespace-v1.json "${target_dir}/extra-link.json"
    expect_repair "extra symlink in cache" "${repo_url}" "${cache_dir}"
    [[ ! -L "${target_dir}/extra-link.json" ]] || fail "symlink survived repair"

    # 10. Replacing a schema file with a symlink to identical content still triggers repair.
    cp "${target_dir}/configmap-v1.json" "${tmp_dir}/external-configmap.json"
    rm "${target_dir}/configmap-v1.json"
    ln -s "${tmp_dir}/external-configmap.json" "${target_dir}/configmap-v1.json"
    expect_repair "symlinked schema file" "${repo_url}" "${cache_dir}"

    # 11. Symlinked target directory itself triggers rejection/re-fetch.
    local alt_dir="${tmp_dir}/alt-schemas"
    mv "${target_dir}" "${alt_dir}"
    ln -s "${alt_dir}" "${target_dir}"
    expect_repair "symlinked target directory" "${repo_url}" "${cache_dir}"
    [[ -d "${target_dir}" && ! -L "${target_dir}" ]] || fail "symlinked target_dir survived repair"

    # 12. Upstream repository containing symlinks is rejected without publishing partial cache.
    local symlink_cache="${tmp_dir}/symlink-cache"
    if KUBECONFORM_SCHEMA_REPO="${symlink_repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${symlink_cache}" 2>/dev/null; then
        fail "expected failure when upstream schema directory contains symlinks"
    fi
    [[ ! -e "${symlink_cache}/v1.36.0-standalone-strict" ]] || fail "symlink repo published target dir"
    [[ ! -e "${symlink_cache}/v1.36.0-standalone-strict.sha256" ]] || fail "symlink repo published manifest"

    # 13. Missing version in repository fails cleanly without creating target dir or manifest.
    if KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.99.0 "${cache_dir}" 2>/dev/null; then
        fail "expected failure for missing schema version"
    fi
    [[ ! -e "${cache_dir}/v1.99.0-standalone-strict" ]] || fail "missing version created target dir"
    [[ ! -e "${cache_dir}/v1.99.0-standalone-strict.sha256" ]] || fail "missing version created manifest"

    # 14. Invalid version format is rejected.
    if "${SCRIPT}" "../1.36.0" "${cache_dir}" 2>/dev/null; then
        fail "expected failure for invalid version string"
    fi

    # 15. Leading zeros in retry delay (octal trap like 08) are rejected.
    if KUBECONFORM_SCHEMA_RETRY_DELAY=08 "${SCRIPT}" 1.36.0 "${cache_dir}" 2>/dev/null; then
        fail "expected failure for leading-zero KUBECONFORM_SCHEMA_RETRY_DELAY=08"
    fi

    # 16. Unreachable repository fails cleanly after exhausting attempts.
    local fail_cache="${tmp_dir}/fail-cache"
    if KUBECONFORM_SCHEMA_REPO="file://${tmp_dir}/does-not-exist.git" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=2 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${fail_cache}" 2>/dev/null; then
        fail "expected failure for unreachable repository"
    fi
    [[ ! -e "${fail_cache}/v1.36.0-standalone-strict" ]] || fail "unreachable repo created target dir"
    [[ ! -e "${fail_cache}/v1.36.0-standalone-strict.sha256" ]] || fail "unreachable repo created manifest"

    # 17. Failing checksum command that emits partial output must not publish a partial manifest.
    local stub_bin="${tmp_dir}/stub-bin"
    local stub_cache="${tmp_dir}/stub-cache"
    mkdir -p "${stub_bin}"
    cat > "${stub_bin}/sha256sum" <<'EOF'
#!/usr/bin/env bash
echo "0000000000000000000000000000000000000000000000000000000000000000  ./namespace-v1.json"
exit 1
EOF
    chmod +x "${stub_bin}/sha256sum"
    if PATH="${stub_bin}:${PATH}" \
        KUBECONFORM_SCHEMA_REPO="${repo_url}" \
        KUBECONFORM_SCHEMA_FETCH_ATTEMPTS=1 \
        KUBECONFORM_SCHEMA_RETRY_DELAY=0 \
        "${SCRIPT}" 1.36.0 "${stub_cache}" 2>/dev/null; then
        fail "expected failure when checksum tool exits non-zero after partial output"
    fi
    [[ ! -e "${stub_cache}/v1.36.0-standalone-strict" ]] || fail "partial checksum failure published target dir"
    [[ ! -e "${stub_cache}/v1.36.0-standalone-strict.sha256" ]] || fail "partial checksum failure published manifest"

    # 18. Unreadable extra file in warm cache triggers integrity repair instead of silent pass.
    if [[ "$(id -u)" -ne 0 ]]; then
        echo '{"extra":true}' > "${target_dir}/unreadable.json"
        chmod 000 "${target_dir}/unreadable.json"
        expect_repair "unreadable extra file in cache" "${repo_url}" "${cache_dir}"
        [[ ! -e "${target_dir}/unreadable.json" ]] || fail "unreadable extra file survived repair"
    fi

    echo "All fetch-kubeconform-schemas tests passed."
}

main "$@"
