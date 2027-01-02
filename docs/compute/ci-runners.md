# Ephemeral GitHub Actions CI Runners (ARC + Kata Containers)

This document defines the staged Tier-1 ephemeral GitHub Actions CI runner deployment (`actions-runner-controller` / ARC) and Kata Containers `4.3.1` microVM foundation on `k8s-prod-1..3`, how Tier-2 Spark compute job dispatch will be added as a gated follow-up, and the prerequisites required before unsuspending Flux reconciliation.

## Architecture: Two-Tier CI Design

Heavy arm64, CUDA, kernel, and Ritornel Atlas CI jobs must never run as raw bursting ARC runner pods directly on the DGX Sparks. In `gha-runner-scale-set`, the ARC listener acquires a job and generates a short-lived Just-In-Time (JIT) registration token before creating the `EphemeralRunner` pod; holding that pod behind a Kueue scheduling gate for 15-60+ minutes while a Spark is busy causes the JIT token to expire and strands the GitHub Actions workflow.

The lab separates CI into two tiers so GitHub's runner lifecycle, microVM isolation, and Kueue's unified Spark memory budget never conflict:

1. **Tier 1 (active in this deployment — x86_64 Kata ARC runners on `k8s-prod-1..3`):** `kubernetes/apps/ci-runners/` deploys `gha-runner-scale-set-controller` and a `gha-runner-scale-set` (`home-lab-x86`, `minRunners: 0`, `maxRunners: 2`) in namespace `ci-runners`. `containerMode` is intentionally unset so every workflow step runs directly inside the Kata Cloud Hypervisor microVM runner pod (`runtimeClassName: kata`, `priorityClassName: compute-batch`, `ServiceAccount/arc-runner` with `automountServiceAccountToken: false`). Omitting `kubernetes` / `kubernetes-novolume` container mode avoids both spawning secondary plain-`runc` hook pods on etcd/Longhorn nodes and ARC generating its `kube-mode` `Role` (which grants `get/list/create/delete` on `Secrets` inside `ci-runners`, exposing `arc-github-app-secret`). Runner pods have zero Kubernetes API access, zero ingress (`ci-runners-default-deny` with explicit `ingress: [{}]`), and HTTPS-only egress to GitHub/Actions/GHCR with RFC1918, VLAN 25 (`10.32.25.0/24`), `host`/`remote-node`/`kube-apiserver` entities, and control-plane node IPs hard-denied.
2. **Tier 2 (deferred follow-up — Kueue `batch/v1` Jobs on DGX Sparks):** Heavy arm64, CUDA, and Atlas CI workloads will be dispatched into a dedicated default-deny `ci-jobs` namespace once both that isolated namespace and `Deny`-mode `ValidatingAdmissionPolicy` enforcement are live (Phase 1 admission guardrails currently soak in `[Warn, Audit]` mode, and granting runner pods `batch/v1` `jobs` `create` in `compute` before `Deny` enforcement and namespace isolation would let a compromised workflow bypass workload guardrails or share network/storage space with interactive compute jobs). Until then, `arc-runner` holds zero RBAC permissions and zero `kube-apiserver` network egress.

Namespace `ci-runners` intentionally omits `compute.home.kelch.io/managed: "true"` because all pods in `ci-runners` are pinned to x86_64 `core` nodes rather than DGX Sparks. Keeping it outside the Spark `compute-resource-defaults` `MutatingAdmissionPolicy` preserves explicit Kata `limits.cpu` sizing and avoids injecting Spark `ephemeral-storage` defaults onto `arc-controller` and `arc-listener`, while cluster-wide `compute-pod-guardrails` `ValidatingAdmissionPolicy` and the `pod-quota` component still apply.

## Capacity Budget, Kata MicroVM Sizing, and `#1968` N-1 Margin

