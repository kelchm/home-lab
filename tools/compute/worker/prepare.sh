#!/bin/sh
# Only the fixed setup step sees the parent directory.
set -eu
test "$(date +%s)" -lt "$LAB_END" || { echo "Window closed" >&2; exit 1; }
if [ "$LAB_RECIPE" = tensorfold-smoke ]; then
    # Pilot thresholds, in addition to the operator's isolation and recovery checks.
    awk '/^MemAvailable:/ {found = ($2 >= 32*1024*1024)} END {exit !found}' /proc/meminfo ||
        { echo "Need 32 GiB available before building" >&2; exit 1; }
    df -Pk /runs | awk 'NR == 2 {ok = ($4 >= 80*1024*1024)} END {exit !ok}' ||
        { echo "Need 80 GiB of free scratch space" >&2; exit 1; }
fi
# The Job UID survives a lost client and identifies the run after pod garbage collection.
mkdir -p "/runs/$JOB_UID"
mkdir -m 700 "/runs/$JOB_UID/$POD_UID"
chown 1000:1000 "/runs/$JOB_UID/$POD_UID"
if [ "${LAB_STAGE:-}" != check ]; then
    chown 1000:1000 /cache
fi
