#!/usr/bin/env bash
# Exercise the instance-manager and policy-enforcement gates against captured
# shapes, without credentials, a cluster, or network access.
set -Eeuo pipefail

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly TEST_DIR="$(mktemp -d)"
trap 'rm -rf "$TEST_DIR"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# --- instance-manager gate ----------------------------------------------------
# Shape captured from a live instance-manager pod on 2026-11-07.
cat > "$TEST_DIR/im.json" <<'JSON'
{
  "metadata": {
    "name": "instance-manager-test",
    "annotations": {
      "k8s.v1.cni.cncf.io/network-status": "[{\"name\":\"cilium\",\"interface\":\"eth0\",\"ips\":[\"10.42.0.79\"],\"default\":true,\"dns\":{}},{\"name\":\"longhorn-system/storage-network\",\"interface\":\"lhnet1\",\"ips\":[\"10.32.25.129\"],\"dns\":{}}]"
    }
  },
  "spec": {"nodeName": "k8s-prod-1"},
  "status": {
    "phase": "Running",
    "podIP": "10.42.0.79",
    "containerStatuses": [{"ready": true}]
  }
}
JSON

im_problems() {
    jq -c -L "$SCRIPT_DIR" "include \"instance-manager\"; $1 | instance_manager_problems" "$TEST_DIR/im.json"
}
expect_im() {
    local got
    got="$(im_problems "$1")"
    [[ "$got" == *"$2"* ]] || fail "instance-manager case '$1': expected '$2', got $got"
}

[[ "$(im_problems .)" == '[]' ]] || fail "healthy instance-manager reported $(im_problems .)"
# The pod was recreated (new IP) but kept its predecessor's annotation.
expect_im '.status.podIP = "10.42.0.200"' 'network-status is not for this pod'
expect_im '.status.podIP = null' 'network-status is not for this pod'
expect_im '.metadata.annotations["k8s.v1.cni.cncf.io/network-status"] |= (fromjson | map(del(.default)) | tojson)' 'network-status is not for this pod'
expect_im '.metadata.annotations["k8s.v1.cni.cncf.io/network-status"] |= (fromjson | map(select(.default)) | tojson)' 'no storage-network on lhnet1'
expect_im '.metadata.annotations = {}' 'no storage-network on lhnet1'
expect_im '.metadata.annotations["k8s.v1.cni.cncf.io/network-status"] = "not json"' 'no storage-network on lhnet1'
expect_im '.status.containerStatuses[0].ready = false' 'not Ready'
expect_im '.status.phase = "Pending"' 'phase Pending'
echo 'ok: instance-manager gate rejects a network-status written for another pod IP'

# --- policy-enforcement matcher -----------------------------------------------
# Entries follow `cilium-dbg policy get -o json` on v1.20.4: one per direction,
# with the policy list serialized as a string.
entry() { # <ingress> <default-deny> <node> <name> <subject-json>
    jq -nc --argjson ingress "$1" --argjson deny "$2" --argjson node "$3" --arg name "$4" --argjson subject "$5" '{
      Subject: $subject, Ingress: $ingress, DefaultDeny: $deny, Node: $node,
      Labels: [{key: "io.cilium.k8s.policy.name", value: $name, source: "k8s"},
               {key: "io.cilium.k8s.policy.namespace", value: "media", source: "k8s"}]}'
}
{
    entry true true false app-in '{"matchLabels":{"any:app":"app","k8s:io.kubernetes.pod.namespace":"media"}}'
    entry false true false app-out '{"matchLabels":{"any:app":"app","k8s:io.kubernetes.pod.namespace":"media"}}'
    entry true true false expr '{"matchExpressions":[{"key":"any:tier","operator":"In","values":["db","cache"]},{"key":"k8s:skip","operator":"DoesNotExist"},{"key":"any:zone","operator":"NotIn","values":["x"]},{"key":"any:team","operator":"Exists"}]}'
    entry true true false wrong-source '{"matchLabels":{"reserved:app":"other"}}'
    entry true false false no-default-deny '{"matchLabels":{"any:app":"allow-only"}}'
    entry true true true host '{"matchLabels":{"any:app":"hostish"}}'
} | jq -sc '{revision: 7, policy: tojson}' > "$TEST_DIR/policy.json"

