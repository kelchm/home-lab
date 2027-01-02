#!/usr/bin/env bash
# Exercise the real pinned renderer/validator and verify representative regressions fail.

set -o errexit
set -o nounset
set -o pipefail

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly TALOS_DIR="${SCRIPT_DIR}/../../talos"

umask 077
readonly TEST_DIR="$(mktemp -d)"
trap 'rm -rf "${TEST_DIR}"' EXIT

"${SCRIPT_DIR}/validate-talos.sh" "${TALOS_DIR}"

# Relative TALOS_DIR path must resolve cleanly before validate-talos.sh changes directories.
(
    cd "${SCRIPT_DIR}/../.."
    scripts/ci/validate-talos.sh talos >/dev/null
)
echo 'ok: validate-talos.sh accepts a relative talos directory path'

function reset_fixture() {
    rm -rf "${TEST_DIR}/talos"
    mkdir "${TEST_DIR}/talos"
    cp "${TALOS_DIR}/cluster.yaml" "${TALOS_DIR}/talenv.yaml" "${TALOS_DIR}/schematic.yaml" "${TEST_DIR}/talos/"
    cp -R "${TALOS_DIR}/patches" "${TEST_DIR}/talos/patches"
    # These default SOPS inputs must never be consulted by the CI render.
    printf 'not a usable secret or env file: [\n' > "${TEST_DIR}/talos/talsecret.sops.yaml"
    cp "${TEST_DIR}/talos/talsecret.sops.yaml" "${TEST_DIR}/talos/talenv.sops.yaml"
}

function expect_failure() {
    local name="$1" diagnostic="$2"
    if "${SCRIPT_DIR}/validate-talos.sh" "${TEST_DIR}/talos" > "${TEST_DIR}/output.log" 2>&1; then
        echo "FAIL: ${name} unexpectedly passed" >&2
        return 1
    fi
    if ! grep -Fq "${diagnostic}" "${TEST_DIR}/output.log"; then
        echo "FAIL: ${name} failed for an unexpected reason" >&2
        cat "${TEST_DIR}/output.log" >&2
        return 1
    fi
    echo "ok: ${name} rejected (${diagnostic})"
}

function expect_success() {
    local name="$1"
    if ! "${SCRIPT_DIR}/validate-talos.sh" "${TEST_DIR}/talos" > "${TEST_DIR}/output.log" 2>&1; then
        echo "FAIL: ${name} unexpectedly failed" >&2
        cat "${TEST_DIR}/output.log" >&2
        return 1
    fi
}

function reset_x86_fixture() {
    reset_fixture
    yq -i '.nodes |= map(select(.controlPlane == true)) | del(.worker)' "${TEST_DIR}/talos/cluster.yaml"
    yq -i 'del(.sparkTalosVersion) | del(.sparkTalosDigest)' "${TEST_DIR}/talos/talenv.yaml"
}

function set_all_install_image() {
    local image="$1"
    IMAGE="${image}" yq -i '.defaultInstallImage = strenv(IMAGE) | del(.nodes[].installImage)' \
        "${TEST_DIR}/talos/cluster.yaml"
}

reset_fixture
# First prove that unusable SOPS defaults do not affect rendering.
expect_success 'SOPS default inputs ignored'
echo "ok: SOPS default inputs ignored"

printf 'machine: [\n' > "${TEST_DIR}/talos/patches/global/machine-files.yaml"
expect_failure 'malformed patch' 'yaml: line'

reset_fixture
yq -i '.filesystem.invalidField = true' "${TEST_DIR}/talos/patches/controller/user-volume-longhorn.yaml"
expect_failure 'unknown UserVolumeConfig field' 'invalidField'

reset_x86_fixture
talos_version="$(yq --exit-status '.talosVersion' "${TEST_DIR}/talos/talenv.yaml")"
talos_minor="${talos_version%.*}"
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer:${talos_minor}.5-dgx1022.11-open-64k"
expect_success 'Kindling DGX installer tag within the same Talos minor'
echo 'ok: Kindling DGX installer tag within the same Talos minor accepted'

