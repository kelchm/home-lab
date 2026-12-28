#!/usr/bin/env bash
# Start a built image the way the cluster does, read-only and unprivileged, with
# made-up keys. It must list exactly the read-only Browse tools. Calls no eBay API.
set -euo pipefail
image="$1"
name="ebay-mcp-smoke-$$"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
fail() { echo "$*" >&2; docker logs "$name" >&2 2>/dev/null || true; exit 1; }
hardened=(--read-only --cap-drop ALL --security-opt no-new-privileges:true)

# Without keys it stops at once and names the missing setting.
if output="$(docker run --rm "${hardened[@]}" "$image" 2>&1)"; then fail "started without keys"; fi
[[ "$output" == *"EBAY_CLIENT_ID is missing"* ]] || fail "unexpected error without keys: $output"

docker run -d --name "$name" "${hardened[@]}" -p 127.0.0.1::8000 \
  -e EBAY_CLIENT_ID=smoke -e EBAY_CLIENT_SECRET=smoke -e EBAY_ENVIRONMENT=production "$image" >/dev/null
url="http://$(docker port "$name" 8000/tcp)"
for _ in $(seq 30); do curl -fsS -o /dev/null "$url/healthz" 2>/dev/null && break; sleep 1; done
curl -fsS -o /dev/null "$url/healthz" || fail "no answer on /healthz"

[[ "$(docker exec "$name" id -u):$(docker exec "$name" id -g)" == 1000:1000 ]] || fail "not running as 1000:1000"
if docker exec "$name" touch /app/written 2>/dev/null; then fail "the root filesystem is writable"; fi

mcp() {
  curl -fsS "$url/mcp" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2025-06-18' -d "$1" | sed -n 's/^data: //p'
}
server="$(mcp '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}' \
  | jq -er '.result.serverInfo | .name + " " + .version')" || fail "initialize failed"

tools="$(mcp '{"jsonrpc":"2.0","id":2,"method":"tools/list"}')"
# ebay_ping is always there; the rest is the buy-browse family.
expected='ebay_check_compatibility ebay_get_item ebay_get_item_by_legacy_id ebay_get_items ebay_get_items_by_item_group ebay_ping ebay_search ebay_search_by_image'
found="$(jq -r '[.result.tools[].name] | sort | join(" ")' <<<"$tools")"
[[ "$found" == "$expected" ]] || fail "expected tools: $expected"$'\n'"found tools:    $found"
jq -e 'all(.result.tools[]; .annotations.readOnlyHint == true)' <<<"$tools" >/dev/null || fail "a tool is not marked read-only"
[[ "$(mcp '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ebay_ping","arguments":{}}}' | jq -r '.result.content[0].text')" == ebay-mcp ]] || fail "ebay_ping failed"

# Kubernetes stops it with SIGTERM; it must not wait to be killed.
docker stop --timeout 10 "$name" >/dev/null
[[ "$(docker inspect --format '{{.State.ExitCode}}' "$name")" == 0 ]] || fail "did not stop cleanly"
echo "$server: $(wc -w <<<"$found" | tr -d ' ') read-only tools as 1000:1000 on a read-only filesystem: $found"