endpoint() { # <ip> <state> <revision> <enabled> <labels...>
    local ip="$1" state="$2" revision="$3" enabled="$4"
    shift 4
    jq -nc --arg ip "$ip" --arg state "$state" --argjson rev "$revision" --arg enabled "$enabled" '{
      status: {state: $state, identity: {id: 1, labels: $ARGS.positional},
               networking: {addressing: [{ipv4: $ip}]},
               policy: {realized: {"policy-enabled": $enabled, "policy-revision": $rev}}}}' --args "$@"
}
ns=k8s:io.kubernetes.pod.namespace=media
{
    endpoint 10.0.0.1 ready 7 none k8s:app=app "$ns"            # the #1348 failure
    endpoint 10.0.0.2 ready 7 both k8s:app=app "$ns"            # enforcing
    endpoint 10.0.0.3 ready 7 ingress k8s:app=app "$ns"         # egress rule not realized
    endpoint 10.0.0.4 ready 6 none k8s:app=app "$ns"            # behind the agent's revision
    endpoint 10.0.0.5 regenerating 7 none k8s:app=app "$ns"     # mid-regeneration
    endpoint 10.0.0.6 ready 7 none k8s:tier=db k8s:team=a "$ns" # matched by expressions
    endpoint 10.0.0.7 ready 7 none k8s:tier=db k8s:team=a k8s:skip=1 "$ns"
    endpoint 10.0.0.8 ready 7 none k8s:tier=db k8s:team=a k8s:zone=x "$ns"
    endpoint 10.0.0.9 ready 7 none k8s:app=other "$ns"          # selector names another source
    endpoint 10.0.0.10 ready 7 none k8s:app=allow-only "$ns"    # no default deny: enforces nothing by design
    endpoint 10.0.0.11 ready 7 none k8s:app=hostish "$ns"       # host policy entry
    endpoint 10.0.0.12 ready 7 none reserved:health             # not a pod endpoint
} | jq -sc . > "$TEST_DIR/endpoints.json"

jq -c --slurpfile agent "$TEST_DIR/policy.json" -f "$SCRIPT_DIR/policy-enforcement.jq" "$TEST_DIR/endpoints.json" \
    | jq -r '[.ip, .status, .expected] | join(" ")' > "$TEST_DIR/got"
cat > "$TEST_DIR/want" <<'EOF'
10.0.0.1 fail ingress+egress
10.0.0.2 ok ingress+egress
10.0.0.3 fail ingress+egress
10.0.0.4 pending ingress+egress
10.0.0.5 pending ingress+egress
10.0.0.6 fail ingress
EOF
diff -u "$TEST_DIR/want" "$TEST_DIR/got" || fail 'policy-enforcement matcher output differs'
echo 'ok: matcher flags selected endpoints that do not enforce, and skips unselected, host and allow-only cases'

# --- cluster-facing wrappers -------------------------------------------------
# One stub kubectl serves both wrappers from files in $GATE_TEST_DIR, so each
# case swaps files rather than code.
mkdir "$TEST_DIR/bin" "$TEST_DIR/state"
cat > "$TEST_DIR/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ "$1" == --kubeconfig ]] && shift 2
d="$GATE_TEST_DIR/state"
args="$*"
case "$args" in
    'get nodes -o json') cat "$d/nodes.json" ;;
    *'get pods -l k8s-app=cilium -o json') cat "$d/agents.json" ;;
    *' exec '*' -- cilium-dbg policy get -o json')
        agent="${args#*exec }"; [[ ! -e "$d/unreadable-${agent%% *}" ]] || { echo 'error: agent unreachable' >&2; exit 1; }
        cat "$GATE_TEST_DIR/policy.json" ;;
    *' exec '*' -- cilium-dbg endpoint list -o json')
        agent="${args#*exec }"; cat "$d/ep-${agent%% *}.json" ;;
    *'get pods -A --field-selector spec.nodeName='*)
        node="${args#*spec.nodeName=}"; cat "$d/pods-${node%% *}.json" ;;
    *' exec '*' -- ip -o -4 addr show dev lhnet1')
        pod="${args#*exec }"; cat "$d/lhnet1-${pod%% *}" 2>/dev/null || { echo 'Device "lhnet1" does not exist.' >&2; exit 1; } ;;
    *) echo "unexpected kubectl call: $args" >&2; exit 1 ;;