Issue [#1968](https://github.com/kelchm/home-lab/issues/1968) established the x86_64 control-plane capacity baseline across `k8s-prod-1..3` (3x HP EliteDesk 705 G4 DM, 4C/8T, 64 GiB RAM each):

| Constraint | Measured Baseline (`#1968`) | Reconciled Cluster-Wide x86 + ARC/Kata Budget |
|---|---|---|
| N-1 CPU drain margin (2 nodes online) | `4.41` CPUs (`15.9` allocatable vs `11.49` requested) | `2.50` CPUs (2x ARC Kata runners: `1` CPU + `250m` Kata `podFixed` each, zero secondary hook pods) + `0.075` CPUs (ARC controller `50m` + listener `25m`) + `0.50` CPUs (Kueue controller) + `1.00` CPU (`core-general` `ClusterQueue` in `#2195`) = `4.075 CPUs <= 4.41 CPUs` (`0.335` CPU reserve) |
| Available RAM per x86 node (7d min) | `45.3-48.6 GiB` | `2Gi` request / `4Gi` container limit + `160Mi` Kata `podFixed` overhead per runner; Kata `4.3.1` adds container limits onto `default_memory = 2048 MiB` for a `~6 GiB` Cloud Hypervisor guest VM (runner container cgroup capped at `4 GiB` inside the guest), with `sandbox_cgroup_only = false` on `amd64` putting VMM host overhead outside the pod cgroup (measure empirically in the smoke test rather than assuming a hard `8.32 GiB` cap) |
| Free `/var` on 100 GiB `EPHEMERAL` (7d min) | `24.4-33.3 GiB` (near 20% warning) | `ephemeral-storage` capped at `2Gi` request / `8Gi` limit per runner |

Both `limits.cpu: "2"` and `limits.memory: 4Gi` are set explicitly on the `runner` container (with `requests.cpu: "1"` and `requests.memory: 2Gi` preserving Burstable QoS). In Kata `4.3.1`, Cloud Hypervisor adds container limits (`2` CPU / `4Gi`) onto its defaults (`default_vcpus = 1`, `default_memory = 2048 MiB`), producing a **~3 vCPU / ~6 GiB** guest VM while keeping the runner container cgroup capped at `4 GiB` inside the guest (so a runaway compile hits the disposable microVM's in-guest OOM killer rather than spilling into host page cache). Because `sandbox_cgroup_only` defaults to `false` on `amd64`, Cloud Hypervisor VMM host overhead sits outside the pod cgroup rather than being enforced against `RuntimeClass` `overhead.podFixed: { cpu: "250m", memory: "160Mi" }`; total host memory usage per runner must therefore be measured empirically during the Kata smoke test instead of assuming a hard `8.32 GiB` ceiling across two runners.

## Network Isolation and Metrics Posture

`kubernetes/apps/ci-runners/networkpolicy.yaml` deploys `ci-runners-default-deny` alongside the namespace itself so every pod in `ci-runners` starts under strict ingress (`ingress: [{}]`) and egress default-deny, allowing only DNS through Cilium's DNS proxy while hard-denying RFC1918, CGNAT, link-local, and VLAN 25 (`10.32.25.0/24`) CIDRs. Workload policies layer only the minimum required flows:

- **`arc-controller` (`app.kubernetes.io/name: gha-rs-controller`, `app.kubernetes.io/instance: arc-controller`):** Ingress only from `host` on TCP `8081` (kubelet `/healthz` and `/readyz`); egress only to `kube-apiserver` on TCP `6443` (blocking Talos `apid`, `etcd`, and `kubelet` ports on control-plane nodes) and GitHub APIs on TCP `443`.
- **`arc-listener` (`app.kubernetes.io/part-of: gha-runner-scale-set`, `app.kubernetes.io/component: runner-scale-set-listener`):** Zero ingress; egress only to `kube-apiserver` on TCP `6443` and GitHub Scale Set long-poll endpoints on TCP `443`.
- **`arc-runner` (`app.kubernetes.io/part-of: gha-runner-scale-set`, `app.kubernetes.io/component: runner`):** Zero ingress; zero `kube-apiserver` egress; explicit `egressDeny` on `host`, `remote-node`, and `kube-apiserver` entities (required because under Cilium's default `policy-cidr-match-mode`, CIDR rules do not independently match node identities) alongside control-plane VIP and node IP CIDRs (`10.32.30.8/32`, `10.32.30.11/32`, `10.32.30.12/32`, `10.32.30.13/32`) for defense-in-depth with default-deny egress; HTTPS-only egress to GitHub, Actions, artifact/cache storage, and GHCR.

Controller and listener Prometheus metrics remain disabled (`metrics` omitted in `arc-controller/app/helmrelease.yaml`, passing `--metrics-addr=0` and `--listener-metrics-addr=0`) with no `:8080` ingress rules until a `VMPodScrape` or `VMServiceScrape` is configured.

## Public-PR Isolation Rule

**Private repositories only on `k8s-prod`.** All three x86_64 nodes (`k8s-prod-1..3`) also run etcd and Longhorn. Even with KVM microVM isolation (`runtimeClassName: kata`), zero Kubernetes API access, `privileged_without_host_devices = true`, and default-deny `CiliumNetworkPolicy` blocking RFC1918 LAN and VLAN 25 (`10.32.25.0/24`) storage networks, untrusted pull requests from arbitrary external forks must stay off `k8s-prod` (keep public repositories such as `kelchm/home-lab` on GitHub-hosted runners or a future isolated `k8s-sbx` cluster).

Accordingly, `kubernetes/apps/ci-runners/arc-runner-set/app/helmrelease.yaml` intentionally ships with a placeholder `githubConfigUrl` (`https://github.com/kelchm/REPLACE-WITH-PRIVATE-REPO`) and `suspend: true` so it cannot register against a public repository by accident.

## Kata Containers `4.3.1` on Talos `v1.14.9` (x86_64 Only)

Inspection of `siderolabs/extensions@v1.14.9` (`container-runtime/kata-containers/`) confirms two important details for `k8s-prod-1..3`:

- **Runtime handlers:** `10-kata-containers.part` registers Cloud Hypervisor under containerd runtime handler `kata` (`ConfigPath = "/usr/local/share/kata-containers/configuration.toml"`, generated from `configuration-clh.toml`), and `11-kata-qemu.part` registers QEMU under `kata-qemu`. `kubernetes/apps/ci-runners/arc-controller/app/runtimeclass.yaml` therefore uses `handler: kata` (not `kata-clh`) with `overhead.podFixed: { cpu: "250m", memory: "160Mi" }` and `scheduling.nodeSelector: { lab.kelch.io/virt-kvm: "true", lab.kelch.io/page-size: "4k" }`.
- **Built-in containerd hardening:** Both `10-kata-containers.part` and `11-kata-qemu.part` already set `privileged_without_host_devices = true` and restrict `pod_annotations` to the exact `io.katacontainers.config.hypervisor.*` allowlist (`enable_iommu`, `kernel_params`, `kernel_verity_params`). No separate `talos/patches/controller/` `CRICustomizationConfig` patch is needed before the extension is installed; Talos `v1.14.9` does support `v1alpha1` `CRICustomizationConfig` if additional containerd runtime overrides are ever needed after rollout.
- **ARM64 64 KiB Sparks deferred:** `k8s-prod-spark-1` and `k8s-prod-spark-2` boot the custom `kindlingai/talos-dgx-kernel` 64 KiB-page installer instead of Talos Image Factory, have unverified `/dev/kvm` and 64K Cloud Hypervisor alignment constraints, and cannot pass the unified-memory GB10 GPU into a VM. The `lab.kelch.io/page-size: "4k"` selector keeps `RuntimeClass/kata` strictly on `k8s-prod-1..3`.

## Activation Checklist

Both `kubernetes/apps/ci-runners/arc-controller/ks.yaml` and `kubernetes/apps/ci-runners/arc-runner-set/ks.yaml` are staged with `suspend: true`. Complete these steps in order before unsuspending them:

1. **Add `siderolabs/kata-containers` to `talos/schematic.yaml` and verify the Talos Image Factory schematic ID:** Add `- siderolabs/kata-containers` in alphabetical order under `customization.systemExtensions.officialExtensions` in `talos/schematic.yaml`:

```yaml
customization:
    systemExtensions:
        officialExtensions:
            - siderolabs/amd-ucode
            - siderolabs/amdgpu
            - siderolabs/iscsi-tools
            - siderolabs/kata-containers
            - siderolabs/realtek-firmware
            - siderolabs/util-linux-tools
```

Submit the updated schematic to Talos Image Factory and confirm the returned 64-hex ID matches `shasum -a 256 talos/schematic.yaml` (required by `scripts/ci/validate-talos.sh`):

```bash
curl -sS -X POST --data-binary @talos/schematic.yaml https://factory.talos.dev/schematics
shasum -a 256 talos/schematic.yaml
```

Update `defaultInstallImage` in `talos/cluster.yaml` with the verified schematic ID, run `scripts/ci/validate-talos.sh`, and roll `k8s-prod-1..3` one node at a time using the `talos-rollout` skill and `task talos:upgrade-node IP=<node-ip>`.

2. **Unsuspend `arc-controller` and run the `#1968` Kata smoke test:** Remove `suspend: true` from `kubernetes/apps/ci-runners/arc-controller/ks.yaml`, `kubernetes/apps/ci-runners/arc-controller/app/ocirepository.yaml`, and `kubernetes/apps/ci-runners/arc-controller/app/helmrelease.yaml` so Flux reconciles the ARC controller, `arc-controller` `CiliumNetworkPolicy`, and `RuntimeClass/kata`. Verify a test pod with `runtimeClassName: kata` and `limits: { cpu: "2", memory: 4Gi }` boots cleanly on an x86 node, shows a distinct guest kernel (`uname -r`), exposes a ~3 vCPU / ~6 GiB Cloud Hypervisor guest VM (`default_vcpus = 1` and `default_memory = 2048 MiB` plus container limits) with the container cgroup capped at 4 GiB inside the guest, resolves DNS and respects `ci-runners-default-deny`, and empirically measure Cloud Hypervisor host memory overhead (since `sandbox_cgroup_only` defaults to `false` on `amd64`, leaving VMM host overhead outside the pod cgroup) rather than assuming a hard 8.32 GiB ceiling across two runners.

3. **Provision the SOPS-encrypted GitHub App secret:** Create a GitHub App scoped strictly to the target private repository (Actions: Read, Administration: Read & Write for repository self-hosted runners, Metadata: Read), encrypt the Kubernetes Secret with SOPS (`.sops.yaml`), commit it under `kubernetes/apps/ci-runners/arc-runner-set/app/` (for example, `secret.sops.yaml`; never commit plaintext keys), and reference the encrypted file under `resources` in `kubernetes/apps/ci-runners/arc-runner-set/app/kustomization.yaml`:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: arc-github-app-secret
  namespace: ci-runners
type: Opaque
stringData:
  github_app_id: "<app-id>"
  github_app_installation_id: "<installation-id>"
  github_app_private_key: |
    -----BEGIN RSA PRIVATE KEY-----
    ...
    -----END RSA PRIVATE KEY-----
```

4. **Point `githubConfigUrl` at a private repository and unsuspend `arc-runner-set`:** Replace `https://github.com/kelchm/REPLACE-WITH-PRIVATE-REPO` in `kubernetes/apps/ci-runners/arc-runner-set/app/helmrelease.yaml` with the private repository URL, remove `suspend: true` from `kubernetes/apps/ci-runners/arc-runner-set/ks.yaml`, `kubernetes/apps/ci-runners/arc-runner-set/app/ocirepository.yaml`, and `kubernetes/apps/ci-runners/arc-runner-set/app/helmrelease.yaml`, and confirm `AutoscalingRunnerSet/home-lab-x86` reports `.status.phase == "Running"` (ARC `0.15.1` exposes scale-set readiness via `.status.phase` rather than a `Ready` condition), the listener pod is `Running` and `Ready`, and `minRunners: 0` keeps zero idle runner pods running.

## Example: Tier-1 Kata VM CI Workflow

A private repository workflow targeting `runs-on: home-lab-x86` runs every step directly inside a disposable x86_64 Kata Cloud Hypervisor microVM (~3 vCPU / ~6 GiB guest VM with `2` CPU / `4 GiB` container cgroup limits, zero Kubernetes API token, HTTPS egress limited to GitHub/Actions/GHCR):

```yaml
name: ci
on:
  push:
    branches: [main]
  pull_request:

jobs:
  verify:
    runs-on: home-lab-x86
    timeout-minutes: 30
    steps:
      - name: Check out repository
        uses: actions/checkout@v4

      - name: Verify Kata microVM isolation
        run: |
          uname -a
          nproc
          free -h
          test ! -e /var/run/secrets/kubernetes.io/serviceaccount/token

      - name: Run build and unit tests
        run: |
          make test
```

## Follow-Up: Enabling Tier-2 Spark Job Dispatch

Before adding Kubernetes Job dispatch from Tier-1 runners to DGX Spark queues, complete these prerequisites in a dedicated follow-up PR:

1. Create a dedicated default-deny `ci-jobs` namespace with its own Kueue `LocalQueue`, strict `CiliumNetworkPolicy` (blocking RFC1918, VLAN 25 storage, and interactive `compute` pods), and `ResourceQuota` / `LimitRange`.
2. Promote the cluster `ValidatingAdmissionPolicyBinding` guardrails from `[Warn, Audit]` soak mode to `Deny` enforcement so CI-submitted jobs cannot bypass privileged-container, `hostPath`, GPU, InfiniBand, or `PriorityClass` controls.
3. Introduce a separate opted-in runner scale set (or dedicated dispatcher service) with least-privilege RBAC scoped solely to `batch/v1` `jobs` (`create`, `get`, `list`, `watch`, `delete`) and read-only `pods` / `pods/log` inside `ci-jobs`, rather than granting Kubernetes API access to general-purpose `home-lab-x86` runners or the shared `compute` namespace.
