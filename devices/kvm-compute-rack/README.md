# Compute rack console

Open [kvm-compute-rack](https://kvm-compute-rack.home.kelch.io/) for video, keyboard, mouse and channel selection. The GL-RM1PE runs [kvmkit](https://github.com/kelchm/kvmkit) independently of Kubernetes and the PVE routers. The [original GL.iNet unit](../glkvm/README.md) is offline for physical rollback. Both use the same name and address. **Disconnect one from Ethernet before connecting the other.** Never run the vendor installer, upgrade or HID scripts against the replacement.

On 2026-12-31 the replacement passed normal boot, trusted HTTPS locally and over cellular with NetBird, operator SSH after reboot, enumeration of one keyboard and two mice, and a 2 → 1 → 2 round trip. Channels 3–8 and the held-Esc boot procedure still need physical verification on this unit. The rack has no remote ATX power control.

The rack Pi checks HTTPS independently. See [monitoring and cutover](monitoring.md) for the failing vendor scrape and optional local collector.

## Operate the switch

Keep the HDMI-side USB-C data port connected to the switch's **Hotkey** socket. Leave virtual media detached. An ordinary sharing socket can pass the selection digit to the host. If the keyboard and both mice disappear, check the cable and downstream hub/controller enumeration before changing the USB configuration.

Choose a channel in the console or use the physical buttons. The [eight labels](configuration.nix) follow the wiring. Channels 1–3 are PVE, 4–6 are the original Kubernetes nodes and 7–8 are the Sparks. The appliance sends Left Ctrl twice, then the digit, with 75 ms holds and 250 ms gaps. Confirm the visible host before entering credentials or commands. Neither the last request nor a video transition establishes the selected host.

Allow the picture to settle before retrying. Capture took about 5.8 seconds to restart going from 1080p to 1440p, beyond the installed 3.5-second observation window. A timeout can follow a successful switch. Never automatically replay the hotkey.

## Build the image

From this directory, use Nix with flakes and a builder that supports `aarch64-linux`. While kvmkit is private, the Nix GitHub fetcher needs authorized read access to fetch either pinned revision. Keep credentials outside the checkout and the flake. On a native ARM Linux builder use `nix build .#image`. On macOS or x86 Linux use the full output path and a configured ARM Linux builder. Selecting the attribute alone does not provide a builder.

```sh
nix eval --no-update-lock-file --raw .#packages.aarch64-linux.image.drvPath
nix build --no-update-lock-file .#packages.aarch64-linux.image
(cd result && sha256sum --check SHA256SUMS)
```

Both outputs use [the current lock](flake.lock), which includes the version display and WebSocket shutdown fixes. In these builds the sign-in form accepts password manager autofill with the fixed `admin` label. `image` preserves the installed site settings, including the build epoch, but uses the updated binaries. For the exact installed pair, use [the recovery build](#reproduce-the-2026-12-31-installation).

The builder generates `SHA256SUMS` for `boot.img` and `rootfs.verity.img`. Check both files together before using them. For each installation, record the home-lab commit and output name privately and retain the build artifacts and checksums. Building, updating the lock and merging here never flash the device.

The **next release candidate** combines [the 10-second observation window](switch.nix) with the [optional collector](monitoring.md). Build it with `nix build --no-update-lock-file .#packages.aarch64-linux.image-next --out-link result-next` and run `(cd result-next && sha256sum --check SHA256SUMS)`. The longer window also delays feedback on a dark port. Without the collector token the service is skipped, so enabling monitoring later needs no image change. This candidate has not been installed.

### Reproduce the 2026-12-31 installation

The installed boot and root filesystem match `image` built with [kvmkit `9f0959f`](https://github.com/kelchm/kvmkit/commit/9f0959f82ca1fd7341ee2d3d7680f2048b70de47) and the complete [installation lock](installed-20261231.lock). Its kvmkit source NAR hash is `sha256-ue1SSqyLcJzl3saWOH7Rw+imaHuM6sGrqzMyl2lrSCs=`. Use the 3.5-second profile in [configuration.nix](configuration.nix) without the collector. Compare the rebuilt pair against the retained installation checksums as well as checking the generated manifest.

Use the installation lock for this build only. It preserves the original nixpkgs revision as well as the appliance source. Keep it unchanged when updating the default pin. If the flake or site profile has since changed, use the home-lab revision that introduced this installation lock.

```sh
nix build --no-update-lock-file --no-write-lock-file \
  --reference-lock-file ./installed-20261231.lock \
  .#packages.aarch64-linux.image --out-link result-installed
(cd result-installed && sha256sum --check SHA256SUMS)
```

## Isolated setup and recovery

1. Retain a private offline copy of the operator access configuration, verified host keys, device-specific backups and recovery instructions. Keep access to 1Password available without the cluster. Test the recovery path before any change that could strand the console.
2. Start on an isolated Ethernet link with separate power or an isolated PoE injector. With no `/persist/kvmkit/rack-active` marker the immutable bench profile gives `end0` link-local IPv4 and IPv6 only. Use a different IPv4 address in the same link-local subnet as [the bench profile](configuration.nix), or scoped IPv6 on the cable interface. Both profiles disable DHCP and router advertisements.
3. Use the upstream provisioning procedure for a fresh unit. Verify its SSH host key out of band. Keep separate pins for the vendor and replacement even though they reuse an IP. The operator's private SSH configuration uses a dedicated host-key file, strict checking and the 1Password agent. With `KVM_SSH_CONFIG` set to that configuration file, `ssh -F "$KVM_SSH_CONFIG" kvm-bench` selects the bench address, `kvm-direct` uses scoped IPv6 even with the rack profile active, and `kvm-rack` selects the management address. Recheck the interface scope when changing adapters. Stop on a host-key mismatch.
4. Provision the operator public key at runtime and verify a fresh login before removing any temporary key. Keep the separate web administrator credential in 1Password. On an isolated link authenticate any temporary TLS certificate against the certificate read over pinned SSH before using the UI. Keep web credentials, hashes, SSH keys, ACME state and peer identity outside Git, the Nix store and build outputs. The cluster's SOPS key is unnecessary for console recovery.
5. Install the scoped Cloudflare DNS-01 credentials from 1Password as a root-only environment file at `/persist/kvmkit/acme.env` (mode `0600`). Use a private transfer over the verified session, with no secrets on command lines or in logs. Defer ordering until online. If an offline attempt left an unregistered account, back up its state and distinguish it from a valid account before retrying. Verify the issued chain, renewal timer and certificate served after reboot. The rack Pi independently checks expiry.
6. Check the original unit is disconnected and the address is reserved. From the verified session create the empty, root-owned `/persist/kvmkit/rack-active` marker for rack use. Remove it to return to bench mode. Changes take effect on reboot. The marker selects a packaged network definition before networkd starts. No script or network file is loaded from writable state. Rack mode sets `10.32.20.10/24` with gateway and DNS `10.32.20.1`. If stranded, isolate the cable again and use scoped IPv6.
7. Check the [UniFi assignment and WAN policy](../../network/unifi/README.md#compute-rack-console) and [standalone NetBird peer](../../docs/runbooks/netbird-remote-access.md#glkvm-console-added-2026-11-11). Enroll a fresh identity with a short-lived, one-use key supplied privately at runtime, remove its temporary file immediately and confirm the key is spent or revoked. Preserve the device's peer state across updates. Never clone another appliance's identity. Test from away, since the home posture check excludes local clients.

## Update and rollback

The first installation committed rootfs B. Primary and recovery boot images both reference B. A is **not** a verified fallback, and cycling power will not restore vendor firmware. Before an update, read back the active and committed slots, recovery target and verified root state. Preserve the known-good slot and its boot path. Stop on any discrepancy or if recovery cannot be tested. Follow the [GL-RM1PE update guide at the pinned revision](https://github.com/kelchm/kvmkit/blob/06e986513abfe7a65e37763a2d10e2953f6b0df7/docs/guide/how-to/update-gl-rm1pe.md) to stage the verified pair on the inactive slot and boot a one-shot trial. Never write the build directory as a whole-disk image.

Both current builds require **operator confirmation**. Older candidates can promote automatically, so check the candidate for the confirmation unit before staging. Expect `trial`, the health service waiting for confirmation and `committed=0`. Verify the running identity, zero verity errors, persistence, fresh pinned SSH, trusted HTTPS sign-in, video, independent NetBird access and the HID inventory. With idle targets, check both switch directions and releases. There is no automatic timeout. Before confirmation, a normal reboot or independent reset returns to the unchanged primary.

Only after those checks, follow the guide to start `kvmkit-confirm-trial@<FIT_SHA256>.service` on the trial with the verified FIT digest recorded from the trusted build. This authorizes the primary write. Keep power connected and follow the guide if interrupted. Verify `primary`, matching active and default groups and `committed=1`. Reboot normally and repeat the checks. After promotion both boot images select the new build. Returning to an older build requires a verified reinstall.

For physical rollback, disconnect the replacement's Ethernet and power, move HDMI and Hotkey cabling to the retained unit and restore its network connection. Reverse any device-specific UniFi changes, check that only its own NetBird peer routes the console address, select the original SSH pin and verify HTTPS, input and monitoring against [the vendor runbook](../glkvm/README.md). Keep the replacement isolated for diagnosis. Restoring a stock dump is a separate operation.