esac
STUB
chmod +x "$TEST_DIR/bin/kubectl"
printf 'fixture\n' > "$TEST_DIR/kubeconfig"
with_stub() {
    local rc=0
    GATE_TEST_DIR="$TEST_DIR" KUBECONFIG="$TEST_DIR/kubeconfig" POLICY_BASELINE_DIR="$TEST_DIR/baseline" \
        PATH="$TEST_DIR/bin:$PATH" "$@" > "$TEST_DIR/out" 2>&1 || rc=$?
    ! grep -q 'unexpected kubectl call' "$TEST_DIR/out" || { cat "$TEST_DIR/out" >&2; fail "$* made an unexpected kubectl call"; }
    return "$rc"
}
expect_out() { grep -qF -- "$1" "$TEST_DIR/out" || { cat "$TEST_DIR/out" >&2; fail "expected output: $1"; }; }

# instance-manager: the annotation passes, so the pod's own lhnet1 decides.
jq '{items: [.]}' "$TEST_DIR/im.json" > "$TEST_DIR/ims.json"
im_rows() { with_stub "$SCRIPT_DIR/failing-instance-managers.sh" < "$TEST_DIR/ims.json" || fail 'failing-instance-managers.sh exited non-zero'; }
printf '5: lhnet1    inet 10.32.25.129/28 brd 10.32.25.143 scope global lhnet1\n' > "$TEST_DIR/state/lhnet1-instance-manager-test"
im_rows
[[ ! -s "$TEST_DIR/out" ]] || fail "instance-manager with its lhnet1 address reported: $(cat "$TEST_DIR/out")"
printf '5: lhnet1    inet 10.32.25.133/28 brd 10.32.25.143 scope global lhnet1\n' > "$TEST_DIR/state/lhnet1-instance-manager-test"
im_rows
expect_out 'does not carry the annotated 10.32.25.129'
rm "$TEST_DIR/state/lhnet1-instance-manager-test"
im_rows
expect_out 'lhnet1 not present'
echo 'ok: instance-manager gate confirms lhnet1 inside the pod, even when the pod IP is reused'

# policy enforcement: k8s-prod-1 enforces; k8s-prod-2 holds one known stale
# endpoint (identity 1, like every fixture endpoint).
agents() { jq -n '{items: [$ARGS.positional[] | split("=") | {metadata: {name: .[1]}, spec: {nodeName: .[0]}, status: {phase: "Running"}}]}' --args "$@" > "$TEST_DIR/state/agents.json"; }
nodes() { jq -n '{items: [$ARGS.positional[] | {metadata: {name: .}}]}' --args "$@" > "$TEST_DIR/state/nodes.json"; }
endpoints() { jq -c "[.[] | select(.status.networking.addressing[0].ipv4 | IN($2))]" "$TEST_DIR/endpoints.json" > "$TEST_DIR/state/ep-$1.json"; }
printf '%s' '{"items":[{"metadata":{"namespace":"media","name":"app-good"},"status":{"podIP":"10.0.0.2"}}]}' > "$TEST_DIR/state/pods-k8s-prod-1.json"
printf '%s' '{"items":[{"metadata":{"namespace":"media","name":"app-stale"},"status":{"podIP":"10.0.0.1"}},{"metadata":{"namespace":"media","name":"app-moved"},"status":{"podIP":"10.0.0.9"}}]}' > "$TEST_DIR/state/pods-k8s-prod-2.json"
nodes k8s-prod-1 k8s-prod-2
agents k8s-prod-1=cilium-a k8s-prod-2=cilium-b
endpoints cilium-a '"10.0.0.2"'
endpoints cilium-b '"10.0.0.1"'
gate() { with_stub "$SCRIPT_DIR/policy-enforcement.sh" "$@"; }

