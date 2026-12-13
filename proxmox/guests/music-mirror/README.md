# Music Metadata Mirror (`music-mirror`)

**Status:** Prepared in Git ([#1842](https://github.com/kelchm/home-lab/issues/1842)); not yet provisioned live on `pve-sbx-3`, Athena, or UniFi. Merging this directory changes no host.

Self-hosted, LAN-only PostgreSQL 18 mirror holding public CC0 music metadata dumps (MusicBrainz core `mbdump`, Discogs monthly XML dumps + exact-link crosswalk, and optional later music-filtered Wikidata/Wikipedia extracts) to back Ritornel's lab experiments without public API rate limits or workstation clutter.

## Target VM specification

| Setting | Planned value |
|---|---|
| VMID | `310` (lab range `300–399`; avoids `300`/`301` which retain historical archives on `backups-pve-sbx`) |
| Node | `pve-sbx-3` (pinned; idle SN770 NVMe) |
| Guest OS | Debian 13 (`debian-13-cloud-template`, VMID `9000`) |
| Compute | 4 vCPU (`host` or `x86-64-v2-AES`), 20 GiB RAM |
| OS disk (`scsi0`) | `24 GiB` `local-lvm` (VirtIO SCSI single, `discard=on`, `ssd=1`) |
| Data disk (`scsi1`) | `320 GiB` `local-lvm` (VirtIO SCSI single, `discard=on`, `ssd=1`, **`backup=0`**) mounted at `/srv/music-mirror` |
| Workloads NIC (`net0`) | `vmbr0`, VLAN 21, static `10.32.21.33/24` (System 3 member 3), default gateway `10.32.21.1` |
| Storage NIC (`net1`) | `vmbr0`, VLAN 25, static `10.32.25.33/24`, no gateway (`never-default`), L2-only to Athena `10.32.25.5` |
| Hostname / DNS | `music-mirror.home.kelch.io` → `10.32.21.33` (UniFi local A record); `music-mirror-storage.home.kelch.io` → `10.32.25.33` |
| Backup posture | `scsi0` (`24 GiB` OS disk) kept in local Athena `daily-backups` when `pve-sbx-3` has no other selected guest; `scsi1` (`320 GiB` data disk) always `backup=0`; no `persistent` tag; **never** in Kopia/B2 |
| Postgres image | `docker.io/library/postgres:18.7-trixie` pinned by digest; Renovate holds major upgrades |

`pve-sbx` SN770 storage qualification remains open in [#1507](https://github.com/kelchm/home-lab/issues/1507). Because every byte in PostgreSQL is reproducible from archived CC0 dumps on Athena, this mirror carries no irreplaceable state. Run the routine `pve-sbx-3` SMART, kernel AER, and `lvs` thin-pool checks from [`proxmox/README.md`](../../README.md#routine-checks) before and after the first bulk load and record the evidence in `#1507` and `#1842`.

## Repository boundary

- **`home-lab` (this directory):** VM definition, Docker Compose, `postgresql.conf`, `pg_hba.conf`, role/extension bootstrap (`init/01-roles.sh`), Renovate guard, and operational procedures.
- **`ritornel`:** Trimmed MusicBrainz `mbdump` DDL (headerless `COPY` keeping upstream column order and asserting `SCHEMA_SEQUENCE = 31`), compiled Discogs XML streaming loader, `medium_sig` duration-vector + crosswalk SQL, and query latency benchmarks.

## Provisioning procedure

1. **Create the Athena dump archive share (outside Kopia):** In DSM on Athena (`10.32.20.5`), create shared folder `music-metadata-dumps` on `/volume1` (do **not** mount it in [`synology/offsite-backup/compose.yaml`](../../../synology/offsite-backup/compose.yaml)). Add an NFSv4.1 export rule admitting only `10.32.25.33` (Read/Write while archiving dumps, or switch to Read-Only once a snapshot is pinned).
2. **Pre-provision checks on `pve-sbx-3`:** Run the routine cluster, SMART, AER, and `lvs` thin-pool checks from [`proxmox/README.md`](../../README.md#routine-checks). Confirm `pve-sbx-3` has zero NVMe/AER errors and ~794 GiB free on `local-lvm`.
3. **Configure `daily-backups` scope before first boot:** Check the live `daily-backups` guest selection on `pve-sbx-3` first. Because [`proxmox/monitoring/backup-metrics/README.md`](../../monitoring/backup-metrics/README.md) expects every node to report a scheduled completion, prefer keeping VM `310`'s small `24 GiB` OS disk (`scsi0`) in local Athena `daily-backups` while setting **`backup=0`** on the `320 GiB` data disk (`scsi1`) whenever `pve-sbx-3` has no other selected guest (nothing in `backups-pve-sbx` goes to Kopia). Only add `310` to `daily-backups`'s `exclude` list if another guest is selected on `pve-sbx-3` or after verifying empty-node completion metrics remain green. Tag the VM `lab` and omit `persistent` so `PVEPersistentGuestNotBackedUp` stays silent.
4. **Clone, migrate, and configure VM `310` on `pve-sbx-3`:** Template `9000` lives on `pve-sbx-1`'s `local-lvm`, so clone locally first (`qm clone 9000 310 --name music-mirror --full 1 --storage local-lvm` on `pve-sbx-1`), migrate the stopped VM to `pve-sbx-3` (`qm migrate 310 pve-sbx-3 --with-local-disks`), and only then resize `scsi0` to `24G` and attach `scsi1` `320 GiB` on `pve-sbx-3` (`local-lvm:320,backup=0,discard=on,ssd=1`). Configure 4 vCPU (`x86-64-v2-AES`), 20 GiB RAM, `net0` VLAN 21 `10.32.21.33/24` (gw `10.32.21.1`), `net1` VLAN 25 `10.32.25.33/24` (no default route), `agent=1`, and serial console. Inside the guest, format `scsi1` as ext4 or xfs, persist it in `/etc/fstab` by UUID at `/srv/music-mirror` (`defaults,noatime,discard`), and persist Athena's `10.32.25.5:/volume1/music-metadata-dumps` in `/etc/fstab` at `/mnt/music-metadata-dumps` as hard NFSv4.1 (`nfsvers=4.1,hard,_netdev,nofail`). Set `net.ipv4.ip_nonlocal_bind=1` via `/etc/sysctl.d/99-music-mirror.conf` so PostgreSQL can bind `10.32.21.33` cleanly across early-boot races, and add `/etc/systemd/system/docker.service.d/wait-music-mirror.conf` with `[Unit]\nRequiresMountsFor=/srv/music-mirror` followed by `systemctl daemon-reload` so Docker never restarts PostgreSQL against an unmounted root-disk directory after a reboot.
5. **Add UniFi local DNS:** Add static A record `music-mirror.home.kelch.io` → `10.32.21.33` (and `music-mirror-storage.home.kelch.io` → `10.32.25.33`) in UniFi local DNS.
6. **Guest firewall and TLS:** Install Docker Engine + Compose plugin and `nftables` (or `ufw`). Allow SSH (TCP 22) and TCP 5432 from Main workstations (`10.32.10.0/24`, including Hyperion at `10.32.10.10`) on `net0`; deny inbound connections on `net1` (VLAN 25). Generate a local CA + server TLS keypair (or Let's Encrypt DNS-01 cert) under `/srv/music-mirror/tls/{server.crt,server.key}` owned by UID/GID `999:999` (`0600` on `server.key`) with SAN `DNS:music-mirror.home.kelch.io,IP:10.32.21.33`, and copy the CA/server certificate to Hyperion for `verify-full` verification.
7. **Credentials and deploy:** Create `/srv/music-mirror/.env` (`0600`, root-owned; save authoritative values in 1Password) with `POSTGRES_PASSWORD`, `MIRROR_LOADER_PASSWORD`, and `RITORNEL_RO_PASSWORD`. Stage this directory at `/opt/music-mirror`, create `/srv/music-mirror/{pgdata,staging,metrics}`, and start PostgreSQL:

```sh
cd /opt/music-mirror
sudo docker compose config --quiet
sudo docker compose up -d
sudo docker exec -u postgres -it music-mirror-postgres psql -d music_mirror -c '\du'
```

Confirm both `mirror_loader` and `ritornel_ro` appear in `\du` (always run `docker exec` with `-u postgres` because `pg_hba.conf` uses `peer` on the Unix socket). If first initialization failed (for example due to a missing `.env` password) and `restart: unless-stopped` restarted the container onto an initialized cluster without roles, run `sudo docker compose down`, remove `/srv/music-mirror/pgdata/18` (safe only before any data is loaded), fix `.env`, and run `sudo docker compose up -d` again.

8. **Verify access boundaries and backup hygiene:**
   - From Hyperion (`10.32.10.10`): confirm `psql "host=music-mirror.home.kelch.io port=5432 dbname=music_mirror user=ritornel_ro sslmode=verify-full sslrootcert=/path/to/music-mirror-ca.crt"` connects, verifies the server certificate/hostname over TLS 1.3, and cannot modify mirror data or write objects (`CREATE TABLE`, `INSERT`, large-object creation via `lo_from_bytea()`, and `nextval()` are denied; note PostgreSQL still allows a role to alter its own session defaults or password).
   - Confirm `mirror_loader` and `postgres` logins from Hyperion are rejected by `pg_hba.conf`, and that `ss -tlnp` shows port `5432` bound only to `10.32.21.33` and `127.0.0.1` (never `10.32.25.33`).
   - Confirm after the next 05:00 `daily-backups` run that `PVEBackupStale` remains green on `pve-sbx-3` and verify in the `vzdump` task log (or extracted archive config) that `scsi1` was explicitly excluded (`backup=0`) and zero `scsi1` data was written to `backups-pve-sbx`.

## Loading, refreshing, and dress-rehearsal metrics

Run full Step 0a (`mbdump`) and Step 0b (Discogs XML) loads **detached on the VM** (not streamed over Hyperion's Wi-Fi). Rebuild **one source at a time** so peak disk stays around ~180–195 GB on the 320 GiB data disk:

1. Download verified compressed dumps once (respecting Discogs rate limits; resume on failure) and archive them under `/volume1/music-metadata-dumps/<YYYY-MM>/` on Athena; access them from the VM at `/mnt/music-metadata-dumps/<YYYY-MM>/` (~21 GB total: ~7.8 GB `mbdump` + ~12.7 GB Discogs XML).
2. As `mirror_loader` on `127.0.0.1:5432`, create the staging schema (`CREATE SCHEMA IF NOT EXISTS <source>_next;`) and load each table in a single transaction with `wal_level = minimal` already active (`BEGIN; CREATE TABLE <source>_next.<table> (...); COPY ... WITH (FREEZE); COMMIT;`) with per-session `SET maintenance_work_mem = '2GB'` (or `'4GB'`).
3. Build indexes, run `ANALYZE`, verify row counts and sample lookups, and swap schemas atomically with a short `lock_timeout` (`init/01-roles.sh` already configures default privileges so `ritornel_ro` gets `USAGE` on schemas and `SELECT` on tables/sequences created by `mirror_loader`). Rebuild the `crosswalk` schema against the swapped tables, drop `<source>_old`, then repeat for the second source.
4. Record dress-rehearsal metrics under `/srv/music-mirror/metrics/` and `#1842`: download/parse/`COPY`/index timings, per-table/index disk sizes (`pg_total_relation_size`) and peak disk during swap, peak and steady-state RAM, cold and warm p50/p95 query latency (1-, 4-, 10-, and 12-track lookups), and pre/post `pve-sbx-3` SMART/AER/`lvs` results.
