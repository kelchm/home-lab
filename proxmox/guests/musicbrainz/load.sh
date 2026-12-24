#!/usr/bin/env bash
# Long-running loads for the musicbrainz guest. Run detached so they outlive the SSH session:
#   sudo systemd-run --collect --unit=mb-load /opt/musicbrainz/load.sh db search
# Follow with: sudo journalctl -fu mb-load -o cat
set -euo pipefail
cd /opt/musicbrainz-docker

BASE=https://data.metabrainz.org/pub/musicbrainz/data

# Upstream's fetch scripts use one connection, which reaches only about 1 MB/s
# from here. Six segments drew 503s, so use three. Archives stay in the volume
# until they are loaded, so a rerun resumes the same set while MetaBrainz still
# has it, even if a newer one is out.
prefetch() { # <remote dir> <volume> <file name regex>
  local remote=$1 dir stamp owner code sum name bad=
  dir=$(docker volume inspect -f '{{.Mountpoint}}' "musicbrainz-docker_$2")
  owner=$(stat -c %u:%g "$dir")
  stamp=
  if compgen -G "$dir/*.tar.*" >/dev/null; then
    stamp=$(cat "$dir/LATEST")
    code=$(curl -sS --retry 5 -o /dev/null -w '%{http_code}' "$BASE/$remote/$stamp/MD5SUMS") || true
    case "$code" in
      200) ;;
      404 | 410) stamp= ;; # no longer hosted, so start on the latest set
      *) echo "cannot check $remote $stamp (HTTP $code); keeping the archives" >&2; return 1 ;;
    esac
  fi
  if [ -z "$stamp" ]; then
    stamp=$(curl -fsS --retry 5 "$BASE/$remote/LATEST")
    find "$dir" -maxdepth 1 -type f ! -name '.for-*' -delete
    echo "$stamp" > "$dir/LATEST"
  fi
  echo "$(date): fetching $remote $stamp"
  curl -fsS --retry 5 "$BASE/$remote/$stamp/MD5SUMS" | tr -d '*' | awk '{print $1 "  " $2}' |
    grep -E "  $3\$" > "$dir/MD5SUMS"
  awk -v base="$BASE/$remote/$stamp/" '{print base $2}' "$dir/MD5SUMS" |
    aria2c -i - -d "$dir" -j1 -x3 -s3 -k1M -c --max-tries=0 --retry-wait=30 --file-allocation=none \
      --auto-file-renaming=false --console-log-level=warn --show-console-readout=false --summary-interval=60
  # aria2 never re-downloads a file of the right size, so drop any that fail.
  while read -r sum name; do
    if ! (cd "$dir" && echo "$sum  $name" | md5sum -c -); then
      rm -f "$dir/$name" "$dir/$name.aria2"
      bad=1
    fi
  done < "$dir/MD5SUMS"
  [ -z "$bad" ] || { echo "removed files that failed their checksum; run again to fetch them" >&2; return 1; }
  chown "$owner" "$dir"/*
}

load_db() { # First load only: imports the latest full dump into an empty database.
  docker compose create # creates the volumes
  prefetch fullexport dbdump 'mbdump(-cdstubs|-cover-art-archive|-derived|-event-art-archive|-stats|-wikidocs)?\.tar\.bz2'
  docker compose run --rm -T musicbrainz createdb.sh
  echo "$(date): import done; building materialized tables"
  docker compose run --rm -T musicbrainz \
    bash -c 'carton exec -- ./admin/BuildMaterializedTables --database=MAINTENANCE all'
  docker compose run --rm -T --no-deps musicbrainz bash -c 'rm -f /media/dbdump/mbdump*.tar.bz2'
  docker compose up -d
}

load_search() { # First load or refresh: replaces every collection with the latest prebuilt index.
  docker compose up -d search
  prefetch solr-backups solrdump '[a-z-]+\.tar\.zst'
  # Upstream's loader (mb-solr 4.1.0) takes any Solr status containing a 0, such
  # as 400 or 500, as success. Run a copy that requires exactly 0.
  docker compose exec -T search bash -euo pipefail -c '
    fixed=/tmp/load-backup-archives
    sed "s/)\" =~ 0 \]\]/)\" == 0 ]]/" "$(command -v load-backup-archives)" > "$fixed"
    grep -q "responseHeader.status)\" == 0 \]\]" "$fixed" ||
      { echo "load-backup-archives changed upstream; recheck its status test" >&2; exit 1; }
    bash "$fixed"' < /dev/null
  docker compose exec -T search remove-backup-archives < /dev/null
}

[ $# -gt 0 ] || { echo "usage: $0 db|search ..." >&2; exit 64; }
for step in "$@"; do
  case "$step" in db | search) ;; *) echo "unknown step: $step" >&2; exit 64 ;; esac
done
exec 9> /run/lock/musicbrainz-load
flock -n 9 || { echo "another load is already running" >&2; exit 75; }
for step in "$@"; do
  "load_$step"
  echo "$(date): $step load complete"
done