! gate || fail 'the cluster-wide check passed with a stale endpoint'
expect_out '  - k8s-prod-2: media/app-stale fail'
! gate k8s-prod-1 || fail 'a node check without a recorded count ignored other nodes'
expect_out 'No count was recorded before rolling k8s-prod-1'
gate --record k8s-prod-1 || { cat "$TEST_DIR/out" >&2; fail 'recording failed'; }
gate k8s-prod-1 || { cat "$TEST_DIR/out" >&2; fail 'the known stale endpoint on another node gated the rolled node'; }
expect_out 'FAIL  media/app-stale'
expect_out 'POLICY ENFORCEMENT PASSED for k8s-prod-1'
# A pod drained off k8s-prod-1 lands on k8s-prod-2 and reuses the stale identity.
jq -c '. + [.[0] | .status.networking.addressing[0].ipv4 = "10.0.0.9"]' "$TEST_DIR/state/ep-cilium-b.json" > "$TEST_DIR/state/ep-new.json"
mv "$TEST_DIR/state/ep-new.json" "$TEST_DIR/state/ep-cilium-b.json"
! gate k8s-prod-1 || fail 'a newly unenforced endpoint on another node passed'
expect_out '  - k8s-prod-2: media/app-moved fail'
endpoints cilium-b '"10.0.0.1"'
endpoints cilium-a '"10.0.0.1", "10.0.0.2"'
! gate k8s-prod-1 || fail 'an unenforced endpoint on the rolled node passed'
expect_out '  - k8s-prod-1: 10.0.0.1 fail'
endpoints cilium-a '"10.0.0.2"'
agents k8s-prod-1=cilium-a
! gate || fail 'the cluster-wide check passed without an agent on every node'
expect_out 'no Running cilium agent on k8s-prod-2'
! gate k8s-prod-1 || fail 'the node check passed without an agent on every node'
expect_out 'no Running cilium agent on k8s-prod-2'
agents
! gate || fail 'the cluster-wide check passed with no agents'
expect_out 'no Running cilium agent on k8s-prod-1'
agents k8s-prod-1=cilium-a k8s-prod-2=cilium-b
! gate 10.32.30.13 || fail 'a node that is not in the cluster passed'
expect_out 'node k8s-prod-3 not found'
# A stale endpoint on the rolled node is recreated on a node whose agent holds
# the same stale identity; the cluster-wide count would not change.
endpoints cilium-a '"10.0.0.1", "10.0.0.2"'
endpoints cilium-b '"10.0.0.2"'
gate --record k8s-prod-1 || { cat "$TEST_DIR/out" >&2; fail 'recording failed'; }
expect_out 'Recorded 0 unenforced endpoint(s) on the other nodes'
endpoints cilium-a '"10.0.0.2"'
jq -c '[.[] | select(.status.networking.addressing[0].ipv4 == "10.0.0.2")]
  + [.[] | select(.status.networking.addressing[0].ipv4 == "10.0.0.1") | .status.networking.addressing[0].ipv4 = "10.0.0.9"]' \
    "$TEST_DIR/endpoints.json" > "$TEST_DIR/state/ep-cilium-b.json"
! gate k8s-prod-1 || fail 'a stale endpoint moved off the rolled node passed'
expect_out '  - k8s-prod-2: media/app-moved fail'
# A pending endpoint could settle into a failure the count would then excuse.
endpoints cilium-b '"10.0.0.2", "10.0.0.4"'
! gate --record k8s-prod-1 || fail 'a count was recorded while an endpoint was pending'
expect_out 'still regenerating'
# Counts are per identity: a new failure in one identity is not excused by
# another identity's recorded failures, even when the total is unchanged.
stale() { jq -c "[.[] | select(.status.networking.addressing[0].ipv4 == \"10.0.0.1\")][0] | .status.networking.addressing[0].ipv4 = \"$1\" | .status.identity.id = $2" "$TEST_DIR/endpoints.json"; }
{ stale 10.0.0.1 1; stale 10.0.0.9 1; } | jq -sc . > "$TEST_DIR/state/ep-cilium-b.json"
gate --record k8s-prod-1 || { cat "$TEST_DIR/out" >&2; fail 'recording failed'; }
expect_out 'Recorded 2 unenforced endpoint(s) on the other nodes'
{ stale 10.0.0.1 1; stale 10.0.0.9 2; } | jq -sc . > "$TEST_DIR/state/ep-cilium-b.json"
! gate k8s-prod-1 || fail 'a new identity failure passed because the total was unchanged'
expect_out '  - k8s-prod-2: media/app-moved fail (identity 2'
! grep -q '^  - k8s-prod-2: media/app-stale' "$TEST_DIR/out" || fail 'a recorded failure gated'
# An agent whose state cannot be read has not been checked.
touch "$TEST_DIR/state/unreadable-cilium-a"
! gate || fail 'an unreadable agent passed'
expect_out 'could not read policy state from cilium-a on k8s-prod-1'
rm "$TEST_DIR/state/unreadable-cilium-a"
# An agent with no policy entries has not been checked either.
jq -c '.policy = "[]"' "$TEST_DIR/policy.json" > "$TEST_DIR/policy-empty.json"
cp "$TEST_DIR/policy.json" "$TEST_DIR/policy-full.json"
cp "$TEST_DIR/policy-empty.json" "$TEST_DIR/policy.json"
! gate || fail 'an empty policy list passed'
expect_out 'unexpected or empty policy state from cilium-a on k8s-prod-1'
cp "$TEST_DIR/policy-full.json" "$TEST_DIR/policy.json"
# An agent that answers with nothing has not been checked.
printf '[]' > "$TEST_DIR/state/ep-cilium-b.json"
! gate || fail 'an empty endpoint list passed'
expect_out 'unexpected or empty policy state from cilium-b on k8s-prod-2'
echo 'ok: rolled node and new failures gate; the recorded known set does not; every node needs a readable agent'

