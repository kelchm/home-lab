#!/usr/bin/env bash
# Start a built image the way the cluster does, read-only and unprivileged, on a
# throwaway SQLite store. Then save, find and fetch one dataset with its own CLI.
set -euo pipefail
image="$1"
name="hangar-smoke-$$"
work="$(mktemp -d "${TMPDIR:-/tmp}/hangar-smoke.XXXXXX")"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
password="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
hardened=(--read-only --cap-drop ALL --security-opt no-new-privileges:true --tmpfs /tmp:mode=1777)

docker run -d --name "$name" "${hardened[@]}" \
  --tmpfs /var/lib/hangar:mode=1777 --tmpfs /var/cache/hangar:mode=1777 -p 127.0.0.1::8080 \
  -e HANGAR_SERVER_PUBLIC_URL=http://127.0.0.1:8080 -e HANGAR_SECURITY_BOOTSTRAP_ADMIN_PASSWORD="$password" \
  "$image" >/dev/null
url="http://$(docker port "$name" 8080/tcp)"
for _ in $(seq 60); do curl -fsS -o /dev/null "$url/readyz" 2>/dev/null && break; sleep 1; done
curl -fsS -o /dev/null "$url/readyz"

touch "$work/cookies"
api() {
  local csrf; csrf="$(awk 'tolower($6) ~ /csrf/ {print $7}' "$work/cookies")"
  curl -fsS -b "$work/cookies" -c "$work/cookies" -H 'Content-Type: application/json' \
    -H 'Origin: http://127.0.0.1:8080' -H "X-CSRF-Token: $csrf" -d "$2" "$url/api/hangar/v1$1"
}
api /auth/login "{\"username\":\"hangar-admin\",\"password\":\"$password\"}" >/dev/null
token="$(api /me/tokens '{"name":"smoke","scope":"write"}' | jq -r .secret)"
cli() {
  docker run --rm "${hardened[@]}" --network "container:$name" --user "$(id -u):$(id -g)" -v "$work:/work" \
    -e HOME=/tmp -e HANGAR_CLI_URL=http://127.0.0.1:8080 -e HANGAR_CLI_TOKEN="$token" "$image" "$@"
}

mkdir "$work/set"
printf -- '---\npretty_name: Dawn Chorus\ndescription: Before sunrise\ntags: [marshland]\n---\n# Recordings\n' > "$work/set/README.md"
head -c 70000000 /dev/urandom > "$work/set/data.bin" # over 64 MiB, so it goes up in parts
cli push /work/set datasets/hangar-admin/one --create >/dev/null 2>&1
# A background job reads the card just after the push.
for _ in $(seq 20); do
  found="$(cli search 'chorus marshland' --type dataset --json | jq -r '[.items[].id] | join(" ")')"
  [[ "$found" == hangar-admin/one ]] && break
  sleep 1
done
[[ "$found" == hangar-admin/one ]] || { echo "search found: '$found'" >&2; exit 1; }
shown="$(curl -fsS -H "Authorization: Bearer $token" "$url/api/hangar/v1/repos?type=dataset" | jq -r '.items[0].summary | .title + ": " + .description')"
[[ "$shown" == "Dawn Chorus: Before sunrise" ]] || { echo "the list shows: '$shown'" >&2; exit 1; }
cli pull datasets/hangar-admin/one --to /work/out >/dev/null 2>&1
cmp "$work/set/data.bin" "$work/out/data.bin"

# The licences, upstream's notices and the list of changes travel with the binary.
docker cp "$name:/usr/share/doc/hangar" "$work/doc" >/dev/null
for file in LICENSE NOTICE MODIFICATIONS.md licences/Ollama.txt licences/SecLists.txt; do
  [[ -s "$work/doc/$file" ]] || { echo "missing /usr/share/doc/hangar/$file" >&2; exit 1; }
done
echo "$(cli version): saved, listed with its title, found by title and tag, and fetched a dataset."
