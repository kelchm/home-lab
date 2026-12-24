#!/usr/bin/env bash
# Install or update the boot script that keeps the GLKVM's vendor remote access
# off, from a workstation. Takes effect immediately; no service the console uses
# is restarted. Safe to rerun.
set -euo pipefail

if (( $# > 1 )); then
    echo "usage: $0 [SSH_TARGET]" >&2
    exit 2
fi

target=${1:-root@10.32.20.10}
src=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

ssh -o BatchMode=yes "$target" '
    set -eu
    boot=/etc/kvmd/user/scripts/S30vendor-cloud-off
    mkdir -p /etc/kvmd/user/scripts
    cat >"$boot.new"
    chmod 0755 "$boot.new"
    mv -f "$boot.new" "$boot"
    "$boot" start
    sleep 1
    "$boot" check
' <"$src/S30vendor-cloud-off"