# Worker nodes and non-trivial YAML layouts resolve cleanly via nodes.sh (yq).
cat > "$TEST_DIR/talconfig-with-worker.yaml" <<'YAML'
nodes: # trailing comment
  - ipAddress: "10.32.30.11"
    hostname: "k8s-prod-1"
    controlPlane: true
    patches:
      - |
        # nested keys inside an inline patch must not overwrite the node row
        ipAddress: "10.99.99.99"
        controlPlane: false
  - hostname: "spark-1"
    ipAddress: "10.32.30.14"
YAML
nodes k8s-prod-1 spark-1
agents k8s-prod-1=cilium-a spark-1=cilium-s1
endpoints cilium-a '"10.0.0.2"'
endpoints cilium-s1 '"10.0.0.2"'
printf '%s' '{"items":[{"metadata":{"namespace":"ai","name":"tensorfold-0"},"status":{"podIP":"10.0.0.2"}}]}' > "$TEST_DIR/state/pods-spark-1.json"
TALOS_CONFIG_FILE="$TEST_DIR/talconfig-with-worker.yaml" gate --record 10.32.30.14 || { cat "$TEST_DIR/out" >&2; fail 'worker recording failed'; }
TALOS_CONFIG_FILE="$TEST_DIR/talconfig-with-worker.yaml" gate spark-1 || { cat "$TEST_DIR/out" >&2; fail 'worker gate failed'; }
expect_out 'POLICY ENFORCEMENT PASSED for spark-1'
# Verify controlPlane and reordered/nested-patch fields directly via list_cluster_nodes.
# shellcheck source=nodes.sh
source "$SCRIPT_DIR/nodes.sh"
got_nodes="$(TALOS_CONFIG_FILE="$TEST_DIR/talconfig-with-worker.yaml" list_cluster_nodes "$TEST_DIR")"
printf 'k8s-prod-1\t10.32.30.11\ttrue\nspark-1\t10.32.30.14\tfalse\n' > "$TEST_DIR/want-nodes"
diff -u "$TEST_DIR/want-nodes" <(printf '%s\n' "$got_nodes") || fail 'list_cluster_nodes output differs'
printf 'nodes: []\n' > "$TEST_DIR/talconfig-empty.yaml"
! TALOS_CONFIG_FILE="$TEST_DIR/talconfig-empty.yaml" list_cluster_nodes "$TEST_DIR" >/dev/null 2>&1 \
    || fail 'list_cluster_nodes accepted an empty node list'
cat > "$TEST_DIR/cluster-string-cp.yaml" <<'YAML'
nodes:
  - hostname: "spark-1"
    ipAddress: "10.32.30.14"
    controlPlane: "false"
YAML
! TALOS_CONFIG_FILE="$TEST_DIR/cluster-string-cp.yaml" list_cluster_nodes "$TEST_DIR" >/dev/null 2>&1 \
    || fail 'list_cluster_nodes accepted quoted string controlPlane'
cat > "$TEST_DIR/cluster-dup-host.yaml" <<'YAML'
nodes:
  - hostname: "k8s-prod-1"
    ipAddress: "10.32.30.11"
    controlPlane: true
  - hostname: "k8s-prod-1"
    ipAddress: "10.32.30.12"
    controlPlane: true
YAML
! TALOS_CONFIG_FILE="$TEST_DIR/cluster-dup-host.yaml" list_cluster_nodes "$TEST_DIR" >/dev/null 2>&1 \
    || fail 'list_cluster_nodes accepted duplicate hostname'
