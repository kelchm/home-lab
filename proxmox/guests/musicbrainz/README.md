# MusicBrainz server (`musicbrainz`)

**Status:** live on `pve-sbx-2` since 2026-12-23 with lookups, search and daily replication working. Loaded from the 2026-12-16 full dump and the 2026-12-23 search indexes.

The official [`musicbrainz-docker`](https://github.com/metabrainz/musicbrainz-docker) composition: the MusicBrainz website and `/ws/2` web service, its PostgreSQL database, Solr search and Valkey. It gives Ritornel development a real MusicBrainz API on the home network, because the public one refuses much of that traffic.

It is separate from [`music-mirror`](../music-mirror/README.md), which holds a trimmed set of MusicBrainz tables beside Discogs data and is read over SQL. That database has no web service or search, and this server needs its own complete schema, so the two share no data.

## Applied VM specification

| Setting | Value |
|---|---|
| VMID / node | `311` on `pve-sbx-2` (`tags=lab`, `onboot=1`) |
| Guest | Debian 13 from template `9000`; 4 vCPU at `cpuunits=50`, so `netbird-router-2` on the same node wins under contention; 16 GiB RAM, no ballooning |
| OS disk (`scsi0`) | 24 GiB `local-lvm`, covered by `daily-backups` |
| Data disk (`scsi1`) | 500 GiB thin `local-lvm`, **`backup=0`**, XFS at `/srv/musicbrainz`; holds Docker's data root |
| Address | `10.32.21.101/24` on VLAN 21 |
| URL | `http://musicbrainz.home.kelch.io` (UniFi local A record), web service under `/ws/2` |
| Access | TCP 80 and 22 from Main (`10.32.10.0/24`) only; plain HTTP; no internet exposure |
| Upstream release | `v-2026-12-03.0`, checked out at `/opt/musicbrainz-docker` |

Everything on the data disk can be downloaded again, so nothing here needs a backup beyond the OS disk.

## Files

| File here | Installed as |
|---|---|
| `compose.home-lab.yml` | `/opt/musicbrainz-docker/local/compose/home-lab.yml` |
| `musicbrainz.env` | `/opt/musicbrainz-docker/.env` |
| `load.sh` | `/opt/musicbrainz/load.sh` |
| `nftables.conf` | `/etc/nftables.conf` |

Outside Git, the guest also has `/etc/docker/daemon.json` with `"data-root": "/srv/musicbrainz/docker"`, and a `docker.service` drop-in with `RequiresMountsFor=/srv/musicbrainz` so Docker never starts against an unmounted disk. Docker's published ports bypass the `input` chain, so `nftables.conf` also filters `forward`. After changing it, use `systemctl reload nftables`; a restart flushes Docker's rules too. `load.sh` needs Debian's `aria2` package.

## Operations

Run these on the guest, in `/opt/musicbrainz-docker`:

```sh
sudo docker compose ps
sudo docker compose restart musicbrainz
sudo docker compose logs --tail 50 musicbrainz
```

### Load

`load.sh db` is for an empty database only. `load.sh search` works for the first load and for later refreshes. Both take hours, so run them detached:

```sh
sudo systemd-run --collect --unit=mb-load-search /opt/musicbrainz/load.sh search
sudo journalctl -fu mb-load-search -o cat
```

`load.sh` downloads in three segments because one connection to MetaBrainz reaches only about 1 MB/s from here. Six connections drew HTTP 503 from their server, so don't raise it. If it is interrupted, run it again: it resumes the same set for as long as MetaBrainz still hosts it. A file that fails its MD5 check is removed, so the next run fetches it again. It also corrects a fault in upstream's index loader, which reported success for a restore that Solr had refused.

To rebuild after losing the data disk:

1. Mount a new XFS disk at `/srv/musicbrainz` and start Docker.
2. Restore the token from 1Password to `/srv/musicbrainz/secrets/metabrainz_access_token`. Compose needs the file to exist.
3. Run `sudo docker compose build` in `/opt/musicbrainz-docker`.
4. Run `load.sh db search`, detached as above.

Solr's very first start can take half an hour, which the download normally hides. If the database import itself is interrupted, it can't be resumed. Run `sudo docker compose down`, remove the `musicbrainz-docker_pgdata` volume, and run `load.sh db` again, or `load.sh db search` if the search indexes aren't loaded yet.

MetaBrainz's scripts ask whether the data is for commercial use. The owner answered non-commercial on 2026-12-23, recorded as `.for-non-commercial-use` in the `dbdump` volume. Revisit that if Ritornel becomes a business: the core data is CC0, but the derived tables (tags, ratings) are CC BY-NC-SA 3.0.

### Update

Read the [release notes](https://github.com/metabrainz/musicbrainz-docker/releases) first, because a schema change needs extra steps. For an ordinary release:

```sh
cd /opt/musicbrainz-docker
sudo git fetch --tags && sudo git checkout NEW_TAG
sudo docker compose build --pull && sudo docker compose up -d
```

Then update the release in this file.

### Replication

The `replication-cron` override runs `replication.sh` in the web container daily at 03:00 UTC, and `replication-token` gives it the MetaBrainz Live Data Feed token. The token is at `/srv/musicbrainz/secrets/metabrainz_access_token` (`0600`, root), which backups skip; the authoritative copy is `musicbrainz-live-data-feed` in the 1Password vault `Project - home-lab`. To see how current the data is, and what the last run did:

```sh
sudo docker compose exec -T db psql -U musicbrainz musicbrainz_db -c 'select * from musicbrainz.replication_control'
sudo docker compose exec -T musicbrainz tail -n 30 mirror.log
```

The log rotates daily, so look in `mirror.log.1` if `mirror.log` is missing. Recreating the container clears both.

To replicate now, run `sudo systemd-run --collect --unit=mb-replicate --working-directory=/opt/musicbrainz-docker docker compose exec -T musicbrainz replication.sh`.

### Search freshness

During a first load, searches return HTTP 200 with zero results rather than an error.

Replication updates the database but not the search indexes, so refresh those with `load.sh search`. While the two have different dates, a search can return an entity that a lookup doesn't have yet, or miss one it does. MetaBrainz calls live indexing unstable, so it is off.

A refresh has not been run yet. It downloads about 69 GB and, by estimate, briefly needs about 230 GB free for the archives, the unpacked recording index and the old one, which is why the data disk is larger than MetaBrainz's recommended 350 GB.

## First load (2026-12-23)

| Step | Result |
|---|---|
| Database download | 8.2 GiB, about 2.8 MB/s |
| Database import | 71 minutes: 224 tables, 405 million rows, then keys and indexes |
| Materialized tables | 15 minutes |
| Replication catch-up | 186 hourly packets in 3 hours 9 minutes |
| Search download | 69 GB of archives, about 3 MB/s |
| Search restore | 11 minutes for 15 collections |
| Disk used afterwards | 204 GB: 84 GB PostgreSQL, 107 GB Solr |

Checked from Main (`10.32.10.0/24`) while the search download was running: an artist lookup took 0.19 s and a release with recordings, credits and labels 0.24–0.34 s. A burst of 300 release lookups, 20 at a time, returned 300 HTTP 200s at 45 requests per second (p50 0.43 s, p95 0.52 s). Ports 5000, 5432, 6379 and 8983 were closed, and `music-mirror`, on the same VLAN, could not connect.

Searches took 0.35–0.95 s cold and 0.09 s for a repeated artist search. Broad recording searches are the slow case: 100 different ones, 10 at a time, all succeeded with p50 1.6 s and p95 4.2 s. After a guest reboot, lookups and then search came back without help in about a minute.

On `pve-sbx-2`, the load left no kernel NVMe or PCIe errors, SMART warnings or media errors, and the thin pool at 25%.

## Throttling

The composition does not limit requests. MetaBrainz throttles its public service in front of the server, and the server's own code has no limiter; it answers 503 only for a backend timeout, a failed search or read-only mode.

To test how a client handles throttling later, put a small reverse proxy on another port of this guest, for example nginx with `limit_req` and `limit_req_status 503`, plus a `Retry-After` header on the 503 response. Port 80 then stays unthrottled. Nothing like that is installed.
