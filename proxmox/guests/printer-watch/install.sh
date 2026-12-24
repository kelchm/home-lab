#!/bin/bash
# Run on the guest as root, from a directory holding this directory's files plus the
# scripts, env file and artifacts/ directory from the private monitoring repository.
# Never starts the console watch.
set -euo pipefail
cd "$(dirname "$0")"

if [ "$(systemctl is-active printer-stall-watch.service)" = active ]; then
  echo "the console watch is running; replacing its files would mask it. Stopping." >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -yq --no-install-recommends qemu-guest-agent nftables iputils-ping python3
systemctl start qemu-guest-agent
timedatectl set-timezone America/New_York

id printer-watch >/dev/null 2>&1 ||
  useradd --system --home-dir /var/lib/printer-watch --no-create-home --shell /usr/sbin/nologin printer-watch
install -d -o printer-watch -g printer-watch -m 0755 /var/lib/printer-watch
install -d -m 0755 /opt/printer-watch/shim /etc/printer-watch /usr/local/lib/systemd/system
install -m 0644 ping-logger.py stall-watch-v2.py /opt/printer-watch/
cp -R --no-preserve=all artifacts /opt/printer-watch/
install -m 0644 stall-watch.env /etc/printer-watch/stall-watch.env
install -m 0755 ping-shim.sh /opt/printer-watch/shim/ping

nft -c -f nftables.conf
install -m 0644 nftables.conf /etc/nftables.conf
systemctl enable --now nftables
systemctl reload nftables

# Units live outside /etc/systemd/system so that `systemctl mask` can work.
install -m 0644 printer-census.service printer-stall-watch.service /usr/local/lib/systemd/system/
systemctl mask printer-stall-watch.service
systemctl daemon-reload
systemctl enable --now printer-census.service
