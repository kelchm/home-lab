# Printer monitoring (`printer-watch`)

**Status:** live on `pve-sbx-1` since 2026-12-24. The ping census is running. The console watch is installed but masked until it takes over from the workstation that runs it now.

A small VM for two long-running Python scripts that monitor a printer on the IoT network at `10.32.90.10`. They ran in terminal sessions on a workstation and stopped whenever those sessions did. The scripts and their settings come from a private repository and are not copied here.

## Applied VM specification

| Setting | Value |
|---|---|
| VMID / node | `201` on `pve-sbx-1` (`tags=monitoring;persistent`, `onboot=1`, `startup=order=30,up=15`; not an HA resource) |
| Guest | Debian 13, full clone of template `9000`; 1 vCPU, 1 GiB RAM, no ballooning |
| Disk | 8 GiB `local-lvm`, covered by `daily-backups` |
| Address | Static `10.32.10.40/24` on VLAN 10 (Main), gateway and resolver `10.32.10.1`, IPv6 blocked by the guest firewall; no DNS record |
| Access | SSH as `kelchm` with the `personal:home-lab` key, from Main only |
| Time zone | `America/New_York`, because the scripts log local time without an offset |

## Why it is on Main

UniFi blocks routed traffic into the Untrusted zone, which holds IoT, except for named rules. `Main to Untrusted` is the only one that covers this printer, so a guest on Workloads or Infra Mgmt cannot reach it. VLAN 10 is already on every node's guest trunk, so this placement needed no UniFi change. The guest routes to the printer through `10.32.10.1` and is never on the printer's own network segment.

Main is more trusted than this guest needs, so [`nftables.conf`](nftables.conf) limits what it can start: ping and TCP 23 to the printer, DNS and ping to the gateway, and the internet for updates and time. It rejects every other private address. The alternative is VLAN 21 with a UniFi rule for this one source and destination.

## Services

| Unit | Script | Log | State |
|---|---|---|---|
| `printer-census.service` | `ping-logger.py`, one ping per second | `/var/lib/printer-watch/ping-census.log` | Enabled and running |
| `printer-stall-watch.service` | `stall-watch-v2.py`, one long console session | Set in `/etc/printer-watch/stall-watch.env` | Masked |

Both run as the unprivileged `printer-watch` user with `Restart=always`. Logs are not rotated.

The printer accepts one console session. Never test TCP 23 from this guest or anywhere else, and stop the current watch before starting this one:

```sh
sudo systemctl unmask printer-stall-watch
sudo systemctl enable --now printer-stall-watch
```

`Restart=always` makes the watch log in again five minutes after it exits, including when the script stops on purpose. To make it stay stopped instead, run `sudo systemctl edit printer-stall-watch` before starting it and set `Restart=no` under `[Service]`.

[`ping-shim.sh`](ping-shim.sh) is on that unit's `PATH` only. The script passes `ping -W 5000`, which means 5 seconds on macOS and 5000 seconds on Linux.

A lost ping logs `MISS rc=1` here. On macOS the same event logs `MISS rc=2`.

## Install or update

Copy this directory to the guest together with `ping-logger.py`, `stall-watch-v2.py`, `stall-watch.env` and the `artifacts/` files the watch reads by relative path, then run `sudo bash install.sh` there ([source](install.sh)). It masks the console watch each time and refuses to run while the watch is active. An already running census keeps its old code until `sudo systemctl restart printer-census`.