cat > "$TEST_DIR/cluster-dup-ip.yaml" <<'YAML'
nodes:
  - hostname: "k8s-prod-1"
    ipAddress: "10.32.30.11"
    controlPlane: true
  - hostname: "k8s-prod-2"
    ipAddress: "10.32.30.11"
    controlPlane: true
YAML
! TALOS_CONFIG_FILE="$TEST_DIR/cluster-dup-ip.yaml" list_cluster_nodes "$TEST_DIR" >/dev/null 2>&1 \
    || fail 'list_cluster_nodes accepted duplicate ipAddress'
# Verify bootstrap_mise_env preserves explicit KUBECONFIG/TALOSCONFIG when mise env runs.
cat > "$TEST_DIR/bin/mise" <<'STUB'
#!/usr/bin/env bash
printf 'export KUBECONFIG="/repo/default/kubeconfig"\nexport TALOSCONFIG="/repo/default/talosconfig"\n'
STUB
chmod +x "$TEST_DIR/bin/mise"
printf 'explicit-talos\n' > "$TEST_DIR/explicit-talosconfig"
(
    export KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/explicit-talosconfig"
    # Force need_mise by omitting yq/talosctl from PATH while keeping stubbed mise.
    PATH="$TEST_DIR/bin:/bin:/usr/bin" bootstrap_mise_env "$TEST_DIR" all
    [[ "$KUBECONFIG" == "$TEST_DIR/kubeconfig" ]] || fail "bootstrap_mise_env clobbered KUBECONFIG: $KUBECONFIG"
    [[ "$TALOSCONFIG" == "$TEST_DIR/explicit-talosconfig" ]] || fail "bootstrap_mise_env clobbered TALOSCONFIG: $TALOSCONFIG"
)
rm -f "$TEST_DIR/bin/mise"
echo 'ok: worker nodes, reordered keys, nested patches, empty inventory, and mise env preservation handled cleanly'

# --- control_plane_endpoints and scripts/talos/upgrade-node.sh ----------------
readonly REPO_ROOT="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"
cat > "$TEST_DIR/talconfig-multi-cp.yaml" <<'YAML'
nodes:
  - hostname: "k8s-prod-1"
    ipAddress: "10.32.30.11"
    controlPlane: true
  - hostname: "k8s-prod-2"
    ipAddress: "10.32.30.12"
    controlPlane: true
  - hostname: "spark-1"
    ipAddress: "10.32.30.14"
    controlPlane: false
YAML
got_eps="$(TALOS_CONFIG_FILE="$TEST_DIR/talconfig-multi-cp.yaml" control_plane_endpoints "$TEST_DIR")"
[[ "$got_eps" == '10.32.30.11,10.32.30.12' ]] || fail "unexpected control_plane_endpoints: $got_eps"
cat > "$TEST_DIR/talconfig-no-cp.yaml" <<'YAML'
nodes:
  - hostname: "spark-1"
    ipAddress: "10.32.30.14"
    controlPlane: false
YAML
! TALOS_CONFIG_FILE="$TEST_DIR/talconfig-no-cp.yaml" control_plane_endpoints "$TEST_DIR" >/dev/null 2>&1 \
    || fail 'control_plane_endpoints accepted a worker-only inventory'

# Exercise the real upgrade-node.sh inside a fake repo layout (zero hooks in production code).
mkdir -p "$TEST_DIR/fake-repo/scripts/talos" "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts"
cp "$REPO_ROOT/scripts/talos/upgrade-node.sh" "$TEST_DIR/fake-repo/scripts/talos/upgrade-node.sh"
cp "$SCRIPT_DIR/nodes.sh" "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/nodes.sh"
cat > "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/preflight.sh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" > "$UPGRADE_TEST_DIR/preflight.log"
STUB
cat > "$TEST_DIR/fake-repo/scripts/talos/node-install-image.sh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "${TEST_INSTALL_IMAGE:-ghcr.io/example/installer@sha256:0000000000000000000000000000000000000000000000000000000000000000}"
STUB
cat > "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/with-node-client.sh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$UPGRADE_TEST_DIR/dispatch.log"
STUB
chmod +x "$TEST_DIR/fake-repo/scripts/talos/"* "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/"*
printf 'fixture\n' > "$TEST_DIR/talosconfig"

