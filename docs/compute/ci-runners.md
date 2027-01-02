# Ephemeral GitHub Actions CI Runners (ARC + Kata Containers)

This document defines the staged Tier-1 ephemeral GitHub Actions CI runner deployment (`actions-runner-controller` / ARC) and Kata Containers `4.3.1` microVM foundation on `k8s-prod-1..3`, how it connects to Tier-2 Spark compute jobs, and the prerequisites required before unsuspending Flux reconciliation.

## Architecture: Two-Tier CI Dispatch

Heavy arm64, CUDA, kernel, and Ritornel Atlas CI jobs must never run as raw bursting ARC runner pods directly on the DGX Sparks. In `gha-runner-scale-set`, the ARC listener acquires a job and generates a short-lived Just-In-Time (JIT) registration token before creating the `EphemeralRunner` pod; holding that pod behind a Kueue scheduling gate for 15-60+ minutes while a Spark is busy causes the JIT token to expire and strands the GitHub Actions workflow.

The lab splits CI into two tiers so GitHub's runner lifecycle and Kueue's unified Spark memory budget never fight each other:

1. **Tier 1 (x86_64 Kata ARC runners on `k8s-prod-1..3`):** `kubernetes/apps/ci-runners/` deploys `gha-runner-scale-set-controller` and a `gha-runner-scale-set` (`home-lab-x86`, `minRunners: 0`, `maxRunners: 2`) in namespace `ci-runners` (`compute.home.kelch.io/managed: "true"`). Runner pods use `containerMode.type: kubernetes-novolume`, `runtimeClassName: kata`, `priorityClassName: compute-batch`, Burstable resource declarations (`1` CPU / `2Gi` memory request, `4Gi` finite memory limit), and strict default-deny `CiliumNetworkPolicy` rules.
2. **Tier 2 (Kueue `batch/v1` Jobs in namespace `compute`):** When a workflow needs arm64 builds, CUDA tests, or heavy Spark CPU/RAM/NVMe runs, the lightweight Tier-1 runner submits a Kueue-managed `batch/v1` `Job` into namespace `compute` using its scoped `Role`/`RoleBinding` (`arc-runner-compute-job-dispatch`, limited strictly to `batch/v1` `jobs` `create/get/list/watch/delete` and read-only `pods` + `pods/log`). Kueue queues, preempts, and restarts the `Job` transparently behind inference or Atlas runs with zero JIT-token expiry risk.

## Capacity Budget and `#1968` N-1 Margin