reset_x86_fixture
mkdir -p "${TEST_DIR}/talos/patches/spark-test-1"
cat > "${TEST_DIR}/talos/patches/spark-test-1/machine.yaml" <<'YAML'
apiVersion: v1alpha1
kind: HostnameConfig
auto: "off"
hostname: spark-test-1
---
apiVersion: v1alpha1
kind: UnattendedInstallConfig
provisioning:
  diskSelector:
    match: disk.dev_path == "/dev/nvme0n1"
---
apiVersion: v1alpha1
kind: LinkConfig
name: eth0
addresses:
  - address: 10.32.30.214/24
YAML
yq -i '.nodes += [{
    "hostname": "spark-test-1",
    "ipAddress": "10.32.30.214",
    "controlPlane": false,
    "installImage": "ghcr.io/kindlingai/talos-dgx-kernel/installer:'"${talos_minor}"'.5-dgx1022.11-open-64k",
    "patches": ["patches/spark-test-1/machine.yaml"]
}]' "${TEST_DIR}/talos/cluster.yaml"
spark_image="$("${SCRIPT_DIR}/../talos/node-install-image.sh" 10.32.30.214 "${TEST_DIR}/talos")"
if [[ "${spark_image}" != "ghcr.io/kindlingai/talos-dgx-kernel/installer:${talos_minor}.5-dgx1022.11-open-64k" ]]; then
    echo "FAIL: node-install-image.sh returned unexpected Spark image: ${spark_image}" >&2
    exit 1
fi
x86_image="$("${SCRIPT_DIR}/../talos/node-install-image.sh" 10.32.30.11 "${TEST_DIR}/talos")"
if [[ "${x86_image}" != "factory.talos.dev/installer/"*":${talos_version}" ]]; then
    echo "FAIL: node-install-image.sh returned unexpected x86 image: ${x86_image}" >&2
    exit 1
fi
echo 'ok: node-install-image.sh resolves per-node Kindling image for workers and Factory image for x86'

reset_x86_fixture
set_all_install_image 'ghcr.io/kindlingai/talos-dgx-kernel/installer:v1.13.1-dgx1022.12-open-64k'
expect_failure 'Kindling minor version drift' 'UnattendedInstallConfig.installer.image version v1.13.1-dgx1022.12-open-64k does not match talenv.yaml'

reset_x86_fixture
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer:${talos_minor}.8-dgx1022.13-standard-4k"
expect_failure 'Kindling wrong variant tag' "UnattendedInstallConfig.installer.image version ${talos_minor}.8-dgx1022.13-standard-4k does not match talenv.yaml"

reset_x86_fixture
fake_digest="sha256:$(printf 'a%.0s' {1..64})"
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer:${talos_minor}.8-dgx1022.13-open-64k@${fake_digest}"
expect_failure 'Kindling combined tag+digest' 'cannot combine both a tag and a digest'

reset_x86_fixture
set_all_install_image "factory.talos.dev/installer:${talos_version}@${fake_digest}"
expect_failure 'Factory combined tag+digest' 'cannot combine both a tag and a digest'

reset_x86_fixture
yq -i ".sparkTalosVersion = \"${talos_minor}.8-dgx1022.13-open-64k\" | .sparkTalosDigest = \"${fake_digest}\"" \
    "${TEST_DIR}/talos/talenv.yaml"
mkdir -p "${TEST_DIR}/talos/patches/spark-test-1"
cat > "${TEST_DIR}/talos/patches/spark-test-1/machine.yaml" <<'YAML'
apiVersion: v1alpha1
kind: HostnameConfig
auto: "off"
hostname: spark-test-1
---
apiVersion: v1alpha1
kind: UnattendedInstallConfig
provisioning:
  diskSelector:
    match: disk.dev_path == "/dev/nvme0n1"
---
apiVersion: v1alpha1
kind: LinkConfig
name: eth0
addresses:
  - address: 10.32.30.214/24
