#!/bin/sh
set -eu
trap 'exit 0' TERM

# Builds cut off by an OOM kill or a reboot leave their scratch directories behind.
rm -rf /data/nix/var/nix/builds

# sshd needs its own user, a host key, and a root account that isn't locked.
{ cat /etc/passwd; echo 'sshd:x:998:998::/var/empty:/bin/false'; } >/tmp/passwd
{ grep -v '^root:' /etc/shadow; echo 'root::1::::::'; } >/tmp/shadow
mv -f /tmp/passwd /tmp/shadow /etc/
mkdir -p /var/empty
ssh-keygen -q -t ed25519 -N '' -f /etc/ssh_host_ed25519_key

# Nix can only bound the store by free disk space, so once a day drop whatever
# is over 100 GB. Anything removed is fetched or built again.
limit=100000000000
while :; do
    if [ -d /data/nix/store ]; then
        used=$(du -s --block-size=1 /data/nix/store | cut -f1)
        if [ "$used" -gt "$limit" ]; then
            nix store gc --max $((used - limit)) || true
        fi
    fi
    sleep 86400 &
    wait $!
done