Issue [#1968](https://github.com/kelchm/home-lab/issues/1968) established the x86_64 control-plane capacity baseline across `k8s-prod-1..3` (3x HP EliteDesk 705 G4 DM, 4C/8T, 64 GiB RAM each):

| Constraint | Measured Baseline (`#1968`) | Staged ARC + Kata Budget |
|---|---|---|
| N-1 CPU drain margin (2 nodes online) | `4.41` CPUs (`15.9` allocatable vs `11.49` requested) | `maxRunners: 2` x (`1` CPU request + `250m` Kata `podFixed` overhead) = `2.50` CPUs (`1.91` CPUs reserve remaining) |
| Available RAM per x86 node (7d min) | `45.3-48.6 GiB` | `2Gi` request / `4Gi` hard guest limit + `160Mi` Kata `podFixed` overhead per runner (`<= 8.32 GiB` peak across 2 runners) |
| Free `/var` on 100 GiB `EPHEMERAL` (7d min) | `24.4-33.3 GiB` (near 20% warning) | `ephemeral-storage` capped at `2Gi` request / `8Gi` limit per runner with `kubernetes-novolume` |

Setting an explicit finite `limits.memory: 4Gi` on every Kata runner pod is mandatory: omitting a memory limit causes Kata to fall back to Talos's `2048 MiB` `default_memory`, triggering premature in-guest OOM kills, whereas a finite limit bounds the KVM guest RAM directly so a runaway compile triggers the guest OOM killer inside the disposable microVM without spilling into host page cache.

## Public-PR Isolation Rule

**Private repositories only on `k8s-prod`.** All three x86_64 nodes (`k8s-prod-1..3`) also run etcd and Longhorn. Even with KVM microVM isolation (`runtimeClassName: kata`), `privileged_without_host_devices = true`, and default-deny `CiliumNetworkPolicy` blocking RFC1918 LAN and VLAN 25 (`10.32.25.0/24`) storage networks, untrusted pull requests from arbitrary external forks must stay off `k8s-prod` (keep public repositories such as `kelchm/home-lab` on GitHub-hosted runners or a future isolated `k8s-sbx` cluster).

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

2. **Unsuspend `arc-controller` and run the `#1968` Kata smoke test:** Remove `suspend: true` from `kubernetes/apps/ci-runners/arc-controller/ks.yaml`, `kubernetes/apps/ci-runners/arc-controller/app/ocirepository.yaml`, and `kubernetes/apps/ci-runners/arc-controller/app/helmrelease.yaml` so Flux reconciles the ARC controller, `arc-controller` `CiliumNetworkPolicy`, and `RuntimeClass/kata`. Verify a test pod with `runtimeClassName: kata` boots cleanly on an x86 node, shows a distinct guest kernel (`uname -r`), resolves DNS and respects Cilium `NetworkPolicy`, and stays within the `160Mi` `podFixed` overhead budget.

3. **Provision the SOPS-encrypted GitHub App secret:** Create a GitHub App scoped strictly to the target private repository (Actions: Read, Administration: Read & Write for repository self-hosted runners, Metadata: Read), encrypt the Kubernetes Secret with SOPS (`.sops.yaml`), and commit it under `kubernetes/apps/ci-runners/arc-runner-set/app/` (never commit plaintext keys):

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

4. **Point `githubConfigUrl` at a private repository and unsuspend `arc-runner-set`:** Replace `https://github.com/kelchm/REPLACE-WITH-PRIVATE-REPO` in `kubernetes/apps/ci-runners/arc-runner-set/app/helmrelease.yaml` with the private repository URL, remove `suspend: true` from `kubernetes/apps/ci-runners/arc-runner-set/ks.yaml`, `kubernetes/apps/ci-runners/arc-runner-set/app/ocirepository.yaml`, and `kubernetes/apps/ci-runners/arc-runner-set/app/helmrelease.yaml`, and confirm `AutoscalingRunnerSet/home-lab-x86` reports `Ready` while `minRunners: 0` keeps zero idle pods running.

## Example: Dispatching a Tier-2 Kueue Job from GitHub Actions

A workflow running on `runs-on: home-lab-x86` uses the runner pod's in-cluster service account (`home-lab-x86-gha-rs-kube-mode`, bound to `Role/arc-runner-compute-job-dispatch` in `compute`) to submit a Kueue-managed arm64/CUDA `Job`, wait for admission and completion, stream logs, and clean up if the workflow is cancelled:

```yaml
jobs:
  spark-build-and-test:
    runs-on: home-lab-x86
    steps:
      - name: Dispatch Kueue compute Job
        env:
          JOB_NAME: ci-${{ github.run_id }}-${{ github.run_attempt }}
        run: |
          set -euo pipefail
          trap 'kubectl -n compute delete job "${JOB_NAME}" --ignore-not-found --wait=false' EXIT
          cat <<EOF | kubectl apply -f -
          apiVersion: batch/v1
          kind: Job
          metadata:
            name: ${JOB_NAME}
            namespace: compute
            labels:
              kueue.x-k8s.io/queue-name: spark-ci
          spec:
            activeDeadlineSeconds: 7200
            backoffLimit: 1
            ttlSecondsAfterFinished: 3600
            template:
              spec:
                priorityClassName: compute-batch
                restartPolicy: Never
                nodeSelector:
                  kubernetes.io/arch: arm64
                tolerations:
                  - key: nvidia.com/gpu
                    operator: Exists
                    effect: NoSchedule
                containers:
                  - name: worker
                    image: ghcr.io/kelchm/ci-worker:pinned-tag
                    command: ["bash", "-lc", "echo running Tier-2 job"]
                    resources:
                      requests:
                        cpu: "4"
                        memory: 8Gi
                      limits:
                        memory: 16Gi
          EOF
          kubectl -n compute wait --for=condition=complete --timeout=120m "job/${JOB_NAME}"
          kubectl -n compute logs "job/${JOB_NAME}" --all-containers=true
```