YAML
yq -i '.nodes += [{
    "hostname": "spark-test-1",
    "ipAddress": "10.32.30.214",
    "controlPlane": false,
    "installImage": "ghcr.io/kindlingai/talos-dgx-kernel/installer@${sparkTalosDigest}",
    "patches": ["patches/spark-test-1/machine.yaml"]
}]' "${TEST_DIR}/talos/cluster.yaml"
expect_success 'digest-only Kindling installer with matching talenv metadata'
spark_digest_image="$("${SCRIPT_DIR}/../talos/node-install-image.sh" 10.32.30.214 "${TEST_DIR}/talos")"
if [[ "${spark_digest_image}" != "ghcr.io/kindlingai/talos-dgx-kernel/installer@${fake_digest}" ]]; then
    echo "FAIL: node-install-image.sh returned unexpected digest-only Spark image: ${spark_digest_image}" >&2
    exit 1
fi
echo 'ok: digest-only Kindling installer accepted with matching sparkTalosVersion and sparkTalosDigest'

reset_x86_fixture
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer@${fake_digest}"
expect_failure 'Kindling digest without talenv metadata' 'requires sparkTalosVersion and sparkTalosDigest in talenv.yaml'

reset_x86_fixture
yq -i ".sparkTalosVersion = \"v1.13.1-dgx1022.12-open-64k\" | .sparkTalosDigest = \"${fake_digest}\"" \
    "${TEST_DIR}/talos/talenv.yaml"
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer@${fake_digest}"
expect_failure 'Kindling digest with drifted sparkTalosVersion minor' 'sparkTalosVersion (v1.13.1-dgx1022.12-open-64k) does not match talenv.yaml minor'

reset_x86_fixture
yq -i ".sparkTalosVersion = \"${talos_minor}.8-dgx1022.13-standard-4k\" | .sparkTalosDigest = \"${fake_digest}\"" \
    "${TEST_DIR}/talos/talenv.yaml"
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer@${fake_digest}"
expect_failure 'Kindling digest with wrong sparkTalosVersion variant' "sparkTalosVersion (${talos_minor}.8-dgx1022.13-standard-4k) does not match talenv.yaml minor"

reset_x86_fixture
other_digest="sha256:$(printf 'b%.0s' {1..64})"
yq -i ".sparkTalosVersion = \"${talos_minor}.8-dgx1022.13-open-64k\" | .sparkTalosDigest = \"${other_digest}\"" \
    "${TEST_DIR}/talos/talenv.yaml"
set_all_install_image "ghcr.io/kindlingai/talos-dgx-kernel/installer@${fake_digest}"
expect_failure 'Kindling digest mismatch with sparkTalosDigest' 'does not match talenv.yaml sparkTalosDigest'

reset_fixture
set_all_install_image "factory.talos.dev/installer:${talos_version}-rc.0"
expect_failure 'stock prerelease suffix' "UnattendedInstallConfig.installer.image version ${talos_version}-rc.0 does not match talenv.yaml"

reset_fixture
set_all_install_image 'factory.talos.dev/installer:v1.13.1'
expect_failure 'Talos version drift' 'UnattendedInstallConfig.installer.image version v1.13.1 does not match talenv.yaml'

reset_x86_fixture
wrong_schematic="$(printf '0%.0s' {1..64})"
set_all_install_image "factory.talos.dev/installer/${wrong_schematic}:${talos_version}"
expect_failure 'schematic ID mismatch' 'does not match talos/schematic.yaml'

reset_x86_fixture
set_all_install_image "factory.talos.dev/installer/deadbeef:${talos_version}"
expect_failure 'truncated schematic ID' 'must include a 64-hex schematic ID matching talos/schematic.yaml'

reset_x86_fixture
set_all_install_image "factory.talos.dev/installer:${talos_version}"
expect_failure 'missing schematic ID' 'must include a 64-hex schematic ID matching talos/schematic.yaml'

reset_x86_fixture
rm -f "${TEST_DIR}/talos/schematic.yaml"
expect_failure 'missing schematic.yaml for Factory installer' 'missing talos/schematic.yaml for Factory installer'

reset_fixture
yq -i '(.nodes[] | select(.hostname == "k8s-prod-spark-2")).installImage = "ghcr.io/kindlingai/talos-dgx-kernel/installer"' \
    "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'bare Kindling repo receiving stock Talos tag' "UnattendedInstallConfig.installer.image version ${talos_version} does not match talenv.yaml"

reset_fixture
yq -i 'del((.nodes[] | select(.hostname == "k8s-prod-spark-2")).installImage)' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'Spark worker missing Kindling override' 'Spark GPU worker must use ghcr.io/kindlingai/talos-dgx-kernel/installer'

