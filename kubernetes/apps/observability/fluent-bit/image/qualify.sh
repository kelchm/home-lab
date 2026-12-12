#!/usr/bin/env bash
# Qualify a built Fluent Bit image on its native architecture:
# 1. Verify Os/Architecture, version, required build flags, and complete absence
#    of jemalloc (required for 64K-page arm64 kernels).
# 2. Dry-run both production configs offline under their hardened contracts.
# 3. Exercise live tail + LuaJIT (normalize.lua, unifi.lua) + OTLP delivery +
#    HTTP metrics/storage endpoints + clean SIGTERM exit against a local sink.
set -euo pipefail

image=${1:?exact image reference or local PR image ID}
report=${2:?qualification report directory}
expected_arch=${3:-$(uname -m)}
case "$expected_arch" in
    x86_64|amd64) expected_arch=amd64 ;;
    aarch64|arm64) expected_arch=arm64 ;;
    *) echo "unsupported expected arch: $expected_arch" >&2; exit 2 ;;
esac

mkdir -p "$report"
report=$(realpath "$report")
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$script_dir/../../../../.." && pwd)
app_config="$repo_root/kubernetes/apps/observability/fluent-bit/app/config"

scratch=$(mktemp -d)
name="fluent-bit-qualify-${expected_arch}-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-0}-$$"
sink_pid=
cleanup() {
    docker logs "$name" > "$report/fluent-bit.log" 2>&1 || true
    docker rm -f "$name" >/dev/null 2>&1 || true
    if [[ -n $sink_pid ]]; then
        kill "$sink_pid" 2>/dev/null || true
        wait "$sink_pid" 2>/dev/null || true
    fi
    rm -rf "$scratch"
}
trap cleanup EXIT

docker image inspect "$image" > "$report/inspect.json"
docker run --rm --network none "$image" -V > "$report/version.txt" 2>&1
docker run --rm --network none "$image" -h > "$report/help.txt" 2>&1
grep -E 'Build Flags\s*=' "$report/help.txt" > "$report/build-flags.txt"

# Offline config validation under the production security contexts.
docker run --rm --network none \
    --user 0:0 --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    --tmpfs /var/lib/fluent-bit:rw,nosuid,nodev,size=16m \
    --env TZ=UTC --env NODE_NAME=ci-qualify \
    --mount "type=bind,src=$app_config,dst=/fluent-bit/etc/conf,readonly" \
    "$image" -D -c /fluent-bit/etc/conf/fluent-bit.conf > "$report/dry-run-daemonset.log" 2>&1
grep -q 'configuration test is successful' "$report/dry-run-daemonset.log"

docker run --rm --network none \
    --user 65534:65534 --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    --tmpfs /var/lib/fluent-bit:rw,nosuid,nodev,size=16m \
    --mount "type=bind,src=$app_config/events,dst=/fluent-bit/etc/conf,readonly" \
    "$image" -D -c /fluent-bit/etc/conf/fluent-bit.conf > "$report/dry-run-events.log" 2>&1
grep -q 'configuration test is successful' "$report/dry-run-events.log"

# Live pipeline smoke test: tail (CRI + normalize.lua), UniFi UDP (unifi.lua),
# Talos TCP (talos_normalize), HTTP server, and OTLP output to a local sink.
chmod 755 "$scratch"
mkdir -p "$scratch/conf" "$scratch/logs"
cp "$app_config/parsers.conf" "$app_config/normalize.lua" "$app_config/unifi.lua" "$scratch/conf/"

# Reserve free loopback ports so concurrent or host services never collide.
read -r sink_port http_port syslog_port talos_port < <(python3 - <<'PY'
import socket
def free_port(kind):
    with socket.socket(socket.AF_INET, kind) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]
print(free_port(socket.SOCK_STREAM), free_port(socket.SOCK_STREAM),
      free_port(socket.SOCK_DGRAM), free_port(socket.SOCK_STREAM))
PY
)

# Derive a live test config from the real production config, keeping all Lua
# filters, parsers, storage settings, and OTLP headers intact while disabling
# only the in-cluster Kubernetes API filter (no API server in CI) and routing
# to our loopback ports.
python3 - "$app_config/fluent-bit.conf" "$scratch/conf/fluent-bit.conf" \
    "$sink_port" "$http_port" "$syslog_port" "$talos_port" <<'PY'
import pathlib, re, sys
src, dst, sink_p, http_p, sys_p, talos_p = sys.argv[1:]
text = pathlib.Path(src).read_text()
# Remove only the in-cluster [FILTER] Name kubernetes block.
text = re.sub(r"\[FILTER\]\n\s+Name\s+kubernetes\b.*?(?=\n\[|\Z)", "", text, flags=re.S)
text = re.sub(r"(\bHTTP_Listen\s+)\S+", r"\g<1>127.0.0.1", text)
text = re.sub(r"(\bHTTP_Port\s+)\d+", rf"\g<1>{http_p}", text)
text = re.sub(r"(\bListen\s+)0\.0\.0\.0", r"\g<1>127.0.0.1", text)
text = re.sub(r"(\bPort\s+)5140\b", rf"\g<1>{sys_p}", text)
text = re.sub(r"(\bPort\s+)5170\b", rf"\g<1>{talos_p}", text)
text = text.replace("victoria-logs-single-server.observability.svc.cluster.local", "127.0.0.1")
text = re.sub(r"(\bPort\s+)9428\b", rf"\g<1>{sink_p}", text)
pathlib.Path(dst).write_text(text)
PY