# On machines using mise shims, upgrade-node.sh cds into fake-repo (outside the
# repo's .mise.toml), so resolve yq's real directory when mise manages it.
upgrade_path="$PATH"
if command -v mise >/dev/null 2>&1; then
    yq_real="$(cd "$REPO_ROOT" && mise which yq 2>/dev/null || true)"
    [[ -n "$yq_real" ]] && upgrade_path="$(dirname "$yq_real"):$upgrade_path"
fi

UPGRADE_TEST_DIR="$TEST_DIR" TALOS_CONFIG_FILE="$TEST_DIR/talconfig-multi-cp.yaml" \
    KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/talosconfig" \
    PATH="$upgrade_path" \
    "$TEST_DIR/fake-repo/scripts/talos/upgrade-node.sh" k8s-prod-1
grep -qxF -- '--nodes=10.32.30.11' "$TEST_DIR/dispatch.log" || fail 'control-plane upgrade missing --nodes'
grep -qxF -- '--endpoints=10.32.30.11' "$TEST_DIR/dispatch.log" || fail 'control-plane upgrade should target its own endpoint'
grep -qxF -- '--reboot-mode=powercycle' "$TEST_DIR/dispatch.log" || fail 'upgrade missing --reboot-mode=powercycle'

UPGRADE_TEST_DIR="$TEST_DIR" TALOS_CONFIG_FILE="$TEST_DIR/talconfig-multi-cp.yaml" \
    KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/talosconfig" \
    PATH="$upgrade_path" \
    "$TEST_DIR/fake-repo/scripts/talos/upgrade-node.sh" spark-1
grep -qxF -- '--nodes=10.32.30.14' "$TEST_DIR/dispatch.log" || fail 'worker upgrade missing --nodes'
grep -qxF -- '--endpoints=10.32.30.11,10.32.30.12' "$TEST_DIR/dispatch.log" \
    || { cat "$TEST_DIR/dispatch.log" >&2; fail 'worker upgrade did not route --endpoints through control-plane nodes'; }
grep -qxF -- '--reboot-mode=powercycle' "$TEST_DIR/dispatch.log" || fail 'worker upgrade missing --reboot-mode=powercycle'
! UPGRADE_TEST_DIR="$TEST_DIR" TALOS_CONFIG_FILE="$TEST_DIR/talconfig-no-cp.yaml" \
    KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/talosconfig" \
    PATH="$upgrade_path" \
    "$TEST_DIR/fake-repo/scripts/talos/upgrade-node.sh" spark-1 >"$TEST_DIR/out" 2>&1 \
    || fail 'worker upgrade succeeded without any control-plane node'
expect_out 'no control-plane nodes defined'
! UPGRADE_TEST_DIR="$TEST_DIR" TALOS_CONFIG_FILE="$TEST_DIR/talconfig-multi-cp.yaml" \
    TEST_INSTALL_IMAGE="ghcr.io/example/installer:v1.14.8@sha256:0000000000000000000000000000000000000000000000000000000000000000" \
    KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/talosconfig" \
    PATH="$upgrade_path" \
    "$TEST_DIR/fake-repo/scripts/talos/upgrade-node.sh" spark-1 >"$TEST_DIR/out" 2>&1 \
    || fail 'upgrade-node.sh accepted a combined tag+digest image'
expect_out 'refusing combined tag+digest installer image'
echo 'ok: upgrade-node.sh keeps self-endpoint for control planes, routes worker upgrades through control-plane endpoints, and rejects combined tag+digest images'

# --- verify-node.sh target version resolution ---------------------------------
git -C "$TEST_DIR/fake-repo" init -q
mkdir -p "$TEST_DIR/fake-repo/talos" "$TEST_DIR/verify-bin"
cp "$SCRIPT_DIR/verify-node.sh" "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/verify-node.sh"
chmod +x "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/verify-node.sh"
cat > "$TEST_DIR/verify-bin/talosctl" <<'STUB'
#!/usr/bin/env bash
printf 'Client:\n\tTag: v1.14.8\nServer:\n\tNODE: 10.32.30.14\n\tTag: %s\n' "${TEST_SERVER_TAG:-v1.14.8}"
STUB
cat > "$TEST_DIR/verify-bin/kubectl" <<'STUB'
#!/usr/bin/env bash
echo 'STOPPED_AFTER_VERSION_CHECK'
exit 42
STUB
chmod +x "$TEST_DIR/verify-bin/"*