reset_fixture
yq -i 'del(.sparkTalosDigest)' "${TEST_DIR}/talos/talenv.yaml"
expect_failure 'missing sparkTalosDigest template variable' "talenv.yaml is missing required value for \${sparkTalosDigest}"

reset_fixture
yq -i ".sparkTalosDigest = \"\${sparkTalosDigest}\"" "${TEST_DIR}/talos/talenv.yaml"
expect_failure 'self-referential talenv template variable' 'cannot contain template expressions'

reset_x86_fixture
set_all_install_image ":${talos_version}"
expect_failure 'malformed empty-repo installer image' 'malformed'

reset_x86_fixture
set_all_install_image "ghcr.io/:${talos_version}"
expect_failure 'malformed empty-basename installer image' 'malformed'

reset_fixture
yq -i '.nodes[0].patches = "patches/k8s-prod-1/machine.yaml"' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'scalar node patches list' 'must be a YAML sequence of non-empty strings'

reset_fixture
yq -i '.patches = "patches/global/machine-files.yaml"' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'scalar global patches list' 'must be a YAML sequence of non-empty strings'

reset_fixture
yq -i '(.nodes[] | select(.hostname == "k8s-prod-spark-1")).controlPlane = "false"' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'quoted string controlPlane value' 'nodes[].controlPlane must be a YAML boolean'

reset_fixture
yq -i '(.nodes[] | select(.hostname == "k8s-prod-1")).patches = ["patches/k8s-prod-2/machine.yaml", "patches/k8s-prod-2/network-extras.yaml"]' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'swapped per-node patches (hostname/IP mismatch)' 'does not match cluster.yaml hostname'

reset_fixture
yq -i '(select(.kind == "LinkConfig") | .addresses[0].address) = "10.32.30.99/24"' "${TEST_DIR}/talos/patches/k8s-prod-1/machine.yaml"
expect_failure 'mismatched rendered LinkConfig ipAddress' 'do not contain cluster.yaml ipAddress (10.32.30.11)'

reset_fixture
yq -i '(.nodes[] | select(.hostname == "k8s-prod-1")).patchs = ["patches/k8s-prod-1/machine.yaml"]' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'unknown node key typo (patchs)' 'unknown key(s) on node entry'

reset_fixture
yq -i '.nodes[1].hostname = "k8s-prod-1"' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'duplicate node hostname' 'duplicate node hostname: k8s-prod-1'

reset_fixture
yq -i '.nodes[1].ipAddress = "10.32.30.11"' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'duplicate node ipAddress' 'duplicate node ipAddress: 10.32.30.11'

reset_fixture
yq -i '(select(.kind == "KubeletConfig") | .image) = "ghcr.io/siderolabs/kubelet:v1.36.1"' "${TEST_DIR}/talos/patches/global/machine-kubelet.yaml"
expect_failure 'kubelet version drift' 'KubeletConfig.image version v1.36.1 does not match talenv.yaml'

for component in KubeAPIServerConfig KubeControllerManagerConfig KubeSchedulerConfig; do
    reset_fixture
    COMPONENT="${component}" yq -i '(select(.kind == strenv(COMPONENT)) | .image) = "registry.k8s.io/component:v1.36.1"' "${TEST_DIR}/talos/patches/controller/cluster.yaml"
    expect_failure "${component} version drift" "${component}.image version v1.36.1 does not match talenv.yaml"
done

reset_fixture
yq -i '.additionalSANs -= ["k8s-prod.home.kelch.io"]' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'API certificate SAN drift' 'missing API certificate SAN k8s-prod.home.kelch.io'

reset_fixture
yq -i '.patches -= ["patches/global/upgrade-compatibility.yaml"]' "${TEST_DIR}/talos/cluster.yaml"
expect_failure 'unintended filesystem trim' 'trim and workload isolation must remain disabled'

reset_fixture
cat >> "${TEST_DIR}/talos/patches/controller/cluster.yaml" <<'PATCH'
---
apiVersion: v1alpha1
kind: KubeEtcdEncryptionConfig
config:
  resources:
    - resources: [secrets]
      providers:
        - secretbox:
            keys:
              - name: future-key
                secret: AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
