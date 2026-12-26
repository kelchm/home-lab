#!/usr/bin/env bash
# Fixture tests for the fail-closed paths in scripts/lib/common.sh,
# scripts/bootstrap-apps.sh, scripts/synology/apply-media-acls.sh and
# scripts/talos/run-command.sh.

set -euo pipefail

ROOT="$(git rev-parse --show-toplevel)"
cd "${ROOT}"

failures=0
fail() {
    echo "FAIL: $*" >&2
    failures=$((failures + 1))
}

# --- log levels ---------------------------------------------------------
if bash -c 'source scripts/lib/common.sh; log fatal "boom"' >/dev/null 2>&1; then
    fail "log accepted the unknown level 'fatal'"
fi
if ! bash -c 'source scripts/lib/common.sh; log info "ok"' >/dev/null 2>&1; then
    fail "log rejected the level 'info'"
fi
if bash -c 'source scripts/lib/common.sh; log error "boom"' >/dev/null 2>&1; then
    fail "log error did not exit non-zero"
fi

# --- node readiness -----------------------------------------------------
nodes_json() {
    # Each argument is one node's Ready status; "none" omits the condition.
    local items=()
    for status in "$@"; do
        if [[ "${status}" == "none" ]]; then
            items+=('{"status":{"conditions":[]}}')
        else
            items+=("{\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"${status}\"}]}}")
        fi
    done
    local IFS=,
    echo "{\"items\":[${items[*]}]}"
}

# shellcheck source=scripts/bootstrap-apps.sh
source scripts/bootstrap-apps.sh

expect_ready() {
    local -r want="$1" expected="$2"
    shift 2
    local got=not-ready
    if nodes_json "$@" | node_readiness "${expected}" >/dev/null; then
        got=ready
    fi
    [[ "${got}" == "${want}" ]] || fail "node_readiness expected=${expected} nodes=[$*] was ${got}, want ${want}"
}

expect_ready not-ready 3
expect_ready not-ready 3 False False
expect_ready ready 3 False False False
expect_ready ready 3 True False True
expect_ready ready 3 True True True
expect_ready not-ready 3 True True Unknown
expect_ready not-ready 3 True True none
expect_ready ready 2 False False
if echo 'not json' | node_readiness 3 >/dev/null 2>&1; then
    fail "node_readiness accepted unparseable input"
fi

# --- ACL verification ---------------------------------------------------
fixtures="$(mktemp -d)"
trap 'rm -rf "${fixtures}"' EXIT

cat >"${fixtures}/synoacltool" <<'STUB'
#!/bin/sh
# synoacltool -get PATH: print the fixture for PATH.
cat "${ACL_FIXTURES}/$(printf '%s' "$2" | tr '/' '_')"
STUB
chmod +x "${fixtures}/synoacltool"

acl() {
    # acl PATH ARCHIVE ACE... : write a `synoacltool -get` fixture.
    local path="$1" archive="$2" index=0
    shift 2
    {
        printf 'ACL version: 1 \nArchive: %s \nOwner: [root(user)] \n--------------------- \n' "${archive}"
        for ace in "$@"; do
            printf '\t [%d] %s\n' "${index}" "${ace}"
            index=$((index + 1))
        done
    } >"${fixtures}/$(printf '%s' "${path}" | tr '/' '_')"
}

mgr="rwxp-DaARWc--"
rdr="r-x---a-R-c--"
inherited=("group:administrators:allow:${mgr}:fd-- (level:1)" "user:jellyfin:allow:${rdr}:fd-- (level:1)")

good_fixtures() {
    acl /volume1/media "is_inherit,has_ACL,is_support_ACL" \
        "group:administrators:allow:${mgr}:fd-- (level:0)" \
        "user:jellyfin:allow:${rdr}:fd-- (level:0)" \
        "group:media:allow:${rdr}:---n (level:0)" \
        "everyone::allow:${rdr}:fd-- (level:1)"
    acl /volume1/media/tv "is_inherit,has_ACL,is_support_ACL" \
        "user:sonarr:allow:${mgr}:fd-- (level:0)" "user:bazarr:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
    acl /volume1/media/movies "is_inherit,has_ACL,is_support_ACL" \
        "user:radarr:allow:${mgr}:fd-- (level:0)" "user:bazarr:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
    acl /volume1/media/music "is_inherit,has_ACL,is_support_ACL" \
        "user:lidarr:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
    acl /volume1/media/.downloads "is_inherit,has_ACL,is_support_ACL" \
        "user:jellyfin:deny:rwxpdDaARWcCo:fd-- (level:0)" "group:media:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
    acl /volume1/media/books "is_inherit,is_support_ACL" "${inherited[@]}"
    acl /volume1/media/audiobooks "is_inherit,is_support_ACL" "${inherited[@]}"
}

