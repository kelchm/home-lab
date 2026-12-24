#!/bin/sh
# stall-watch-v2.py passes `-W 5000`, which is 5 s on macOS but 5000 s with iputils.
# One lost reply would block the watch for over an hour. Rewrite only that value.
if [ "$1 $2 $3 $4" = "-c 1 -W 5000" ]; then
  shift 4
  set -- -c 1 -W 5 "$@"
fi
exec /usr/bin/ping "$@"