PATCH
expect_failure 'unexpected encryption key layout' 'unexpected encryption providers; refusing to rewrite them'

reset_fixture
cat >> "${TEST_DIR}/talos/patches/controller/cluster.yaml" <<'PATCH'
---
apiVersion: v1alpha1
kind: KubeEtcdEncryptionConfig
$patch: delete
PATCH
expect_failure 'missing encryption document in renderer' 'missing encryption document in control-plane config'

# Guard direct helper invocation on incomplete input as well.
printf 'machine:\n  type: controlplane\n' > "${TEST_DIR}/missing-encryption.yaml"
if "${SCRIPT_DIR}/../talos/preserve-encryption.sh" "${TEST_DIR}/missing-encryption.yaml" > "${TEST_DIR}/output.log" 2>&1; then
    echo 'FAIL: missing encryption document passed the preservation helper' >&2
    exit 1
fi
grep -Fq 'missing encryption document in control-plane config' "${TEST_DIR}/output.log"
echo 'ok: direct helper rejects a missing control-plane encryption document'

# --- Offline Talos v1.15.0 + VirtualMachineConfig multi-doc validation --------
reset_fixture
yq -i '.talosVersion = "v1.15.0" | .sparkTalosVersion = "v1.15.0-dgx1022.13-open-64k"' "${TEST_DIR}/talos/talenv.yaml"
# In Talos 1.15, etcd member configuration moves from cluster.etcd to EtcdMemberConfig.
yq -i 'select(.kind != null)' "${TEST_DIR}/talos/patches/controller/cluster.yaml"
cat >> "${TEST_DIR}/talos/patches/controller/cluster.yaml" <<'PATCH'
---
apiVersion: v1alpha1
kind: EtcdMemberConfig
advertisedSubnets:
  - 10.32.30.0/24
extraArgs:
  listen-metrics-urls: http://0.0.0.0:2381
PATCH
cat > "${TEST_DIR}/talos/patches/k8s-prod-1/vm-test.yaml" <<'PATCH'
apiVersion: v1alpha1
kind: VirtualMachineConfig
name: test-vm
powerState: running
cpu:
  count: 2
memory:
  size: 2GiB
firmware:
  type: uefi
PATCH
yq -i '(.nodes[] | select(.hostname == "k8s-prod-1") | .patches) += ["patches/k8s-prod-1/vm-test.yaml"]' \
    "${TEST_DIR}/talos/cluster.yaml"
expect_success 'Talos v1.15.0 with EtcdMemberConfig and VirtualMachineConfig'
talosctl gen secrets --output-file "${TEST_DIR}/v15-secrets.yaml" >/dev/null
"${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TEST_DIR}/talos" \
    --out-dir "${TEST_DIR}/v15-out" \
    --secret-file "${TEST_DIR}/v15-secrets.yaml" \
    --node k8s-prod-1
talosctl validate --config "${TEST_DIR}/v15-out/kubernetes-k8s-prod-1.yaml" --mode metal >/dev/null
yq --exit-status 'select(.kind == "VirtualMachineConfig" and .name == "test-vm")' "${TEST_DIR}/v15-out/kubernetes-k8s-prod-1.yaml" >/dev/null
yq --exit-status 'select(.kind == "EtcdMemberConfig") | .advertisedSubnets[] | select(. == "10.32.30.0/24")' "${TEST_DIR}/v15-out/kubernetes-k8s-prod-1.yaml" >/dev/null
echo 'ok: offline Talos v1.15.0 rendering and validation pass with EtcdMemberConfig and VirtualMachineConfig'

# --- Offline standalone --with-kubernetes=false host config -------------------
rm -rf "${TEST_DIR}/standalone" "${TEST_DIR}/standalone-out"
mkdir -p "${TEST_DIR}/standalone/patches/vm-host-1"
cp "${TALOS_DIR}/schematic.yaml" "${TEST_DIR}/standalone/"
cat > "${TEST_DIR}/standalone/talenv.yaml" <<'YAML'
talosVersion: v1.15.0
YAML
cat > "${TEST_DIR}/standalone/patches/vm-host-1/machine.yaml" <<'YAML'
apiVersion: v1alpha1
kind: HostnameConfig
auto: "off"
hostname: vm-host-1
---
apiVersion: v1alpha1
kind: LinkConfig
name: eth0
addresses:
  - address: 10.32.31.11/24