verify() {
    PATH="${fixtures}:${PATH}" ACL_FIXTURES="${fixtures}" APPLY_MEDIA_ACLS_SOURCE_ONLY=1 \
        sh -c '. scripts/synology/apply-media-acls.sh; verify_final_state' >/dev/null 2>&1
}

good_fixtures
verify || fail "ACL verification rejected the target state"

good_fixtures
acl /volume1/media/tv "is_inherit,has_ACL,is_support_ACL" \
    "user:sonarr:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
verify && fail "ACL verification accepted a missing local ACE"

good_fixtures
acl /volume1/media/music "is_inherit,has_ACL,is_support_ACL" \
    "user:lidarr:allow:${mgr}:fd-- (level:0)" "user:radarr:allow:${mgr}:fd-- (level:0)" "${inherited[@]}"
verify && fail "ACL verification accepted an extra local ACE"

good_fixtures
acl /volume1/media/books "is_support_ACL"
verify && fail "ACL verification accepted a child that does not inherit"

good_fixtures
acl /volume1/media/.downloads "is_inherit,has_ACL,is_support_ACL" \
    "group:media:allow:${mgr}:fd-- (level:0)" "user:jellyfin:deny:rwxpdDaARWcCo:fd-- (level:0)" "${inherited[@]}"
verify && fail "ACL verification accepted an allow entry before a deny entry"

# --- native talosctl command runner -------------------------------------
# A stub talosctl records every invocation and simulates failures.
# run-command.sh must stop at the first failing node, route worker requests
# through control-plane endpoints, fail fast on invalid inputs, and retry
# only transient talosctl failures under --retry.
mkdir -p "${fixtures}/talos/clusterconfig"
cat >"${fixtures}/talos/cluster.yaml" <<'YAML'
clusterName: kubernetes
endpoint: https://10.32.30.8:6443
nodes:
  - hostname: "node-1"
    ipAddress: "10.32.30.11"
    controlPlane: true
  - hostname: "node-2"
    ipAddress: "10.32.30.12"
    controlPlane: true
  - hostname: "worker-1"
    ipAddress: "10.32.30.14"
    controlPlane: false
YAML
printf 'cfg-1\n' >"${fixtures}/talos/clusterconfig/kubernetes-node-1.yaml"
printf 'cfg-2\n' >"${fixtures}/talos/clusterconfig/kubernetes-node-2.yaml"
printf 'cfg-w\n' >"${fixtures}/talos/clusterconfig/kubernetes-worker-1.yaml"
printf 'talosconfig\n' >"${fixtures}/talos/clusterconfig/talosconfig"

cat >"${fixtures}/talosctl" <<'STUB'
#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >>"${TALOSCTL_LOG}"
if [[ -n "${FAIL_ON_NODE:-}" && "$*" == *"--nodes=${FAIL_ON_NODE}"* ]]; then
    exit 3
fi
if [[ -n "${SUCCEED_ON_ATTEMPT:-}" ]]; then
    count="$(wc -l <"${TALOSCTL_LOG}" | tr -d ' ')"
    (( count >= SUCCEED_ON_ATTEMPT )) || exit 4
fi
STUB
chmod +x "${fixtures}/talosctl"

run_cmd() {
    : >"${fixtures}/talosctl.log"
    PATH="${fixtures}:${PATH}" TALOSCTL_LOG="${fixtures}/talosctl.log" \
        TALOSCONFIG="${fixtures}/talos/clusterconfig/talosconfig" \
        RETRY_INTERVAL=0 \
        scripts/talos/run-command.sh --talos-dir "${fixtures}/talos" --out-dir "${fixtures}/talos/clusterconfig" "$@" >/dev/null 2>&1
}

# apply --insecure targets every node directly without requiring talosconfig.
run_cmd apply --extra-flags="--insecure" || fail "run-command apply --insecure failed"
[[ "$(wc -l <"${fixtures}/talosctl.log" | tr -d ' ')" == "3" ]] || fail "run-command apply did not run for all 3 nodes"
grep -q -- 'apply-config --nodes=10.32.30.14 --endpoints=10.32.30.14 .* --insecure' "${fixtures}/talosctl.log" \
    || fail "run-command apply --insecure did not target worker directly"

