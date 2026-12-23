#!/usr/bin/env bash
# Long-running loads for the musicbrainz guest. Run detached so they outlive the SSH session:
#   sudo systemd-run --unit=mb-load /opt/musicbrainz/load.sh db search
# Follow with: sudo journalctl -fu mb-load -o cat
set -euo pipefail
cd /opt/musicbrainz-docker

BASE=https://data.metabrainz.org/pub/musicbrainz/data

# Upstream's fetch scripts use one connection, which reaches only about 1 MB/s
# from here, and start over if a newer set is published before they finish. This
# stays on the set it started with. Six segments drew 503s, so use three.
prefetch() { # <remote dir> <volume> <file name regex>
  local remote=$1 dir stamp owner
  dir=$(docker volume inspect -f '{{.Mountpoint}}' "musicbrainz-docker_$2")
  owner=$(stat -c %u:%g "$dir")
  stamp=$(curl -fsS "$BASE/$remote/LATEST")
  if [ "$(cat "$dir/LATEST" 2>/dev/null)" != "$stamp" ]; then
    find "$dir" -maxdepth 1 -type f ! -name '.for-*' -delete
    echo "$stamp" > "$dir/LATEST"
  fi
  echo "$(date): fetching $remote $stamp"
  curl -fsS "$BASE/$remote/$stamp/MD5SUMS" | tr -d '*' | awk '{print $1 "  " $2}' |
    grep -E "  $3\$" > "$dir/MD5SUMS"
  awk -v base="$BASE/$remote/$stamp/" '{print base $2}' "$dir/MD5SUMS" |
    aria2c -i - -d "$dir" -j1 -x3 -s3 -k1M -c --max-tries=0 --retry-wait=30 --file-allocation=none \
      --auto-file-renaming=false --console-log-level=warn --show-console-readout=false --summary-interval=60
  (cd "$dir" && md5sum -c MD5SUMS)
  chown "$owner" "$dir"/*
}

load_db() { # First load only: imports the latest full dump into an empty database.
  prefetch fullexport dbdump 'mbdump(-cdstubs|-cover-art-archive|-derived|-event-art-archive|-stats|-wikidocs)?\.tar\.bz2'
  docker compose run --rm -T musicbrainz createdb.sh
  echo "$(date): import done; building materialized tables"
  docker compose run --rm -T musicbrainz \
    bash -c 'carton exec -- ./admin/BuildMaterializedTables --database=MAINTENANCE all'
  docker compose up -d
}

load_search() { # First load or refresh: replaces every collection with the latest prebuilt index.
  docker compose up -d search
  prefetch solr-backups solrdump '[a-z-]+\.tar\.zst'
  docker compose exec -T search load-backup-archives
  docker compose exec -T search remove-backup-archives
}

[ $# -gt 0 ] || { echo "usage: $0 db|search ..." >&2; exit 64; }
for step in "$@"; do
  case "$step" in db | search) ;; *) echo "unknown step: $step" >&2; exit 64 ;; esac
done
for step in "$@"; do
  "load_$step"
  echo "$(date): $step load complete"
done