---
apiVersion: v1alpha1
kind: VirtualMachineConfig
name: lab-vm
powerState: running
cpu:
  count: 2
memory:
  size: 2GiB
firmware:
  type: uefi
---
apiVersion: v1alpha1
kind: FilesystemTrimConfig
$patch: delete
---
apiVersion: v1alpha1
kind: SecurityProfileConfig
$patch: delete
YAML
if command -v sha256sum >/dev/null 2>&1; then
    standalone_schematic_id="$(sha256sum "${TEST_DIR}/standalone/schematic.yaml" | awk '{print $1}')"
else
    standalone_schematic_id="$(shasum -a 256 "${TEST_DIR}/standalone/schematic.yaml" | awk '{print $1}')"
fi
cat > "${TEST_DIR}/standalone/cluster.yaml" <<YAML
clusterName: standalone-lab
withKubernetes: false
defaultInstallImage: factory.talos.dev/installer/${standalone_schematic_id}:\${talosVersion}
nodes:
  - hostname: "vm-host-1"
    ipAddress: "10.32.31.11"
    controlPlane: true
    patches:
      - patches/vm-host-1/machine.yaml
YAML
"${SCRIPT_DIR}/validate-talos.sh" "${TEST_DIR}/standalone" > "${TEST_DIR}/output.log" 2>&1 \
    || { cat "${TEST_DIR}/output.log" >&2; echo 'FAIL: standalone --with-kubernetes=false validation failed' >&2; exit 1; }
talosctl gen secrets --with-kubernetes=false --output-file "${TEST_DIR}/standalone-secrets.yaml" >/dev/null
"${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TEST_DIR}/standalone" \
    --out-dir "${TEST_DIR}/standalone-out" \
    --secret-file "${TEST_DIR}/standalone-secrets.yaml"
talosctl validate --config "${TEST_DIR}/standalone-out/standalone-lab-vm-host-1.yaml" --mode metal >/dev/null
yq --exit-status 'select(.kind == "VirtualMachineConfig" and .name == "lab-vm")' "${TEST_DIR}/standalone-out/standalone-lab-vm-host-1.yaml" >/dev/null
if [[ -n "$(yq 'select(.kind == "KubeletConfig" or .kind == "KubeClusterConfig" or .kind == "KubeAPIServerConfig" or .kind == "KubeEtcdEncryptionConfig") | .kind' "${TEST_DIR}/standalone-out/standalone-lab-vm-host-1.yaml")" ]]; then
    echo 'FAIL: standalone --with-kubernetes=false config unexpectedly included Kubernetes documents' >&2
    exit 1
fi
echo 'ok: standalone --with-kubernetes=false host config renders and validates cleanly'

# --- Secret isolation, permissions, invalid --with-kubernetes=false, Bash 3.2 -
reset_fixture
talosctl gen secrets --output-file "${TEST_DIR}/sec-test.yaml" >/dev/null

# Empty --secret-file must fail closed and never fall back to talsecret.sops.yaml.
for flag in "--secret-file=" "--secret-file"; do
    if [[ "${flag}" == "--secret-file=" ]]; then
        if "${SCRIPT_DIR}/../talos/genconfig.sh" --talos-dir "${TEST_DIR}/talos" --out-dir "${TEST_DIR}/empty-sec-out" --secret-file= > "${TEST_DIR}/output.log" 2>&1; then
            echo 'FAIL: genconfig.sh --secret-file= unexpectedly succeeded' >&2
            exit 1
        fi
    else
        if "${SCRIPT_DIR}/../talos/genconfig.sh" --talos-dir "${TEST_DIR}/talos" --out-dir "${TEST_DIR}/empty-sec-out" --secret-file "" > "${TEST_DIR}/output.log" 2>&1; then
            echo 'FAIL: genconfig.sh --secret-file "" unexpectedly succeeded' >&2
            exit 1
        fi
    fi
    grep -Fq -- '--secret-file requires a non-empty file path' "${TEST_DIR}/output.log" \
        || { cat "${TEST_DIR}/output.log" >&2; echo 'FAIL: empty --secret-file failed for unexpected reason' >&2; exit 1; }
