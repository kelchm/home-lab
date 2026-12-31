# Compute rack console monitoring

On 2026-12-31 the replacement answered `http://127.0.0.1:9100/metrics` locally. The old `glkvm-kvmd` job cannot scrape it. **GLKVMMetricsMissing is expected to keep firing until cutover.** Do not silence it, install a vendor patch or open port 9100. Check the [console](https://kvm-compute-rack.home.kelch.io/) and the [rack Pi probe](../../docs/runbooks/host-monitoring.md#service-probes) separately. The Pi checks trusted HTTPS and the certificate served to clients even when appliance metrics are missing.

## Collect on the appliance

The optional [collector](collector.nix) uses the lab's existing [host ingestion path](../../docs/runbooks/host-monitoring.md#identity). It needs no new ingress, console login or SSH key. It scrapes [selected metrics](scrape.yaml) over loopback every 30 seconds and sends them to `https://metrics-ingest.home.kelch.io/api/v1/write`. Both the metrics listener and vmagent's status endpoint stay on loopback. No console service requires vmagent, DNS resolution of the ingest host or cluster availability to start.

The service runs under a dynamic identity with a 96 MiB ceiling. Its runtime directory is volatile and the [persistent queue is disabled](https://docs.victoriametrics.com/victoriametrics/vmagent/#disabling-on-disk-persistence). Expect gaps during outages. Favor console responsiveness over replay. Confirm image fit, resource use under video load and behavior with ingest unavailable before accepting this variant.

## Enable in order

Both manifests named `kvmkit.yaml` are deliberately outside their apps' resource lists. The vendor job, its four alerts and egress policy remain active. Dashboard queries show the new series when present and keep vendor history available for shared measurements.

1. **Prepare ingestion independently.** Generate a dedicated random token in the private operator workflow. Add `KVM_COMPUTE_RACK_TOKEN` to the SOPS-encrypted `metrics-ingest-tokens` Secret in a separate reviewed change. Confirm reconciliation before including [the VMUser](../../kubernetes/apps/observability/metrics-ingest/app/kvmkit.yaml) in the [ingest kustomization](../../kubernetes/apps/observability/metrics-ingest/app/kustomization.yaml). Check the resulting write-only route and labels. It grants no log or query route. Do not reuse a Pi token or copy a SOPS decryption key onto the console.
2. **Install separately.** Build `nix build .#packages.aarch64-linux.image-monitored --out-link result-monitored` here using an ARM Linux builder. This adds only the collector to the [baseline](README.md#build-the-image). Follow the [update and recovery checks](README.md#update-and-rollback). With no token the service is skipped. Transfer just the dedicated token via the verified operator channel to `/persist/kvmkit/metrics-token`, root-owned mode `0600`. Keep it out of arguments, logs and the image. Start `kvmkit-collector` or restart it after rotation to reload the systemd credential.
3. **Verify before retiring anything.** On the appliance check the loopback binds, `http://127.0.0.1:8429/targets`, service restarts and remote-write failures. Confirm fresh samples in VictoriaMetrics over several scrape intervals, including after reboot. Require exactly one matching job, correct identity, `up` equal to 1, sample age under 90 seconds, plausible temperature and used memory, and positive total memory. Compare with local readings. Check the GLKVM dashboard's two scrape rows, Home, e-paper and the independent HTTPS probe. Run `scripts/ci/validate-host-alerts.sh` from the repository root for failure, recovery and sensor tests.
4. **Switch alerts in a later reviewed change.** Once acceptance passes, replace `./glkvm.yaml` with [`./kvmkit.yaml`](../../kubernetes/apps/observability/victoria-metrics-k8s-stack/app/kvmkit.yaml) in the [stack kustomization](../../kubernetes/apps/observability/victoria-metrics-k8s-stack/app/kustomization.yaml). This updates the existing VMRule and retires the vendor VMStaticScrape. Remove only the stack vmagent's vendor TCP 443 egress exception. Leave Homepage and the Pi probe alone. Verify Flux pruned the vendor target, vmalert loaded all four rules for the new job, no errors or missing-data alarms persist and the data stays fresh. Retain the vendor manifest for physical rollback.

```promql
up{job="glkvm-kvmkit",instance="kvm-compute-rack",platform="glkvm"}
time() - tlast_over_time(up{job="glkvm-kvmkit",instance="kvm-compute-rack",platform="glkvm"}[1h])
{job="glkvm-kvmkit",instance="kvm-compute-rack",platform="glkvm",__name__=~"kvmkit_host_.*"}
```

## Diagnose and roll back

A zero `up` means vmagent delivered a failed local scrape. No fresh samples can mean the collector stopped, its token is missing or invalid, or the path to ingestion failed. Check the local listener, service and credentials before restarting anything. The staged warning waits ten minutes on a failed scrape or a two-minute absence. The health warning covers missing temperature or memory inputs for 30 minutes. The temperature and memory thresholds remain above 95 °C for 15 minutes and above 90% for 30 minutes.

Inspect HDMI signal, dimensions and frame rate alongside USB controller state and HID write stalls. Confirm the visible host separately. Check OS slot and commitment and investigate any increase in verity errors. `kvmkit_tls_cert_expiry_seconds` is time remaining. Do not subtract the current time from it.

If the collector interferes with access, stop it and remove its token to keep it off across boots. Revoke the ingest user and token if retiring it. Preserve the independent HTTPS check and leave any telemetry failure visible. For [physical rollback](README.md#update-and-rollback), restore the vendor scrape, rules and their egress exception if cutover occurred. Verify fresh `glkvm-kvmd` samples from the original unit and the Pi probe before declaring recovery.