verify_digest="sha256:$(printf 'a%.0s' {1..64})"
other_verify_digest="sha256:$(printf 'b%.0s' {1..64})"
cat > "$TEST_DIR/fake-repo/talos/talenv.yaml" <<YAML
talosVersion: v1.14.8
sparkTalosVersion: v1.14.8-dgx1022.13-open-64k
sparkTalosDigest: ${verify_digest}
YAML

run_verify_version() {
    local node="$1" image="$2" server_tag="$3" rc=0
    TALOS_CONFIG_FILE="$TEST_DIR/talconfig-multi-cp.yaml" \
        TEST_INSTALL_IMAGE="$image" \
        TEST_SERVER_TAG="$server_tag" \
        KUBECONFIG="$TEST_DIR/kubeconfig" TALOSCONFIG="$TEST_DIR/talosconfig" \
        PATH="$TEST_DIR/verify-bin:$upgrade_path" \
        "$TEST_DIR/fake-repo/.agents/skills/talos-rollout/scripts/verify-node.sh" "$node" >"$TEST_DIR/out" 2>&1 || rc=$?
    return "$rc"
}

# Digest-only Kindling image resolves target version through sparkTalosVersion and matches base Server Tag v1.14.8.
rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer@${verify_digest}" "v1.14.8" || rc=$?
[[ "$rc" -eq 42 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh failed on valid digest-only Kindling image (rc=$rc)"; }
expect_out 'server version v1.14.8 (target v1.14.8-dgx1022.13-open-64k)'
expect_out 'STOPPED_AFTER_VERSION_CHECK'

# Stock tagged Factory image and tagged Kindling image keep working unchanged.
rc=0
run_verify_version k8s-prod-1 "factory.talos.dev/installer/abc:v1.14.8" "v1.14.8" || rc=$?
[[ "$rc" -eq 42 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh failed on stock Factory image (rc=$rc)"; }
expect_out 'server version v1.14.8 (target v1.14.8)'

rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer:v1.14.8-dgx1022.13-open-64k" "v1.14.8" || rc=$?
[[ "$rc" -eq 42 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh failed on tagged Kindling image (rc=$rc)"; }

# Mismatched server version fails before Kubernetes readiness.
rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer@${verify_digest}" "v1.14.7" || rc=$?
[[ "$rc" -eq 1 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh accepted wrong server version (rc=$rc)"; }
expect_out 'server version v1.14.7 does not match target v1.14.8-dgx1022.13-open-64k'

# Mismatched sparkTalosDigest fails cleanly.
rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer@${other_verify_digest}" "v1.14.8" || rc=$?
[[ "$rc" -eq 1 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh accepted mismatched sparkTalosDigest (rc=$rc)"; }
expect_out 'does not match talos/talenv.yaml sparkTalosDigest'

# Combined tag+digest fails cleanly.
rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer:v1.14.8-dgx1022.13-open-64k@${verify_digest}" "v1.14.8" || rc=$?
[[ "$rc" -eq 1 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh accepted combined tag+digest (rc=$rc)"; }
expect_out 'cannot combine both a tag and a digest'

# Unsupported digest-only non-Kindling image fails cleanly.
rc=0
run_verify_version spark-1 "factory.talos.dev/installer/abc@${verify_digest}" "v1.14.8" || rc=$?
[[ "$rc" -eq 1 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh accepted unsupported digest-only image (rc=$rc)"; }
expect_out 'unsupported digest-only installer image'

# Missing sparkTalosVersion / sparkTalosDigest in talenv.yaml fails cleanly.
printf 'talosVersion: v1.14.8\n' > "$TEST_DIR/fake-repo/talos/talenv.yaml"
rc=0
run_verify_version spark-1 "ghcr.io/kindlingai/talos-dgx-kernel/installer@${verify_digest}" "v1.14.8" || rc=$?
[[ "$rc" -eq 1 ]] || { cat "$TEST_DIR/out" >&2; fail "verify-node.sh accepted digest-only Kindling image without talenv metadata (rc=$rc)"; }
expect_out 'requires sparkTalosVersion and sparkTalosDigest in talos/talenv.yaml'
echo 'ok: verify-node.sh resolves digest-only Kindling versions via sparkTalosVersion and rejects mismatches'