done
echo 'ok: empty --secret-file fails closed without touching SOPS'

# Pre-existing permissive output files and symlink targets are tightened to 0600 without replacing symlinks.
mkdir -p "${TEST_DIR}/perm-out" "${TEST_DIR}/perm-targets"
printf 'stale\n' > "${TEST_DIR}/perm-out/kubernetes-k8s-prod-1.yaml"
chmod 0644 "${TEST_DIR}/perm-out/kubernetes-k8s-prod-1.yaml"
printf 'stale\n' > "${TEST_DIR}/perm-targets/talosconfig"
chmod 0644 "${TEST_DIR}/perm-targets/talosconfig"
ln -s "${TEST_DIR}/perm-targets/talosconfig" "${TEST_DIR}/perm-out/talosconfig"
"${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TEST_DIR}/talos" \
    --out-dir "${TEST_DIR}/perm-out" \
    --secret-file "${TEST_DIR}/sec-test.yaml" \
    --node k8s-prod-1
[[ -L "${TEST_DIR}/perm-out/talosconfig" ]] || { echo 'FAIL: genconfig.sh replaced talosconfig symlink' >&2; exit 1; }
file_mode() {
    local mode=""
    if mode="$(stat -c '%a' "$1" 2>/dev/null)"; then
        printf '%s\n' "${mode}"
    else
        stat -f '%Lp' "$1"
    fi
}
[[ "$(file_mode "${TEST_DIR}/perm-out/kubernetes-k8s-prod-1.yaml")" == "600" ]] \
    || { echo 'FAIL: rendered node config did not enforce mode 0600' >&2; exit 1; }
[[ "$(file_mode "${TEST_DIR}/perm-targets/talosconfig")" == "600" ]] \
    || { echo 'FAIL: talosconfig symlink target did not enforce mode 0600' >&2; exit 1; }
echo 'ok: genconfig.sh enforces mode 0600 on existing files and symlink targets'

# Incompatible --with-kubernetes=false override on a Kubernetes inventory must fail validation and publish nothing.
rm -rf "${TEST_DIR}/bad-nok8s-out"
if "${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TEST_DIR}/talos" \
    --out-dir "${TEST_DIR}/bad-nok8s-out" \
    --secret-file "${TEST_DIR}/sec-test.yaml" \
    --with-kubernetes=false > "${TEST_DIR}/output.log" 2>&1; then
    echo 'FAIL: --with-kubernetes=false with Kubernetes patches unexpectedly succeeded' >&2
    exit 1
fi
grep -Fq 'rendered config failed validation' "${TEST_DIR}/output.log" \
    || { cat "${TEST_DIR}/output.log" >&2; echo 'FAIL: incompatible --with-kubernetes=false failed for unexpected reason' >&2; exit 1; }
[[ ! -e "${TEST_DIR}/bad-nok8s-out" ]] \
    || { echo 'FAIL: failed genconfig.sh still created output directory' >&2; exit 1; }
echo 'ok: incompatible --with-kubernetes=false fails validation and writes no output files'

# Patchless standalone inventory must work cleanly even under macOS /bin/bash (3.2).
rm -rf "${TEST_DIR}/patchless" "${TEST_DIR}/patchless-out"
mkdir -p "${TEST_DIR}/patchless"
cat > "${TEST_DIR}/patchless/talenv.yaml" <<'YAML'
talosVersion: v1.15.0
YAML
cat > "${TEST_DIR}/patchless/cluster.yaml" <<'YAML'
clusterName: bare-lab
withKubernetes: false
nodes:
  - hostname: "bare-1"
    ipAddress: "10.32.31.21"
    controlPlane: true
YAML
/bin/bash "${SCRIPT_DIR}/../talos/genconfig.sh" \
    --talos-dir "${TEST_DIR}/patchless" \
    --out-dir "${TEST_DIR}/patchless-out" \
    --secret-file "${TEST_DIR}/standalone-secrets.yaml"
talosctl validate --config "${TEST_DIR}/patchless-out/bare-lab-bare-1.yaml" --mode metal >/dev/null
echo 'ok: patchless standalone inventory renders cleanly under /bin/bash'