cat > "$scratch/logs/qualify-pod_observability_app-0123456789abcdef.log" <<'LOG'
2026-12-11T20:10:00.000000000Z stdout F 2026-12-11T20:10:00Z INFO fb-qualify-plain-probe
2026-12-11T20:10:01.000000000Z stdout F {"level":"warn","msg":"fb-qualify-json-probe","extra":null,"code":42}
LOG

rm -f "$report/sink-stats.json" "$report/sink-stats.json.tmp"
python3 -u - "$sink_port" "$report/sink-stats.json" <<'PY' > "$report/sink.log" 2>&1 &
import http.server, json, os, pathlib, sys, threading
port = int(sys.argv[1])
out = pathlib.Path(sys.argv[2])
lock = threading.Lock()
stats = {"total_posts": 0, "total_bytes": 0, "streams": {}, "markers": {}}
MARKERS = [
    b"fb-qualify-plain-probe",
    b"fb-qualify-json-probe",
    b"fb-qualify-unifi-probe",
    b"fb-qualify-cef-probe",
    b"fb-qualify-talos-probe",
    b"cef.device_product",
]
class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n)
        if self.path != "/insert/opentelemetry/v1/logs":
            self.send_response(404)
            self.end_headers()
            return
        sf = self.headers.get("VL-Stream-Fields", "")
        with lock:
            stats["total_posts"] += 1
            stats["total_bytes"] += n
            stats["streams"][sf] = stats["streams"].get(sf, 0) + 1
            for m in MARKERS:
                if m in body:
                    k = m.decode()
                    stats["markers"][k] = stats["markers"].get(k, 0) + 1
            tmp = out.with_suffix(".json.tmp")
            tmp.write_text(json.dumps(stats, indent=2, sort_keys=True) + "\n")
            os.replace(tmp, out)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b"{}")
    def do_GET(self):
        with lock:
            payload = json.dumps(stats, sort_keys=True).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(payload)
http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
PY
sink_pid=$!

for _ in {1..20}; do
    if curl --noproxy '*' --fail --silent "http://127.0.0.1:${sink_port}/" >/dev/null; then break; fi
    sleep 0.25
done
kill -0 "$sink_pid"

docker run -d --name "$name" --network host \
    --user 0:0 --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    --memory 256m \
    --tmpfs /var/lib/fluent-bit:rw,nosuid,nodev,size=32m \
    --env TZ=UTC --env NODE_NAME=ci-qualify \
    --mount "type=bind,src=$scratch/conf,dst=/fluent-bit/etc/conf,readonly" \
    --mount "type=bind,src=$scratch/logs,dst=/var/log/containers,readonly" \
    "$image" -c /fluent-bit/etc/conf/fluent-bit.conf >/dev/null

for _ in {1..40}; do
    if curl --noproxy '*' --fail --silent "http://127.0.0.1:${http_port}/" > "$report/http-root.json"; then break; fi
    sleep 0.25
done
[[ -s "$report/http-root.json" ]] || { echo "fluent-bit HTTP server never became ready" >&2; exit 1; }

python3 - "$syslog_port" "$talos_port" <<'PY'
import socket, sys
sys_p, talos_p = int(sys.argv[1]), int(sys.argv[2])
u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
u.sendto(b"<134>Dec 11 20:10:00 udm-pro kernel: fb-qualify-unifi-probe", ("127.0.0.1", sys_p))
u.sendto(b"Dec 11 20:10:00 udm-pro CEF:0|Ubiquiti|UniFi Network|9.0|100|fb-qualify-cef-probe|5|src=10.32.30.14 dst=10.32.10.5", ("127.0.0.1", sys_p))
u.close()
with socket.create_connection(("127.0.0.1", talos_p), timeout=5) as t:
    t.sendall(b'{"talos-time":"2026-12-11T20:10:00Z","talos-level":"info","talos-service":"machined","msg":"fb-qualify-talos-probe"}\n')
PY

# Wait up to 15s for all 6 expected markers to reach the OTLP sink.
for _ in {1..30}; do
    if [[ -f "$report/sink-stats.json" ]] && python3 - "$report/sink-stats.json" <<'PY'
import json, sys
s = json.loads(open(sys.argv[1]).read())
want = {
    "fb-qualify-plain-probe",
    "fb-qualify-json-probe",
    "fb-qualify-unifi-probe",
    "fb-qualify-cef-probe",
    "fb-qualify-talos-probe",
    "cef.device_product",
}
sys.exit(0 if want.issubset(s.get("markers", {}).keys()) else 1)
PY
    then
        break
    fi
    sleep 0.5
done

for _ in {1..20}; do
    if curl --noproxy '*' --fail --silent "http://127.0.0.1:${http_port}/api/v1/storage" > "$report/http-storage.json"; then break; fi
    sleep 0.5
done
[[ -s "$report/http-storage.json" ]] || { echo "fluent-bit /api/v1/storage never became ready" >&2; exit 1; }
curl --noproxy '*' --fail --silent "http://127.0.0.1:${http_port}/api/v1/metrics/prometheus" > "$report/http-metrics.txt"

docker stop -t 15 "$name" >/dev/null
exit_code=$(docker inspect -f '{{.State.ExitCode}}' "$name")
printf '%s\n' "$exit_code" > "$report/exit-code.txt"
[[ $exit_code == 0 ]] || { echo "fluent-bit exited with $exit_code on SIGTERM" >&2; exit 1; }

python3 "$repo_root/scripts/ci/fluent-bit-inputs.py" verify "$report" --arch "$expected_arch" > "$report/inventory.json"
cat "$report/inventory.json"
echo "Native linux/${expected_arch} Fluent Bit qualification passed (no jemalloc, LuaJIT + OTLP verified)."