# Live apply routes workers through control-plane endpoints and stops on first failure.
run_cmd apply --node worker-1 --extra-flags '--mode=auto --dry-run' || fail "run-command apply --node worker-1 failed"
grep -q -- 'apply-config --talosconfig=.* --nodes=10.32.30.14 --endpoints=10.32.30.11,10.32.30.12 .* --mode=auto --dry-run' "${fixtures}/talosctl.log" \
    || fail "run-command live worker apply did not route through control-plane endpoints"

# Empty or whitespace --node must fail closed and never target the whole cluster.
for bad_node_args in "--node=" "--node"; do
    : >"${fixtures}/talosctl.log"
    if [[ "${bad_node_args}" == "--node=" ]]; then
        run_cmd reset --node= && fail "run-command reset --node= unexpectedly succeeded"
    else
        run_cmd reset --node "" && fail "run-command reset --node '' unexpectedly succeeded"
    fi
    [[ ! -s "${fixtures}/talosctl.log" ]] || fail "run-command reset with empty --node still invoked talosctl"
done
: >"${fixtures}/talosctl.log"
run_cmd apply --node "   " && fail "run-command apply --node whitespace unexpectedly succeeded"
[[ ! -s "${fixtures}/talosctl.log" ]] || fail "run-command apply with whitespace --node still invoked talosctl"

# Cluster-wide reset must target workers before control-plane endpoints are torn down.
run_cmd reset --extra-flags="--reboot" || fail "run-command reset failed"
reset_order="$(awk '{ for (i = 1; i <= NF; i++) if ($i ~ /^--nodes=/) { sub(/^--nodes=/, "", $i); printf "%s ", $i } }' "${fixtures}/talosctl.log")"
[[ "${reset_order}" == "10.32.30.14 10.32.30.11 10.32.30.12 " ]] \
    || fail "run-command reset did not reset workers before control planes (got: ${reset_order})"

# Empty EXTRA_ARGS must work cleanly (including under macOS /bin/bash 3.2).
: >"${fixtures}/talosctl.log"
PATH="${fixtures}:${PATH}" TALOSCTL_LOG="${fixtures}/talosctl.log" \
    TALOSCONFIG="${fixtures}/talos/clusterconfig/talosconfig" \
    /bin/bash scripts/talos/run-command.sh --talos-dir "${fixtures}/talos" --out-dir "${fixtures}/talos/clusterconfig" bootstrap >/dev/null 2>&1 \
    || fail "run-command bootstrap without extra flags failed under /bin/bash"

FAIL_ON_NODE=10.32.30.12 run_cmd apply --extra-flags="--insecure" && fail "run-command hid node-2 failure"
[[ "$(wc -l <"${fixtures}/talosctl.log" | tr -d ' ')" == "2" ]] || fail "run-command continued past failed node-2"

# bootstrap, kubeconfig, upgrade-k8s target the first control-plane node.
run_cmd upgrade-k8s --extra-flags "--to 'v1.36.8' --dry-run" || fail "run-command upgrade-k8s failed"
grep -q -- 'upgrade-k8s --talosconfig=.* --nodes=10.32.30.11 --endpoints=10.32.30.11 --to v1.36.8 --dry-run' "${fixtures}/talosctl.log" \
    || fail "run-command upgrade-k8s did not parse quoted --extra-flags cleanly"

# --retry reruns transient talosctl failures until the 3rd attempt succeeds.
SUCCEED_ON_ATTEMPT=3 run_cmd --retry bootstrap || fail "run-command --retry gave up before succeeding"
[[ "$(wc -l <"${fixtures}/talosctl.log" | tr -d ' ')" == "3" ]] || fail "run-command --retry did not attempt 3 times"

# Invalid inputs must fail immediately even under --retry (never spin forever).
run_cmd --retry apply --node does-not-exist && fail "run-command --retry accepted unknown node"
rm -f "${fixtures}/talos/clusterconfig/kubernetes-node-1.yaml"
run_cmd --retry apply --node node-1 && fail "run-command --retry accepted missing rendered config"
run_cmd --retry apply --extra-flags "'unterminated" && fail "run-command accepted unterminated quote in --extra-flags"

# Every Taskfile must go through the runner rather than pipe into bash.
if grep -nE '\|[[:space:]]*bash([^[:alnum:]_-]|$)' Taskfile.yaml .taskfiles/*/Taskfile.yaml; then
    fail "a Taskfile pipes generated commands into bash; use scripts/talos/run-command.sh"
fi

if ((failures > 0)); then
    echo "bootstrap script tests failed: ${failures}" >&2
    exit 1
fi
echo "bootstrap script tests OK"
